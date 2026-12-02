package fsutil

import (
	"fmt"
	"slices"
	"strings"

	"github.com/pkg/errors"
)

// MaxTreeDepth is how far below where it starts a walk of a tree goes: no
// directory that many levels down is read. A tenant can nest directories as
// deep as its disk allows, and the walks of this package and of the archives
// look up every entry by its path from the root and keep the path of each
// directory on the way: the time and memory one takes grow with the square of
// the depth. A copy of a chain of directories 4000 levels deep took 30 s and
// 100 MiB, one of 1000 levels 2 s and 7 MiB. The hand-over of a tree to the
// game server user stops at the same depth.
const MaxTreeDepth = 1024

// MaxTreePath is how long the path of a directory a walk reads may be: 4096
// bytes, the longest path Linux opens, which no game server goes beyond. The
// paths a walk holds grow with the names as well: a copy of a chain 1023
// levels deep with names of 255 bytes held 531 MiB.
const MaxTreePath = 4096

// maxReportedPath is how long a path is told in full, see ShortPath.
const maxReportedPath = 256

// ErrTooDeep is what a walk fails with, or tells of, at a directory it does not
// read, see TooDeep.
var ErrTooDeep = errors.Errorf(
	"the tree is nested too deep: no directory %d levels below where the walk starts, "+
		"or with a path longer than %d bytes, is read", MaxTreeDepth, MaxTreePath,
)

// TooDeep reports whether a walk does not read a directory depth levels below
// where it started, whose paths are names.
func TooDeep(depth int, names ...string) bool {
	return depth >= MaxTreeDepth || slices.ContainsFunc(names, func(name string) bool { return len(name) > MaxTreePath })
}

// TooDeepError is what a walk fails with, or tells of, at the directory name it
// does not read, depth levels below where it started. A long name is told by
// ShortPath, with depth for how many levels down it is: the bound counts from
// where the walk starts, which name may lie below.
func TooDeepError(name string, depth int) error {
	return errors.WithMessagef(ErrTooDeep, "directory %q", shortPath(name, depth))
}

// ShortPath is name, a path with slashes, the way a message tells it: in full
// up to 256 bytes, and a longer one as the names at its start that fit in 128
// bytes, its last name and how many levels down that is, by the names in its
// path. A slash it starts or ends with adds no level.
func ShortPath(name string) string {
	return shortPath(name, strings.Count(strings.Trim(name, "/"), "/")+1)
}

// shortPath is ShortPath that tells a long name as levels levels down.
func shortPath(name string, levels int) string {
	if len(name) <= maxReportedPath {
		return name
	}

	names := strings.Split(name, "/")
	last := len(names) - 1

	var head strings.Builder

	for _, dir := range names[:last] {
		if head.Len()+len(dir)+1 > maxReportedPath/2 {
			break
		}

		head.WriteString(dir)
		head.WriteString("/")
	}

	return fmt.Sprintf("%s.../%s (%d levels down)", head.String(), names[last], levels)
}
