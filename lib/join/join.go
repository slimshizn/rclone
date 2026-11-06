// Package join provides PathJoin and FilePathJoin, which return the same
// results as path.Join() and filepath.Join().
package join

import "path/filepath"

// PathJoin - like path.Join() but sizing a builder for the joined string before
// cleaning it, so an already clean result takes one allocation.
func PathJoin(elements ...string) string {
	return pathJoin(elements...)
}

// FilePathJoin - filepath.Join().
func FilePathJoin(elements ...string) string {
	return filepath.Join(elements...)
}
