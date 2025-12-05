package combine

import (
	"bytes"
	"context"
	"fmt"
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

func TestAdjustmentDo(t *testing.T) {
	for _, test := range []struct {
		root       string
		mountpoint string
		in         string
		want       string
		wantErr    error
	}{
		{
			root:       "",
			mountpoint: "mountpoint",
			in:         "path/to/file.txt",
			want:       "mountpoint/path/to/file.txt",
		},
		{
			root:       "mountpoint",
			mountpoint: "mountpoint",
			in:         "path/to/file.txt",
			want:       "path/to/file.txt",
		},
		{
			root:       "mountpoint/path",
			mountpoint: "mountpoint",
			in:         "path/to/file.txt",
			want:       "to/file.txt",
		},
		{
			root:       "mountpoint/path",
			mountpoint: "mountpoint",
			in:         "wrongpath/to/file.txt",
			want:       "",
			wantErr:    errNotUnderRoot,
		},
	} {
		what := fmt.Sprintf("%+v", test)
		a := newAdjustment(test.root, test.mountpoint)
		got, gotErr := a.do(test.in)
		assert.Equal(t, test.wantErr, gotErr)
		assert.Equal(t, test.want, got, what)
	}

}

func TestAdjustmentUndo(t *testing.T) {
	for _, test := range []struct {
		root       string
		mountpoint string
		in         string
		want       string
		wantErr    error
	}{
		{
			root:       "",
			mountpoint: "mountpoint",
			in:         "mountpoint/path/to/file.txt",
			want:       "path/to/file.txt",
		},
		{
			root:       "mountpoint",
			mountpoint: "mountpoint",
			in:         "path/to/file.txt",
			want:       "path/to/file.txt",
		},
		{
			root:       "mountpoint/path",
			mountpoint: "mountpoint",
			in:         "to/file.txt",
			want:       "path/to/file.txt",
		},
		{
			root:       "wrongmountpoint/path",
			mountpoint: "mountpoint",
			in:         "to/file.txt",
			want:       "",
			wantErr:    errNotUnderRoot,
		},
	} {
		what := fmt.Sprintf("%+v", test)
		a := newAdjustment(test.root, test.mountpoint)
		got, gotErr := a.undo(test.in)
		assert.Equal(t, test.wantErr, gotErr)
		assert.Equal(t, test.want, got, what)
	}

}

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
		src := object.NewStaticObjectInfo("a/file.txt", time.Now(), int64(len(data)), true, nil, nil)
		_, err := f.Put(context.Background(), bytes.NewReader(data), src, owner)
		require.NoError(t, err)
	}

	t.Run("over-local", func(t *testing.T) {
		dir, other := t.TempDir(), t.TempDir()
		f, err := fs.NewFs(context.Background(), ":combine,upstreams='a="+dir+" b="+other+"':")
		require.NoError(t, err)
		assert.True(t, f.Features().WriteOwner)
		put(t, f)
		fstest.RequireOwnedFiles(t, dir, uid, gid, 0o751)
	})

	t.Run("over-memory", func(t *testing.T) {
		bucket := strings.ReplaceAll(t.Name(), "/", "_")
		f, err := fs.NewFs(context.Background(), ":combine,upstreams='a=:memory:"+bucket+"-a b=:memory:"+bucket+"-b':")
		require.NoError(t, err)
		assert.False(t, f.Features().WriteOwner)
	})
}
