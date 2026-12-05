//go:build linux

package mount2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/cmd/mountlib"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestTranslateError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want syscall.Errno
	}{
		// Errors that were already mapped keep their mapping.
		{"nil", nil, 0},
		{"vfs.ENOENT", vfs.ENOENT, syscall.ENOENT},
		{"fs.ErrorObjectNotFound", fs.ErrorObjectNotFound, syscall.ENOENT},
		{"wrapped fs.ErrorDirNotFound", fmt.Errorf("list: %w", fs.ErrorDirNotFound), syscall.ENOENT},
		{"vfs.EEXIST", vfs.EEXIST, syscall.EEXIST},
		{"vfs.EPERM", vfs.EPERM, syscall.EPERM},
		{"fs.ErrorPermissionDenied", fs.ErrorPermissionDenied, syscall.EPERM},
		{"vfs.EROFS", vfs.EROFS, syscall.EROFS},
		{"vfs.ENOTEMPTY", vfs.ENOTEMPTY, syscall.ENOTEMPTY},
		{"fs.ErrorNotImplemented", fs.ErrorNotImplemented, syscall.ENOSYS},
		{"vfs.EINVAL", vfs.EINVAL, syscall.EINVAL},
		{"vfs.ELOOP", vfs.ELOOP, syscall.ELOOP},
		// Errors with no mapping stay EIO.
		{"unknown error", errors.New("boom"), syscall.EIO},
		{"io.ErrClosedPipe", io.ErrClosedPipe, syscall.EIO},
		// An errno a client acts on reaches the client, bare or wrapped.
		{"ENOSPC", syscall.ENOSPC, syscall.ENOSPC},
		{"EDQUOT", syscall.EDQUOT, syscall.EDQUOT},
		{"EACCES", syscall.EACCES, syscall.EACCES},
		{"EXDEV", syscall.EXDEV, syscall.EXDEV},
		{"ENAMETOOLONG", syscall.ENAMETOOLONG, syscall.ENAMETOOLONG},
		{"ENOTDIR", syscall.ENOTDIR, syscall.ENOTDIR},
		{"EISDIR", syscall.EISDIR, syscall.EISDIR},
		{"EROFS errno", syscall.EROFS, syscall.EROFS},
		{"ENOSPC in PathError", &os.PathError{Op: "write", Path: "/x", Err: syscall.ENOSPC}, syscall.ENOSPC},
		{"ENOSPC wrapped with %w", fmt.Errorf("upload: %w", &os.PathError{Op: "write", Path: "/x", Err: syscall.ENOSPC}), syscall.ENOSPC},
		{"EACCES in SyscallError", os.NewSyscallError("open", syscall.EACCES), syscall.EACCES},
		// An errno that says nothing a client can act on stays EIO.
		{"ECONNRESET", fmt.Errorf("read: %w", syscall.ECONNRESET), syscall.EIO},
		{"EINTR", syscall.EINTR, syscall.EIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, translateError(tc.err))
		})
	}
}

// TestNodeRenameRefusesFlags checks that a rename flag the VFS cannot
// honour is refused with EINVAL and leaves the source in place.
func TestNodeRenameRefusesFlags(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags uint32
	}{
		{"RENAME_NOREPLACE", unix.RENAME_NOREPLACE},
		{"RENAME_EXCHANGE", unix.RENAME_EXCHANGE},
		{"RENAME_WHITEOUT", unix.RENAME_WHITEOUT},
		{"NOREPLACE and EXCHANGE", unix.RENAME_NOREPLACE | unix.RENAME_EXCHANGE},
		{"unknown flag", 1 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newMount2NodeFixture(t, "file1", "file2")
			errno := fixture.root.Rename(fixture.ctx, "file1", fixture.root, "file3", tc.flags)
			assert.Equal(t, syscall.EINVAL, errno)
			_, err := fixture.dir.Stat("file1")
			assert.NoError(t, err, "source must remain")
			_, err = fixture.dir.Stat("file3")
			assert.Error(t, err, "destination must not appear")
		})
	}
}

// mountFs mounts f at a new directory and returns the directory.
func mountFs(t *testing.T, f fs.Fs) string {
	t.Helper()
	mountPoint := t.TempDir()
	mountOpt := mountlib.Opt
	vfsOpt := vfscommon.Opt
	mnt := mountlib.NewMountPoint(mount, mountPoint, f, &mountOpt, &vfsOpt)
	_, err := mnt.Mount()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mnt.Unmount()) })
	return mountPoint
}

// TestMount2RenameFlags renames with RENAME_EXCHANGE and RENAME_NOREPLACE
// through a real mount: the kernel must see EINVAL and both files must keep
// their contents.
func TestMount2RenameFlags(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags uint
		dst   string
	}{
		{"RENAME_EXCHANGE onto an existing file", unix.RENAME_EXCHANGE, "b"},
		{"RENAME_NOREPLACE to a new name", unix.RENAME_NOREPLACE, "c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMountedLocalFixture(t, map[string]string{"a": "contents of a", "b": "contents of b"})
			src := filepath.Join(f.mount, "a")
			dst := filepath.Join(f.mount, tc.dst)

			err := unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, tc.flags)
			require.ErrorIs(t, err, syscall.EINVAL)

			for name, want := range map[string]string{"a": "contents of a", "b": "contents of b"} {
				got, err := os.ReadFile(filepath.Join(f.mount, name))
				require.NoError(t, err, "through the mount")
				assert.Equal(t, want, string(got))
				got, err = os.ReadFile(filepath.Join(f.backing, name))
				require.NoError(t, err, "in the backing directory")
				assert.Equal(t, want, string(got))
			}
			if tc.dst == "c" {
				_, err := os.Stat(filepath.Join(f.backing, "c"))
				assert.True(t, os.IsNotExist(err), "destination must not appear")
			}
		})
	}
}

// failPutFs is a local Fs whose Put fails with err.
type failPutFs struct {
	fs.Fs
	err error
}

// Features hides the wrapped Fs's PutStream so uploads go through Put.
func (f *failPutFs) Features() *fs.Features {
	return new(fs.Features).Fill(context.Background(), f)
}

func (f *failPutFs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return nil, f.err
}

// TestMount2WriteErrnoPassThrough checks that an errno from the backend's
// upload reaches the client as that errno, not EIO.
func TestMount2WriteErrnoPassThrough(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want syscall.Errno
	}{
		{"ENOSPC", &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}, syscall.ENOSPC},
		{"EDQUOT", &os.PathError{Op: "write", Path: "x", Err: syscall.EDQUOT}, syscall.EDQUOT},
		{"EACCES", &os.PathError{Op: "open", Path: "x", Err: syscall.EACCES}, syscall.EACCES},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			base, err := fs.NewFs(ctx, t.TempDir())
			require.NoError(t, err)
			dir := mountFs(t, &failPutFs{Fs: base, err: tc.err})

			// The upload runs when the file is closed, so the error
			// comes back from close.
			err = os.WriteFile(filepath.Join(dir, "new"), []byte("data"), 0666)
			require.Error(t, err)
			assert.ErrorIs(t, err, tc.want, "got %v", err)
		})
	}
}
