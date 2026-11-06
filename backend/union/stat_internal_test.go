package union

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/memory"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// namedRemote configures a remote called name of the given backend type with
// the given options through the environment, and returns the remote string
// for it at root. The configuration lasts for the test.
func namedRemote(t *testing.T, name, backend, root string, opts map[string]string) string {
	t.Helper()
	t.Setenv("RCLONE_CONFIG_"+name+"_TYPE", backend)
	for key, value := range opts {
		t.Setenv("RCLONE_CONFIG_"+name+"_"+strings.ToUpper(key), value)
	}
	return name + ":" + root
}

// newStatUnion returns a union over the given upstream remotes.
func newStatUnion(t *testing.T, upstreams ...string) *Fs {
	t.Helper()
	f, err := fs.NewFs(context.Background(), fmt.Sprintf(":union,upstreams='%s':", strings.Join(upstreams, " ")))
	require.NoError(t, err)
	u, ok := f.(*Fs)
	require.True(t, ok, "%T is not a union", f)
	return u
}

// listed returns the entry of f's listing of dir called remote, requiring
// exactly one.
func listed(t *testing.T, f *Fs, dir, remote string) fs.DirEntry {
	t.Helper()
	entries, err := f.List(context.Background(), dir)
	require.NoError(t, err)
	var found []fs.DirEntry
	for _, entry := range entries {
		if entry.Remote() == remote {
			found = append(found, entry)
		}
	}
	require.Len(t, found, 1, "listing entries called %q", remote)
	return found[0]
}

// entryIdentity returns the identity of entry, failing the test if it has no
// identity method.
func entryIdentity(t *testing.T, entry fs.DirEntry) uint64 {
	t.Helper()
	id, ok := entry.(fs.EntryIdentifier)
	require.True(t, ok, "%T does not implement fs.EntryIdentifier", entry)
	return id.EntryIdentity()
}

// requireSameAsListing requires union Stat of dir and leaf to give the
// entry the listing of dir gives: the same remote, type and identity.
func requireSameAsListing(t *testing.T, f *Fs, dir, leaf string) fs.DirEntry {
	t.Helper()
	remote := leaf
	if dir != "" {
		remote = dir + "/" + leaf
	}
	want := listed(t, f, dir, remote)
	got, err := f.Stat(context.Background(), dir, leaf)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, want.Remote(), got.Remote())
	assert.IsType(t, want, got)
	assert.Equal(t, entryIdentity(t, want), entryIdentity(t, got), "identity")
	return got
}

// requireUnsure requires union Stat of dir and leaf to give an error that
// wraps fs.ErrorNotImplemented and that no caller can read as a miss.
func requireUnsure(t *testing.T, f *Fs, dir, leaf string) {
	t.Helper()
	got, err := f.Stat(context.Background(), dir, leaf)
	assert.Nil(t, got)
	require.Error(t, err)
	assert.ErrorIs(t, err, fs.ErrorNotImplemented)
	assert.False(t, fs.IsDefiniteMiss(err), "must not read as a miss: %v", err)
}

// putTestFile writes content to remote on f.
func putTestFile(t *testing.T, f fs.Fs, remote, content string) {
	t.Helper()
	src := object.NewStaticObjectInfo(remote, time.Now(), int64(len(content)), true, nil, nil)
	_, err := f.Put(context.Background(), strings.NewReader(content), src)
	require.NoError(t, err)
}

// localIdentityOf returns the identity of the file at remote on a local Fs
// rooted at root.
func localIdentityOf(t *testing.T, root, remote string) uint64 {
	t.Helper()
	ctx := context.Background()
	f, err := local.NewFs(ctx, "local", root, configmap.Simple{})
	require.NoError(t, err)
	o, err := f.NewObject(ctx, remote)
	require.NoError(t, err)
	return entryIdentity(t, o)
}

// An upstream without Stat makes the union's Stat unsure: the other
// upstream's entry alone is not the listing's merged entry.
func TestUnionStatUpstreamWithoutStat(t *testing.T) {
	ctx := context.Background()
	local := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(local, "b"), 0o777))
	require.NoError(t, os.WriteFile(filepath.Join(local, "b", "x"), []byte("local"), 0o666))
	memRoot := namedRemote(t, "STATMEM", "memory", "", nil)
	mem, err := fs.NewFs(ctx, memRoot)
	require.NoError(t, err)
	_, hasStat := mem.(fs.Stater)
	require.False(t, hasStat, "the memory backend must not implement fs.Stater")
	require.NoError(t, mem.Mkdir(ctx, "b"))
	putTestFile(t, mem, "b/x", "memory")

	f := newStatUnion(t, namedRemote(t, "STATLOC", "local", local, nil), memRoot)

	// The listing merges two candidates, so it has no single identity.
	require.Zero(t, entryIdentity(t, listed(t, f, "b", "b/x")))
	requireUnsure(t, f, "b", "x")
}

// An upstream whose Stat fails with something other than a miss makes the
// union's Stat unsure.
func TestUnionStatUnsureUpstream(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		t.Skip("needs a symlink loop")
	}
	a, b := t.TempDir(), t.TempDir()
	require.NoError(t, os.Symlink("x", filepath.Join(a, "x")))
	require.NoError(t, os.WriteFile(filepath.Join(b, "x"), []byte("regular"), 0o666))

	f := newStatUnion(t,
		namedRemote(t, "STATUNA", "local", a, map[string]string{"copy_links": "true"}),
		namedRemote(t, "STATUNB", "local", b, nil))

	requireUnsure(t, f, "", "x")
}

// Two spellings that the listing merges into one name make Stat unsure, as
// one upstream's Stat finds only the spelling it is asked for.
func TestUnionStatNormalizedTwins(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a filesystem that keeps NFD and NFC names distinct, which only Linux guarantees")
	}
	dir := t.TempDir()
	nfc := "\u00e9.txt"
	nfd := "e\u0301.txt"
	require.NoError(t, os.WriteFile(filepath.Join(dir, nfc), []byte("nfc"), 0o666))
	require.NoError(t, os.WriteFile(filepath.Join(dir, nfd), []byte("nfd"), 0o666))

	// A union needs two upstreams; the second holds nothing.
	f := newStatUnion(t,
		namedRemote(t, "STATNORM", "local", dir, map[string]string{"unicode_normalization": "true"}),
		namedRemote(t, "STATNORMB", "local", t.TempDir(), nil))

	require.Zero(t, entryIdentity(t, listed(t, f, "", nfc)))
	requireUnsure(t, f, "", nfc)
}

// Stat and List agree under skip_recent: an upstream that hides the recent
// file leaves the other upstream's entry as the only candidate on both routes.
func TestUnionStatSkipRecent(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		t.Skip("List does not apply skip_recent on this OS")
	}
	a, b := t.TempDir(), t.TempDir()
	for _, root := range []string{a, b} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, "d"), 0o777))
		require.NoError(t, os.WriteFile(filepath.Join(root, "d", "x"), []byte(root), 0o666))
	}
	old := time.Now().Add(-4 * time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(b, "d"), old, old))

	skip := map[string]string{"skip_recent": "true"}
	f := newStatUnion(t,
		namedRemote(t, "STATSRA", "local", a, skip),
		namedRemote(t, "STATSRB", "local", b, skip))

	got := requireSameAsListing(t, f, "d", "x")
	require.NotZero(t, entryIdentity(t, got))
	assert.Equal(t, localIdentityOf(t, b, "d/x"), entryIdentity(t, got), "B's identity")
}

// Misses and merges that need no unsure answer are not changed.
func TestUnionStatSure(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, root := range []string{a, b} {
		require.NoError(t, os.WriteFile(filepath.Join(root, "both"), []byte(root), 0o666))
	}
	f := newStatUnion(t,
		namedRemote(t, "STATSUREA", "local", a, nil),
		namedRemote(t, "STATSUREB", "local", b, nil))

	t.Run("AllMiss", func(t *testing.T) {
		got, err := f.Stat(context.Background(), "", "absent")
		assert.Nil(t, got)
		require.Error(t, err)
		assert.True(t, fs.IsDefiniteMiss(err), "%v", err)
	})
	t.Run("BothHold", func(t *testing.T) {
		got := requireSameAsListing(t, f, "", "both")
		assert.Zero(t, entryIdentity(t, got))
	})
}
