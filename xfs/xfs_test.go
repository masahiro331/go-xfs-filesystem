package xfs_test

import (
	"container/list"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/masahiro331/go-xfs-filesystem/xfs"
	"golang.org/x/xerrors"
)

func TestFileSystemCheckFileExtents(t *testing.T) {
	testFileCace := []struct {
		filesystem   string
		name         string
		expectedSize int
		mode         os.FileMode
		expectedErr  error
	}{
		{
			filesystem:   "testdata/image.xfs",
			name:         "fmt_extents_file_1024",
			expectedSize: 1024,
			mode:         0o644,
		},
		{
			filesystem:   "testdata/image.xfs",
			name:         "fmt_extents_file_4096",
			expectedSize: 4096,
			mode:         0o644,
		},
		{
			filesystem:   "testdata/image.xfs",
			name:         "fmt_extents_file_16384",
			expectedSize: 16384,
			mode:         0o644,
		},
		{
			filesystem:  "testdata/image.xfs",
			name:        "no_exist_file",
			expectedErr: fmt.Errorf("file does not exist"),
		},
		{
			filesystem:  "testdata/image.xfs",
			name:        "no_exist_directory/no_exist_file",
			expectedErr: fmt.Errorf("file does not exist"),
		},
	}

	for _, tt := range testFileCace {
		t.Run(fmt.Sprintf("test %s read", tt.name), func(t *testing.T) {
			f, err := os.Open(tt.filesystem)
			if err != nil {
				t.Fatal(err)
			}
			info, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}

			fileSystem, err := xfs.NewFS(*io.NewSectionReader(f, 0, info.Size()), nil)
			if err != nil {
				t.Fatal(err)
			}

			testFile, err := fileSystem.Open(tt.name)
			if err != nil {
				if tt.expectedErr == nil {
					t.Fatal(err)
				}
				if !strings.Contains(err.Error(), tt.expectedErr.Error()) {
					t.Fatalf("name: %s, expected: %s, actual %s", tt.name, tt.expectedErr.Error(), err.Error())
				}
				return
			}

			stat, err := testFile.Stat()
			if err != nil {
				t.Fatal(err)
			}

			if stat.Size() != int64(tt.expectedSize) {
				t.Errorf("expected %d, actual %d", tt.expectedSize, stat.Size())
			}
			if stat.Name() != tt.name {
				t.Errorf("expected %s, actual %s", tt.name, stat.Name())
			}
			if stat.Mode() != tt.mode {
				t.Errorf("expected %s, actual %s", tt.mode, stat.Mode())
			}
		})
	}
}

func TestFileSystemCheckWalkDir(t *testing.T) {
	testExecutableFileCases := []struct {
		filesystem    string
		name          string
		parentPath    string
		expectedFiles []string
	}{
		{
			filesystem: "testdata/image.xfs",
			name:       "search executable file",
			parentPath: "parent",
			expectedFiles: []string{
				"parent/child/child/child/child/child/executable",
				"parent/child/child/child/child/executable",
			},
		},
		{
			filesystem: "testdata/image.xfs",
			name:       "search executable file with root node",
			parentPath: "/",
			expectedFiles: []string{
				"/parent/child/child/child/child/child/executable",
				"/parent/child/child/child/child/executable",
			},
		},
		{
			filesystem: "testdata/image.xfs",
			name:       "search executable file with deep path",
			parentPath: "/parent/child/child/child/child/child/",
			expectedFiles: []string{
				"/parent/child/child/child/child/child/executable",
			},
		},
	}

	for _, tt := range testExecutableFileCases {
		t.Run(fmt.Sprintf(tt.name), func(t *testing.T) {
			f, err := os.Open(tt.filesystem)
			if err != nil {
				t.Fatal(err)
			}
			info, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}

			fileSystem, err := xfs.NewFS(*io.NewSectionReader(f, 0, info.Size()), nil)
			if err != nil {
				t.Fatal(err)
			}

			filePaths := []string{}
			err = fs.WalkDir(fileSystem, tt.parentPath, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return xerrors.Errorf("file walk error: %w", err)
				}
				if d.IsDir() {
					return nil
				}

				fileInfo, err := d.Info()
				if err != nil {
					t.Fatalf("failed to get file info: %v", err)
				}
				if fileInfo.Mode().Perm()&0111 == 0 {
					return nil
				}
				filePaths = append(filePaths, path)
				return nil
			})
			if err != nil {
				t.Fatalf("failed to walk dir: %v", err)
			}

			sort.Slice(filePaths, func(i, j int) bool { return filePaths[i] < filePaths[j] })
			sort.Slice(tt.expectedFiles, func(i, j int) bool { return tt.expectedFiles[i] < tt.expectedFiles[j] })
			if len(filePaths) != len(tt.expectedFiles) {
				t.Fatalf("length error: actual %d, expected %d", len(filePaths), len(tt.expectedFiles))
			}

			for i := 0; i < len(filePaths); i++ {
				if filePaths[i] != tt.expectedFiles[i] {
					t.Fatalf("%d: actual %s, expected: %s", i, filePaths[i], tt.expectedFiles[i])
				}
			}
		})
	}
}

func TestFileSystemCheckReadDir(t *testing.T) {

	testDirectoryCases := []struct {
		filesystem string
		name       string
		entriesLen int
	}{
		{
			filesystem: "testdata/image.xfs",
			name:       "fmt_extents_block_directories",
			entriesLen: 8,
		},
		{
			filesystem: "testdata/image.xfs",
			name:       "fmt_leaf_directories",
			entriesLen: 200,
		},
		{
			filesystem: "testdata/image.xfs",
			name:       "fmt_local_directory",
			entriesLen: 1,
		},
		{
			filesystem: "testdata/image.xfs",
			name:       "fmt_node_directories",
			entriesLen: 1024,
		},
	}

	for _, tt := range testDirectoryCases {
		t.Run(fmt.Sprintf("test %s read", tt.name), func(t *testing.T) {
			f, err := os.Open(tt.filesystem)
			if err != nil {
				t.Fatal(err)
			}
			info, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}

			fileSystem, err := xfs.NewFS(*io.NewSectionReader(f, 0, info.Size()), nil)
			if err != nil {
				t.Fatal(err)
			}
			dirEntries, err := fileSystem.ReadDir(tt.name)
			if err != nil {
				t.Fatal(err)
			}
			if len(dirEntries) != tt.entriesLen {
				t.Errorf("expected %d, actual %d", len(dirEntries), tt.entriesLen)
			}
		})
	}
}

func TestFileSystemCheckReadFile(t *testing.T) {
	testDirectoryCases := []struct {
		filesystem   string
		name         string
		expectedFile string
	}{
		{
			filesystem:   "testdata/image.xfs",
			name:         "etc/os-release",
			expectedFile: "testdata/os-release",
		},
	}

	for _, tt := range testDirectoryCases {
		t.Run(fmt.Sprintf("test %s read", tt.name), func(t *testing.T) {
			f, err := os.Open(tt.filesystem)
			if err != nil {
				t.Fatal(err)
			}
			info, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}

			fileSystem, err := xfs.NewFS(*io.NewSectionReader(f, 0, info.Size()), nil)
			if err != nil {
				t.Fatal(err)
			}
			file, err := fileSystem.Open(tt.name)
			if err != nil {
				t.Fatalf("failed to open file: %v", err)
			}
			expectedFile, err := os.Open(tt.expectedFile)
			if err != nil {
				t.Fatal(err)
			}

			buf, err := io.ReadAll(file)
			if err != nil {
				t.Fatal(err)
			}
			expectedBuf, err := io.ReadAll(expectedFile)
			if err != nil {
				t.Fatal(err)
			}
			if string(expectedBuf) != string(buf) {
				t.Fatalf("expected %s, actual %s", expectedBuf, buf)
			}
		})
	}
}

// testdata/dirblk8k.xfs has 8 KiB directory blocks on 4 KiB filesystem blocks
// (Dirblklog=1), which the other test images do not, so each directory block
// spans two filesystem blocks.
func TestFileSystemMultiBlockDirectoryBlocks(t *testing.T) {
	f, err := os.Open("testdata/dirblk8k.xfs")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	fileSystem, err := xfs.NewFS(*io.NewSectionReader(f, 0, info.Size()), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := fileSystem.PrimaryAG.SuperBlock.Dirblklog; got != 1 {
		t.Fatalf("Dirblklog = %d, want 1", got)
	}

	// block_dir, leaf_dir and node_dir are in block, leaf and node format.
	for _, tt := range []struct {
		dir     string
		entries int
	}{
		{dir: "block_dir", entries: 40},
		{dir: "leaf_dir", entries: 400},
		{dir: "node_dir", entries: 4000},
	} {
		t.Run(tt.dir, func(t *testing.T) {
			dirEntries, err := fileSystem.ReadDir(tt.dir)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]bool{}
			for i := 0; i < tt.entries; i++ {
				want[fmt.Sprintf("entry_with_a_reasonably_long_name_%05d", i)] = true
			}
			for _, e := range dirEntries {
				if !want[e.Name()] {
					t.Errorf("unexpected or duplicate entry %q", e.Name())
				}
				delete(want, e.Name())
			}
			if len(want) != 0 {
				t.Errorf("%d entries missing", len(want))
			}
		})
	}

	file, err := fileSystem.Open("multi_block_file")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	// multi_block_file holds the output of `seq -w 1 4000`.
	const wantSum = "75af5fcf1fdb4e79a5a0ec92c697ee90d1d3b87b6f2c50c1dbf668c089743894"
	if got := fmt.Sprintf("%x", sha256.Sum256(b)); len(b) != 20000 || got != wantSum {
		t.Errorf("multi_block_file: %d bytes, sha256 %s; want 20000 bytes, sha256 %s", len(b), got, wantSum)
	}
}

func openImage(t testing.TB, image string) *xfs.FileSystem {
	t.Helper()
	f, err := os.Open(image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	fileSystem, err := xfs.NewFS(*io.NewSectionReader(f, 0, info.Size()), nil)
	if err != nil {
		t.Fatal(err)
	}
	return fileSystem
}

// describeInfo returns the attributes that a scan of info sees.
func describeInfo(info fs.FileInfo) string {
	return fmt.Sprintf("%s %s %d %s", info.Name(), info.Mode(), info.Size(), info.ModTime().UTC())
}

// describe returns what ReadDir, Stat and Open return for name, errors
// included.
func describe(fileSystem *xfs.FileSystem, name string) string {
	var b strings.Builder
	entries, err := fileSystem.ReadDir(name)
	if err != nil {
		fmt.Fprintf(&b, "ReadDir: %v\n", err)
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			fmt.Fprintf(&b, "ReadDir %s: %v\n", e.Name(), err)
			continue
		}
		fmt.Fprintf(&b, "ReadDir %s %s\n", e.Type(), describeInfo(info))
	}

	if info, err := fileSystem.Stat(name); err != nil {
		fmt.Fprintf(&b, "Stat: %v\n", err)
	} else {
		fmt.Fprintf(&b, "Stat: %s\n", describeInfo(info))
	}

	f, err := fileSystem.Open(name)
	if err != nil {
		fmt.Fprintf(&b, "Open: %v\n", err)
		return b.String()
	}
	defer f.Close()
	sum := crc32.NewIEEE()
	if _, err := io.Copy(sum, f); err != nil {
		fmt.Fprintf(&b, "Read: %v\n", err)
	}
	fmt.Fprintf(&b, "Read: %x\n", sum.Sum32())
	return b.String()
}

// walkPaths returns the paths in image, without the leading "/", sampled
// evenly down to at most n, and paths that do not resolve.
func walkPaths(t *testing.T, image string, n int) []string {
	t.Helper()
	var dirs, files []string
	err := fs.WalkDir(openImage(t, image), "/", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == "/" {
			return nil
		}
		p = strings.TrimPrefix(p, "/")
		if d.IsDir() {
			dirs = append(dirs, p)
		} else {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) == 0 || len(files) == 0 {
		t.Fatalf("need a directory and a file in %s, found %d and %d", image, len(dirs), len(files))
	}

	all := make([]string, 0, len(dirs)+len(files))
	all = append(append(all, dirs...), files...)
	sort.Strings(all)
	var paths []string
	step := (len(all) + n - 1) / n
	for i := 0; i < len(all); i += step {
		paths = append(paths, all[i])
	}
	return append(paths,
		"", ".", "/",
		"no_exist",
		"no_exist_directory/no_exist_file",
		path.Join(dirs[len(dirs)-1], "no_exist"),
		path.Join(files[0], "under_a_file"),
		"../"+files[0],
	)
}

// TestFileSystemReusesDirectories checks that a FileSystem used for many
// paths in a row returns the same as a new FileSystem for each path, which
// has no directory to reuse, whatever the order of the paths.
func TestFileSystemReusesDirectories(t *testing.T) {
	for _, image := range []string{"testdata/image.xfs", "testdata/image40.xfs", "testdata/dirblk8k.xfs"} {
		image := image
		t.Run(image, func(t *testing.T) {
			paths := walkPaths(t, image, 32)
			want := make(map[string]string)
			for _, p := range paths {
				want[p] = describe(openImage(t, image), p)
			}

			reversed := make([]string, len(paths))
			for i, p := range paths {
				reversed[len(paths)-1-i] = p
			}
			shuffled := append([]string(nil), paths...)
			rand.New(rand.NewSource(1)).Shuffle(len(shuffled), func(i, j int) {
				shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
			})

			for _, order := range []struct {
				name  string
				paths []string
			}{
				{"walk order", paths},
				{"reversed", reversed},
				{"shuffled", shuffled},
			} {
				fileSystem := openImage(t, image)
				for _, p := range order.paths {
					if got := describe(fileSystem, p); got != want[p] {
						t.Errorf("%s: %q:\ngot:\n%s\nwant:\n%s", order.name, p, got, want[p])
					}
				}
			}
		})
	}
}

// TestReadDirReturnsNewSlice checks that changing a slice ReadDir returned
// does not change what the next call returns.
func TestReadDirReturnsNewSlice(t *testing.T) {
	fileSystem := openImage(t, "testdata/image.xfs")
	first, err := fileSystem.ReadDir("/")
	if err != nil {
		t.Fatal(err)
	}
	want := make([]string, len(first))
	for i, e := range first {
		want[i] = e.Name()
	}
	for i := range first {
		first[i] = nil
	}

	second, err := fileSystem.ReadDir("/")
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != len(want) {
		t.Fatalf("ReadDir returned %d entries, want %d", len(second), len(want))
	}
	for i, e := range second {
		if e == nil || e.Name() != want[i] {
			t.Fatalf("entry %d changed after the slice of an earlier call was changed", i)
		}
	}
}

// walkTree returns the attributes of each path under root, and the checksum
// of the contents of each regular file.
func walkTree(fileSystem *xfs.FileSystem, root string) (map[string]string, error) {
	tree := make(map[string]string)
	err := fs.WalkDir(fileSystem, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		tree[p] = describeInfo(info)
		if !d.Type().IsRegular() {
			return nil
		}
		f, err := fileSystem.Open(strings.TrimPrefix(p, "/"))
		if err != nil {
			return err
		}
		defer f.Close()
		sum := crc32.NewIEEE()
		if _, err := io.Copy(sum, f); err != nil {
			return err
		}
		tree[p] += fmt.Sprintf(" %x", sum.Sum32())
		return nil
	})
	return tree, err
}

// TestFileSystemConcurrentWalk walks different directories of one FileSystem
// at the same time, so that each walk replaces the directories the others
// reuse. Run with -race.
func TestFileSystemConcurrentWalk(t *testing.T) {
	const image = "testdata/image.xfs"
	top, err := openImage(t, image).ReadDir("/")
	if err != nil {
		t.Fatal(err)
	}
	var roots []string
	for _, e := range top {
		if e.IsDir() {
			roots = append(roots, "/"+e.Name())
		}
	}
	if len(roots) < 2 {
		t.Fatalf("need at least 2 directories in the root, found %d", len(roots))
	}

	want := make(map[string]map[string]string)
	for _, root := range roots {
		tree, err := walkTree(openImage(t, image), root)
		if err != nil {
			t.Fatal(err)
		}
		want[root] = tree
	}

	fileSystem := openImage(t, image)
	got := make(map[string]map[string]string)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, root := range roots {
		root := root
		wg.Add(1)
		go func() {
			defer wg.Done()
			tree, err := walkTree(fileSystem, root)
			if err != nil {
				t.Errorf("failed to walk %s: %v", root, err)
				return
			}
			mu.Lock()
			got[root] = tree
			mu.Unlock()
		}()
	}
	wg.Wait()

	for _, root := range roots {
		if len(got[root]) != len(want[root]) {
			t.Errorf("%s: walked %d paths, want %d", root, len(got[root]), len(want[root]))
		}
		for p, w := range want[root] {
			if g := got[root][p]; g != w {
				t.Errorf("%s: got %q, want %q", p, g, w)
			}
		}
	}
}

// countingReaderAt counts ReadAt calls per offset and the block fetches a
// fixed-size LRU block cache in front of the reader would make, like a
// reader that fetches remote storage in large blocks.
type countingReaderAt struct {
	r io.ReaderAt

	blockSize int64
	maxBlocks int

	mu      sync.Mutex
	reads   int
	ranges  map[readRange]int
	fetches int
	lru     *list.List
	blocks  map[int64]*list.Element
}

func newCountingReaderAt(r io.ReaderAt, blockSize int64, maxBlocks int) *countingReaderAt {
	return &countingReaderAt{
		r:         r,
		blockSize: blockSize,
		maxBlocks: maxBlocks,
		ranges:    map[readRange]int{},
		lru:       list.New(),
		blocks:    map[int64]*list.Element{},
	}
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.mu.Lock()
	c.reads++
	c.ranges[readRange{off: off, size: len(p)}]++
	if len(p) > 0 {
		for b := off / c.blockSize; b <= (off+int64(len(p))-1)/c.blockSize; b++ {
			if e, ok := c.blocks[b]; ok {
				c.lru.MoveToFront(e)
				continue
			}
			c.fetches++
			c.blocks[b] = c.lru.PushFront(b)
			if c.lru.Len() > c.maxBlocks {
				last := c.lru.Back()
				c.lru.Remove(last)
				delete(c.blocks, last.Value.(int64))
			}
		}
	}
	c.mu.Unlock()
	return c.r.ReadAt(p, off)
}

type readRange struct {
	off  int64
	size int
}

// maxReadsOfSize returns the largest number of ReadAt calls of size bytes at
// one offset.
func (c *countingReaderAt) maxReadsOfSize(size int) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	var m int
	for r, n := range c.ranges {
		if r.size == size && n > m {
			m = n
		}
	}
	return m
}

func newCountingFS(t testing.TB, image string, blockSize int64, maxBlocks int) (*xfs.FileSystem, *countingReaderAt) {
	t.Helper()
	f, err := os.Open(image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	counter := newCountingReaderAt(f, blockSize, maxBlocks)
	fileSystem, err := xfs.NewFS(*io.NewSectionReader(counter, 0, info.Size()), nil)
	if err != nil {
		t.Fatal(err)
	}
	return fileSystem, counter
}

// walkAndOpen walks the tree like a scanner does: ReadDir for every directory
// and Open and Read for every regular file.
func walkAndOpen(t testing.TB, fileSystem *xfs.FileSystem) {
	t.Helper()
	err := fs.WalkDir(fileSystem, "/", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		f, err := fileSystem.Open(strings.TrimPrefix(p, "/"))
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(io.Discard, f)
		return err
	})
	if err != nil {
		t.Fatalf("failed to walk: %v", err)
	}
}

// TestWalkDirReadsEachDirectoryOnce checks that a walk does not list the
// ancestors of a directory again for every ReadDir and Open, so it reads each
// directory block, like each file block, only once.
func TestWalkDirReadsEachDirectoryOnce(t *testing.T) {
	for _, image := range []string{"testdata/image.xfs", "testdata/image40.xfs", "testdata/dirblk8k.xfs"} {
		image := image
		t.Run(image, func(t *testing.T) {
			fileSystem, counter := newCountingFS(t, image, 512*1024, 128)
			walkAndOpen(t, fileSystem)
			t.Logf("ReadAt calls: %d, 512 KiB block fetches: %d", counter.reads, counter.fetches)
			// Inodes are not checked: listing a directory reads the inode of
			// each entry, "." and ".." included, so the inode of a directory
			// is read again for each of its subdirectories.
			blockSize := int(fileSystem.PrimaryAG.SuperBlock.BlockSize)
			if got := counter.maxReadsOfSize(blockSize); got > 1 {
				t.Errorf("a block was read %d times during the walk, want at most once", got)
			}
		})
	}
}

// failingReader fails the reads that overlap [off, end) while failures is
// above zero.
type failingReader struct {
	r        io.ReaderAt
	off, end int64

	mu       sync.Mutex
	failures int
}

var errReadFailed = errors.New("read failed")

func (f *failingReader) ReadAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	fail := f.failures > 0 && off < f.end && f.off < off+int64(len(p))
	if fail {
		f.failures--
	}
	f.mu.Unlock()
	if fail {
		return 0, errReadFailed
	}
	return f.r.ReadAt(p, off)
}

// openFailingImage opens testdata/image.xfs with the first failures reads of
// block 1383 failing. Block 1383 holds the entries of fmt_leaf_directories.
func openFailingImage(t *testing.T, failures int) *xfs.FileSystem {
	t.Helper()
	f, err := os.Open("testdata/image.xfs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	r := &failingReader{r: f, off: 1383 * 4096, end: 1384 * 4096, failures: failures}
	fileSystem, err := xfs.NewFS(*io.NewSectionReader(r, 0, info.Size()), nil)
	if err != nil {
		t.Fatal(err)
	}
	return fileSystem
}

// TestResolveAfterReadFailure checks that a directory that failed to be listed
// is listed again by the next call, rather than kept as it was.
func TestResolveAfterReadFailure(t *testing.T) {
	fileSystem := openFailingImage(t, 1)
	if _, err := fileSystem.ReadDir("fmt_leaf_directories"); !errors.Is(err, errReadFailed) {
		t.Fatalf("ReadDir(fmt_leaf_directories) = %v, want %v", err, errReadFailed)
	}
	entries, err := fileSystem.ReadDir("fmt_leaf_directories")
	if err != nil {
		t.Fatalf("ReadDir(fmt_leaf_directories) after the failure: %v", err)
	}
	if len(entries) != 200 {
		t.Errorf("ReadDir(fmt_leaf_directories) returned %d entries, want 200", len(entries))
	}
	f, err := fileSystem.Open("fmt_leaf_directories/1")
	if err != nil {
		t.Fatalf("Open(fmt_leaf_directories/1) after the failure: %v", err)
	}
	f.Close()
}

// TestPathErrors pins the error messages, which callers parse in their logs.
func TestPathErrors(t *testing.T) {
	const readFailure = "failed to list directory entries inode: 11086: failed to list entries: failed to parse extents tree: failed to parse dir2 block: failed to read block: failed to read block 1383: failed to read size error: actual(0), expected(4096): read failed"
	tests := []struct {
		name string
		call func(*xfs.FileSystem) error
		fail bool // fail the reads of the fmt_leaf_directories entries
		want string
	}{
		{
			name: "open in missing directory",
			call: func(f *xfs.FileSystem) error { _, err := f.Open("no_exist/a"); return err },
			want: "open no_exist/a: failed to read directory: read directory no_exist/: file does not exist",
		},
		{
			name: "open under a file",
			call: func(f *xfs.FileSystem) error { _, err := f.Open("fmt_extents_file_1024/a"); return err },
			want: "open fmt_extents_file_1024/a: failed to read directory: read directory fmt_extents_file_1024/: fmt_extents_file_1024 is file, directory: file does not exist",
		},
		{
			name: "open missing file",
			call: func(f *xfs.FileSystem) error { _, err := f.Open("fmt_leaf_directories/no_exist"); return err },
			want: "file does not exist",
		},
		{
			name: "open with read failure",
			call: func(f *xfs.FileSystem) error { _, err := f.Open("fmt_leaf_directories/1"); return err },
			fail: true,
			want: "open fmt_leaf_directories/1: failed to read directory: read directory fmt_leaf_directories/: " + readFailure,
		},
		{
			name: "read missing directory",
			call: func(f *xfs.FileSystem) error { _, err := f.ReadDir("fmt_leaf_directories/no_exist"); return err },
			want: "read directory fmt_leaf_directories/no_exist: file does not exist",
		},
		{
			name: "read directory under a file",
			call: func(f *xfs.FileSystem) error { _, err := f.ReadDir("fmt_extents_file_1024/a"); return err },
			want: "read directory fmt_extents_file_1024/a: fmt_extents_file_1024 is file, directory: file does not exist",
		},
		{
			name: "read a file as a directory",
			call: func(f *xfs.FileSystem) error { _, err := f.ReadDir("fmt_extents_file_1024"); return err },
			want: "read directory fmt_extents_file_1024: fmt_extents_file_1024 is file, directory: file does not exist",
		},
		{
			name: "read directory with read failure",
			call: func(f *xfs.FileSystem) error { _, err := f.ReadDir("fmt_leaf_directories"); return err },
			fail: true,
			want: "read directory fmt_leaf_directories: " + readFailure,
		},
		{
			name: "stat missing file",
			call: func(f *xfs.FileSystem) error { _, err := f.Stat("fmt_leaf_directories/no_exist"); return err },
			want: "stat fmt_leaf_directories/no_exist: failed to read dir info: file does not exist",
		},
		{
			name: "stat with read failure",
			call: func(f *xfs.FileSystem) error { _, err := f.Stat("fmt_leaf_directories/1"); return err },
			fail: true,
			want: "stat fmt_leaf_directories/1: failed to read dir info: failed to read dir entry: " + readFailure,
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			failures := 0
			if tt.fail {
				failures = 100
			}
			err := tt.call(openFailingImage(t, failures))
			if err == nil {
				t.Fatal("got no error")
			}
			if err.Error() != tt.want {
				t.Errorf("error = %q\nwant    %q", err.Error(), tt.want)
			}
		})
	}
}
