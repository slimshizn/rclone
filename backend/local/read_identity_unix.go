//go:build darwin || dragonfly || freebsd || netbsd || openbsd || solaris

package local

import (
	"os"
	"syscall"
)

// readIdentity returns the device and inode identity, or 0 if unavailable.
func readIdentity(fi os.FileInfo) uint64 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return localIdentity(uint64(st.Dev), uint64(st.Ino)) // nolint: unconvert
}
