//go:build !windows && !plan9 && !js

package local

// haveWriteOwner is true where an open file can be given an owner and
// permission bits, so Update can apply an fs.OwnerOption.
const haveWriteOwner = true
