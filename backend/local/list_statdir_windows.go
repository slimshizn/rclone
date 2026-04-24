//go:build windows

package local

// closeStatDirFD marks the batch-scoped stat dirfd invalid. Windows never opens
// a stat dirfd (openDirAtReadFD always returns invalidStatDirFD), so there is
// nothing to close.
func closeStatDirFD(fd *int) {
	if fd == nil {
		return
	}
	*fd = invalidStatDirFD
}
