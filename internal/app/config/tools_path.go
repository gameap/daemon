package config

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

const (
	toolsDirName = "tools"

	toolsDirPerm os.FileMode = 0o755

	// maxListedEntries is how many entries of a tools directory that is no
	// longer used the warning about it names.
	maxListedEntries = 30

	// maxReadEntries is how many entries of such a directory are read for the
	// warning, at most. Whoever can write to it decides how many it holds, and
	// the warning is made at every start of the daemon.
	maxReadEntries = 1024

	// readEntriesBatch is how many entries are read from a directory at once.
	readEntriesBatch = 128
)

// ToolsDir returns the tools directory: tools_path, or the tools directory in
// work_path when it is not set. RelocateUnsafeToolsPath may have moved it from
// where the configuration put it, and puts the one of a daemon that runs as
// root and has no tools_path in state_path.
func (cfg *Config) ToolsDir() string {
	if cfg.ToolsPath == "" {
		return filepath.Join(cfg.WorkPath, toolsDirName)
	}

	return cfg.ToolsPath
}

// ConfiguredToolsPath returns tools_path as configured, also once
// RelocateUnsafeToolsPath has moved the tools directory elsewhere, and "" when
// the configuration does not set it.
func (cfg *Config) ConfiguredToolsPath() string {
	switch {
	case cfg.toolsPathDefault:
		return ""
	case cfg.configuredToolsPath != "":
		return cfg.configuredToolsPath
	default:
		return cfg.ToolsPath
	}
}

// EnsureToolsDir makes sure the tools directory exists and returns it. A
// directory it creates gets the permissions 0755. On a daemon that runs as
// root it fails unless the directory is root's alone: the tools put there run
// as root.
func (cfg *Config) EnsureToolsDir() (string, error) {
	dir := cfg.ToolsDir()

	if err := mkdirAllRootOnly(dir, toolsDirPerm); err != nil {
		return "", errors.WithMessagef(err, "tools directory %s cannot be used", dir)
	}

	return dir, nil
}

// RelocateUnsafeToolsPath moves the tools directory of a daemon that runs as
// root into state_path when someone other than root can change tools_path.
//
// The tools directory is on PATH, and its tools run as root, called by name
// from the node commands of plugins among others. gameapctl puts it inside
// work_path, or makes work_path itself the tools directory, and work_path
// belongs to the user the game servers run as: the tools, and every program
// that is run by a name they shadow, would be theirs to replace. A tools_path
// inside work_path is moved even when root owns it, because the file manager
// of the panel reaches everything there, and the owner of work_path can
// rename it and put their own in its place.
//
// The tools are not copied over: they have been where someone else could
// change them, so what they are now is not known. The warning lists what the
// old directory holds, and the plugin setup has to be run again.
//
// A daemon that runs as root and has no tools_path keeps its tools in
// state_path from the start: the default, the tools directory in work_path,
// is no place for them either. It says nothing about it unless the tools
// directory in work_path holds something, where daemons with no tools_path
// kept their tools before: those are no longer on PATH, and the warning lists
// them.
//
// When the tools directory cannot be made in state_path, tools_path stays out
// of use all the same, and the error says why: the tools directory is the one
// in state_path, from which PATH, get-tool and the programs run as root take
// nothing that others can change.
//
// Nothing changes on Windows and on a daemon that does not run as root. When
// tools_path is moved, ConfiguredToolsPath still returns it, and when it is not
// set, ConfiguredToolsPath returns "" either way.
func RelocateUnsafeToolsPath(cfg *Config) error {
	if !isRootDaemon() {
		return nil
	}

	if cfg.ConfiguredToolsPath() == "" {
		return useStateToolsDir(cfg)
	}

	reason := unsafeToolsPathReason(cfg)
	if reason == "" {
		return nil
	}

	configured := cfg.ConfiguredToolsPath()

	// Falling back on tools_path would leave the tools to whoever can change
	// it. A sticky directory, for one, lets them put a hard link to a program
	// of root there under the name of a tool, on macOS and wherever
	// fs.protected_hardlinks is off, and the check for programs run as root
	// takes the link for root's program.
	cfg.configuredToolsPath = configured
	cfg.ToolsPath = filepath.Join(cfg.StateDir(), toolsDirName)

	if _, err := cfg.EnsureStateSubdir(toolsDirName, toolsDirPerm); err != nil {
		return errors.WithMessagef(
			err, "tools_path %s cannot be used, %s, and the tools directory %s that replaces it cannot be set up",
			configured, reason, cfg.ToolsPath,
		)
	}

	found, _ := listEntries(configured)

	log.Warnf(
		"tools_path %s is not used, %s. Tools are kept in %s instead. "+
			"The tools in %s are no longer on PATH; re-run the plugin setup on this node. Found there: %s. "+
			"To stop this warning, %s, or remove tools_path from the configuration",
		configured, reason, cfg.ToolsPath, configured, found, safeToolsPathAdvice,
	)

	return nil
}

// safeToolsPathAdvice tells how to give a daemon that runs as root a
// tools_path it uses.
const safeToolsPathAdvice = "set tools_path to a directory outside work_path that only root can change"

// useStateToolsDir makes the tools directory in state_path the one of a daemon
// that runs as root and has no tools_path.
func useStateToolsDir(cfg *Config) error {
	dir := filepath.Join(cfg.StateDir(), toolsDirName)
	inUse := cfg.ToolsPath == dir

	cfg.toolsPathDefault = true
	cfg.ToolsPath = dir

	if _, err := cfg.EnsureStateSubdir(toolsDirName, toolsDirPerm); err != nil {
		return errors.WithMessagef(err, "tools_path is not set, and the tools directory %s cannot be set up", dir)
	}

	// Once is enough when this is done again.
	if !inUse {
		warnAboutOldToolsDir(cfg)
	}

	return nil
}

// warnAboutOldToolsDir warns that the tools in the tools directory in
// work_path, where a daemon with no tools_path kept them before, are no
// longer on PATH. A directory that is missing or empty has nothing to say.
func warnAboutOldToolsDir(cfg *Config) {
	if cfg.WorkPath == "" {
		return
	}

	old := filepath.Join(cfg.WorkPath, toolsDirName)
	if filepath.Clean(old) == filepath.Clean(cfg.ToolsPath) {
		return
	}

	found, held := listEntries(old)
	if !held {
		return
	}

	log.Warnf(
		"tools_path is not set, and tools are kept in %s. The tools in %s, where they were kept before, "+
			"are no longer on PATH: it is inside work_path %s; re-run the plugin setup on this node. "+
			"Found there: %s. To stop this warning, remove %s once its tools are installed again, or %s",
		cfg.ToolsPath, old, cfg.WorkPath, found, old, safeToolsPathAdvice,
	)
}

// unsafeToolsPathReason tells why tools_path cannot be the tools directory of
// a daemon that runs as root, or returns "" when it can be. A missing
// directory is created first.
func unsafeToolsPathReason(cfg *Config) string {
	toolsPath := filepath.Clean(cfg.ToolsPath)

	if !filepath.IsAbs(toolsPath) {
		return "it is not an absolute path"
	}

	if cfg.WorkPath != "" {
		workPath := filepath.Clean(cfg.WorkPath)

		if isWithin(toolsPath, workPath) || isWithin(evalSymlinks(toolsPath), evalSymlinks(workPath)) {
			return "it is inside work_path " + cfg.WorkPath
		}
	}

	if err := mkdirAllRootOnly(toolsPath, toolsDirPerm); err != nil {
		return err.Error()
	}

	return ""
}

// isWithin reports whether path is dir or lies below it.
func isWithin(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)

	return err == nil && filepath.IsLocal(rel)
}

// evalSymlinks returns path with its symbolic links resolved, or path as it is
// when they cannot be, as when it does not exist.
func evalSymlinks(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path
	}

	return resolved
}

// listEntries names the entries of dir for a log line, and tells whether dir
// may hold something: it has entries, or it cannot be listed. The names are
// quoted: anyone who could write to dir may have chosen them.
//
// Only a directory is opened, and without waiting: whoever can change dir can
// put a FIFO in its place, and an open of a FIFO for reading waits for a
// writer, which would hold the start of the daemon forever.
//
// No more than maxReadEntries+1 entries are read, and the names are the first
// ones by name among those. Whoever can write to dir can fill it with millions
// of names, and reading them all would take as much memory and time as they
// choose, at every start.
func listEntries(dir string) (string, bool) {
	f, err := openDirToList(dir)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "nothing, it does not exist", false
	case errors.Is(err, syscall.ENOTDIR):
		return "nothing, it is not a directory", false
	case err != nil:
		return "nothing that can be listed (" + err.Error() + ")", true
	}

	defer func() { _ = f.Close() }()

	entries, complete, err := readEntries(f, maxReadEntries)
	if err != nil {
		return "nothing that can be listed (" + err.Error() + ")", true
	}

	if len(entries) == 0 {
		return "nothing", false
	}

	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })

	names := make([]string, 0, min(len(entries), maxListedEntries+1))

	for i, entry := range entries {
		if i == maxListedEntries {
			more := "and " + strconv.Itoa(len(entries)-i) + " more"
			if !complete {
				more = "and at least " + strconv.Itoa(len(entries)-i) + " more"
			}

			names = append(names, more)

			break
		}

		name := entry.Name()
		if entry.IsDir() {
			name += string(filepath.Separator)
		}

		names = append(names, strconv.Quote(name))
	}

	return strings.Join(names, ", "), true
}

// readEntries reads the entries of the directory f, a batch at a time, and
// tells whether it has read them all. It stops once it has more than limit of
// them, and then returns limit+1 entries.
func readEntries(f *os.File, limit int) ([]fs.DirEntry, bool, error) {
	var entries []fs.DirEntry

	for len(entries) <= limit {
		batch, err := f.ReadDir(min(readEntriesBatch, limit+1-len(entries)))
		entries = append(entries, batch...)

		switch {
		case errors.Is(err, io.EOF):
			return entries, true, nil
		case err != nil:
			return nil, false, errors.Wrap(err, "failed to read the directory")
		}
	}

	return entries, false, nil
}

// UpdateEnvPath appends the tools directory and the directories right inside
// it to PATH, the ones PATH does not have yet.
//
// They go after the directories already there: the first directory that holds
// a program decides what its name stands for, for every program the daemon
// runs by name, systemctl and su among them, and the tools directory is one
// that plugins fill. On a daemon that runs as root a directory that someone
// else can change, or add an entry to as a sticky one lets them, is left out
// with a warning (see fsutil.RootOnlyCreatable): root takes a program from
// there under every name it finds nowhere before it, and what they put there
// would run as root.
func UpdateEnvPath(cfg *Config) error {
	if cfg.ToolsPath == "" {
		return nil
	}

	info, err := os.Stat(cfg.ToolsPath)
	if err != nil || !info.IsDir() {
		return nil
	}

	dirs := []string{cfg.ToolsPath}

	entries, err := os.ReadDir(cfg.ToolsPath)
	if err != nil {
		log.WithError(err).Warnf("Failed to list %s, the directories in it are not added to PATH", cfg.ToolsPath)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(cfg.ToolsPath, entry.Name()))
		}
	}

	path := filepath.SplitList(os.Getenv("PATH"))

	listed := make(map[string]struct{}, len(path)+len(dirs))
	for _, dir := range path {
		listed[dir] = struct{}{}
	}

	added := false

	for _, dir := range dirs {
		if _, ok := listed[dir]; ok {
			continue
		}

		if isRootDaemon() {
			if err := rootOnlyCreatable(dir); err != nil {
				log.WithError(err).Warnf("%s is not added to PATH: what is put there would run as root", dir)

				continue
			}
		}

		listed[dir] = struct{}{}
		path = append(path, dir)
		added = true
	}

	if !added {
		return nil
	}

	if err := os.Setenv("PATH", strings.Join(path, string(os.PathListSeparator))); err != nil {
		return errors.Wrap(err, "failed to set PATH")
	}

	return nil
}
