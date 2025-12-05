package fstest

import (
	"context"
	iofs "io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// OwnerTestIDs returns the uid and gid owner tests ask for: ids no test
// process owns when running as root, else the process's own.
func OwnerTestIDs() (uid, gid uint32) {
	if os.Geteuid() == 0 {
		return 1000, 32574
	}
	return uint32(os.Geteuid()), uint32(os.Getegid())
}

// RequireOwnedFiles checks that the local directory dir holds at least
// one regular file and that every one has the permission bits mode and
// the owner uid:gid.
func RequireOwnedFiles(t *testing.T, dir string, uid, gid uint32, mode os.FileMode) {
	t.Helper()
	ctx := context.Background()
	localFs, err := fs.NewFs(ctx, dir)
	require.NoError(t, err)
	files := 0
	err = filepath.WalkDir(dir, func(p string, d iofs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		files++
		fi, err := d.Info()
		if err != nil {
			return err
		}
		assert.Equal(t, mode.Perm(), fi.Mode().Perm(), p)
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		obj, err := localFs.NewObject(ctx, filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		meta, err := fs.GetMetadata(ctx, obj)
		if err != nil {
			return err
		}
		assert.Equal(t, strconv.FormatUint(uint64(uid), 10), meta["uid"], p)
		assert.Equal(t, strconv.FormatUint(uint64(gid), 10), meta["gid"], p)
		return nil
	})
	require.NoError(t, err)
	assert.Positive(t, files, "no file was written under %s", dir)
}
