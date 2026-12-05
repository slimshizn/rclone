package vfs

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDirStatUnsafeLeaf checks that a stat of an empty, "." or ".." leaf
// does not reach the backend's Stater and adds no entry to the directory.
func TestDirStatUnsafeLeaf(t *testing.T) {
	for _, leaf := range []string{"", ".", ".."} {
		t.Run("leaf="+leaf, func(t *testing.T) {
			r := fstest.NewRun(t)
			if _, ok := r.Fremote.(fs.Stater); !ok {
				t.Skip("backend does not implement fs.Stater")
			}
			r.WriteObject(context.Background(), "dir/file1", "file1 contents", t1)
			wrapped := &linksTestStater{Fs: r.Fremote}
			v := New(context.Background(), wrapped, nil)
			t.Cleanup(func() { cleanupVFS(t, v) })
			node, err := v.Stat("dir")
			require.NoError(t, err)
			dir := node.(*Dir)
			calls := wrapped.calls

			assert.False(t, dir._stat(leaf))
			assert.Equal(t, calls, wrapped.calls, "the backend was asked to stat %q", leaf)
			dir.mu.RLock()
			assert.Empty(t, dir.items, "an unsafe leaf must not enter the directory cache")
			assert.Empty(t, dir.statRead, "an unsafe leaf must not get a stat time")
			dir.mu.RUnlock()
		})
	}
}
