package vfs

import (
	"context"
	"sync"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/require"
)

// TestDirStatWhileForgetting checks that stat finds an entry which exists
// while the directory cache is being forgotten, as the cache cleanup does
// when the directory cache time is short. The lookup must not miss an
// entry the refresh has just accepted, whether it is asked for by its own
// name or by a name that matches it only case-insensitively.
func TestDirStatWhileForgetting(t *testing.T) {
	for _, test := range []struct {
		name  string
		wrap  func(fs.Fs) fs.Fs
		stats bool
		leaf  string
		ci    bool
	}{
		{"Stater", func(f fs.Fs) fs.Fs { return f }, true, "file1", false},
		// An Fs which only embeds fs.Fs has no Stater, so stat lists the directory
		{"List", func(f fs.Fs) fs.Fs { return struct{ fs.Fs }{f} }, false, "file1", false},
		// With a case-insensitive VFS a name that differs only by case is
		// found by scanning the listing for it
		{"StaterAlias", func(f fs.Fs) fs.Fs { return f }, true, "FILE1", true},
		{"ListAlias", func(f fs.Fs) fs.Fs { return struct{ fs.Fs }{f} }, false, "FILE1", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := fstest.NewRun(t)
			// The test makes thousands of calls to the backend
			if !r.Fremote.Features().IsLocal {
				t.Skip("only runs on a local remote")
			}
			if _, ok := r.Fremote.(fs.Stater); test.stats && !ok {
				t.Skip("backend does not implement fs.Stater")
			}
			r.WriteObject(context.Background(), "dir/file1", "file1 contents", t1)
			opt := vfscommon.Opt
			opt.CaseInsensitive = test.ci
			v := New(context.Background(), test.wrap(r.Fremote), &opt)
			t.Cleanup(func() { cleanupVFS(t, v) })
			node, err := v.Stat("dir")
			require.NoError(t, err)
			dir := node.(*Dir)

			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						dir.ForgetAll()
					}
				}
			}()
			defer func() {
				close(stop)
				wg.Wait()
			}()

			for i := range 2000 {
				node, err := dir.stat(test.leaf)
				require.NoError(t, err, "stat %d", i)
				require.Equal(t, "file1", node.Name(), "stat %d", i)
			}
		})
	}
}
