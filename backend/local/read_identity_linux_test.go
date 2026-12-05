//go:build linux

package local

import (
	"errors"
	"hash/fnv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/sys/mountinfo"
	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"
)

// testRow returns a mount table row for device dev.
func testRow(dev uint64, fsType, source string) *mountinfo.Info {
	return &mountinfo.Info{
		Major:      int(unix.Major(dev)),
		Minor:      int(unix.Minor(dev)),
		Mountpoint: "/mnt/test",
		FSType:     fsType,
		Source:     source,
	}
}

// testResolver returns a resolver reading the given rows by device number,
// or failing with readErr when it is not nil, and a count of its reads.
func testResolver(rows map[uint64][]*mountinfo.Info, readErr error) (*identityResolver, *atomic.Int32) {
	var reads atomic.Int32
	return newIdentityResolver(func(major, minor uint32) ([]*mountinfo.Info, error) {
		reads.Add(1)
		if readErr != nil {
			return nil, readErr
		}
		return rows[unix.Mkdev(major, minor)], nil
	}), &reads
}

// sourceKey returns the key a source text gives its device, by Go's own
// FNV-1a 64 hash.
func sourceKey(source string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(source))
	return h.Sum64()
}

// The same source on a new device keeps the identity of a file.
func TestIdentityDeviceMove(t *testing.T) {
	const ino = 12345
	const source = "Ceph-Pools-Merged:"
	was, _ := testResolver(map[uint64][]*mountinfo.Info{95: {testRow(95, "fuse.rclone", source)}}, nil)
	now, _ := testResolver(map[uint64][]*mountinfo.Info{93: {testRow(93, "fuse.rclone", source)}}, nil)

	before := was.identity(95, ino)
	after := now.identity(93, ino)
	assert.Equal(t, before, after)
	assert.NotEqual(t, localIdentity(95, ino), before)
	assert.NotEqual(t, localIdentity(93, ino), after)
}

// Every listed type takes its identity from the source.
func TestIdentityListedTypes(t *testing.T) {
	const ino = 777
	for _, fsType := range []string{"ceph", "nfs", "nfs4", "cifs", "smb3", "zfs", "fuse", "fuse.sshfs"} {
		t.Run(fsType, func(t *testing.T) {
			source := "host:/export"
			if fsType == "fuse" {
				source = "abc"
			}
			was, _ := testResolver(map[uint64][]*mountinfo.Info{95: {testRow(95, fsType, source)}}, nil)
			now, _ := testResolver(map[uint64][]*mountinfo.Info{93: {testRow(93, fsType, source)}}, nil)
			before, after := was.identity(95, ino), now.identity(93, ino)
			assert.Equal(t, before, after)
			assert.NotEqual(t, localIdentity(95, ino), before)
			assert.Equal(t, localIdentity(sourceKey(source), ino), before)
		})
	}
	t.Run("TwoRowsOneSource", func(t *testing.T) {
		r, _ := testResolver(map[uint64][]*mountinfo.Info{
			95: {testRow(95, "ceph", "mon:/vol"), testRow(95, "ceph", "mon:/vol")},
		}, nil)
		assert.Equal(t, localIdentity(sourceKey("mon:/vol"), ino), r.identity(95, ino))
	})
}

// The source key is FNV-1a 64 of the source text, whose vector is fixed.
func TestIdentitySourceKey(t *testing.T) {
	r, _ := testResolver(map[uint64][]*mountinfo.Info{95: {testRow(95, "fuse.rclone", "abc")}}, nil)
	assert.Equal(t, localIdentity(0xe71fa2190541574b, 5), r.identity(95, 5))
}

// A device that is not of a listed type, or has no usable source, keeps the
// identity from its device number.
func TestIdentityFallback(t *testing.T) {
	const ino = 4242
	const dev = 95
	for _, tc := range []struct {
		name string
		rows []*mountinfo.Info
		err  error
	}{
		{"tmpfs", []*mountinfo.Info{testRow(dev, "tmpfs", "tmpfs")}, nil},
		{"xfs", []*mountinfo.Info{testRow(dev, "xfs", "/dev/sda1")}, nil},
		{"ext4", []*mountinfo.Info{testRow(dev, "ext4", "/dev/sda2")}, nil},
		{"btrfs", []*mountinfo.Info{testRow(dev, "btrfs", "/dev/sda3")}, nil},
		{"overlay", []*mountinfo.Info{testRow(dev, "overlay", "overlay")}, nil},
		{"fuseblk", []*mountinfo.Info{testRow(dev, "fuseblk", "/dev/sdb1")}, nil},
		{"virtiofs", []*mountinfo.Info{testRow(dev, "virtiofs", "share")}, nil},
		{"placeholder subtype", []*mountinfo.Info{testRow(dev, "fuse.ceph-fuse", "ceph-fuse")}, nil},
		{"placeholder fuse", []*mountinfo.Info{testRow(dev, "fuse", "fuse")}, nil},
		{"placeholder ceph", []*mountinfo.Info{testRow(dev, "ceph", "ceph")}, nil},
		{"placeholder none", []*mountinfo.Info{testRow(dev, "fuse.rclone", "none")}, nil},
		{"empty source", []*mountinfo.Info{testRow(dev, "fuse.rclone", "")}, nil},
		{"different sources", []*mountinfo.Info{testRow(dev, "fuse.rclone", "a:"), testRow(dev, "fuse.rclone", "b:")}, nil},
		{"no row", nil, nil},
		{"read error", nil, errors.New("read failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := testResolver(map[uint64][]*mountinfo.Info{dev: tc.rows}, tc.err)
			assert.Equal(t, localIdentity(dev, ino), r.identity(dev, ino))
			assert.Equal(t, localIdentity(dev, ino+1), r.identity(dev, ino+1))
		})
	}
}

// One source is the number base of one device only, the first one met.
func TestIdentityOneDevicePerSource(t *testing.T) {
	const ino = 99
	const source = "shared:"
	rows := func() map[uint64][]*mountinfo.Info {
		return map[uint64][]*mountinfo.Info{
			95: {testRow(95, "fuse.rclone", source)},
			96: {testRow(96, "fuse.rclone", source)},
		}
	}
	key := sourceKey(source)

	t.Run("FirstMetWins", func(t *testing.T) {
		r, _ := testResolver(rows(), nil)
		first := r.identity(95, ino)
		second := r.identity(96, ino)
		assert.Equal(t, localIdentity(key, ino), first)
		assert.Equal(t, localIdentity(96, ino), second)
		assert.NotEqual(t, first, second)
		assert.Equal(t, first, r.identity(95, ino), "the answer holds")
		assert.Equal(t, second, r.identity(96, ino), "the answer holds")
	})

	t.Run("Concurrent", func(t *testing.T) {
		r, _ := testResolver(rows(), nil)
		const callers = 32
		got := make([]uint64, 2*callers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < callers; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				got[2*i] = r.identity(95, ino)
			}()
			go func() {
				defer wg.Done()
				<-start
				got[2*i+1] = r.identity(96, ino)
			}()
		}
		close(start)
		wg.Wait()
		for i := 1; i < callers; i++ {
			assert.Equal(t, got[0], got[2*i], "callers for device 95")
			assert.Equal(t, got[1], got[2*i+1], "callers for device 96")
		}
		keyed, own := localIdentity(key, ino), []uint64{localIdentity(95, ino), localIdentity(96, ino)}
		switch {
		case got[0] == keyed:
			assert.Equal(t, own[1], got[1], "device 96 takes its own number")
		case got[1] == keyed:
			assert.Equal(t, own[0], got[0], "device 95 takes its own number")
		default:
			t.Fatalf("no device took the source key: %d %d", got[0], got[1])
		}
	})
}

// The mount table is read once per device, a failure included.
func TestIdentityOneReadPerDevice(t *testing.T) {
	const ino = 31
	t.Run("Repeated", func(t *testing.T) {
		r, reads := testResolver(map[uint64][]*mountinfo.Info{95: {testRow(95, "fuse.rclone", "abc")}}, nil)
		r.identity(95, ino)
		r.identity(95, ino+1)
		assert.Equal(t, int32(1), reads.Load(), "rows reads")
	})

	t.Run("AfterReadError", func(t *testing.T) {
		r, reads := testResolver(nil, errors.New("read failed"))
		assert.Equal(t, localIdentity(95, ino), r.identity(95, ino))
		assert.Equal(t, int32(1), reads.Load())
		assert.Equal(t, localIdentity(95, ino), r.identity(95, ino))
		assert.Equal(t, int32(1), reads.Load(), "no second read after an error")
	})

	t.Run("Concurrent", func(t *testing.T) {
		var reads atomic.Int32
		entered := make(chan struct{}, 8)
		release := make(chan struct{})
		r := newIdentityResolver(func(major, minor uint32) ([]*mountinfo.Info, error) {
			reads.Add(1)
			entered <- struct{}{}
			<-release
			return []*mountinfo.Info{testRow(unix.Mkdev(major, minor), "fuse.rclone", "abc")}, nil
		})
		ids := make([]uint64, 2)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids[0] = r.identity(95, ino)
		}()
		select {
		case <-entered: // the first caller is inside its read
		case <-time.After(10 * time.Second):
			t.Fatal("the first caller never read the mount table")
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids[1] = r.identity(95, ino)
		}()
		select {
		case <-entered:
			t.Error("a second caller started a second read of one device")
		case <-time.After(time.Second):
		}
		close(release)
		wg.Wait()
		assert.Equal(t, ids[0], ids[1])
		assert.Equal(t, localIdentity(sourceKey("abc"), ino), ids[0])
		assert.Equal(t, int32(1), reads.Load(), "rows reads")
	})
}
