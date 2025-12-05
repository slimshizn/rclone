//go:build windows || plan9 || js

package local

// haveWriteOwner is false where an open file cannot be given an owner
// and permission bits, so Update ignores an fs.OwnerOption.
const haveWriteOwner = false
