//go:build linux || darwin || windows

package processmanager

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/pkg/errors"
)

const (
	// installScriptName is the name an earlier daemon wrote the installation
	// script under into the server directory, for the container to find it
	// there.
	installScriptName = ".gameap_install.sh"

	// installScriptPath is where the installation container finds its script:
	// in the filesystem of the container itself, which the tenant cannot reach.
	// A script in the server directory could be replaced by the tenant between
	// the moment the daemon wrote it and the moment the container ran it.
	installScriptPath = "/tmp/gameap_install.sh"

	// installScriptArchiveDir is the directory of the container the script is
	// extracted in. The script carries the rest of its path in its name, so a
	// container whose image has no /tmp still receives it.
	installScriptArchiveDir = "/"

	installScriptPerm os.FileMode = 0o755
	serverDirPerm     os.FileMode = 0o755
)

// openServerDir opens the directory of server for its installation container
// within the boundaries opts name, see fsutil.OpenDir. A directory a symlink
// leads to has to belong to root or to the user the server runs as, the one
// the directory is handed to.
func openServerDir(cfg *config.Config, server *domain.Server, opts []fsutil.ConfineOption) (*os.Root, error) {
	return fsutil.OpenDir(
		cfg.WorkDir(), server.Dir(), serverDirPerm,
		append(slices.Clip(opts), fsutil.WithServerUser(server.User()))...,
	)
}

// installScriptArchive packs the installation script into the tar stream a
// container engine extracts into installScriptArchiveDir of a container that
// has been created and not started yet. The script is owned by uid and gid,
// the user the container runs as where it is named by number.
func installScriptArchive(script string, uid, gid int) (*bytes.Buffer, error) {
	content := normalizeLineEndings(script)

	archive := &bytes.Buffer{}
	writer := tar.NewWriter(archive)

	header := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     strings.TrimPrefix(path.Clean(installScriptPath), "/"),
		Mode:     int64(installScriptPerm),
		Size:     int64(len(content)),
		Uid:      uid,
		Gid:      gid,
		ModTime:  time.Now(),
	}

	if err := writer.WriteHeader(header); err != nil {
		return nil, errors.Wrap(err, "failed to write the header of the installation script")
	}

	if _, err := writer.Write([]byte(content)); err != nil {
		return nil, errors.Wrap(err, "failed to write the installation script")
	}

	if err := writer.Close(); err != nil {
		return nil, errors.Wrap(err, "failed to finish the archive of the installation script")
	}

	return archive, nil
}

// removeLegacyInstallScript removes the installation script an earlier daemon
// may have left in the server directory. Whatever stands under its name goes
// as it stands, through the root the directory was opened with: a symlink is
// removed, not followed, and a tree as deep and as wide as the tenant made
// it, see fsutil.RemoveAll, until ctx is done. No game installs anything under
// that name.
func removeLegacyInstallScript(ctx context.Context, serverDir *os.Root) error {
	if err := fsutil.RemoveAll(ctx, serverDir, installScriptName); err != nil {
		return errors.WithMessagef(err, "failed to remove %s an earlier installation left", installScriptName)
	}

	return nil
}
