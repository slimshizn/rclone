package compress

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/memory"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWriteOwner checks the wrapper declares WriteOwner only over a
// remote that declares it, and that an OwnerOption reaches the files it
// writes.
func TestWriteOwner(t *testing.T) {
	switch runtime.GOOS {
	case "windows", "plan9", "js":
		t.Skipf("local does not set owners on %s", runtime.GOOS)
	}
	uid, gid := fstest.OwnerTestIDs()
	owner := &fs.OwnerOption{UID: uid, GID: gid, Mode: 0o751}
	put := func(t *testing.T, f fs.Fs) {
		t.Helper()
		data := []byte("hello owner")
		src := object.NewStaticObjectInfo("dir/file.txt", time.Now(), int64(len(data)), true, nil, nil)
		_, err := f.Put(context.Background(), bytes.NewReader(data), src, owner)
		require.NoError(t, err)
	}

	t.Run("over-local", func(t *testing.T) {
		dir := t.TempDir()
		f, err := fs.NewFs(context.Background(), ":compress,remote='"+dir+"':")
		require.NoError(t, err)
		assert.True(t, f.Features().WriteOwner)
		put(t, f)
		fstest.RequireOwnedFiles(t, dir, uid, gid, 0o751)
	})

	t.Run("over-memory", func(t *testing.T) {
		f, err := fs.NewFs(context.Background(), ":compress,remote=\":memory:"+strings.ReplaceAll(t.Name(), "/", "_")+"\":")
		require.NoError(t, err)
		assert.False(t, f.Features().WriteOwner)
	})

	t.Run("over-local-no-putstream", func(t *testing.T) {
		ctx, ci := fs.AddConfig(context.Background())
		ci.DisableFeatures = []string{"PutStream"}
		f, err := fs.NewFs(ctx, ":compress,remote='"+t.TempDir()+"':")
		require.NoError(t, err)
		assert.False(t, f.Features().WriteOwner)
	})
}

// TestWriteOwnerWriteOnlyMode checks that a non-root mount whose file mode
// has no read bit still uploads through compress: compress reads back the
// data to verify its hash and the metadata object on every lookup, so it
// keeps them readable by their owner and leaves no orphan on failure.
func TestWriteOwnerWriteOnlyMode(t *testing.T) {
	switch runtime.GOOS {
	case "windows", "plan9", "js":
		t.Skipf("local does not set owners on %s", runtime.GOOS)
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores permission bits")
	}
	ctx := context.Background()
	dir := t.TempDir()
	f, err := fs.NewFs(ctx, ":compress,remote='"+dir+"':")
	require.NoError(t, err)
	owner := &fs.OwnerOption{UID: uint32(os.Geteuid()), GID: uint32(os.Getegid()), Mode: 0o200}
	data := []byte("hello owner")
	src := object.NewStaticObjectInfo("dir/file.txt", time.Now(), int64(len(data)), true, nil, nil)
	_, err = f.Put(ctx, bytes.NewReader(data), src, owner)
	require.NoError(t, err)

	o, err := f.NewObject(ctx, "dir/file.txt")
	require.NoError(t, err)
	rc, err := o.Open(ctx)
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	assert.Equal(t, data, got)

	files := 0
	require.NoError(t, filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			files++
		}
		return err
	}))
	assert.Equal(t, 2, files, "one data object and one metadata object")
}
