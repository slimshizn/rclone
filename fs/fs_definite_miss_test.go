package fs

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsDefiniteMiss(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{"ObjectNotFound", ErrorObjectNotFound, true},
		{"DirNotFound", ErrorDirNotFound, true},
		{"ErrNotExist", os.ErrNotExist, true},
		{"WrappedObjectNotFound", fmt.Errorf("a: %w", ErrorObjectNotFound), true},
		{"WrappedDirNotFound", fmt.Errorf("a: %w", ErrorDirNotFound), true},
		{"WrappedErrNotExist", fmt.Errorf("a: %w", os.ErrNotExist), true},
		{"PathError", &os.PathError{Op: "lstat", Path: "x", Err: os.ErrNotExist}, true},
		{"JoinOfMisses", errors.Join(ErrorObjectNotFound, ErrorDirNotFound), true},
		{"JoinWithNotImplemented", errors.Join(ErrorObjectNotFound, ErrorNotImplemented), false},
		{"NotImplemented", ErrorNotImplemented, false},
		{"WrappedNotImplemented", fmt.Errorf("a: %w", ErrorNotImplemented), false},
		{"Plain", errors.New("boom"), false},
		{"Nil", nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, IsDefiniteMiss(test.err))
		})
	}
}
