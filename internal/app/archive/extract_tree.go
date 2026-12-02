package archive

import (
	"context"
	"io"
	"math"
	"os"
	"runtime"

	"github.com/pkg/errors"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/internal/app/osowner"
	pb "github.com/gameap/gameap/pkg/proto"
)

// TreeOptions tune ExtractTree.
type TreeOptions struct {
	// Owner is given to every entry the archive creates.
	Owner    osowner.Options
	Progress ProgressFunc
	// Format is what the archive is unpacked as when the caller was told. Left
	// unspecified, it is taken from the content and, failing that, from the
	// name.
	Format pb.ArchiveFormat
	// Placed is told of every regular file the archive creates, as its
	// descriptor describes it once it is written and given its owner: what it
	// is, not what stands under its name by the time Placed is told.
	Placed func(os.FileInfo)
	// DestMode, where set, is told the mode a tar has for the destination
	// itself ("./"), every time it lists it, and the destination is not given
	// that mode: the caller gives it the last one told once the archive is
	// through. An installation does so once it has handed the tree over. A
	// destination closed to the other users of the node, as a server directory
	// that an installation container left locked to root with what it holds
	// unchecked, stays closed meanwhile, also where the archive opens it. A
	// directory entry that is the destination under another name, through a
	// symlink the tree holds or the archive made, is an entry for the
	// destination as well: its mode is told, and neither its mode nor its
	// owner is given.
	//
	// A destination its owner may not write into, as one an earlier tar listed
	// with 0555, is opened to its owner alone from the entry the tar has for
	// it on, the way a directory the tar closes to its owner is, and takes its
	// mode back once the run is through, also where the run fails: a daemon
	// that is not root can unpack the entries that come after that one. The
	// entries before it, and those of an archive that does not list the
	// destination, need a destination the caller has opened to its owner.
	DestMode func(perm os.FileMode)

	// hook is handed to the sink, see sink.hook.
	hook func(at hookPoint, target string)
}

// SkippedLink is a symlink entry ExtractTree left out.
type SkippedLink struct {
	Name   string
	Target string
	Reason string
}

// UnfollowedLink is a symlink of the destination ExtractTree did not unpack
// through: the root does not follow it, because it leads out of the
// destination or nowhere. The entries of the archive below it are left out.
type UnfollowedLink = fsutil.UnfollowedLink

// IsArchiveName reports whether name ends the way the archives this package
// unpacks are conventionally named. A caller that is handed a file without
// being told what it is uses it to tell an archive to unpack from a file to
// keep as it is: the content cannot say, since a jar or a pk3 is a zip to
// anything that looks inside.
func IsArchiveName(name string) bool {
	return formatFromExtension(name) != pb.ArchiveFormat_ARCHIVE_FORMAT_UNSPECIFIED
}

// ExtractTree unpacks archiveFile into the directory root is opened at.
//
// It is Extract for a caller that holds both ends already: the archive as an
// open file, wherever it came from, and the destination as the root every
// entry is written through. Nothing is resolved by a path here, so what the
// entries can reach is decided by how the caller opened root. name is what the
// archive is called; its format is taken from the content and, failing that,
// from the name, unless the options give one.
//
// The archive is an installation source the operator configured, and the tree
// it lands in may hold what a tenant put there. The entries are therefore
// placed as follows:
//
//   - a file entry replaces the file or the symlink standing under its name:
//     what stands there is taken away and the entry created anew in its place,
//     never written into, and given its mode and owner through the file
//     itself. Something put under the name in between fails the run;
//   - a hardlink entry of a tar is stored as a copy of the file under its
//     target name, which has to be a regular file inside the root, reached
//     without following a symlink and known by no other name;
//   - a directory entry merges into a directory, also through a symlink the
//     root follows to one. A symlink the root does not follow, because it leads
//     out of the destination or nowhere, is neither followed nor taken away:
//     the entries below it are left out, and the link is reported in
//     Result.UnfollowedLinks with how many there were. A symlink to something
//     else than a directory fails the run;
//   - a symlink entry is created when its target stays inside the destination.
//     One that does not is left out and reported in Result.SkippedLinks, so that
//     an archive carrying an absolute link still installs;
//   - a directory standing where the archive has a file or a symlink fails the
//     run: a tree is not removed to make room for an entry.
//
// These rules describe a tree that holds still. Whoever owns it can change it
// while the archive is unpacked, and what holds then is the root alone: an
// entry lands inside the directory root is opened at, wherever in it.
//
// File entries keep the permission bits of the archive. So do the directories
// a tar lists, the destination itself among them when the tar has an entry for
// it ("./") and TreeOptions.DestMode is not set, and also a directory that was
// there before: a directory the archive keeps closed to the other users of the
// node stays closed, whatever the files in it allow.
//
// A directory the archive keeps its owner from writing into (0555) takes that
// mode once the archive is through, and stays open to its owner until then:
// its entries come after its own, and a daemon that is not root could not
// create them otherwise. A directory the archive lists more than once, under
// one name or under two that a symlink makes of it, takes the mode it is
// listed with last.
//
// Every other directory is created with 0755, and one that was there keeps its
// mode. That is a directory the archive only implies, and any directory of the
// other formats: those may record no permissions, and their readers make them
// up then (0777 for a directory of a zip made on Windows). An entry without
// any permission bits is taken to record none either, as the archives written
// without them have it: a file is then created with 0644, a directory with
// 0755, and a directory that was there keeps its mode, the destination among
// them.
//
// The umask of the daemon has no part in any of these modes.
//
// An entry name that is absolute is unpacked below the destination, the way
// GNU tar does it: the leading "/" is taken off, and on Windows a drive letter
// or the host and share of a UNC path before it. What was taken off is
// reported in Result.StrippedPrefixes. A name that leaves the destination all
// the same, through "..", fails the run.
//
// The files and directories of a tar take the modification and access times
// their entries record, as go-getter gave them: a file once it is written, a
// directory once the run is through, the deepest first. A time before 1970, or
// 1970 itself, is taken for none recorded. A symlink keeps the time it is
// created at. The other formats are unpacked with the time of the run.
//
// An error that comes from the archive itself rather than from the destination
// is told apart by IsSourceError.
//
// A run that fails takes away what it had put where nothing stood before: the
// files, links and directories that are new to the destination. A run that
// cannot give its directories their modes in the end is one that fails as well.
// Whoever tries another source next does not find the leftovers of this one
// among its files. They are taken away where they were put, also when the
// archive has since replaced the symlink they came through. What the run had
// replaced by then, a file replaced by a directory among it, is not brought
// back and stays as the archive has it, and a directory that stays is given its
// mode as after a run that went through.
//
// The limits Extract applies to the request of a panel user are not applied.
func ExtractTree(
	ctx context.Context,
	archiveFile *os.File,
	name string,
	root *os.Root,
	opts TreeOptions,
) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(err, "extract archive canceled")
	}

	archiveInfo, err := archiveFile.Stat()
	if err != nil {
		return nil, fromSource(errors.Wrapf(err, "failed to stat archive %q", name))
	}

	if _, err := archiveFile.Seek(0, io.SeekStart); err != nil {
		return nil, fromSource(errors.Wrapf(err, "failed to rewind archive %q", name))
	}

	format := opts.Format
	if format == pb.ArchiveFormat_ARCHIVE_FORMAT_UNSPECIFIED {
		if format, err = detectFormat(archiveFile, name); err != nil {
			return nil, fromSource(err)
		}
	}

	class, err := classify(format)
	if err != nil {
		return nil, fromSource(err)
	}

	s := &sink{
		ctx:             ctx,
		root:            root,
		dest:            ".",
		policy:          pb.ArchiveConflictPolicy_ARCHIVE_CONFLICT_POLICY_OVERWRITE,
		preserveFiles:   true,
		preserveDirs:    class == classTar,
		owner:           opts.Owner,
		acc:             newAccumulator(math.MaxUint64, math.MaxUint32, opts.Progress),
		mergeLinkedDirs: true,
		skipUnsafeLinks: true,
		skipUnfollowed:  true,
		stripAbsolute:   true,
		windows:         runtime.GOOS == "windows",
		keepTimes:       class == classTar,
		keepDirs:        true,
		applyDestMode:   true,
		destMode:        opts.DestMode,
		undoCreated:     true,
		placed:          opts.Placed,
		hook:            opts.hook,
	}

	extractErr := extractEntries(ctx, archiveFile, name, class, format, s)

	// As in Extract: the links are settled against the finished tree and the
	// directory modes after them, also after a run that failed.
	linkErr := s.revalidateLinks()

	failed := extractErr != nil || linkErr != nil

	// Once nothing is written into the directories any more, and before their
	// modes may keep the daemon out of them.
	var timeErr error
	if !failed {
		timeErr = s.applyDirTimes()
		failed = timeErr != nil
	}

	// Before the modes: an entry is taken out of a directory that can still be
	// written to.
	if failed {
		s.removeCreated()
	}

	modeErr := s.applyDirModes()

	// The modes are the last thing the run does, and a run that fails over them
	// is taken back like any other. The directories that have taken their modes
	// by then are opened to their owner again for it, and those that stay are
	// given their modes once more.
	if modeErr != nil && !failed {
		s.openDirModes()
		s.removeCreated()

		_ = s.applyDirModes()
	}

	if extractErr != nil {
		return nil, extractErr
	}
	if linkErr != nil {
		return nil, linkErr
	}
	if timeErr != nil {
		return nil, errors.WithMessagef(timeErr, "failed to settle the directory times of archive %q", name)
	}
	if modeErr != nil {
		return nil, errors.WithMessagef(modeErr, "failed to settle the directory modes of archive %q", name)
	}

	return &Result{
		FilesProcessed:   s.acc.files,
		BytesProcessed:   s.acc.bytes,
		ArchiveSize:      archiveInfo.Size(),
		Format:           format,
		SkippedLinks:     s.unsafeLinks,
		UnfollowedLinks:  s.unfollowed,
		StrippedPrefixes: s.stripped,
	}, nil
}
