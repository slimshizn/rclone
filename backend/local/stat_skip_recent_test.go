//go:build !windows && !plan9

package local

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newSkipRecentFs returns a local Fs with the given options over a new
// directory.
func newSkipRecentFs(t *testing.T, opts configmap.Simple) (*Fs, string) {
	t.Helper()
	root := t.TempDir()
	f, err := NewFs(context.Background(), "local", root, opts)
	require.NoError(t, err)
	localFs, ok := f.(*Fs)
	require.True(t, ok)
	t.Cleanup(func() {
		require.NoError(t, localFs.Shutdown(context.Background()))
	})
	return localFs, root
}

// listHolds returns whether a listing of dir shows leaf.
func listHolds(t *testing.T, f *Fs, dir, leaf string) bool {
	t.Helper()
	entries, err := f.List(context.Background(), dir)
	require.NoError(t, err)
	for _, entry := range entries {
		if entry.Remote() == leaf {
			return true
		}
	}
	return false
}

// statHolds returns whether Stat of leaf in dir finds it, failing the test
// for any error other than fs.ErrorObjectNotFound.
func statHolds(t *testing.T, f *Fs, dir, leaf string) bool {
	t.Helper()
	entry, err := f.Stat(context.Background(), dir, leaf)
	if err == nil {
		require.NotNil(t, entry)
		return true
	}
	require.ErrorIs(t, err, fs.ErrorObjectNotFound, "Stat of %q", leaf)
	return false
}

// With skip_recent, Stat hides a recent file in a recently changed directory
// just as List does.
func TestStatSkipRecent(t *testing.T) {
	t.Run("RecentFileHidden", func(t *testing.T) {
		f, root := newSkipRecentFs(t, configmap.Simple{"skip_recent": "true"})
		writeTestFile(t, root, "recent.txt")

		assert.False(t, listHolds(t, f, "", "recent.txt"), "List")
		assert.False(t, statHolds(t, f, "", "recent.txt"), "Stat")
	})

	t.Run("CopyLinks", func(t *testing.T) {
		f, root := newSkipRecentFs(t, configmap.Simple{"skip_recent": "true", "copy_links": "true"})
		writeTestFile(t, root, "target")
		require.NoError(t, os.Symlink("target", filepath.Join(root, "link")))

		assert.False(t, listHolds(t, f, "", "target"), "List of target")
		assert.True(t, listHolds(t, f, "", "link"), "List of link")
		assert.False(t, statHolds(t, f, "", "target"), "Stat of target")
		assert.True(t, statHolds(t, f, "", "link"), "Stat of link")
	})

	t.Run("OldDirectoryShown", func(t *testing.T) {
		f, root := newSkipRecentFs(t, configmap.Simple{"skip_recent": "true"})
		writeTestFile(t, root, "recent.txt")
		old := time.Now().Add(-4 * time.Hour)
		require.NoError(t, os.Chtimes(root, old, old))

		assert.True(t, listHolds(t, f, "", "recent.txt"), "List")
		assert.True(t, statHolds(t, f, "", "recent.txt"), "Stat")
	})

	t.Run("FutureDirectoryShown", func(t *testing.T) {
		f, root := newSkipRecentFs(t, configmap.Simple{"skip_recent": "true"})
		writeTestFile(t, root, "recent.txt")
		future := time.Now().Add(2 * time.Hour)
		require.NoError(t, os.Chtimes(root, future, future))

		assert.True(t, listHolds(t, f, "", "recent.txt"), "List")
		assert.True(t, statHolds(t, f, "", "recent.txt"), "Stat")
	})

	t.Run("OptionOffShown", func(t *testing.T) {
		f, root := newSkipRecentFs(t, configmap.Simple{})
		writeTestFile(t, root, "recent.txt")

		assert.True(t, listHolds(t, f, "", "recent.txt"), "List")
		assert.True(t, statHolds(t, f, "", "recent.txt"), "Stat")
	})
}

// With unicode_normalization the listing shows U+212A (the Kelvin sign) as
// "K", so a Stat of "K" that finds an ASCII "K" and then does not return it is
// no proof that the listing lacks an entry called "K".
func TestStatUnsureNormalizedMiss(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a filesystem that keeps K and the Kelvin sign distinct, which only Linux guarantees")
	}
	const kelvin = "\u212a"

	// A recent regular K is hidden by skip_recent, while a symlink named with
	// the Kelvin sign is listed as K.
	t.Run("SkipRecent", func(t *testing.T) {
		for _, utfNorm := range []bool{true, false} {
			t.Run("UTFNorm="+strconv.FormatBool(utfNorm), func(t *testing.T) {
				f, root := newSkipRecentFs(t, configmap.Simple{
					"skip_recent":           "true",
					"copy_links":            "true",
					"unicode_normalization": strconv.FormatBool(utfNorm),
				})
				writeTestFile(t, root, "target")
				writeTestFile(t, root, "K")
				require.NoError(t, os.Symlink("target", filepath.Join(root, kelvin)))

				entry, err := f.Stat(context.Background(), "", "K")
				assert.Nil(t, entry)
				require.Error(t, err)
				if utfNorm {
					assert.True(t, listHolds(t, f, "", "K"), "List shows the symlink as K")
					assert.ErrorIs(t, err, fs.ErrorNotImplemented)
					assert.False(t, fs.IsDefiniteMiss(err), "must not read as a miss: %v", err)
				} else {
					assert.False(t, listHolds(t, f, "", "K"), "List hides the recent file")
					assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
				}
			})
		}
	})

	// A K that is a broken symlink is skipped by the listing, which shows the
	// regular Kelvin sign file as K.
	t.Run("BrokenSymlink", func(t *testing.T) {
		f, root := newSkipRecentFs(t, configmap.Simple{
			"copy_links":            "true",
			"unicode_normalization": "true",
		})
		require.NoError(t, os.Symlink("missing", filepath.Join(root, "K")))
		writeTestFile(t, root, kelvin)

		assert.True(t, listHolds(t, f, "", "K"), "List shows the Kelvin sign file as K")
		entry, err := f.Stat(context.Background(), "", "K")
		assert.Nil(t, entry)
		require.Error(t, err)
		assert.ErrorIs(t, err, fs.ErrorNotImplemented)
		assert.False(t, fs.IsDefiniteMiss(err), "must not read as a miss: %v", err)
	})
}
