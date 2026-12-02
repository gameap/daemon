//go:build linux || darwin

package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const nobodyUID = 65534

// givenUmask sets the umask of the process until the test ends. Nothing in
// the package runs in parallel.
func givenUmask(t *testing.T, mask int) {
	t.Helper()

	saved := syscall.Umask(mask)

	t.Cleanup(func() { syscall.Umask(saved) })
}

func assertMode(t *testing.T, want os.FileMode, path string) {
	t.Helper()

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, want, info.Mode().Perm(), path)
}

func TestEnsureStateSubdir_Permissions(t *testing.T) {
	givenNonRootDaemon(t)
	givenUmask(t, 0o077)

	t.Run("created", func(t *testing.T) {
		cfg := &Config{StatePath: filepath.Join(t.TempDir(), "state")}

		systemd, err := cfg.EnsureStateSubdir("systemd", 0o700)
		require.NoError(t, err)
		tools, err := cfg.EnsureStateSubdir("tools", 0o755)
		require.NoError(t, err)

		assertMode(t, 0o755, cfg.StatePath)
		assertMode(t, 0o700, systemd)
		assertMode(t, 0o755, tools)
	})

	t.Run("existing directory with other permissions", func(t *testing.T) {
		cfg := &Config{StatePath: t.TempDir()}
		systemd := givenDir(t, cfg.StatePath, "systemd")
		require.NoError(t, os.Chmod(systemd, 0o777))

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		require.NoError(t, err)
		assertMode(t, 0o700, systemd)
	})
}

// givenReadOnlyDir returns a directory the user running the tests cannot
// create anything in, unless that is root.
func givenReadOnlyDir(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o555))

	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	return dir
}

// The default state_path lies in a directory of root. A daemon that does not
// run as root uses state_path only for systemd in the system scope, and has to
// be given one it can write to: the error says so.
func TestEnsureStateSubdir_NonRootDaemonCannotWriteToStatePath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a directory whatever its permissions")
	}

	givenNonRootDaemon(t)

	const hint = " cannot be used: a daemon that does not run as root needs state_path set to a directory it can write to"

	t.Run("state_path that cannot be created", func(t *testing.T) {
		cfg := &Config{StatePath: filepath.Join(givenReadOnlyDir(t), "gameap-daemon")}

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		require.ErrorIs(t, err, fs.ErrPermission)
		assert.Contains(t, err.Error(), "state_path "+cfg.StatePath+hint)
		assert.NoDirExists(t, cfg.StatePath)
	})

	t.Run("state_path the directory cannot be created in", func(t *testing.T) {
		cfg := &Config{StatePath: givenReadOnlyDir(t)}

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		require.ErrorIs(t, err, fs.ErrPermission)
		assert.Contains(t, err.Error(), "state_path "+cfg.StatePath+hint)
		assert.NoDirExists(t, filepath.Join(cfg.StatePath, "systemd"))
	})
}

// A symbolic link would let whoever chose its target decide where the daemon
// keeps its files.
func TestEnsureStateSubdir_SymbolicLink(t *testing.T) {
	givenNonRootDaemon(t)
	cfg := &Config{StatePath: t.TempDir()}
	target := givenDir(t, t.TempDir(), "elsewhere")
	require.NoError(t, os.Symlink(target, filepath.Join(cfg.StatePath, "systemd")))

	_, err := cfg.EnsureStateSubdir("systemd", 0o700)

	require.ErrorIs(t, err, ErrNotADirectory)
	assertMode(t, 0o755, target)
}

func TestEnsureToolsDir_Permissions(t *testing.T) {
	givenNonRootDaemon(t)
	givenUmask(t, 0o077)
	cfg := &Config{ToolsPath: filepath.Join(t.TempDir(), "tools")}

	dir, err := cfg.EnsureToolsDir()

	require.NoError(t, err)
	assertMode(t, 0o755, dir)
}

func TestRelocateUnsafeToolsPath_ThroughASymbolicLink(t *testing.T) {
	base := t.TempDir()
	workPath := givenDir(t, base, "srv", "gameap")
	tools := givenDir(t, workPath, "tools")
	link := filepath.Join(base, "opt-tools")
	require.NoError(t, os.Symlink(tools, link))
	givenRootDaemon(t)
	givenLog(t)
	cfg := &Config{WorkPath: workPath, ToolsPath: link, StatePath: filepath.Join(base, "state")}

	require.NoError(t, RelocateUnsafeToolsPath(cfg))

	assert.Equal(t, filepath.Join(base, "state", "tools"), cfg.ToolsPath)
	assert.Equal(t, link, cfg.ConfiguredToolsPath())
}

func TestRelocateUnsafeToolsPath_CreatesAMissingToolsDirectory(t *testing.T) {
	base := t.TempDir()
	givenRootDaemon(t)
	givenUmask(t, 0o077)
	cfg := &Config{
		WorkPath:  givenDir(t, base, "srv", "gameap"),
		ToolsPath: filepath.Join(base, "opt", "tools"),
		StatePath: filepath.Join(base, "state"),
	}

	require.NoError(t, RelocateUnsafeToolsPath(cfg))

	assert.Equal(t, filepath.Join(base, "opt", "tools"), cfg.ToolsPath)
	assertMode(t, 0o755, cfg.ToolsPath)
}

// Whoever can change work_path can put a FIFO in place of the tools directory
// in it, and an open of a FIFO for reading waits for a writer: listing what
// the directory held, for the warning, stopped the start of the daemon for as
// long as nobody wrote to the FIFO.
func TestRelocateUnsafeToolsPath_FIFOInPlaceOfAToolsDirectory(t *testing.T) {
	tests := []struct {
		name        string
		configured  bool
		wantWarning string
	}{
		{name: "tools_path not set"},
		{name: "tools_path set to it", configured: true, wantWarning: "Found there: nothing, it is not a directory."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			workPath := givenDir(t, base, "srv", "gameap")
			fifo := filepath.Join(workPath, "tools")
			require.NoError(t, syscall.Mkfifo(fifo, 0o600))
			givenRootDaemon(t, workPath)
			hook := givenLog(t)

			cfg := givenConfigWithoutToolsPath(t, workPath, filepath.Join(base, "state"))
			if tt.configured {
				cfg = &Config{WorkPath: workPath, ToolsPath: fifo, StatePath: filepath.Join(base, "state")}
			}

			done := make(chan error, 1)

			go func() { done <- RelocateUnsafeToolsPath(cfg) }()

			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("the FIFO was waited for")
			}

			assert.Equal(t, filepath.Join(base, "state", "tools"), cfg.ToolsPath)

			if tt.wantWarning == "" {
				assert.Empty(t, warnings(hook))
			} else {
				require.Len(t, warnings(hook), 1)
				assert.Contains(t, warnings(hook)[0], tt.wantWarning)
			}
		})
	}
}

// givenRootOwnedBase returns a directory of root that only root can change,
// whatever the temporary directory is.
func givenRootOwnedBase(t *testing.T) string {
	t.Helper()

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(base, 0o755))
	require.NoError(t, fsutil.RootOnlyWritable(base), "the temporary directory has to be root's alone")

	return base
}

// The layout gameapctl leaves: the work directory and the tools directory in
// it belong to the user the game servers run as.
func TestRelocateUnsafeToolsPathAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a directory to another user")
	}

	base := givenRootOwnedBase(t)
	workPath := givenDir(t, base, "srv", "gameap")
	tools := givenDir(t, workPath, "tools")
	givenFile(t, tools, "fastdl.sh")
	require.NoError(t, os.Chown(workPath, nobodyUID, nobodyUID))
	require.NoError(t, os.Chown(tools, nobodyUID, nobodyUID))
	hook := givenLog(t)
	cfg := &Config{WorkPath: workPath, ToolsPath: workPath, StatePath: filepath.Join(base, "var", "lib", "gameap-daemon")}
	t.Setenv("PATH", "/usr/bin")

	require.NoError(t, RelocateUnsafeToolsPath(cfg))
	require.NoError(t, UpdateEnvPath(cfg))

	assert.Equal(t, filepath.Join(cfg.StatePath, "tools"), cfg.ToolsPath)
	assert.Equal(t, workPath, cfg.ConfiguredToolsPath())
	assert.NoError(t, fsutil.RootOnlyWritable(cfg.ToolsPath))
	assertMode(t, 0o755, cfg.StatePath)
	assertMode(t, 0o755, cfg.ToolsPath)
	assert.Equal(t, "/usr/bin"+string(os.PathListSeparator)+cfg.ToolsPath, os.Getenv("PATH"))
	require.Len(t, warnings(hook), 1)
	assert.Contains(t, warnings(hook)[0], `Found there: "tools/"`)

	dir, err := cfg.EnsureToolsDir()
	require.NoError(t, err)
	assert.Equal(t, cfg.ToolsPath, dir)

	cfg.ToolsPath = tools
	_, err = cfg.EnsureToolsDir()
	var nonRoot *fsutil.NonRootWritableError
	require.ErrorAs(t, err, &nonRoot)
	assert.Equal(t, workPath, nonRoot.Path)
}

// The layout gameapctl leaves, with tools_path not set: the tools are kept in
// state_path, and only tools left in work_path are warned about.
func TestRelocateUnsafeToolsPathAsRoot_NotSet(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a directory to another user")
	}

	for _, toolsLeft := range []bool{false, true} {
		base := givenRootOwnedBase(t)
		workPath := givenDir(t, base, "srv", "gameap")
		require.NoError(t, os.Chown(workPath, nobodyUID, nobodyUID))

		if toolsLeft {
			old := givenDir(t, workPath, "tools")
			givenFile(t, old, "fastdl.sh")
			require.NoError(t, os.Chown(old, nobodyUID, nobodyUID))
		}

		hook := givenLog(t)
		cfg := givenConfigWithoutToolsPath(t, workPath, filepath.Join(base, "var", "lib", "gameap-daemon"))
		t.Setenv("PATH", "/usr/bin")

		require.NoError(t, RelocateUnsafeToolsPath(cfg))
		require.NoError(t, UpdateEnvPath(cfg))

		assert.Equal(t, filepath.Join(cfg.StatePath, "tools"), cfg.ToolsDir())
		assert.Empty(t, cfg.ConfiguredToolsPath())
		require.NoError(t, fsutil.RootOnlyWritable(cfg.ToolsDir()))
		assertMode(t, 0o755, cfg.ToolsDir())
		assert.Equal(t, "/usr/bin"+string(os.PathListSeparator)+cfg.ToolsDir(), os.Getenv("PATH"))

		if toolsLeft {
			require.Len(t, warnings(hook), 1)
			assert.Contains(t, warnings(hook)[0], `Found there: "fastdl.sh".`)
		} else {
			assert.Empty(t, warnings(hook))
		}
	}
}

// The sticky bit keeps others from renaming or removing what root puts in a
// directory such as /tmp, not from putting their own entries there first: a
// link under the name the daemon is about to create a directory by, which it
// would follow, and whose target it would then chmod. The daemon creates
// nothing in such a directory.
func TestStateAndToolsDirectoriesAsRoot_StickyDirectoryOthersCanWriteTo(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can be the daemon here")
	}

	base := givenRootOwnedBase(t)
	sticky := givenDir(t, base, "tmp")
	require.NoError(t, os.Chmod(sticky, 0o777|os.ModeSticky))
	require.NoError(t, fsutil.RootOnlyWritable(sticky), "a sticky directory is fine on the way to a program")

	assertRefused := func(t *testing.T, err error) {
		t.Helper()

		var nonRoot *fsutil.NonRootWritableError
		require.ErrorAs(t, err, &nonRoot)
		assert.Equal(t, sticky, nonRoot.Path)
		assert.Equal(t, "writable by others", nonRoot.Reason)
	}

	t.Run("missing state_path in it", func(t *testing.T) {
		cfg := &Config{StatePath: filepath.Join(sticky, "gameap-daemon")}

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		assertRefused(t, err)
		assert.Contains(t, err.Error(), "refusing to create "+cfg.StatePath)
		assert.NoDirExists(t, cfg.StatePath)
	})

	t.Run("state_path that is the directory", func(t *testing.T) {
		cfg := &Config{StatePath: sticky}

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		assertRefused(t, err)
		assert.NoDirExists(t, filepath.Join(sticky, "systemd"))
	})

	t.Run("missing state_path below a directory of root in it", func(t *testing.T) {
		cfg := &Config{StatePath: filepath.Join(givenDir(t, sticky, "root"), "gameap-daemon")}

		dir, err := cfg.EnsureStateSubdir("systemd", 0o700)

		require.NoError(t, err)
		assertMode(t, 0o700, dir)
	})

	t.Run("missing tools_path in it", func(t *testing.T) {
		cfg := &Config{ToolsPath: filepath.Join(sticky, "tools")}

		_, err := cfg.EnsureToolsDir()

		assertRefused(t, err)
		assert.NoDirExists(t, cfg.ToolsPath)
	})

	t.Run("missing tools_path in it is moved into state_path", func(t *testing.T) {
		givenLog(t)
		toolsPath := filepath.Join(sticky, "gameap-tools")
		cfg := &Config{
			WorkPath:  givenDir(t, base, "srv", "gameap"),
			ToolsPath: toolsPath,
			StatePath: filepath.Join(base, "state"),
		}

		require.NoError(t, RelocateUnsafeToolsPath(cfg))

		assert.Equal(t, filepath.Join(base, "state", "tools"), cfg.ToolsPath)
		assert.NoDirExists(t, toolsPath)
	})

	t.Run("tools_path that is the directory is moved into state_path", func(t *testing.T) {
		givenLog(t)
		cfg := &Config{
			WorkPath:  givenDir(t, base, "srv", "gameap"),
			ToolsPath: sticky,
			StatePath: filepath.Join(base, "state"),
		}

		require.NoError(t, RelocateUnsafeToolsPath(cfg))

		assert.Equal(t, filepath.Join(base, "state", "tools"), cfg.ToolsPath)
		assert.Equal(t, sticky, cfg.ConfiguredToolsPath())
	})

	t.Run("tools_path that is such a directory is not used when it cannot be moved", func(t *testing.T) {
		givenLog(t)
		toolsPath := givenDir(t, base, "shared-tools")
		require.NoError(t, os.Chmod(toolsPath, 0o777|os.ModeSticky))
		statePath := givenDir(t, base, "tenant-state")
		require.NoError(t, os.Chown(statePath, nobodyUID, nobodyUID))
		cfg := &Config{WorkPath: givenDir(t, base, "srv", "gameap"), ToolsPath: toolsPath, StatePath: statePath}
		t.Setenv("PATH", "/usr/bin")

		err := RelocateUnsafeToolsPath(cfg)
		require.NoError(t, UpdateEnvPath(cfg))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "tools_path "+toolsPath+" cannot be used, "+toolsPath+" is writable by others")
		assert.Equal(t, filepath.Join(statePath, "tools"), cfg.ToolsDir())
		assert.Equal(t, "/usr/bin", os.Getenv("PATH"))
	})

	// Root takes a program from a directory on PATH under every name it finds
	// nowhere before it, so others may not even add entries to one.
	t.Run("such directories are not on PATH", func(t *testing.T) {
		hook := givenLog(t)
		stickyTools := givenDir(t, base, "var", "tmp", "tools")
		require.NoError(t, os.Chmod(stickyTools, 0o777|os.ModeSticky))
		tools := givenDir(t, base, "opt", "tools")
		stickyInTools := givenDir(t, tools, "shared")
		require.NoError(t, os.Chmod(stickyInTools, 0o777|os.ModeSticky))
		t.Setenv("PATH", "/usr/bin")

		require.NoError(t, UpdateEnvPath(&Config{ToolsPath: stickyTools}))
		require.NoError(t, UpdateEnvPath(&Config{ToolsPath: tools}))

		assert.Equal(t, pathList("/usr/bin", tools), os.Getenv("PATH"))
		lines := warnings(hook)
		require.Len(t, lines, 2)
		assert.Contains(t, lines[0], stickyTools+" is not added to PATH")
		assert.Contains(t, lines[0], stickyTools+" is writable by others")
		assert.Contains(t, lines[1], stickyInTools+" is not added to PATH")
		assert.Contains(t, lines[1], stickyInTools+" is writable by others")
	})
}

func TestEnsureStateSubdirAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a directory to another user")
	}

	base := givenRootOwnedBase(t)

	t.Run("state directory of root", func(t *testing.T) {
		cfg := &Config{StatePath: filepath.Join(base, "root-state")}

		dir, err := cfg.EnsureStateSubdir("systemd", 0o700)

		require.NoError(t, err)
		assertMode(t, 0o700, dir)
		require.NoError(t, fsutil.RootOnlyWritable(dir))
	})

	t.Run("state directory of another user", func(t *testing.T) {
		statePath := givenDir(t, base, "tenant-state")
		require.NoError(t, os.Chown(statePath, nobodyUID, nobodyUID))
		cfg := &Config{StatePath: statePath}

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		var nonRoot *fsutil.NonRootWritableError
		require.ErrorAs(t, err, &nonRoot)
		assert.Equal(t, statePath, nonRoot.Path)
		assert.NoDirExists(t, filepath.Join(statePath, "systemd"))
	})

	t.Run("state directory writable by others", func(t *testing.T) {
		statePath := givenDir(t, base, "shared-state")
		require.NoError(t, os.Chmod(statePath, 0o777))
		cfg := &Config{StatePath: statePath}

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		var nonRoot *fsutil.NonRootWritableError
		require.ErrorAs(t, err, &nonRoot)
		assert.Equal(t, "writable by others", nonRoot.Reason)
	})

	t.Run("directory of another user in the state directory", func(t *testing.T) {
		statePath := givenDir(t, base, "state")
		systemd := givenDir(t, statePath, "systemd")
		require.NoError(t, os.Chown(systemd, nobodyUID, nobodyUID))
		cfg := &Config{StatePath: statePath}

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		var nonRoot *fsutil.NonRootWritableError
		require.ErrorAs(t, err, &nonRoot)
		assert.Equal(t, systemd, nonRoot.Path)
	})
}
