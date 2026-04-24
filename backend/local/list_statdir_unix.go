//go:build !windows

package local

import "syscall"

// closeStatDirFD closes the batch-scoped stat dirfd, if any, and marks it
// invalid.
func closeStatDirFD(fd *int) {
	if fd == nil || *fd < 0 {
		return
	}
	_ = syscall.Close(*fd)
	*fd = invalidStatDirFD
}
