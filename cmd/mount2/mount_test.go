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
