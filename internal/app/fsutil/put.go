package fsutil

import (
	"crypto/rand"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/pkg/errors"
)

// StagedFileSuffix ends the name a file written by PutFile has until it is
// complete.
const StagedFileSuffix = ".part"

// maxLinksResolved is how many symlinks os.Root follows on the way to a name.
const maxLinksResolved = 8

// errPathEscapes says of a path what os.Root says of one that leads out of it.
var errPathEscapes = errors.New("path escapes from parent")

// PutFile puts a new file in place of name in root, the directory holding name
// being the tenant's, who may have anything standing under that name: a
// symlink, a FIFO, or a hard link to a file of the node, as long as
// fs.protected_hardlinks is off. Writing to it, or changing its mode by its
// name, would be done to whatever that is.
//
// The file is therefore created next to name under prefix, a part nobody can
// know beforehand and StagedFileSuffix, anew, and handed to write, which also
// gives it its mode and owner through the descriptor. Once write is through it
// is closed and renamed onto name: the rename takes the place of what stood
// there and does not write through it. What stood there stays until then. An
// error of write is returned as it is, and the file is taken away on any
// failure.
//
// The file is created with perm, subject to the umask.
func PutFile(root *os.Root, name, prefix string, perm os.FileMode, write func(*os.File) error) error {
	staged := path.Join(path.Dir(name), prefix+rand.Text()+StagedFileSuffix)

	out, err := root.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return errors.Wrapf(err, "failed to create a file next to %q", name)
	}

	err = write(out)

	if closeErr := out.Close(); err == nil && closeErr != nil {
		err = errors.Wrapf(closeErr, "failed to close the file written for %q", name)
	}

	if err == nil {
		err = errors.Wrapf(root.Rename(staged, name), "failed to put the file written for %q in its place", name)
	}

	if err != nil {
		_ = root.Remove(staged)
	}

	return err
}

// ResolveInRoot returns what name of root leads to, with the symlinks on the
// way, the last component of name included, followed the way root follows
// them: each relative to the directory holding it, and refused when it leads
// out of root, is absolute, or is one too many. A component that does not
// exist is taken as it is named, and nothing is found above it.
//
// A file put in place of a name with PutFile takes the place of a symlink
// standing there. Writing a file through a symlink of its own tree, as opening
// it through root did, needs the name the link leads to.
func ResolveInRoot(root *os.Root, name string) (string, error) {
	var resolved []string

	pending := strings.Split(name, "/")
	links := 0
	missing := false

	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]

		switch part {
		case "", ".":
			continue
		case "..":
			if missing {
				return "", &os.PathError{Op: "resolve", Path: name, Err: syscall.ENOENT}
			}

			if len(resolved) == 0 {
				return "", errors.WithMessagef(errPathEscapes, "%q", name)
			}

			resolved = resolved[:len(resolved)-1]

			continue
		}

		next := path.Join(path.Join(resolved...), part)

		info, err := root.Lstat(next)
		if errors.Is(err, os.ErrNotExist) {
			resolved = append(resolved, part)
			missing = true

			continue
		}

		if err != nil {
			return "", err
		}

		if info.Mode()&os.ModeSymlink == 0 {
			resolved = append(resolved, part)

			continue
		}

		links++
		if links > maxLinksResolved {
			return "", &os.PathError{Op: "resolve", Path: name, Err: syscall.ELOOP}
		}

		target, err := root.Readlink(next)
		if err != nil {
			return "", err
		}

		slashed := filepath.ToSlash(target)
		if strings.HasPrefix(slashed, "/") || filepath.VolumeName(target) != "" {
			return "", errors.WithMessagef(errPathEscapes, "%q leads to %q", next, target)
		}

		pending = append(strings.Split(slashed, "/"), pending...)
	}

	if len(resolved) == 0 {
		return ".", nil
	}

	return path.Join(resolved...), nil
}
