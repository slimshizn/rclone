//go:build !windows && !plan9 && !js

package local

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newOwnerTestFs returns a local Fs on a new temporary directory and its path.
func newOwnerTestFs(t *testing.T) (*Fs, string) {
	t.Helper()
	root := t.TempDir()
	f, err := fs.NewFs(context.Background(), root)
	require.NoError(t, err)
	return f.(*Fs), root
}

// putWithOptions puts data under remote with options.
func putWithOptions(t *testing.T, f *Fs, remote string, data []byte, options ...fs.OpenOption) (fs.Object, error) {
	t.Helper()
	src := object.NewStaticObjectInfo(remote, time.Now(), int64(len(data)), true, nil, nil)
	return f.Put(context.Background(), bytes.NewReader(data), src, options...)
}

func TestWriteOwnerOption(t *testing.T) {
	uid, gid := fstest.OwnerTestIDs()
	opt := &fs.OwnerOption{UID: uid, GID: gid, Mode: 0o751}

	check := func(t *testing.T, root, name string) {
		t.Helper()
		fi, err := os.Stat(filepath.Join(root, name))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o751), fi.Mode().Perm())
		st := fi.Sys().(*syscall.Stat_t)
		assert.Equal(t, uid, st.Uid)
		assert.Equal(t, gid, st.Gid)
	}

	t.Run("Put", func(t *testing.T) {
		f, root := newOwnerTestFs(t)
		assert.True(t, f.Features().WriteOwner)
		_, err := putWithOptions(t, f, "new.txt", []byte("hello"), opt)
		require.NoError(t, err)
		check(t, root, "new.txt")
	})

	t.Run("Update", func(t *testing.T) {
		f, root := newOwnerTestFs(t)
		o, err := putWithOptions(t, f, "old.txt", []byte("hello"))
		require.NoError(t, err)
		data := []byte("goodbye")
		src := object.NewStaticObjectInfo("old.txt", time.Now(), int64(len(data)), true, nil, nil)
		require.NoError(t, o.Update(context.Background(), bytes.NewReader(data), src, opt))
		check(t, root, "old.txt")
	})

	t.Run("ForeignOwnerSkipped", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("needs a user other than root")
		}
		f, root := newOwnerTestFs(t)
		euid, egid := os.Geteuid(), os.Getegid()
		notMember := egid + 1
		for slices.Contains(processGroups(), notMember) {
			notMember++
		}
		foreign := &fs.OwnerOption{UID: uint32(euid + 1), GID: uint32(notMember), Mode: 0o751}
		_, err := putWithOptions(t, f, "foreign.txt", []byte("hello"), foreign)
		require.NoError(t, err)
		fi, err := os.Stat(filepath.Join(root, "foreign.txt"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o751), fi.Mode().Perm())
		st := fi.Sys().(*syscall.Stat_t)
		assert.Equal(t, uint32(euid), st.Uid)
		assert.Equal(t, uint32(egid), st.Gid)
	})
}

func TestApplyOwnerClosedFile(t *testing.T) {
	uid, gid := fstest.OwnerTestIDs()
	file, err := os.CreateTemp(t.TempDir(), "closed")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	err = applyOwner(file, &fs.OwnerOption{UID: uid, GID: gid, Mode: 0o751})
	require.Error(t, err)
	assert.ErrorIs(t, err, os.ErrClosed)
}

func TestWriteOwnerFailureRemovesFile(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root inside a user namespace that maps only root")
	}
	probe := filepath.Join(t.TempDir(), "probe")
	require.NoError(t, os.WriteFile(probe, nil, 0o600))
	if err := os.Chown(probe, 1000, 1000); err == nil {
		t.Skip("chown to 1000:1000 succeeds here, so setting the owner cannot fail")
	}

	f, root := newOwnerTestFs(t)
	_, err := putWithOptions(t, f, "x.partial", []byte("hello"), &fs.OwnerOption{UID: 1000, GID: 1000, Mode: 0o751})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to set owner")
	_, statErr := os.Stat(filepath.Join(root, "x.partial"))
	assert.True(t, os.IsNotExist(statErr), "the file written before the failure is removed: %v", statErr)
}
