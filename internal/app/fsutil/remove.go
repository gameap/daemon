package fsutil

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// RemoveAll removes name of root with everything below it, the way
// os.Root.RemoveAll does: a symlink on the way to name is followed the way
// root follows it, and one in the tree, name among them, is removed as such,
// never followed. What is not there is no error. A name that ends in "." is
// refused, and so is one with a ".." element anywhere, which no caller needs:
// on Unix the directory holding name is opened by the cleaned path before its
// last element, and cleaning takes a symlink away with the ".." after it,
// where root would go up from where the link leads.
//
// The tree may be a tenant's, as deep and as wide as the tenant made it.
// os.Root.RemoveAll holds a batch of up to 1024 names on every level it is
// down, some 300 KiB with names of 255 bytes, and a descriptor: 200 such levels
// took 60 MiB, and a chain of empty directories takes a descriptor for each.
// On Unix, RemoveAll lists a directory one name at a time instead, holding a
// descriptor and a buffer of 8 KiB on every level, and goes no more than
// MaxTreeDepth levels down, see treeRemover. On Windows, it is
// os.Root.RemoveAll.
//
// On Unix, a directory is listed anew for as long as its listing before took
// something away, and no more than maxListings (4) times in a row: a process
// of the tenant that keeps putting names into it makes the removal fail with
// ENOTEMPTY there, as os.Root.RemoveAll fails where it finds a directory
// filled again. Once ctx is done, the removal lists no directory and takes
// nothing out of one any more, and fails with the error of ctx: what it has
// not reached yet stays. A name that is no directory is removed whatever ctx
// says. On Windows, ctx does not stop it.
func RemoveAll(ctx context.Context, root *os.Root, name string) error {
	if slices.Contains(strings.Split(filepath.ToSlash(name), "/"), "..") {
		return &os.PathError{Op: "RemoveAll", Path: name, Err: syscall.EINVAL}
	}

	return removeAll(ctx, root, name)
}
