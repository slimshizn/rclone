package policy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lookupFs counts the List calls made on the Fs it wraps.
//
// It is not a fs.Stater itself; wrap it in statFs for that. A non-nil stat
// replaces the wrapped Fs's Stat. A true caseInsensitive makes it report a
// case insensitive Fs.
type lookupFs struct {
	fs.Fs
	lists, stats    atomic.Int32
	caseInsensitive bool
	stat            func(ctx context.Context, dir, leaf string) (fs.DirEntry, error)
}

func (f *lookupFs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	f.lists.Add(1)
	return f.Fs.List(ctx, dir)
}

func (f *lookupFs) Features() *fs.Features {
	ft := *f.Fs.Features()
	ft.CaseInsensitive = f.caseInsensitive
	return &ft
}

// statFs is a lookupFs that is a fs.Stater, counting its Stat calls.
type statFs struct{ *lookupFs }

func (f statFs) Stat(ctx context.Context, dir, leaf string) (fs.DirEntry, error) {
	f.stats.Add(1)
	if f.stat != nil {
		return f.stat(ctx, dir, leaf)
	}
	return f.Fs.(fs.Stater).Stat(ctx, dir, leaf)
}

// newLookupFs returns a local Fs holding a file "file.txt", a directory
// "dir" and a file "dir/inner.txt".
func newLookupFs(t *testing.T) *lookupFs {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "dir"), 0o777))
	require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), []byte("file"), 0o666))
	require.NoError(t, os.WriteFile(filepath.Join(root, "dir", "inner.txt"), []byte("inner"), 0o666))
	base, err := fs.NewFs(ctx, root)
	require.NoError(t, err)
	return &lookupFs{Fs: base}
}

// statResult returns a Stat that always returns err.
func statResult(err error) func(ctx context.Context, dir, leaf string) (fs.DirEntry, error) {
	return func(ctx context.Context, dir, leaf string) (fs.DirEntry, error) {
		return nil, err
	}
}

// A name that Stat proves absent is a miss without a listing.
func TestFindEntryProvedMiss(t *testing.T) {
	ctx := context.Background()
	t.Run("Local", func(t *testing.T) {
		for _, remote := range []string{"nope.txt", "dir/nope.txt", "nodir/inner.txt"} {
			t.Run(remote, func(t *testing.T) {
				base := newLookupFs(t)
				assert.Nil(t, findEntry(ctx, statFs{base}, remote))
				assert.Zero(t, base.lists.Load(), "listings")
				assert.Equal(t, int32(1), base.stats.Load(), "Stat calls")
			})
		}
	})
	t.Run("Fake", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"object not found", fs.ErrorObjectNotFound},
			{"dir not found", fs.ErrorDirNotFound},
			{"not exist", os.ErrNotExist},
			{"wrapped", fmt.Errorf("%q: fetching info: %w", "x", os.ErrNotExist)},
			{"joined", errors.Join(fs.ErrorObjectNotFound, fmt.Errorf("b: %w", os.ErrNotExist))},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := newLookupFs(t)
				base.stat = statResult(tc.err)
				assert.Nil(t, findEntry(ctx, statFs{base}, "dir/inner.txt"))
				assert.Zero(t, base.lists.Load(), "listings")
				assert.Equal(t, int32(1), base.stats.Load(), "Stat calls")
			})
		}
	})
}

// A name that Stat finds is looked up in the listing, as without Stat.
func TestFindEntryHitLists(t *testing.T) {
	ctx := context.Background()
	for _, remote := range []string{"file.txt", "dir", "dir/inner.txt", "dir//../dir/inner.txt"} {
		t.Run(remote, func(t *testing.T) {
			want := findEntry(ctx, newLookupFs(t), remote)
			require.NotNil(t, want, "listing result")

			base := newLookupFs(t)
			got := findEntry(ctx, statFs{base}, remote)
			require.NotNil(t, got, "Stat result")
			assert.Equal(t, want.Remote(), got.Remote())
			_, wantDir := want.(fs.Directory)
			_, gotDir := got.(fs.Directory)
			assert.Equal(t, wantDir, gotDir, "same kind as the listing result")
			assert.Equal(t, int32(1), base.lists.Load(), "listings")
		})
	}
}

// A hit from Stat for a name the listing lacks is not an entry.
func TestFindEntryHitNotInListing(t *testing.T) {
	ctx := context.Background()
	base := newLookupFs(t)
	base.stat = func(ctx context.Context, dir, leaf string) (fs.DirEntry, error) {
		return fs.NewDir(dir+"/"+leaf, time.Time{}), nil
	}
	assert.Nil(t, findEntry(ctx, statFs{base}, "dir/hidden.txt"))
}

// A Stat that cannot answer leaves the answer to the listing.
func TestFindEntryUnsureStat(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		stat func(ctx context.Context, dir, leaf string) (fs.DirEntry, error)
	}{
		{"not implemented", statResult(fs.ErrorNotImplemented)},
		{"wrapped not implemented", statResult(fmt.Errorf("%q: not found by name: %w", "x", fs.ErrorNotImplemented))},
		{"not found mixed with another error", statResult(errors.Join(fs.ErrorObjectNotFound, errors.New("b failed")))},
		{"other error", statResult(errors.New("backend unavailable"))},
		{"no entry and no error", func(ctx context.Context, dir, leaf string) (fs.DirEntry, error) {
			return nil, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := newLookupFs(t)
			base.stat = tc.stat
			got := findEntry(ctx, statFs{base}, "dir/inner.txt")
			require.NotNil(t, got, "the listing holds the entry")
			assert.Equal(t, "dir/inner.txt", got.Remote())
			assert.Equal(t, int32(1), base.lists.Load(), "listings")

			base = newLookupFs(t)
			base.stat = tc.stat
			assert.Nil(t, findEntry(ctx, statFs{base}, "dir/nope.txt"), "the listing lacks the entry")
			assert.Equal(t, int32(1), base.lists.Load(), "listings")
		})
	}
}

// With links on, the listing shows a symlink "x" as "x.rclonelink" and hides
// a recent native file of that name, so a Stat miss or hit on that name
// proves nothing about the listing.
func TestFindEntryTranslatedSuffix(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		t.Skip("needs symlinks and a listing that applies skip_recent")
	}
	ctx := context.Background()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "dir"), 0o777))
	require.NoError(t, os.Symlink("target", filepath.Join(root, "dir", "x")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "dir", "x"+fs.LinkSuffix), []byte("native"), 0o666))
	f, err := fs.NewFs(ctx, ":local,links=true,skip_recent=true:"+root)
	require.NoError(t, err)

	base := &lookupFs{Fs: f}
	got := findEntry(ctx, statFs{base}, "dir/x"+fs.LinkSuffix)
	require.NotNil(t, got, "the listing shows the translated symlink")
	assert.Equal(t, "dir/x"+fs.LinkSuffix, got.Remote())
	assert.Equal(t, int32(1), base.lists.Load(), "listings")
}

// An Fs without Stat is listed.
func TestFindEntryNoStater(t *testing.T) {
	ctx := context.Background()
	base := newLookupFs(t)
	got := findEntry(ctx, base, "dir/inner.txt")
	require.NotNil(t, got)
	assert.Equal(t, "dir/inner.txt", got.Remote())
	assert.Equal(t, int32(1), base.lists.Load(), "listings")
	assert.Nil(t, findEntry(ctx, base, "dir/nope.txt"))
	assert.Equal(t, int32(2), base.lists.Load(), "listings")
}

// The root is found by listing it, with or without Stat.
func TestFindEntryRoot(t *testing.T) {
	ctx := context.Background()
	for _, remote := range []string{"", "."} {
		t.Run(fmt.Sprintf("%q", remote), func(t *testing.T) {
			want := findEntry(ctx, newLookupFs(t), remote)
			require.NotNil(t, want)
			base := newLookupFs(t)
			got := findEntry(ctx, statFs{base}, remote)
			require.NotNil(t, got)
			assert.Equal(t, want.Remote(), got.Remote())
			assert.Equal(t, int32(1), base.lists.Load(), "listings")
		})
	}
}

// A case insensitive Fs is listed without a Stat call, and matches a name
// that differs only in case.
func TestFindEntryCaseInsensitive(t *testing.T) {
	ctx := context.Background()
	base := newLookupFs(t)
	base.caseInsensitive = true

	got := findEntry(ctx, statFs{base}, "dir/INNER.txt")
	require.NotNil(t, got, "case insensitive match")
	assert.Equal(t, "dir/inner.txt", got.Remote())
	assert.Nil(t, findEntry(ctx, statFs{base}, "dir/nope.txt"))
	assert.Zero(t, base.stats.Load(), "Stat calls")
	assert.Equal(t, int32(2), base.lists.Load(), "listings")
}
