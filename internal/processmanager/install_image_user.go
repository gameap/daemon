//go:build linux || darwin || windows

package processmanager

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"strconv"

	"github.com/pkg/errors"
)

const (
	// imagePasswdPath is the file the container engine looks a user given by
	// name up in, in the filesystem of the container, when it starts it.
	imagePasswdPath = "/etc/passwd"

	// maxImagePasswdSize bounds the /etc/passwd of an image the daemon reads.
	maxImagePasswdSize = 16 << 20

	// maxImageArchiveSize bounds what the daemon takes of an archive that
	// holds a file of an image: a file of maxImagePasswdSize, and the headers
	// of the archive around it.
	maxImageArchiveSize = maxImagePasswdSize + 64<<10
)

var (
	errImageUserUnknown    = errors.New("the image gives the user no uid, and the container engine would not start it")
	errImagePasswdNotAFile = errors.New("not a regular file, and the daemon does not follow it")
	errImagePasswdTooLarge = errors.New("too large to read")
	errImageArchiveEmpty   = errors.New("the container engine sent an empty archive")
)

// containerArchive reads path as the container engine does when it starts the
// installation container that has been created: in the filesystem of the
// container, without the mounts of the container, which the server directory
// of the tenant is one of. It answers with the tar stream of the archive
// endpoint of the engine, and reports a path that is not there as
// os.ErrNotExist. Podman's archive endpoint reads a container that has not
// started so, but for a path in a volume the image declares, which podman
// fills only when it starts the container: that is reported as such, see
// Podman.installArchive. Docker's reads it with its mounts in place, and is
// asked for a container of the same image that mounts nothing, see
// Docker.imageArchive; Docker fills the volumes of that container from the
// image when it creates it.
type containerArchive func(ctx context.Context, path string) (io.ReadCloser, error)

// imageUser looks the user name up in the /etc/passwd archive reads, as the
// container engine does when it starts the container, see passwdUIDField. It
// returns the uid field of the entry, and whether the engine runs the user as
// root, see uidFieldIsRoot. The engine reads that file in the filesystem of
// the container, without the mounts of the container, and nothing changes it
// meanwhile: the container runs nothing until then.
//
// The file has to be a regular file. The engine follows a symlink in its
// place within the filesystem of the container, which the daemon does not
// see: it would have to tell the target the same way.
func imageUser(ctx context.Context, archive containerArchive, name string) (uid string, root bool, err error) {
	if name == "" {
		// Without a name the engine runs the container as the first user the
		// image gives uid 0, or as uid 0 where it gives none.
		return "0", true, nil
	}

	stream, err := archive(ctx, imagePasswdPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, errors.Wrapf(errImageUserUnknown, "the image has no %s", imagePasswdPath)
	}

	if err != nil {
		return "", false, err
	}

	defer stream.Close()

	passwd, err := archivedFile(stream)
	if err != nil {
		return "", false, errors.WithMessagef(err, "%s of the image", imagePasswdPath)
	}

	uid, found, err := passwdUIDField(passwd, name)

	switch {
	case err != nil:
		return "", false, errors.WithMessagef(err, "failed to read %s of the image", imagePasswdPath)
	case !found:
		return "", false, errors.Wrapf(errImageUserUnknown, "%s of the image has no entry for %q", imagePasswdPath, name)
	}

	return uid, uidFieldIsRoot(uid), nil
}

// archivedFile returns the content of the file a tar stream of the archive
// endpoint holds: its first entry, which has to be a regular file.
func archivedFile(stream io.Reader) (io.Reader, error) {
	archive := tar.NewReader(stream)

	header, err := archive.Next()

	switch {
	case errors.Is(err, io.EOF):
		return nil, errImageArchiveEmpty
	case err != nil:
		return nil, errors.Wrap(err, "failed to read the archive the container engine sent")
	case header.Typeflag == tar.TypeSymlink:
		return nil, errors.Wrapf(errImagePasswdNotAFile, "a symlink to %q", header.Linkname)
	case header.Typeflag != tar.TypeReg:
		return nil, errors.Wrapf(errImagePasswdNotAFile, "of type %q", header.Typeflag)
	case header.Size > maxImagePasswdSize:
		return nil, errors.Wrapf(errImagePasswdTooLarge, "%d bytes", header.Size)
	}

	return archive, nil
}

// passwdUIDField looks name up in passwd the way the container engines do
// when they start a container as a user given by name, and returns the uid
// field of its entry. Docker and Podman share the code,
// github.com/moby/sys/user: each line is trimmed and an empty one skipped,
// the fields are split at colons, and the first entry of that name wins. A
// file they fail to read, as one with a line longer than 64 KiB, has them
// refuse the container, and so does a name without an entry.
func passwdUIDField(passwd io.Reader, name string) (uid string, found bool, err error) {
	scanner := bufio.NewScanner(passwd)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if found || len(line) == 0 {
			continue
		}

		fields := bytes.SplitN(line, []byte(":"), 4)
		if string(fields[0]) != name {
			continue
		}

		found = true

		if len(fields) > 2 {
			uid = string(fields[2])
		}
	}

	if err = scanner.Err(); err != nil {
		return "", false, errors.Wrap(err, "failed to read the entries")
	}

	return uid, found, nil
}

// uidFieldIsRoot reports whether the container engines run a user whose uid
// field in /etc/passwd is field as uid 0. They read the field as a decimal
// int: a missing one, or one that is not a number, as 0, and one out of the
// range of an int as the nearest int. They pass the uid on as 32 bits, see
// wrapsToZero. Every field that is not an int is taken as root here.
func uidFieldIsRoot(field string) bool {
	n, err := strconv.Atoi(field)

	return err != nil || wrapsToZero(n)
}
