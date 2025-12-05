//go:build !windows && !plan9 && !js

package vfs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/memory"
	_ "github.com/rclone/rclone/backend/union"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/log"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/vfs/vfscache/writeback"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ownerMove is what ownerRemote saw at the entry of one Move: the name
// of the object being renamed and the staged file's mode and owner.
type ownerMove struct {
	name string
	mode os.FileMode
	uid  uint32
	gid  uint32
}

// ownerRemote wraps a remote for the owner tests. Its Move records the
// staged file in stageDir before it renames, its objects count
// SetMetadata calls, and while armed its Put fails after it has written.
type ownerRemote struct {
	fs.Fs
	stageDir     string // directory of the writable upstream, where the staged file appears
	declareOwner bool   // declare WriteOwner, as the fault wrapper of the failure test does

	armed atomic.Bool // fail each Put after the real one succeeded

	mu               sync.Mutex
	moves            []ownerMove
	setMetadataCalls int
}

var errInjected = errors.New("injected owner failure")

// Features returns the wrapped Features with Move replaced by the recording Move.
func (f *ownerRemote) Features() *fs.Features {
	ft := *f.Fs.Features()
	if f.declareOwner {
		ft.WriteOwner = true
	}
	inner := ft.Move
	if inner != nil {
		ft.Move = func(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
			rec := ownerMove{name: src.Remote()}
			if fi, err := os.Lstat(filepath.Join(f.stageDir, src.Remote())); err == nil {
				st := fi.Sys().(*syscall.Stat_t)
				rec.mode, rec.uid, rec.gid = fi.Mode().Perm(), st.Uid, st.Gid
			}
			f.mu.Lock()
			f.moves = append(f.moves, rec)
			f.mu.Unlock()
			o, err := inner(ctx, src, remote)
			if err != nil || o == nil {
				return o, err
			}
			return &ownerObject{Object: o, remote: f}, nil
		}
	}
	return &ft
}

// Put calls the wrapped Put and then fails with errInjected while armed.
func (f *ownerRemote) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	o, err := f.Fs.Put(ctx, in, src, options...)
	if err == nil && f.armed.Load() {
		return nil, errInjected
	}
	return o, err
}

// recorded returns the Move records and the SetMetadata count so far.
func (f *ownerRemote) recorded() (moves []ownerMove, setMetadataCalls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.moves), f.setMetadataCalls
}

// ownerObject counts the SetMetadata calls made on an object.
type ownerObject struct {
	fs.Object
	remote *ownerRemote
}

// SetMetadata counts the call and delegates.
func (o *ownerObject) SetMetadata(ctx context.Context, metadata fs.Metadata) error {
	o.remote.mu.Lock()
	o.remote.setMetadataCalls++
	o.remote.mu.Unlock()
	do, ok := o.Object.(fs.SetMetadataer)
	if !ok {
		return fs.ErrorNotImplemented
	}
	return do.SetMetadata(ctx, metadata)
}

// ownerLogLine is one captured log line with its level.
type ownerLogLine struct {
	level slog.Level
	text  string
}

// captureLevelLogs captures log lines with their levels until the end of
// the test and returns a function that gives the lines so far.
func captureLevelLogs(t *testing.T) func() []ownerLogLine {
	var mu sync.Mutex
	var captured []ownerLogLine
	log.Handler.SetOutput(func(level slog.Level, text string) {
		mu.Lock()
		captured = append(captured, ownerLogLine{level, text})
		mu.Unlock()
	})
	t.Cleanup(log.Handler.ResetOutput)
	return func() []ownerLogLine {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(captured)
	}
}

// ownerTestEnv is the context, options and directories of one subtest.
type ownerTestEnv struct {
	ctx      context.Context
	opt      vfscommon.Options
	stageDir string // the writable directory
	remote   *ownerRemote
}

// newOwnerTestEnv builds the remote for the named shape and the VFS
// options. The shapes are "local", "union" (a writable and a read-only
// local directory), "union-mixed" (a writable local directory and a
// read-only memory bucket) and "union-disabled" (the "union" shape under
// a context that disables WriteOwner).
func newOwnerTestEnv(t *testing.T, shape string, declareOwner bool) *ownerTestEnv {
	t.Helper()
	if *fstest.RemoteName != "" {
		t.Skip("Skipping as -remote set")
	}
	ctx, ci := fs.AddConfig(context.Background())
	ci.Metadata = false
	ci.MetadataSet = nil
	ci.Inplace = false
	ci.MultiThreadStreams = 0
	if shape == "union-disabled" {
		ci.DisableFeatures = []string{"WriteOwner"}
	}

	oldCacheDir := config.GetCacheDir()
	require.NoError(t, config.SetCacheDir(t.TempDir()))
	t.Cleanup(func() { require.NoError(t, config.SetCacheDir(oldCacheDir)) })

	stageDir := t.TempDir()
	unionSpec := func(readOnly string) string {
		return ":union,create_policy=ff,action_policy=epall,search_policy=epff,upstreams='" + stageDir + " " + readOnly + ":ro':"
	}
	var spec string
	switch shape {
	case "local":
		spec = stageDir
	case "union", "union-disabled":
		spec = unionSpec(t.TempDir())
	case "union-mixed":
		// the bucket name is private to this subtest, since remotes are cached by name
		spec = unionSpec(":memory:" + strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
				return r
			}
			return '_'
		}, t.Name()))
	default:
		t.Fatalf("unknown shape %q", shape)
	}
	base, err := fs.NewFs(ctx, spec)
	require.NoError(t, err)

	uid, gid := fstest.OwnerTestIDs()
	opt := vfscommon.Opt
	opt.CacheMode = vfscommon.CacheModeWrites
	opt.WriteBack = fs.Duration(time.Hour)
	opt.CachePollInterval = 0
	opt.PollInterval = 0
	opt.SkipMetadata = false
	opt.FilePerms = 0o751
	opt.Umask = 0
	opt.UID = uid
	opt.GID = gid
	return &ownerTestEnv{
		ctx:      ctx,
		opt:      opt,
		stageDir: stageDir,
		remote:   &ownerRemote{Fs: base, stageDir: stageDir, declareOwner: declareOwner},
	}
}

// newVFS starts a VFS over the environment's remote.
func (e *ownerTestEnv) newVFS() *VFS {
	return New(e.ctx, e.remote, &e.opt)
}

// ownerQueue returns the write-back queue of v.
func ownerQueue(v *VFS) []writeback.QueueInfo {
	return v.cache.Queue()["queue"].([]writeback.QueueInfo)
}

// expireAll makes every queued upload of v due now and waits until the
// queue is empty.
func expireAll(t *testing.T, v *VFS) {
	t.Helper()
	for _, item := range ownerQueue(v) {
		require.NoError(t, v.cache.QueueSetExpiry(item.ID, time.Now(), 0))
	}
	require.Eventually(t, func() bool { return len(ownerQueue(v)) == 0 }, 15*time.Second, 5*time.Millisecond)
}

// statOwner returns the permission bits and owner of path.
func statOwner(t *testing.T, path string) (mode os.FileMode, uid, gid uint32) {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	st := fi.Sys().(*syscall.Stat_t)
	return fi.Mode().Perm(), st.Uid, st.Gid
}

func TestCacheOwnerBeforeRename(t *testing.T) {
	for _, shape := range []string{"local", "union", "union-mixed", "union-disabled"} {
		t.Run("remote="+shape, func(t *testing.T) {
			for _, route := range []string{"save", "replay"} {
				t.Run("route="+route, func(t *testing.T) {
					e := newOwnerTestEnv(t, shape, false)
					wantUID, wantGID := e.opt.UID, e.opt.GID
					isRoot := os.Geteuid() == 0
					const name = "image.jpg"

					v := e.newVFS()
					t.Cleanup(func() { v.Shutdown() })
					require.NoError(t, v.WriteFile(name, []byte("test image"), 0o666))
					require.Len(t, ownerQueue(v), 1)
					if route == "replay" {
						v.Shutdown()
						v = e.newVFS()
						require.Len(t, ownerQueue(v), 1)
					}
					expireAll(t, v)

					moves, setMetadataCalls := e.remote.recorded()
					require.Len(t, moves, 1, "the upload stages through one rename")
					require.NotZero(t, moves[0].mode, "the staged file was found at rename")
					assert.True(t, strings.HasSuffix(moves[0].name, ".partial"), "staged name %q", moves[0].name)
					mode, uid, gid := statOwner(t, filepath.Join(e.stageDir, name))

					if shape == "union-disabled" {
						assert.NotEqual(t, os.FileMode(0o751), moves[0].mode, "no owner was applied before the rename")
						if route == "save" {
							assert.Equal(t, 1, setMetadataCalls)
							assert.Equal(t, os.FileMode(0o751), mode)
						} else {
							assert.Zero(t, setMetadataCalls)
						}
						return
					}

					assert.Equal(t, os.FileMode(0o751), moves[0].mode, "mode at rename")
					assert.Equal(t, os.FileMode(0o751), mode, "mode at the end")
					assert.Zero(t, setMetadataCalls)
					if isRoot {
						assert.Equal(t, [2]uint32{wantUID, wantGID}, [2]uint32{moves[0].uid, moves[0].gid}, "owner at rename")
						assert.Equal(t, [2]uint32{wantUID, wantGID}, [2]uint32{uid, gid}, "owner at the end")
					}
				})
			}
		})
	}
}

// TestCacheOwnerSkipMetadata checks that with --vfs-skip-metadata=true
// the cache sends no owner, so the staged file does not carry
// --file-perms at the rename and nothing sets metadata afterwards.
func TestCacheOwnerSkipMetadata(t *testing.T) {
	e := newOwnerTestEnv(t, "union", false)
	e.opt.SkipMetadata = true
	v := e.newVFS()
	t.Cleanup(func() { v.Shutdown() })
	const name = "image.jpg"
	require.NoError(t, v.WriteFile(name, []byte("test image"), 0o666))
	expireAll(t, v)

	moves, setMetadataCalls := e.remote.recorded()
	require.Len(t, moves, 1, "the upload stages through one rename")
	require.NotZero(t, moves[0].mode, "the staged file was found at rename")
	assert.NotEqual(t, os.FileMode(0o751), moves[0].mode, "no owner was sent with --vfs-skip-metadata=true")
	mode, _, _ := statOwner(t, filepath.Join(e.stageDir, name))
	assert.NotEqual(t, os.FileMode(0o751), mode, "mode at the end")
	assert.Zero(t, setMetadataCalls)
}

func TestCacheOwnerFailureKeepsOldFile(t *testing.T) {
	e := newOwnerTestEnv(t, "union", true)
	const (
		name     = "f"
		peerName = "peer"
		oldData  = "old bytes"
		newData  = "new bytes, longer"
	)
	path, peerPath := filepath.Join(e.stageDir, name), filepath.Join(e.stageDir, peerName)
	require.NoError(t, os.WriteFile(path, []byte(oldData), 0o644))
	require.NoError(t, os.Link(path, peerPath))
	oldInfo, err := os.Stat(path)
	require.NoError(t, err)

	lines := captureLevelLogs(t)
	e.remote.armed.Store(true)
	v := e.newVFS()
	t.Cleanup(v.Shutdown)

	readBack := func(t *testing.T, p string) string {
		t.Helper()
		data, err := os.ReadFile(p)
		require.NoError(t, err)
		return string(data)
	}

	t.Run("phase=failure", func(t *testing.T) {
		require.NoError(t, v.WriteFile(name, []byte(newData), 0o666))
		queue := ownerQueue(v)
		require.Len(t, queue, 1)
		require.NoError(t, v.cache.QueueSetExpiry(queue[0].ID, time.Now(), 0))
		require.Eventually(t, func() bool {
			queue := ownerQueue(v)
			return len(queue) == 1 && queue[0].Tries == 1 && !queue[0].Uploading
		}, 15*time.Second, 5*time.Millisecond)

		partials, err := filepath.Glob(filepath.Join(e.stageDir, "*.partial"))
		require.NoError(t, err)
		assert.Empty(t, partials)
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.True(t, os.SameFile(oldInfo, info), "the final name keeps its inode")
		assert.Equal(t, oldData, readBack(t, path))
		peerInfo, err := os.Stat(peerPath)
		require.NoError(t, err)
		assert.True(t, os.SameFile(oldInfo, peerInfo), "the peer keeps the inode")
		assert.Equal(t, oldData, readBack(t, peerPath))
		assert.Len(t, ownerQueue(v), 1, "the save stays queued")

		var failures int
		for _, line := range lines() {
			if line.level == slog.LevelError && strings.Contains(line.text, "failed to upload try #1") {
				failures++
			}
		}
		assert.Equal(t, 1, failures, "one ERROR line for the failed try")
	})

	t.Run("phase=retry", func(t *testing.T) {
		e.remote.armed.Store(false)
		expireAll(t, v)

		moves, _ := e.remote.recorded()
		require.NotEmpty(t, moves)
		last := moves[len(moves)-1]
		assert.True(t, strings.HasSuffix(last.name, ".partial"), "staged name %q", last.name)
		assert.Equal(t, os.FileMode(0o751), last.mode, "mode at rename")
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.False(t, os.SameFile(oldInfo, info), "the final name is a new inode")
		assert.Equal(t, newData, readBack(t, path))
		peerInfo, err := os.Stat(peerPath)
		require.NoError(t, err)
		assert.True(t, os.SameFile(oldInfo, peerInfo), "the peer keeps the old inode")
		assert.Equal(t, oldData, readBack(t, peerPath))
	})
}
