//go:build linux

package local

import (
	"hash/fnv"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/moby/sys/mountinfo"
	"github.com/rclone/rclone/fs"
	"golang.org/x/sys/unix"
)

// mountRowsFunc returns the mount table rows of the device major:minor.
type mountRowsFunc func(major, minor uint32) ([]*mountinfo.Info, error)

// identityResolver turns a device and inode number into an identity.
//
// The kernel hands a Ceph, FUSE, NFS, CIFS or ZFS mount a device number at
// mount time, and that number changes when the mount is made again. The text
// of the mount's source is the steadier name, so a file on such a mount
// takes the hash of that text in place of the device number, which keeps its
// identity across remounts. Every other kind of filesystem keeps the device
// number.
//
// The first lookup on a device reads its mount rows and decides its base
// once: the source key, or the device number. Later lookups on that device
// reuse the decision, so a device that the kernel hands to a different
// filesystem while rclone runs keeps its first answer. One source gives its
// key to one device only, the first met, so no two devices share a source
// key. A source key is not checked against device numbers, so it can equal
// the number that another device keeps as its base.
type identityResolver struct {
	rows  mountRowsFunc
	bases sync.Map // device number (uint64) -> base (uint64)

	mu   sync.Mutex        // a leaf lock; guards keys and the decision for a new device
	keys map[uint64]uint64 // source key -> the device that uses it
}

// newIdentityResolver returns a resolver reading mount rows with rows.
func newIdentityResolver(rows mountRowsFunc) *identityResolver {
	return &identityResolver{rows: rows, keys: make(map[uint64]uint64)}
}

// identity returns the identity of inode ino on device dev, or 0 if ino is 0.
func (r *identityResolver) identity(dev, ino uint64) uint64 {
	base, ok := r.bases.Load(dev)
	if !ok {
		base = r.resolve(dev)
	}
	return localIdentity(base.(uint64), ino)
}

// resolve decides and records the base of dev, once, and logs the decision
// when it is worth a line.
func (r *identityResolver) resolve(dev uint64) uint64 {
	base, fsType, reason, decided := r.claim(dev)
	if decided && reason != "" {
		// The mount source and the error text stay out of the log, as the
		// parser fills them with whole mount rows.
		fs.Debugf(nil, "Device %s keeps its device number as inode identity base (type %q): %s",
			deviceName(dev), fsType, reason)
	}
	return base
}

// claim decides and records the base of dev under r.mu, and returns whether
// this call decided it.
func (r *identityResolver) claim(dev uint64) (base uint64, fsType, reason string, decided bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if known, ok := r.bases.Load(dev); ok {
		return known.(uint64), "", "", false
	}
	base, fsType, reason = r.decide(dev)
	r.bases.Store(dev, base)
	return base, fsType, reason, true
}

// decide returns the base of dev, the type of its filesystem when known, and
// the reason for keeping the device number when a listed type or a failed
// read made it a decision worth a log line. The caller holds r.mu.
func (r *identityResolver) decide(dev uint64) (base uint64, fsType, reason string) {
	rows, err := r.rows(unix.Major(dev), unix.Minor(dev))
	if err != nil {
		return dev, "", "mount table read failed"
	}
	if len(rows) == 0 {
		return dev, "", ""
	}
	fsType = rows[0].FSType
	for _, row := range rows {
		if !listedMountType(row.FSType) {
			return dev, fsType, ""
		}
	}
	source := rows[0].Source
	for _, row := range rows {
		if row.Source != source {
			return dev, fsType, "rows show different sources"
		}
	}
	if placeholderSource(source, fsType) {
		return dev, fsType, "placeholder source"
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(source))
	key := h.Sum64()
	if holder, taken := r.keys[key]; taken && holder != dev {
		return dev, fsType, "source held by device " + deviceName(holder)
	}
	r.keys[key] = dev
	return key, fsType, ""
}

// listedMountType returns whether fsType is a kind of filesystem whose device
// number the kernel hands out at mount time.
func listedMountType(fsType string) bool {
	switch fsType {
	case "ceph", "nfs", "nfs4", "cifs", "smb3", "zfs", "fuse":
		return true
	}
	return strings.HasPrefix(fsType, "fuse.")
}

// placeholderSource returns whether source names no mount in particular: it
// is empty, "none", or the filesystem type or subtype again.
func placeholderSource(source, fsType string) bool {
	if source == "" || source == "none" || source == fsType {
		return true
	}
	_, subtype, found := strings.Cut(fsType, ".")
	return found && source == subtype
}

// deviceName returns dev as "major:minor".
func deviceName(dev uint64) string {
	return strconv.FormatUint(uint64(unix.Major(dev)), 10) + ":" + strconv.FormatUint(uint64(unix.Minor(dev)), 10)
}

// mountRows returns the mount table rows of the device major:minor.
func mountRows(major, minor uint32) ([]*mountinfo.Info, error) {
	return mountinfo.GetMounts(func(m *mountinfo.Info) (skip, stop bool) {
		return m.Major != int(major) || m.Minor != int(minor), false
	})
}

// mountIdentity is the process's resolver.
var mountIdentity = newIdentityResolver(mountRows)

// readIdentity returns the device and inode identity, or 0 if unavailable.
func readIdentity(fi os.FileInfo) uint64 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return mountIdentity.identity(uint64(st.Dev), uint64(st.Ino)) // nolint: unconvert
}
