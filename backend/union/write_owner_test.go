package union_test

import (
	"context"
	"runtime"
	"strings"
	"testing"

	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/memory"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newOwnerUnion makes a union over upstreams, which is the text of the
// upstreams option, under ctx.
func newOwnerUnion(ctx context.Context, t *testing.T, upstreams string) fs.Fs {
	t.Helper()
	f, err := fs.NewFs(ctx, ":union,create_policy=ff,action_policy=epall,search_policy=epff,upstreams='"+upstreams+"':")
	require.NoError(t, err)
	return f
}

// TestWriteOwnerFeature checks the union stages uploads and declares
// WriteOwner from its writable upstreams only, and moves only when every
// upstream can.
func TestWriteOwnerFeature(t *testing.T) {
	ctx := context.Background()

	// haveOwner is whether local declares WriteOwner on this platform
	haveOwner := runtime.GOOS != "windows" && runtime.GOOS != "plan9" && runtime.GOOS != "js"

	// bucket returns a memory bucket name used by this subtest only,
	// since Fs are cached by name
	bucket := func(t *testing.T) string {
		return ":memory:" + strings.ReplaceAll(t.Name(), "/", "_")
	}

	t.Run("two-local", func(t *testing.T) {
		f := newOwnerUnion(ctx, t, t.TempDir()+" "+t.TempDir())
		ft := f.Features()
		assert.Equal(t, haveOwner, ft.WriteOwner)
		assert.True(t, ft.PartialUploads)
		assert.NotNil(t, ft.Move)
	})

	t.Run("local-memory-writable", func(t *testing.T) {
		f := newOwnerUnion(ctx, t, t.TempDir()+" "+bucket(t))
		ft := f.Features()
		assert.False(t, ft.WriteOwner)
		assert.False(t, ft.PartialUploads)
	})

	t.Run("local-rw-memory-ro", func(t *testing.T) {
		f := newOwnerUnion(ctx, t, t.TempDir()+" "+bucket(t)+":ro")
		ft := f.Features()
		assert.Equal(t, haveOwner, ft.WriteOwner)
		assert.True(t, ft.PartialUploads)
		assert.NotNil(t, ft.Move)
	})

	t.Run("local-rw-memory-ro-nocopy", func(t *testing.T) {
		ctx, ci := fs.AddConfig(ctx)
		ci.DisableFeatures = []string{"Copy"}
		f := newOwnerUnion(ctx, t, t.TempDir()+" "+bucket(t)+":ro")
		ft := f.Features()
		assert.True(t, ft.PartialUploads)
		// Without Move the union does not stage uploads, so a rename
		// onto an existing file never meets a source it cannot move
		assert.Nil(t, ft.Move)
	})

	t.Run("all-ro", func(t *testing.T) {
		f := newOwnerUnion(ctx, t, t.TempDir()+":ro "+t.TempDir()+":ro")
		ft := f.Features()
		assert.False(t, ft.WriteOwner)
		assert.True(t, ft.PartialUploads)
		assert.NotNil(t, ft.Move)
	})

	t.Run("union-disable", func(t *testing.T) {
		a, b := t.TempDir(), t.TempDir()
		for _, dir := range []string{a, b} {
			up, err := cache.Get(context.Background(), dir)
			require.NoError(t, err)
			assert.Equal(t, haveOwner, up.Features().WriteOwner, dir)
			assert.True(t, up.Features().PartialUploads, dir)
		}
		ctx, ci := fs.AddConfig(ctx)
		ci.DisableFeatures = []string{"WriteOwner", "PartialUploads"}
		f := newOwnerUnion(ctx, t, a+" "+b)
		ft := f.Features()
		assert.False(t, ft.WriteOwner)
		assert.False(t, ft.PartialUploads)
	})
}
