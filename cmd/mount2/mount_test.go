//go:build linux

package mount2

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	fusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/cmd/mountlib"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest/mockfs"
	"github.com/rclone/rclone/fstest/mockobject"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/rclone/rclone/vfs/vfstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestMount(t *testing.T) {
	vfstest.RunTests(t, false, vfscommon.CacheModeOff, true, mount)
}

type foreignInodeNode struct {
	fusefs.Inode
}

var _ fusefs.InodeEmbedder = (*foreignInodeNode)(nil)

func TestNodeLookupChildFallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(*mount2NodeFixture) *Node
		leaf      string
		wantName  string
		wantErrno syscall.Errno
	}{
		{
			name:     "success via dir.Stat",
			setup:    func(f *mount2NodeFixture) *Node { return f.root },
			leaf:     "file1",
			wantName: "file1",
		},
		{
			name: "vfsDir nil fallback",
			setup: func(f *mount2NodeFixture) *Node {
				f.root.vfsDir.Store(nil)
				return f.root
			},
			leaf:     "file1",
			wantName: "file1",
		},
		{
			name: "type assert miss leaves nil dir fallback",
			setup: func(f *mount2NodeFixture) *Node {
				return f.node["file1"]
			},
			wantName: "file1",
		},
		{
			name:      "error translation",
			setup:     func(f *mount2NodeFixture) *Node { return f.root },
			leaf:      "missing",
			wantErrno: syscall.ENOENT,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newMount2NodeFixture(t, "file1")
			node := tc.setup(fixture)
			got, errno := node.lookupChild(tc.leaf)
			require.Equal(t, tc.wantErrno, errno, "errno")
			if tc.wantErrno != 0 {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tc.wantName, got.Name())
		})
	}
}

func TestNodeLookupSelfFallback(t *testing.T) {
	for _, tc := range []struct {
		name            string
		setup           func(*testing.T, *mount2NodeFixture) *Node
		wantName        string
		wantErrno       syscall.Errno
		wantErrFallback bool
	}{
		{
			name:     "root VFS Stat path",
			setup:    func(t *testing.T, f *mount2NodeFixture) *Node { return f.root },
			wantName: "/",
		},
		{
			name:     "success via parent lookupChild",
			setup:    func(t *testing.T, f *mount2NodeFixture) *Node { return f.node["file1"] },
			wantName: "file1",
		},
		{
			name: "parent nil fallback",
			setup: func(t *testing.T, f *mount2NodeFixture) *Node {
				child := f.node["file1"]
				ok, _ := f.root.EmbeddedInode().RmChild("file1")
				require.True(t, ok, "detach file1 child")
				_, parent := child.EmbeddedInode().Parent()
				require.Nil(t, parent, "detached child parent")
				require.NotSame(t, f.fsys.root, child, "detached child should not be root")
				return child
			},
			wantErrFallback: true,
		},
		{
			name: "parent non Node fallback",
			setup: func(t *testing.T, f *mount2NodeFixture) *Node {
				foreign := &foreignInodeNode{}
				foreignInode := f.root.NewInode(f.ctx, foreign, fusefs.StableAttr{Mode: fuse.S_IFDIR | 0755})
				require.True(t, f.root.EmbeddedInode().AddChild("foreign", foreignInode, false))
				vfsNode, err := f.dir.Stat("file1")
				require.NoError(t, err)
				child := newNode(f.fsys, vfsNode)
				var out fuse.EntryOut
				f.fsys.setEntryOut(vfsNode, &out)
				childInode := foreign.NewInode(f.ctx, child, fusefs.StableAttr{Mode: out.Attr.Mode})
				require.True(t, foreignInode.AddChild("file1", childInode, false))
				return child
			},
			wantErrFallback: true,
		},
		{
			name: "parent vfsDir nil chained fallback",
			setup: func(t *testing.T, f *mount2NodeFixture) *Node {
				f.root.vfsDir.Store(nil)
				return f.node["file1"]
			},
			wantName: "file1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newMount2NodeFixture(t, "file1")
			got, errno := tc.setup(t, fixture).lookupSelf()
			if tc.wantErrFallback {
				require.NotEqual(t, syscall.Errno(0), errno, "errno")
				assert.Nil(t, got)
				return
			}
			require.Equal(t, tc.wantErrno, errno, "errno")
			if tc.wantErrno != 0 {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tc.wantName, got.Name())
		})
	}
}

type mount2LocalFixture struct {
	backing  string
	mount    string
	counting *countingStatFs
	mnt      *mountlib.MountPoint
}

// newMountedLocalFixture mounts a local directory holding files. Each adjust
// runs on the mount and VFS options before the mount is made.
func newMountedLocalFixture(t *testing.T, files map[string]string, adjust ...func(*mountlib.Options, *vfscommon.Options)) *mount2LocalFixture {
	t.Helper()
	ctx := context.Background()
	backing := t.TempDir()
	for name, contents := range files {
		fullPath := filepath.Join(backing, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0777))
		require.NoError(t, os.WriteFile(fullPath, []byte(contents), 0666))
	}

	baseFs, err := fs.NewFs(ctx, backing)
	require.NoError(t, err)
	countingFs := &countingStatFs{Fs: baseFs}

	mountPoint := t.TempDir()
	mountOpt := mountlib.Opt
	mountOpt.AttrTimeout = fs.Duration(50 * time.Millisecond)
	vfsOpt := vfscommon.Opt
	vfsOpt.DirCacheTime = fs.Duration(50 * time.Millisecond)
	for _, fn := range adjust {
		fn(&mountOpt, &vfsOpt)
	}

	mnt := mountlib.NewMountPoint(mount, mountPoint, countingFs, &mountOpt, &vfsOpt)
	mounted := false
	t.Cleanup(func() {
		if mounted {
			require.NoError(t, mnt.Unmount())
		}
	})
	_, err = mnt.Mount()
	require.NoError(t, err)
	mounted = true

	return &mount2LocalFixture{
		backing:  backing,
		mount:    mountPoint,
		counting: countingFs,
		mnt:      mnt,
	}
}

func requireDirNames(t *testing.T, dir string) map[string]struct{} {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		names[entry.Name()] = struct{}{}
	}
	return names
}

func requireEventuallyNotExist(t *testing.T, filePath string) {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	var err error
	for {
		_, err = os.Stat(filePath)
		if os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			require.True(t, os.IsNotExist(err), "path %q error = %v", filePath, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func forgetMountedRoot(t *testing.T, f *mount2LocalFixture) {
	t.Helper()
	root, err := f.mnt.VFS.Root()
	require.NoError(t, err)
	root.ForgetAll()
}

func TestMount2LookupRenameRace(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *mount2LocalFixture)
	}{
		{
			name: "CHILD rename mid Lookup",
			run: func(t *testing.T, f *mount2LocalFixture) {
				require.NoError(t, os.Rename(filepath.Join(f.backing, "file1"), filepath.Join(f.backing, "file1_renamed")))
				forgetMountedRoot(t, f)
				requireEventuallyNotExist(t, filepath.Join(f.mount, "file1"))
				_, newErr := os.Stat(filepath.Join(f.mount, "file1_renamed"))
				require.NoError(t, newErr)
			},
		},
		{
			name: "SELF rename mid Getattr",
			run: func(t *testing.T, f *mount2LocalFixture) {
				file, err := os.Open(filepath.Join(f.mount, "file1"))
				require.NoError(t, err)
				defer func() { require.NoError(t, file.Close()) }()
				require.NoError(t, os.Rename(filepath.Join(f.backing, "file1"), filepath.Join(f.backing, "file1_renamed")))
				_, statErr := file.Stat()
				assert.NoError(t, statErr)
			},
		},
		{
			name: "parent rename mid Lookup",
			run: func(t *testing.T, f *mount2LocalFixture) {
				require.NoError(t, os.Rename(filepath.Join(f.backing, "dir1"), filepath.Join(f.backing, "dir2")))
				forgetMountedRoot(t, f)
				requireEventuallyNotExist(t, filepath.Join(f.mount, "dir1", "file1"))
				_, newErr := os.Stat(filepath.Join(f.mount, "dir2", "file1"))
				require.NoError(t, newErr)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, newMountedLocalFixture(t, map[string]string{
				"file1":      "file1",
				"dir1/file1": "nested",
			}))
		})
	}
}

func TestMount2OpendirHandleStaleness(t *testing.T) {
	fixture := newMount2NodeFixture(t, "file1", "file2", "file3")
	fh, _, errno := fixture.root.OpendirHandle(fixture.ctx, 0)
	require.Equal(t, syscall.Errno(0), errno, "OpendirHandle errno")
	dirHandle, ok := fh.(*mount2DirHandle)
	require.True(t, ok, "handle is %T", fh)
	defer dirHandle.Releasedir(fixture.ctx, 0)

	snapshotHasFile2 := false
	for _, entry := range dirHandle.entries {
		snapshotHasFile2 = snapshotHasFile2 || entry.Name == "file2"
	}
	require.True(t, snapshotHasFile2, "opened handle snapshot should contain file2")

	fixture.dir.DelVirtual("file2")

	var out fuse.EntryOut
	_, errno = dirHandle.Lookup(fixture.ctx, "file2", &out)
	require.Equal(t, syscall.ENOENT, errno, "handle Lookup should reflect external removal")
}

func TestMount2OpendirHandleVirtualEntries(t *testing.T) {
	fixture := newMountedLocalFixture(t, map[string]string{
		"file1": "file1",
	})
	require.NoError(t, fixture.mnt.VFS.AddVirtual("virtual-file", 12, false))

	names := requireDirNames(t, fixture.mount)
	require.Contains(t, names, "virtual-file")
	_, err := os.Stat(filepath.Join(fixture.mount, "virtual-file"))
	assert.NoError(t, err)
}

func TestMount2OpendirHandleConcurrent(t *testing.T) {
	fixture := newMountedLocalFixture(t, map[string]string{
		"dir/file1": "file1",
		"dir/file2": "file2",
		"dir/file3": "file3",
	})

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 3 {
				names := requireDirNames(t, filepath.Join(fixture.mount, "dir"))
				if _, ok := names["file1"]; !ok {
					errs <- syscall.ENOENT
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		assert.NoError(t, err)
	}
}

func TestMountOptionsSyncRead(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		asyncRead                bool
		links                    bool
		wantSyncRead             bool
		wantEnableSymlinkCaching bool
	}{
		{name: "async read enabled without links", asyncRead: true, wantSyncRead: false},
		{name: "async read disabled without links", asyncRead: false, wantSyncRead: true},
		{name: "async read enabled with links", asyncRead: true, links: true, wantSyncRead: false, wantEnableSymlinkCaching: true},
		{name: "async read disabled with links", asyncRead: false, links: true, wantSyncRead: true, wantEnableSymlinkCaching: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mountOpt := mountlib.Opt
			mountOpt.AsyncRead = tc.asyncRead
			fsys := &FS{
				VFS: &vfs.VFS{Opt: vfscommon.Options{Links: tc.links}},
				opt: &mountOpt,
			}

			got := mountOptions(fsys, nil, &mountOpt)

			assert.Equal(t, tc.wantSyncRead, got.SyncRead)
			assert.Equal(t, tc.wantEnableSymlinkCaching, got.EnableSymlinkCaching)
		})
	}
}

func TestSetNegativeTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout fs.Duration
		wantSet bool
	}{
		{name: "zero attr timeout", timeout: 0, wantSet: false},
		{name: "positive attr timeout", timeout: fs.Duration(time.Second), wantSet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mountOpt := mountlib.Options{AttrTimeout: tc.timeout}
			opts := fusefs.Options{
				AttrTimeout: (*time.Duration)(&mountOpt.AttrTimeout),
			}

			setNegativeTimeout(&opts, &mountOpt.AttrTimeout)

			if !tc.wantSet {
				assert.Nil(t, opts.NegativeTimeout)
				return
			}
			require.NotNil(t, opts.NegativeTimeout)
			assert.True(t, opts.NegativeTimeout == opts.AttrTimeout, "NegativeTimeout should alias AttrTimeout")
			assert.Equal(t, *opts.AttrTimeout, *opts.NegativeTimeout)
		})
	}
}

// fakeVFSHandle is a minimal vfs.Handle stub used by passthrough fd tests. It
// returns a *vfs.File node for the FileHandle.PassthroughFd type guard and a
// caller-owned fd from each Fd call.
type fakeVFSHandle struct {
	vfs.Handle

	node vfs.Node
	fds  []int
}

func (h *fakeVFSHandle) Fd() uintptr {
	if len(h.fds) == 0 {
		return 0
	}
	fd := h.fds[0]
	h.fds = h.fds[1:]
	return uintptr(fd)
}

func (h *fakeVFSHandle) Node() vfs.Node { return h.node }

func (*fakeVFSHandle) Release() error { return nil }

func requireFdOpen(t *testing.T, fd int, msg string) {
	t.Helper()
	_, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	require.NoError(t, err, msg)
}

func assertFdClosed(t *testing.T, fd int, msg string) {
	t.Helper()
	_, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	assert.Error(t, err, msg)
}

// TestFileHandlePassthroughFdRecordsAndCloses verifies the fd lifecycle of
// FileHandle.PassthroughFd and FileHandle.Release:
//   - PassthroughFd records the fd returned by the vfs handle.
//   - A second PassthroughFd closes the prior recorded fd before replacement.
//   - Release closes the final fd exactly once via the -1 sentinel.
func TestFileHandlePassthroughFdRecordsAndCloses(t *testing.T) {
	tmp, err := os.CreateTemp(t.TempDir(), "fh_passthrough_test")
	require.NoError(t, err)
	dupFd1, err := syscall.Dup(int(tmp.Fd()))
	require.NoError(t, err)
	dupFd2, err := syscall.Dup(int(tmp.Fd()))
	require.NoError(t, err)
	require.NoError(t, tmp.Close())
	t.Cleanup(func() {
		_ = syscall.Close(dupFd1)
		_ = syscall.Close(dupFd2)
	})

	handle := &fakeVFSHandle{
		node: &vfs.File{},
		fds:  []int{dupFd1, dupFd2},
	}
	fh := newFileHandle(handle, nil)

	fd1, ok := fh.PassthroughFd()
	require.True(t, ok, "first PassthroughFd should succeed")
	assert.Equal(t, dupFd1, fd1)
	assert.Equal(t, fd1, fh.passthroughFd)
	requireFdOpen(t, fd1, "first passthrough fd should be open")

	fd2, ok := fh.PassthroughFd()
	require.True(t, ok, "second PassthroughFd should succeed")
	assert.Equal(t, dupFd2, fd2)
	assert.Equal(t, fd2, fh.passthroughFd)
	assertFdClosed(t, fd1, "prior passthrough fd should be closed after replacement")
	requireFdOpen(t, fd2, "second passthrough fd should be open")

	errno := fh.Release(context.Background())
	require.Equal(t, syscall.Errno(0), errno, "Release should succeed")
	assert.Equal(t, -1, fh.passthroughFd, "sentinel must be -1 after Release")
	assertFdClosed(t, fd2, "final passthrough fd should be closed after Release")

	errno2 := fh.Release(context.Background())
	require.Equal(t, syscall.Errno(0), errno2, "second Release should be a no-op")
}

// refresherObject is a mock object that implements fs.ObjectRefresher. Refresh
// counts its calls and returns err.
type refresherObject struct {
	*mockobject.ContentMockObject

	mu    sync.Mutex
	calls int
	err   error
}

var _ fs.ObjectRefresher = (*refresherObject)(nil)

// Refresh counts the call and returns the test's error
func (o *refresherObject) Refresh(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls++
	return o.err
}

func (o *refresherObject) refreshCalls() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.calls
}

func TestNodeOpenReadOnlyNotifiesAttributes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		flags       int
		refreshErr  error
		wantRefresh int
		wantNotifys int
	}{
		{name: "refreshed", flags: os.O_RDONLY, wantRefresh: 1, wantNotifys: 1},
		{name: "refresh error", flags: os.O_RDONLY, refreshErr: fs.ErrorObjectNotFound, wantRefresh: 1, wantNotifys: 0},
		{name: "write open", flags: os.O_WRONLY, wantRefresh: 0, wantNotifys: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			baseFs, err := mockfs.NewFs(ctx, "mockfs", "root", nil)
			require.NoError(t, err)
			base := baseFs.(*mockfs.Fs)
			obj := &refresherObject{
				ContentMockObject: mockobject.New("file1").WithContent([]byte("file1 contents"), mockobject.SeekModeRegular),
				err:               tc.refreshErr,
			}
			base.AddObject(obj)
			fixture := newMount2NodeFixtureFs(t, base, "file1")

			fh, _, errno := fixture.node["file1"].Open(fixture.ctx, uint32(tc.flags))
			require.Equal(t, syscall.Errno(0), errno)
			if releaser, ok := fh.(fusefs.FileReleaser); ok {
				_ = releaser.Release(fixture.ctx)
			}
			require.Equal(t, tc.wantRefresh, obj.refreshCalls())

			calls := fixture.callbacks.recordedInodeCalls()
			require.Len(t, calls, tc.wantNotifys)
			for _, call := range calls {
				// An offset of -1 invalidates the attributes only
				assert.Equal(t, int64(-1), call.off)
				assert.Equal(t, int64(0), call.length)
			}
		})
	}
}

// TestMount2OpenSeesReplacedFile checks that the first open of a file replaced
// outside the mount, with the kernel and VFS caches still warm, reports the new
// size to fstat and reads the new bytes.
func TestMount2OpenSeesReplacedFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		oldSize int
		newSize int
		mmap    bool
	}{
		{name: "shrink", oldSize: 4000, newSize: 3000},
		{name: "growth within last page", oldSize: 3000, newSize: 4000},
		{name: "growth past last page", oldSize: 3000, newSize: 5000},
		{name: "stale empty start", oldSize: 0, newSize: 11},
		{name: "mmap after fstat", oldSize: 3000, newSize: 5000, mmap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMountedLocalFixture(t,
				map[string]string{"file": strings.Repeat("a", tc.oldSize)},
				func(mountOpt *mountlib.Options, vfsOpt *vfscommon.Options) {
					mountOpt.AttrTimeout = fs.Duration(time.Minute)
					vfsOpt.DirCacheTime = fs.Duration(time.Minute)
				})
			mounted := filepath.Join(f.mount, "file")

			// Stat through the mount so the kernel caches the old size
			fi, err := os.Stat(mounted)
			require.NoError(t, err)
			require.Equal(t, int64(tc.oldSize), fi.Size())

			// Replace the file by renaming a new one over it
			want := strings.Repeat("b", tc.newSize)
			backing := filepath.Join(f.backing, "file")
			require.NoError(t, os.WriteFile(backing+".new", []byte(want), 0666))
			require.NoError(t, os.Rename(backing+".new", backing))

			file, err := os.Open(mounted)
			require.NoError(t, err)
			defer func() { require.NoError(t, file.Close()) }()
			fi, err = file.Stat()
			require.NoError(t, err)
			require.Equal(t, int64(tc.newSize), fi.Size(), "size of fstat before any read")

			if tc.mmap {
				assert.Equal(t, want, readMappedInChild(t, file, tc.newSize))
				return
			}
			got, err := io.ReadAll(file)
			require.NoError(t, err)
			assert.Equal(t, want, string(got))
		})
	}
}

// mmapHelperSize names the environment variable that makes
// TestMount2MmapHelper map and print the file it inherits. Its value is the
// number of bytes to map.
const mmapHelperSize = "MOUNT2_MMAP_HELPER_SIZE"

// readMappedInChild maps the first size bytes of file read-only in a child
// process and returns what the child read through the mapping.
//
// A page fault on the mount blocks until the mount's server answers the read.
// The test process runs that server. A garbage collection stops the server's
// goroutines and then waits for the faulting thread, which cannot stop until
// the read is answered, so the fault must happen in another process.
func readMappedInChild(t *testing.T, file *os.File, size int) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMount2MmapHelper$")
	cmd.Env = append(os.Environ(), mmapHelperSize+"="+strconv.Itoa(size))
	cmd.ExtraFiles = []*os.File{file} // becomes file descriptor 3
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "mmap helper process: %s", stderr.String())
	return string(out)
}

// TestMount2MmapHelper is the child process of readMappedInChild, not a test.
// It writes the bytes of the mapped file descriptor 3 to its standard output
// and unmaps the file.
func TestMount2MmapHelper(t *testing.T) {
	sizeText := os.Getenv(mmapHelperSize)
	if sizeText == "" {
		t.Skip("helper process of readMappedInChild")
	}
	size, err := strconv.Atoi(sizeText)
	var data []byte
	if err == nil {
		data, err = unix.Mmap(3, 0, size, unix.PROT_READ, unix.MAP_SHARED)
	}
	if err == nil {
		_, err = os.Stdout.Write(data)
	}
	if err == nil {
		err = unix.Munmap(data)
	}
	if err != nil {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}
	os.Exit(0)
}
