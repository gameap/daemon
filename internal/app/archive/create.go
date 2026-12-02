package archive

import (
	"context"
	"io"
	"os"
	"path"

	"github.com/pkg/errors"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/internal/app/osowner"
	pb "github.com/gameap/gameap/pkg/proto"
)

// sourceEntry is one item scheduled for archiving: a regular file, a
// directory or a symlink stored as-is.
type sourceEntry struct {
	root *os.Root // the root the entry is read through
	rel  string   // path inside the root
	name string   // entry name inside the archive, relative to base_path
	info os.FileInfo
	link string // symlink target, set when the symlink is stored as a symlink
	// tenant is the one the entry is read for, see fsutil.Confined.Tenant.
	tenant fsutil.Tenant
}

func (e sourceEntry) isSymlink() bool {
	return e.info.Mode()&os.ModeSymlink != 0
}

// Create packs the requested sources into archive_path. See the package doc
// for the confinement model.
func Create(
	ctx context.Context,
	workDir string,
	p *pb.CreateArchiveParams,
	progress ProgressFunc,
	confineOpts ...fsutil.ConfineOption,
) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(err, "create archive canceled")
	}

	if len(p.GetSources()) == 0 {
		return nil, errors.New("no sources given")
	}

	confiner := fsutil.NewConfiner(workDir, confineOpts...)

	// The archive file and the tree it is packed from are placed separately:
	// they need not belong to the same game server directory.
	archive, err := confiner.ResolveChange(p.GetArchivePath(), fsutil.TargetEntry)
	if err != nil {
		return nil, err
	}
	defer archive.Close()

	root, archiveRel := archive.Root, archive.Rel

	// The proto resolves an unset create format from the target file extension.
	format := p.GetFormat()
	if format == pb.ArchiveFormat_ARCHIVE_FORMAT_UNSPECIFIED {
		if format = formatFromExtension(archiveRel); format == pb.ArchiveFormat_ARCHIVE_FORMAT_UNSPECIFIED {
			return nil, errors.Errorf(
				"archive format is unspecified and %q has no known extension", p.GetArchivePath(),
			)
		}
	}

	class, err := classifyForCreate(format)
	if err != nil {
		return nil, err
	}

	base, err := confiner.Resolve(p.GetBasePath(), fsutil.TargetTree)
	if err != nil {
		return nil, err
	}
	defer base.Close()

	if parent := path.Dir(archiveRel); parent != "." && parent != "/" {
		if err := fsutil.MkdirAllFor(root, archive.Tenant, parent, 0o755); err != nil {
			return nil, err
		}
	}

	archiveName, replaced, err := archiveTarget(root, archiveRel, p)
	if err != nil {
		return nil, err
	}

	acc := newAccumulator(p.GetMaxTotalBytes(), p.GetMaxFiles(), progress)
	owner := ownerOptions(p.GetOwnerUser(), p.GetOwnerUid(), p.GetOwnerGid())

	var size int64

	err = writeArchive(root, archiveName, p, replaced, func(archiveFile *os.File) error {
		if err := createInto(ctx, confiner, base, archiveFile, p, format, class, acc, replaced); err != nil {
			return err
		}

		if err := settleArchive(root, archive.Tenant, archiveFile, p, owner, replaced); err != nil {
			return err
		}

		info, err := archiveFile.Stat()
		if err != nil {
			return errors.Wrap(err, "failed to stat archive file")
		}

		size = info.Size()

		return nil
	})
	if err != nil {
		return nil, err
	}

	return &Result{
		FilesProcessed: acc.files,
		BytesProcessed: acc.bytes,
		ArchiveSize:    size,
		Format:         format,
	}, nil
}

// settleArchive gives archiveFile, written for tenant, the mode and the owner
// the request names.
// They are set through the descriptor: the name of the archive is the
// tenant's to swap for a hard link to a file of the node. An archive written
// over keeps the permission bits of replaced, never the setuid and setgid
// ones, and its owner, see fsutil.KeepOwner, where the request names none, as
// writing into replaced did.
func settleArchive(
	root *os.Root,
	tenant fsutil.Tenant,
	archiveFile *os.File,
	p *pb.CreateArchiveParams,
	owner osowner.Options,
	replaced os.FileInfo,
) error {
	mode, chmod := os.FileMode(p.GetMode()).Perm(), p.GetMode() != 0
	if !chmod && replaced != nil {
		mode, chmod = replaced.Mode().Perm(), true
	}

	if chmod {
		if err := archiveFile.Chmod(mode); err != nil {
			return errors.Wrap(err, "failed to chmod archive file")
		}
	}

	if owner.IsZero() && replaced != nil {
		fsutil.KeepOwner(root, tenant, archiveFile, replaced)

		return nil
	}

	return errors.WithMessage(osowner.ApplyToFile(archiveFile, owner), "failed to apply archive owner")
}

// archiveFilePrefix starts the name of an archive written over another file
// until it is complete, see fsutil.PutFile.
const archiveFilePrefix = ".gameap-archive-"

// archiveTarget returns the name the archive is written under, and the file it
// replaces there, if any. A file is replaced only with overwrite, and is
// reached through the symlinks to it, the way root follows them: opening it
// for writing did so.
func archiveTarget(root *os.Root, archiveRel string, p *pb.CreateArchiveParams) (string, os.FileInfo, error) {
	if !p.GetOverwrite() {
		return archiveRel, nil, nil
	}

	name, err := fsutil.ResolveInRoot(root, archiveRel)
	if err != nil {
		return "", nil, errors.WithMessagef(err, "failed to place archive %q", p.GetArchivePath())
	}

	replaced, err := root.Lstat(name)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return name, nil, nil
	case err != nil:
		return "", nil, errors.Wrapf(err, "failed to look at archive %q", p.GetArchivePath())
	case !replaced.Mode().IsRegular():
		return "", nil, fsutil.NotRegular(p.GetArchivePath(), replaced.Mode())
	}

	return name, replaced, nil
}

// writeArchive creates the archive file under name and hands it to write. A
// file it replaces is not written into: it may be a hard link to a file of
// the node. The archive is put in its place with fsutil.PutFile then. A new
// one is created where it is to stay, with no file standing there: a link the
// sources hold to the archive leads to the archive while it is written, and
// is left out with it.
//
// A failed write leaves no archive behind, and what was replaced as it was.
func writeArchive(
	root *os.Root, name string, p *pb.CreateArchiveParams, replaced os.FileInfo, write func(*os.File) error,
) error {
	if replaced != nil {
		return fsutil.PutFile(root, name, archiveFilePrefix, 0o644, write)
	}

	archiveFile, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) && !p.GetOverwrite() {
			return errors.Errorf("archive %q already exists and overwrite is disabled", p.GetArchivePath())
		}

		return errors.Wrap(err, "failed to create archive file")
	}

	err = write(archiveFile)

	if closeErr := archiveFile.Close(); err == nil && closeErr != nil {
		err = errors.Wrap(closeErr, "failed to close archive file")
	}

	if err != nil {
		_ = root.Remove(name)
	}

	return err
}

func createInto(
	ctx context.Context,
	confiner *fsutil.Confiner,
	base *fsutil.Confined,
	archiveFile *os.File,
	p *pb.CreateArchiveParams,
	format pb.ArchiveFormat,
	class formatClass,
	acc *accumulator,
	replaced os.FileInfo,
) error {
	archiveInfo, err := archiveFile.Stat()
	if err != nil {
		return errors.Wrap(err, "failed to stat archive file")
	}

	walker := &sourceWalker{
		ctx:      ctx,
		confiner: confiner,
		limits: &walkLimits{
			follow:     p.GetFollowSymlinks(),
			maxEntries: acc.maxFiles,
			archive:    archiveInfo,
			replaced:   replaced,
		},
	}
	defer walker.close()

	entries, err := walker.collect(base, p.GetBasePath(), p.GetSources())
	if err != nil {
		return err
	}

	if class == classSingle {
		return createSingle(archiveFile, entries, p, format, acc)
	}

	if len(entries) == 0 {
		return errors.New("nothing to archive: sources contain no files")
	}

	if class == classZip {
		return createZip(ctx, archiveFile, entries, p, acc)
	}

	return createTar(ctx, archiveFile, entries, p, tarCompression(format), acc)
}

// walkLimits bounds one source expansion.
type walkLimits struct {
	follow bool
	// maxEntries stops the expansion itself, not just the write phase. The
	// whole entry list is materialized before a single byte is archived, and
	// with follow_symlinks a handful of links fans out into an enormous number
	// of distinct paths, so the limit has to apply here too.
	maxEntries uint64
	// archive identifies the file being written, so it is never archived into
	// itself. Comparing identity rather than the path name also covers reaching
	// it through a symlink, where the path differs.
	archive os.FileInfo
	// replaced identifies the file the archive takes the place of once it is
	// written, if any. Writing into it used to make it the archive.
	replaced os.FileInfo
}

// isArchive reports whether info is of the archive being written, or of the
// file it is to take the place of.
func (l *walkLimits) isArchive(info os.FileInfo) bool {
	return os.SameFile(info, l.archive) || (l.replaced != nil && os.SameFile(info, l.replaced))
}

// sourceWalker expands the request sources (relative to base_path) into a flat
// entry list. Directories are walked recursively; symlinks are stored as
// symlinks unless follow is set, in which case the symlink target contents are
// archived.
//
// Every source is placed by the confiner on its own, and the walk keeps to the
// same boundary as it goes: a game server directory it enters from above is
// read through a root opened at it, and a link it follows from above is read
// where the link ends, in the game server directory that place lies in. Above
// is the work directory as much as a game server directory that holds another
// one. A tree packed for the node, or for a game server with others inside it,
// is thus confined the way a tree packed for a single game server is: os.Root
// refuses a link leading out of the game server directory it stands in,
// whichever directory the request started from.
type sourceWalker struct {
	ctx      context.Context
	confiner *fsutil.Confiner
	limits   *walkLimits
	entries  []sourceEntry
	scopes   []*sourceScope
	// depth is how many directories of the source the walk is in.
	depth int
	// listings are the entries of those directories. The walk goes through
	// them before an entry counts against maxEntries or maxNameBytes, see
	// fsutil.Listings.
	listings fsutil.Listings
	// nameBytes is how long the paths of the entries are in all, see
	// maxNameBytes.
	nameBytes int
}

// maxNameBytes is how long the paths and link targets of the entries of an
// archive may be in all. Every entry is listed before a byte of the archive
// is written, by its path, and a tenant makes the paths as long as it likes:
// 100000 entries in a directory 1000 levels down with names of 255 bytes
// would take 50 GB. 100000 entries with paths of 300 bytes fit.
const maxNameBytes = 64 << 20

// sourceScope is a root the sources are read through.
type sourceScope struct {
	root *os.Root
	dir  os.FileInfo
	// path is where root stands, relative to the work directory.
	path string
	// placed is the placement the scope was made of.
	placed *fsutil.Confined
	// confined is set for a root standing in a game server directory that
	// holds no other one. Nothing read through it leads out of that directory,
	// so the walk can skip placement of non-boundaries below it. That holds for the
	// game servers known when the root was placed, and the walk outlasts it:
	// the flag is read through sourceWalker.confined.
	confined bool
	// owned roots are opened by the walker and closed with it.
	owned bool
}

// tenant is the one what is read through scope is read for, see
// fsutil.Confined.Tenant.
func (s *sourceScope) tenant() fsutil.Tenant {
	return s.placed.Tenant
}

// close releases the roots the entries are read through, so it has to wait
// until the archive is written.
func (w *sourceWalker) close() {
	for _, scope := range w.scopes {
		if scope.owned {
			_ = scope.root.Close()
		}
	}
}

// collect expands every source into one flat, bounded entry list.
func (w *sourceWalker) collect(base *fsutil.Confined, basePath string, sources []string) ([]sourceEntry, error) {
	baseRel, err := fsutil.RootRel(basePath)
	if err != nil {
		return nil, err
	}

	if _, err := w.adopt(base, false); err != nil {
		return nil, err
	}

	for _, src := range sources {
		srcRel, err := fsutil.RootRel(src)
		if err != nil {
			return nil, errors.Wrapf(err, "invalid source %q", src)
		}

		// The base path is a directory to pack from. Anything else is an entry
		// of it: a link is packed as a link unless the request has links
		// followed, and a directory is entered by the walk like any other.
		target := fsutil.TargetEntry
		if srcRel == "." {
			target = fsutil.TargetTree
		}

		placed, err := w.confiner.Resolve(path.Join(baseRel, srcRel), target)
		if err != nil {
			return nil, err
		}

		scope, err := w.adopt(placed, true)
		if err != nil {
			return nil, err
		}

		if err := w.walk(scope, placed.Rel, srcRel, 0); err != nil {
			return nil, err
		}
	}

	return w.entries, nil
}

// adopt returns the scope to read the directory of placed through: the one
// already open there, or one made of placed, whose root is then kept. The
// sources of one request mostly share a directory, and a link can lead to a
// game server directory any number of times; neither may cost a descriptor
// each.
func (w *sourceWalker) adopt(placed *fsutil.Confined, owned bool) (*sourceScope, error) {
	dir, err := placed.Root.Stat(".")
	if err != nil {
		if owned {
			_ = placed.Root.Close()
		}

		return nil, errors.Wrapf(err, "failed to stat source directory %q", placed.Scope)
	}

	if known := w.scopeOf(dir); known != nil {
		if owned {
			_ = placed.Root.Close()
		}

		// One directory can be placed under several names, and a later
		// placement knows of game servers an earlier one did not: the scope is
		// confined only while every placement finds it so.
		known.confined = known.confined && placed.Innermost

		return known, nil
	}

	scope := &sourceScope{
		root:     placed.Root,
		dir:      dir,
		path:     placed.Scope,
		placed:   placed,
		confined: placed.Innermost,
		owned:    owned,
	}

	w.scopes = append(w.scopes, scope)

	return scope, nil
}

// confined reports whether scope still stands in a game server directory that
// holds no other one. The daemon learns of game servers while the walk lasts,
// so the question is put anew before every directory entered and every link
// followed. A scope found to hold a game server directory stays unconfined:
// from then on its directories are asked about one by one.
func (w *sourceWalker) confined(scope *sourceScope) bool {
	if scope.confined && !w.confiner.StillInnermost(scope.placed) {
		scope.confined = false
	}

	return scope.confined
}

func (w *sourceWalker) scopeOf(dir os.FileInfo) *sourceScope {
	for _, scope := range w.scopes {
		if os.SameFile(scope.dir, dir) {
			return scope
		}
	}

	return nil
}

func (w *sourceWalker) add(e sourceEntry) error {
	if uint64(len(w.entries)) >= w.limits.maxEntries {
		return errors.Errorf("max files limit exceeded (%d)", w.limits.maxEntries)
	}

	w.nameBytes += len(e.rel) + len(e.name) + len(e.link)
	if w.nameBytes > maxNameBytes {
		return errors.Errorf(
			"the paths of the files to archive are longer than %d MiB in all, at %q",
			maxNameBytes>>20, fsutil.ShortPath(e.name),
		)
	}

	w.entries = append(w.entries, e)

	return nil
}

// copySource streams the source file of e into an archive entry writer,
// capping the read one byte past the remaining byte budget so an oversized
// payload is reported by the accumulator instead of silently truncated.
func copySource(e sourceEntry, w io.Writer, bytesLeft int64) (int64, error) {
	// The walk looked at the entry by its name, which the tenant can have put
	// a FIFO or a hard link to a file of the node under since.
	src, _, err := fsutil.OpenOwnFile(e.root, e.tenant, e.rel)
	if err != nil {
		return 0, errors.WithMessagef(err, "failed to open source %q", e.rel)
	}
	defer src.Close()

	n, err := io.Copy(w, io.LimitReader(src, bytesLeft+1))
	if err != nil {
		return 0, errors.Wrapf(err, "failed to write %q", e.rel)
	}

	return n, nil
}

func (w *sourceWalker) walk(scope *sourceScope, rel, name string, symlinkDepth int) error {
	if err := w.ctx.Err(); err != nil {
		return errors.Wrap(err, "create archive canceled")
	}

	root := scope.root

	info, err := root.Lstat(rel)
	if err != nil {
		return errors.Wrapf(err, "failed to stat source %q", rel)
	}

	if w.limits.isArchive(info) {
		return nil
	}

	if info.Mode()&os.ModeSymlink != 0 && w.limits.follow {
		symlinkDepth++
		if symlinkDepth > maxFollowDepth {
			return errors.Errorf("symlink nesting too deep at %q", rel)
		}

		info, err = root.Stat(rel)
		if err != nil {
			return errors.Wrapf(err, "failed to resolve symlink %q", rel)
		}

		// Following the link is what makes it point at a file: a link aimed at
		// the archive only becomes the archive here, after the resolution.
		if w.limits.isArchive(info) {
			return nil
		}

		into, intoRel, err := w.cross(scope, rel, w.confiner.IsServerDir(info))
		if err != nil {
			return err
		}

		if into != nil {
			return w.walk(into, intoRel, name, symlinkDepth)
		}
	}

	switch {
	case info.IsDir():
		return w.walkDir(scope, rel, name, info, symlinkDepth)
	case info.Mode()&os.ModeSymlink != 0:
		link, err := root.Readlink(rel)
		if err != nil {
			return errors.Wrapf(err, "failed to read symlink %q", rel)
		}

		return w.add(sourceEntry{root: root, rel: rel, name: name, info: info, link: link, tenant: scope.tenant()})
	case info.Mode().IsRegular():
		return w.add(sourceEntry{root: root, rel: rel, name: name, info: info, tenant: scope.tenant()})
	default:
		// Sockets, fifos and device nodes cannot be archived; game-server work
		// directories legitimately contain unix sockets. Matches fsutil.Copy.
		return nil
	}
}

// cross returns where to go on reading rel of scope, when that lies behind a
// boundary: the scope of the game server directory rel is, or the followed
// link rel ends in, and the path there. What crosses no boundary is read
// through the root it stands in, and nothing is returned. A boundary already
// observed by identity takes precedence over the confined shortcut.
//
// The root of scope would follow a link wherever it leads below it, into the
// middle of a game server directory as well, and the links the tenant keeps
// there would then be followed through that root too, out of the game server
// directory again.
func (w *sourceWalker) cross(scope *sourceScope, rel string, serverBoundary bool) (*sourceScope, string, error) {
	if !serverBoundary && w.confined(scope) {
		return nil, "", nil
	}

	placed, err := w.confiner.Resolve(path.Join(scope.path, rel), fsutil.TargetTree)
	if err != nil {
		return nil, "", err
	}

	into, err := w.adopt(placed, true)
	if err != nil {
		return nil, "", err
	}

	if into == scope {
		return nil, "", nil
	}

	return into, placed.Rel, nil
}

func (w *sourceWalker) walkDir(scope *sourceScope, rel, name string, info os.FileInfo, symlinkDepth int) error {
	if fsutil.TooDeep(w.depth, rel, name) {
		return fsutil.TooDeepError(name, w.depth)
	}

	w.depth++
	defer func() { w.depth-- }()

	scope, rel, err := w.enter(scope, rel, info)
	if err != nil {
		return err
	}

	root := scope.root

	// The "." source contributes its children only; storing "." itself would
	// produce a useless root entry.
	if name != "." {
		if err := w.add(sourceEntry{root: root, rel: rel, name: name, info: info, tenant: scope.tenant()}); err != nil {
			return err
		}
	}

	// The tenant can have put a FIFO or another directory under the name since
	// it was looked at: the directory read has to be the one info describes.
	dirEntries, err := w.listings.Read(root, rel, info)
	defer w.listings.Release(dirEntries)

	if errors.Is(err, fsutil.ErrTooWide) {
		return errors.WithMessagef(fsutil.ErrTooWide, "directory %q", fsutil.ShortPath(name))
	}

	if err != nil {
		return errors.Wrapf(err, "failed to read directory %q", rel)
	}

	for _, child := range dirEntries {
		childName := child.Name()
		if name != "." {
			childName = path.Join(name, child.Name())
		}

		if err := w.walk(scope, path.Join(rel, child.Name()), childName, symlinkDepth); err != nil {
			return err
		}
	}

	return nil
}

// enter returns where to read the directory rel of scope from. A game server
// directory is read through a root of its own from there on; any other
// directory stays where it is.
func (w *sourceWalker) enter(scope *sourceScope, rel string, info os.FileInfo) (*sourceScope, string, error) {
	if rel == "." || !w.confiner.IsServerDir(info) {
		return scope, rel, nil
	}

	into, intoRel, err := w.cross(scope, rel, true)
	if err != nil {
		return nil, "", errors.WithMessagef(err, "failed to enter game server directory %q", path.Join(scope.path, rel))
	}

	if into == nil {
		return scope, rel, nil
	}

	return into, intoRel, nil
}
