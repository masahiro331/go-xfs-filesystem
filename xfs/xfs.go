package xfs

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/xerrors"
)

var (
	_ fs.FS        = &FileSystem{}
	_ fs.ReadDirFS = &FileSystem{}
	_ fs.StatFS    = &FileSystem{}

	_ fs.File     = &File{}
	_ fs.FileInfo = &FileInfo{}
	_ fs.DirEntry = dirEntry{}

	ErrOpenSymlink = xerrors.New("symlink open not support")
)

var (
	ErrReadSizeFormat   = "failed to read size error: actual(%d), expected(%d)"
	ErrSeekOffsetFormat = "failed to seek offset error: actual(%d), expected(%d)"
)

// FileSystem is implemented io/fs FS interface
type FileSystem struct {
	r         io.ReaderAt
	PrimaryAG AG
	AGs       []AG

	cache Cache[string, any]

	// dirs holds the directories on the path resolved last, from the root
	// down, so that resolving a path lists only the directories after the
	// part it shares with that path. fs.WalkDir resolves a directory right
	// after its parent, so each directory is listed once in a walk.
	dirsMu sync.Mutex
	dirs   []*dirLevel
}

// dirLevel is a directory on a resolved path. It is never modified once
// built, so it may be used after dirs no longer holds it.
type dirLevel struct {
	// name is the path element of the directory, or "" for the root.
	name      string
	fileInfos []FileInfo
}

func Check(r io.Reader) bool {
	_, err := parseSuperBlock(r)
	if err != nil {
		return false
	}
	return true
}

func NewFS(r io.SectionReader, cache Cache[string, any]) (*FileSystem, error) {
	primaryAG, err := ParseAG(&r, 0)
	if err != nil {
		return nil, xerrors.Errorf("failed to parse primary allocation group: %w", err)
	}

	if cache == nil {
		cache = &mockCache[string, any]{}
	}
	fileSystem := FileSystem{
		r:         &r,
		PrimaryAG: *primaryAG,
		AGs:       []AG{*primaryAG},
		cache:     cache,
	}

	AGSize := int64(primaryAG.SuperBlock.Agblocks) * int64(primaryAG.SuperBlock.BlockSize)
	for i := int64(1); i < int64(primaryAG.SuperBlock.Agcount); i++ {
		ag, err := ParseAG(&r, AGSize*i)
		if err != nil {
			return nil, xerrors.Errorf("failed to parse allocation group %d: %w", i, err)
		}
		fileSystem.AGs = append(fileSystem.AGs, *ag)
	}
	return &fileSystem, nil
}

func (xfs *FileSystem) Close() error {
	return nil
}

// parseTimestamp converts an XFS on-disk timestamp to time.Time.
// XFS has two timestamp formats:
//   - Legacy: upper 32 bits = seconds (signed, since Unix epoch), lower 32 bits = nanoseconds
//     (xfs_timestamp_t is {__be32 t_sec, __be32 t_nsec}, read as big-endian uint64)
//   - Bigtime: 64-bit nanoseconds since Dec 13, 1901 20:45:52 UTC
//
// NOTE: This must be used for all inode timestamp fields (Atime, Mtime, Ctime, Crtime)
// when they are exposed, not just Mtime.
func parseTimestamp(ts uint64, bigtime bool) time.Time {
	if bigtime {
		// Bigtime format: 64-bit nanoseconds since bigtime epoch
		sec := int64(ts/1_000_000_000) - XFS_BIGTIME_EPOCH_OFFSET
		nsec := int64(ts % 1_000_000_000)
		return time.Unix(sec, nsec)
	}

	// Legacy format: upper 32 bits = t_sec (signed), lower 32 bits = t_nsec
	sec := int64(int32(ts >> 32))
	nsec := int64(ts & 0xFFFFFFFF)
	return time.Unix(sec, nsec)
}

func (xfs *FileSystem) Stat(name string) (fs.FileInfo, error) {
	const op = "stat"

	f, err := xfs.Open(name)
	if err != nil {
		info, err := xfs.ReadDirInfo(name)
		if err != nil {
			return nil, xfs.wrapError(op, name, xerrors.Errorf("failed to read dir info: %w", err))
		}
		return info, nil
	}
	return f.Stat()
}

func (xfs *FileSystem) newFile(dirEntry dirEntry) (*File, error) {
	var recs []BmbtRec
	if dirEntry.inode.regularExtent != nil {
		recs = dirEntry.inode.regularExtent.bmbtRecs
	} else if dirEntry.inode.regularBtree != nil {
		recs = dirEntry.inode.regularBtree.bmbtRecs
	} else {
		return nil, xerrors.Errorf("unsupported inode: %+v", dirEntry.inode)
	}

	dt := make(dataTable)
	for _, rec := range recs {
		p := rec.Unpack()
		// Unwritten extents (State == 1) are preallocated but not yet written.
		// They should be read as zero-filled data, so skip adding them to the table.
		if p.State != 0 {
			continue
		}
		physicalBlockOffset := xfs.PrimaryAG.SuperBlock.BlockToPhysicalOffset(p.StartBlock)
		for i := int64(0); i < int64(p.BlockCount); i++ {
			dt[int64(p.StartOff)+i] = physicalBlockOffset + i
		}
	}

	return &File{
		fs:           xfs,
		FileInfo:     dirEntry.FileInfo,
		buffer:       bytes.NewBuffer(nil),
		blockSize:    int64(xfs.PrimaryAG.SuperBlock.BlockSize),
		currentBlock: -1,
		table:        dt,
	}, nil
}

const readDirOp = "read directory"

func (xfs *FileSystem) ReadDir(name string) ([]fs.DirEntry, error) {
	dirEntries, err := xfs.readDirEntry(name)
	if err != nil {
		return nil, xfs.wrapError(readDirOp, name, err)
	}
	return dirEntries, nil
}

func (xfs *FileSystem) ReadDirInfo(name string) (fs.FileInfo, error) {
	if name == "/" {
		inode, err := xfs.getRootInode()
		if err != nil {
			return nil, xerrors.Errorf("failed to parse root inode: %w", err)
		}
		return FileInfo{
			name:    "/",
			inode:   inode,
			bigtime: xfs.PrimaryAG.SuperBlock.HasBigtime(),
		}, nil
	}
	name = strings.TrimRight(name, string(filepath.Separator))

	dirs, dir := path.Split(name)
	parent, err := xfs.resolveDir(dirs)
	if err != nil {
		return nil, xerrors.Errorf("failed to read dir entry: %w", err)
	}
	dir = strings.Trim(dir, string(filepath.Separator))
	for _, fileInfo := range parent.fileInfos {
		if isDotEntry(fileInfo.Name()) {
			continue
		}
		if fileInfo.Name() == dir {
			return fileInfo, nil
		}
	}

	return nil, fs.ErrNotExist
}

func (xfs *FileSystem) getRootInode() (*Inode, error) {
	inode, err := xfs.ParseInode(xfs.PrimaryAG.SuperBlock.Rootino)
	if err != nil {
		return nil, xerrors.Errorf("failed to parse root inode: %w", err)
	}
	return inode, nil
}

// TODO: support ReadFile Interface
func (xfs *FileSystem) ReadFile(name string) ([]byte, error) {
	panic("implement me")
}

// TODO: support GlobFS Interface
func (xfs *FileSystem) Glob(pattern string) ([]string, error) {
	panic("implement me")
}

func (xfs *FileSystem) wrapError(op, path string, err error) error {
	return &fs.PathError{
		Op:   op,
		Path: path,
		Err:  err,
	}
}

func (xfs *FileSystem) Open(name string) (fs.File, error) {
	const op = "open"

	if !fs.ValidPath(name) {
		return nil, xfs.wrapError(op, name, fs.ErrInvalid)
	}

	dirName, fileName := filepath.Split(name)
	dir, err := xfs.resolveDir(dirName)
	if err != nil {
		err = xfs.wrapError(readDirOp, dirName, err)
		return nil, xfs.wrapError(op, name, xerrors.Errorf("failed to read directory: %w", err))
	}

	// "." and ".." are directories, so the IsDir check also skips them.
	for _, fileInfo := range dir.fileInfos {
		if !fileInfo.IsDir() && fileInfo.Name() == fileName {
			entry := dirEntry{fileInfo}
			if entry.Type()&fs.ModeSymlink != 0 {
				return nil, ErrOpenSymlink
			}

			f, err := xfs.newFile(entry)
			if err != nil {
				return nil, xerrors.Errorf("failed to new file: %w", err)
			}

			return f, nil
		}
	}
	return nil, fs.ErrNotExist
}

// Valid on-disk inode sizes (XFS_DINODE_MIN_SIZE and XFS_DINODE_MAX_SIZE).
const (
	minInodeSize = 256
	maxInodeSize = 2048
)

// Valid filesystem block sizes (XFS_MIN_BLOCKSIZE and XFS_MAX_BLOCKSIZE).
const (
	minBlockSize = 512
	maxBlockSize = 65536
)

// readInode reads the on-disk inode n with a single ReadAt.
func (xfs *FileSystem) readInode(n uint64) ([]byte, error) {
	inodeSize := int(xfs.PrimaryAG.SuperBlock.Inodesize)
	if inodeSize < minInodeSize || inodeSize > maxInodeSize || inodeSize&(inodeSize-1) != 0 {
		return nil, xerrors.Errorf("invalid inode size: %d, must be a power of 2 between %d and %d", inodeSize, minInodeSize, maxInodeSize)
	}
	offset := int64(xfs.PrimaryAG.SuperBlock.InodeAbsOffset(n))
	buf, err := xfs.readAt(offset, inodeSize)
	if err != nil {
		return nil, xerrors.Errorf("failed to read inode %d: %w", n, err)
	}
	return buf, nil
}

// readBlockAt reads the n-th filesystem block with a single ReadAt.
func (xfs *FileSystem) readBlockAt(n int64) ([]byte, error) {
	blockSize := int64(xfs.PrimaryAG.SuperBlock.BlockSize)
	if blockSize < minBlockSize || blockSize > maxBlockSize || blockSize&(blockSize-1) != 0 {
		return nil, xerrors.Errorf("invalid block size: %d, must be a power of 2 between %d and %d", blockSize, minBlockSize, maxBlockSize)
	}
	buf, err := xfs.readAt(n*blockSize, int(blockSize))
	if err != nil {
		return nil, xerrors.Errorf("failed to read block %d: %w", n, err)
	}
	return buf, nil
}

// readAt reads exactly size bytes at offset without touching any shared
// seek position, so it is safe for concurrent use.
func (xfs *FileSystem) readAt(offset int64, size int) ([]byte, error) {
	buf := make([]byte, size)
	n, err := xfs.r.ReadAt(buf, offset)
	if n != size {
		// A short read means a truncated image; it must not look like io.EOF.
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, xerrors.Errorf(ErrReadSizeFormat+": %w", n, size, err)
	}
	// io.ReaderAt may return io.EOF along with a full read at the end of input,
	// but any other error means the data cannot be trusted.
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, xerrors.Errorf("failed to read at offset %d: %w", offset, err)
	}
	return buf, nil
}

func (xfs *FileSystem) readDirEntry(name string) ([]fs.DirEntry, error) {
	dir, err := xfs.resolveDir(name)
	if err != nil {
		return nil, err
	}

	// Build a new slice for each call, so that a caller changing it does not
	// change the entries that later calls see.
	var dirEntries []fs.DirEntry
	for _, fileInfo := range dir.fileInfos {
		// Skip current directory and parent directory
		// infinit loop in walkDir
		if isDotEntry(fileInfo.Name()) {
			continue
		}

		dirEntries = append(dirEntries, dirEntry{fileInfo})
	}
	return dirEntries, nil
}

func isDotEntry(name string) bool {
	return name == "." || name == ".."
}

// resolveDir lists the directory name and the directories on its path. It
// reuses the directories it shares with the path resolved last, and lists
// the rest.
func (xfs *FileSystem) resolveDir(name string) (*dirLevel, error) {
	elems := strings.Split(strings.Trim(filepath.Clean(name), string(filepath.Separator)), string(filepath.Separator))
	// when dir string is empty ("", "."), that is root directory
	if len(elems) == 1 && (elems[0] == "" || elems[0] == ".") {
		elems = nil
	}

	xfs.dirsMu.Lock()
	last := xfs.dirs
	xfs.dirsMu.Unlock()

	// levels[0] is the root and levels[i] is elems[i-1].
	levels := make([]*dirLevel, 0, len(elems)+1)
	if len(last) > 0 {
		levels = append(levels, last[0])
	} else {
		root, err := xfs.listRootDir()
		if err != nil {
			return nil, err
		}
		levels = append(levels, root)
	}

	listed := false
	for i, elem := range elems {
		if !listed && i+1 < len(last) && last[i+1].name == elem {
			levels = append(levels, last[i+1])
			continue
		}

		var inode *Inode
		for _, fileInfo := range levels[i].fileInfos {
			if fileInfo.Name() == elem {
				if !fileInfo.IsDir() {
					return nil, xerrors.Errorf("%s is file, directory: %w", fileInfo.Name(), fs.ErrNotExist)
				}
				inode = fileInfo.inode
				break
			}
		}
		if inode == nil {
			return nil, fs.ErrNotExist
		}

		fileInfos, err := xfs.listFileInfo(inode.inodeCore.Ino)
		if err != nil {
			return nil, xerrors.Errorf("failed to list directory entries inode: %d: %w", inode.inodeCore.Ino, err)
		}
		levels = append(levels, &dirLevel{name: elem, fileInfos: fileInfos})
		listed = true
	}

	// Keep the deeper directories of the last path when name is one of its
	// ancestors, as a walk goes back to an ancestor to open its files.
	if listed || len(last) == 0 {
		xfs.dirsMu.Lock()
		xfs.dirs = levels
		xfs.dirsMu.Unlock()
	}
	return levels[len(levels)-1], nil
}

func (xfs *FileSystem) listRootDir() (*dirLevel, error) {
	inode, err := xfs.getRootInode()
	if err != nil {
		return nil, xerrors.Errorf("failed to get root inode: %w", err)
	}

	fileInfos, err := xfs.listFileInfo(inode.inodeCore.Ino)
	if err != nil {
		return nil, xerrors.Errorf("failed to list root inode directory entries: %w", err)
	}
	return &dirLevel{fileInfos: fileInfos}, nil
}

func (xfs *FileSystem) listFileInfo(ino uint64) ([]FileInfo, error) {
	entries, err := xfs.listEntries(ino)
	if err != nil {
		return nil, xerrors.Errorf("failed to list entries: %w", err)
	}

	var fileInfos []FileInfo
	for _, entry := range entries {

		inode, err := xfs.ParseInode(entry.InodeNumber())
		if err != nil {
			return nil, xerrors.Errorf("failed to parse inode %d: %w", entry.InodeNumber(), err)
		}
		// The entry may outlive its inode when the image has directory changes
		// that only the log holds, such as a snapshot of a mounted filesystem.
		if inode.inodeCore.isFree() {
			continue
		}
		// TODO: mode use inode.InodeCore.Mode
		fileInfos = append(fileInfos,
			FileInfo{
				name:    entry.Name(),
				inode:   inode,
				bigtime: xfs.PrimaryAG.SuperBlock.HasBigtime(),
			},
		)
	}
	return fileInfos, nil
}

func (xfs *FileSystem) parseTree(bmbtRecs []BmbtRec) ([]Entry, error) {
	var entries []Entry
	for _, b := range bmbtRecs {
		p := b.Unpack()
		blockEntries, err := xfs.parseDir2Block(p)
		if err != nil {
			return nil, xerrors.Errorf("failed to parse dir2 block: %w", err)
		}
		for _, entry := range blockEntries {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

func (xfs *FileSystem) listEntries(ino uint64) ([]Entry, error) {
	inode, err := xfs.ParseInode(ino)
	if err != nil {
		return nil, xerrors.Errorf("failed to parse inode: %w", err)
	}

	if !inode.inodeCore.IsDir() {
		return nil, xerrors.New("error inode is not directory")
	}

	var entries []Entry
	if inode.directoryLocal != nil {
		for _, entry := range inode.directoryLocal.entries {
			entries = append(entries, entry)
		}
	} else if inode.directoryExtents != nil {
		if len(inode.directoryExtents.bmbtRecs) == 0 {
			return nil, xerrors.New("directory extents tree bmbtRecs is empty error")
		}
		entries, err = xfs.parseTree(inode.directoryExtents.bmbtRecs)
		if err != nil {
			return nil, xerrors.Errorf("failed to parse extents tree: %w", err)
		}
	} else if inode.directoryBtree != nil {
		if len(inode.directoryBtree.bmbtRecs) == 0 {
			return nil, xerrors.New("directory extents btree bmbtRecs is empty error")
		}
		entries, err = xfs.parseTree(inode.directoryBtree.bmbtRecs)
		if err != nil {
			return nil, xerrors.Errorf("failed to parse btree: %w", err)
		}

	} else {
		return nil, xerrors.New("not found entries")
	}

	return entries, nil
}

// FileInfo is implemented io/fs FileInfo interface
type FileInfo struct {
	name    string
	inode   *Inode
	bigtime bool
}

func (i FileInfo) IsDir() bool {
	return i.inode.inodeCore.IsDir()
}

func (i FileInfo) ModTime() time.Time {
	return parseTimestamp(i.inode.inodeCore.Mtime, i.bigtime)
}

func (i FileInfo) Size() int64 {
	return int64(i.inode.inodeCore.Size)
}

func (i FileInfo) Name() string {
	return i.name
}

func (i FileInfo) Sys() interface{} {
	return nil
}

func (i FileInfo) Mode() fs.FileMode {
	m := i.inode.inodeCore.Mode
	// Bottom 9 bits are same in fs.FileMode and XFS inode (unix permission bits)
	translatedMode := fs.FileMode(m & 0o777)

	// Bits 9-12 in the inode are sticky, setuid, and setgid bits
	if m&0o1000 != 0 {
		translatedMode |= fs.ModeSticky
	}
	if m&0o2000 != 0 {
		translatedMode |= fs.ModeSetgid
	}
	if m&0o4000 != 0 {
		translatedMode |= fs.ModeSetuid
	}

	// bits 13-16 are file type bits, defined in stat.h
	switch m & 0xF000 {
	case 0xC000:
		translatedMode |= fs.ModeSocket
	case 0xA000:
		translatedMode |= fs.ModeSymlink
	case 0x8000:
		// Regular file, no flags to set
	case 0x6000:
		translatedMode |= fs.ModeDevice
	case 0x4000:
		translatedMode |= fs.ModeDir
	case 0x2000:
		translatedMode |= fs.ModeCharDevice | fs.ModeDevice
	case 0x1000:
		translatedMode |= fs.ModeNamedPipe
	default:
		translatedMode |= fs.ModeIrregular
	}

	return translatedMode
}

// dirEntry is implemented io/fs DirEntry interface
type dirEntry struct {
	FileInfo
}

func (d dirEntry) Type() fs.FileMode {
	return d.FileInfo.Mode().Type()
}

func (d dirEntry) Info() (fs.FileInfo, error) { return d.FileInfo, nil }

// File is implemented io/fs File interface
type File struct {
	fs *FileSystem
	FileInfo

	buffer *bytes.Buffer

	blockSize    int64
	currentBlock int64
	table        dataTable
}

// map[offset]
type dataTable map[int64]int64

func (f *File) Stat() (fs.FileInfo, error) {
	return &f.FileInfo, nil
}

func (f *File) Read(buf []byte) (int, error) {
	if f.buffer == nil {
		return 0, io.EOF
	}
	if f.buffer.Len() == 0 {
		f.currentBlock++
		if f.currentBlock*f.blockSize >= f.Size() {
			f.buffer = nil
			return 0, io.EOF
		}
	} else {
		return f.buffer.Read(buf)
	}

	offset, ok := f.table[f.currentBlock]
	if !ok {
		if f.Size()-f.blockSize*f.currentBlock < f.blockSize {
			f.buffer.Write(make([]byte, f.Size()-f.blockSize*f.currentBlock))
		} else {
			f.buffer.Write(make([]byte, f.blockSize))
		}
	} else {
		b, err := f.fs.readBlockAt(offset)
		if err != nil {
			return 0, xerrors.Errorf("failed to read block: %w", err)
		}

		if f.Size()-f.blockSize*f.currentBlock < f.blockSize {
			b = b[:f.Size()-f.blockSize*f.currentBlock]
		}
		n, err := f.buffer.Write(b)
		if n != len(b) {
			return 0, xerrors.Errorf("write buffer error: actual(%d), expected(%d)", n, len(b))
		}
	}

	return f.buffer.Read(buf)
}

func (f *File) Close() error {
	return nil
}
