//go:build !windows && !plan9 && !js

package operations_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ownerRouteFs wraps a local Fs for TestCopyWithOwnerRoutes. It declares
// WriteOwner as flag says, and records every route Copy might use: the
// server-side copy and the multi-thread writer (both refused or
// delegated), and the options each Put receives.
type ownerRouteFs struct {
	fs.Fs
	flag bool

	mu            sync.Mutex
	copyCalls     int
	writerAtCalls int
	putOptions    [][]fs.OpenOption
}

// Features returns the local Features with WriteOwner set per flag, a
// server-side Copy that always refuses, and an OpenWriterAt that records.
func (f *ownerRouteFs) Features() *fs.Features {
	ft := *f.Fs.Features()
	ft.WriteOwner = f.flag
	ft.Copy = func(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
		f.mu.Lock()
		f.copyCalls++
		f.mu.Unlock()
		return nil, fs.ErrorCantCopy
	}
	inner := ft.OpenWriterAt
	ft.OpenWriterAt = func(ctx context.Context, remote string, size int64) (fs.WriterAtCloser, error) {
		f.mu.Lock()
		f.writerAtCalls++
		f.mu.Unlock()
		return inner(ctx, remote, size)
	}
	return &ft
}

// Put records the options it receives and delegates.
func (f *ownerRouteFs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	f.mu.Lock()
	f.putOptions = append(f.putOptions, slices.Clone(options))
	f.mu.Unlock()
	return f.Fs.Put(ctx, in, src, options...)
}

// ownerOptions returns the *fs.OwnerOption values among all recorded Put options.
func (f *ownerRouteFs) ownerOptions() (out []*fs.OwnerOption) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, options := range f.putOptions {
		for _, option := range options {
			if o, ok := option.(*fs.OwnerOption); ok {
				out = append(out, o)
			}
		}
	}
	return out
}

// unknownSizeObject is an object whose size is not known.
type unknownSizeObject struct {
	fs.Object
}

// Size returns -1.
func (o unknownSizeObject) Size() int64 { return -1 }

func TestCopyWithOwnerRoutes(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("Skipping as -remote set")
	}
	uid, gid := fstest.OwnerTestIDs()
	owner := &fs.OwnerOption{UID: uid, GID: gid, Mode: 0751}
	payload := make([]byte, 3000)
	for i := range payload {
		payload[i] = byte(i)
	}

	// run copies a source file to the destination wrapper under the
	// named config and returns what CopyWithOwner returned
	type result struct {
		f        *ownerRouteFs
		root     string
		ownerSet bool
		err      error
	}
	run := func(t *testing.T, flag bool, sendOwner bool, remote string, configure func(ci *fs.ConfigInfo), wrapSrc func(fs.Object) fs.Object) (res result) {
		ctx, ci := fs.AddConfig(context.Background())
		ci.Metadata = false
		ci.MetadataSet = nil
		ci.Inplace = false
		ci.DryRun = false
		ci.PartialSuffix = ".partial"
		ci.MultiThreadStreams = 2
		ci.MultiThreadSet = true
		ci.MultiThreadCutoff = 1
		if configure != nil {
			configure(ci)
		}
		res.root = t.TempDir()
		local, err := fs.NewFs(ctx, res.root)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Join(res.root, "src"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(res.root, "src", "file.txt"), payload, 0o644))
		src, err := local.NewObject(ctx, "src/file.txt")
		require.NoError(t, err)
		if wrapSrc != nil {
			src = wrapSrc(src)
		}
		res.f = &ownerRouteFs{Fs: local, flag: flag}
		var o *fs.OwnerOption
		if sendOwner {
			o = owner
		}
		_, res.ownerSet, res.err = operations.CopyWithOwner(ctx, res.f, nil, remote, src, o)
		return res
	}

	// noOwner checks the copy went through without an owner option
	noOwner := func(t *testing.T, res result) {
		require.NoError(t, res.err)
		assert.False(t, res.ownerSet)
		assert.Empty(t, res.f.ownerOptions())
	}

	t.Run("control", func(t *testing.T) {
		res := run(t, true, false, "dst/file.txt", nil, nil)
		require.NoError(t, res.err)
		assert.False(t, res.ownerSet)
		assert.Positive(t, res.f.copyCalls, "the server-side copy route is eligible")
		assert.Positive(t, res.f.writerAtCalls, "the multi-thread route is eligible")
	})

	t.Run("owner", func(t *testing.T) {
		res := run(t, true, true, "dst/file.txt", nil, nil)
		require.NoError(t, res.err)
		assert.True(t, res.ownerSet)
		assert.Zero(t, res.f.copyCalls, "server-side copy is not tried")
		assert.Zero(t, res.f.writerAtCalls, "multi-thread copy is not used")
		require.Len(t, res.f.ownerOptions(), 1)
		assert.Equal(t, *owner, *res.f.ownerOptions()[0])
		fi, err := os.Stat(filepath.Join(res.root, "dst", "file.txt"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o751), fi.Mode().Perm())
		st := fi.Sys().(*syscall.Stat_t)
		assert.Equal(t, uid, st.Uid)
		assert.Equal(t, gid, st.Gid)
	})

	t.Run("unknown-size", func(t *testing.T) {
		noOwner(t, run(t, true, true, "dst/file.txt", nil, func(o fs.Object) fs.Object { return unknownSizeObject{o} }))
	})
	t.Run("flag-off", func(t *testing.T) {
		noOwner(t, run(t, false, true, "dst/file.txt", nil, nil))
	})
	t.Run("metadata", func(t *testing.T) {
		noOwner(t, run(t, true, true, "dst/file.txt", func(ci *fs.ConfigInfo) { ci.Metadata = true }, nil))
	})
	t.Run("inplace", func(t *testing.T) {
		noOwner(t, run(t, true, true, "dst/file.txt", func(ci *fs.ConfigInfo) { ci.Inplace = true }, nil))
	})
	t.Run("rclonelink-final", func(t *testing.T) {
		noOwner(t, run(t, true, true, "dst/file.rclonelink", nil, nil))
	})
	t.Run("rclonelink-partial", func(t *testing.T) {
		noOwner(t, run(t, true, true, "dst/file.txt", func(ci *fs.ConfigInfo) { ci.PartialSuffix = ".rclonelink" }, nil))
	})
	t.Run("dry-run", func(t *testing.T) {
		noOwner(t, run(t, true, true, "dst/file.txt", func(ci *fs.ConfigInfo) { ci.DryRun = true }, nil))
	})
}
