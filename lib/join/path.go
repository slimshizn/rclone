package join

import (
	"path"
	"strings"
)

// unixSlashSeparator - slash separator for unix.
const unixSlashSeparator = "/"

// pathJoin implements the logic from path.Join() but builds the result in a
// strings.Builder sized up front, so an already clean result is allocated once.
// path.Join() builds the result in a byte slice and copies it into a string.
// References:
// - https://pkg.go.dev/path#Join
// - https://cs.opensource.google/go/go/+/refs/tags/go1.22rc2:src/path/path.go;l=155
func pathJoin(elements ...string) string {
	size := 0

	for _, element := range elements {
		size += len(element)
	}

	if size == 0 {
		return ""
	}

	size += len(unixSlashSeparator) * (len(elements) - 1)

	var dst strings.Builder
	dst.Grow(size)

	added := 0

	for _, e := range elements {
		if added > 0 || e != "" {
			if added > 0 {
				dst.WriteString(unixSlashSeparator)
			}
			dst.WriteString(e)
			added += len(e)
		}
	}

	return path.Clean(dst.String())
}
