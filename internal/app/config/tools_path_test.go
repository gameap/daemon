package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const systemPATHEntry = "/usr/bin"

// Whatever comes first in PATH decides what a bare name the daemon runs
// stands for, systemctl and su included. The tools directory is filled by
// plugins and may not shadow the system.
func TestUpdateEnvPath_AppendsTheToolsDirectories(t *testing.T) {
	givenNonRootDaemon(t)
	tools := givenDir(t, t.TempDir(), "tools")
	givenDir(t, tools, "b")
	givenDir(t, tools, "a")
	givenFile(t, tools, "tool")
	t.Setenv("PATH", pathList(systemPATHEntry, "/bin"))

	require.NoError(t, UpdateEnvPath(&Config{ToolsPath: tools}))

	assert.Equal(
		t,
		pathList(systemPATHEntry, "/bin", tools, filepath.Join(tools, "a"), filepath.Join(tools, "b")),
		os.Getenv("PATH"),
	)
}

func TestUpdateEnvPath_AddsADirectoryOnce(t *testing.T) {
	givenNonRootDaemon(t)
	tools := givenDir(t, t.TempDir(), "tools")
	givenDir(t, tools, "a")
	t.Setenv("PATH", pathList(filepath.Join(tools, "a"), systemPATHEntry))
	cfg := &Config{ToolsPath: tools}

	require.NoError(t, UpdateEnvPath(cfg))
	require.NoError(t, UpdateEnvPath(cfg))

	assert.Equal(t, pathList(filepath.Join(tools, "a"), systemPATHEntry, tools), os.Getenv("PATH"))
}

// An empty entry in PATH stands for the directory the daemon happens to run
// in, so none may appear where PATH had none.
func TestUpdateEnvPath_EmptyPATH(t *testing.T) {
	givenNonRootDaemon(t)
	tools := givenDir(t, t.TempDir(), "tools")
	givenDir(t, tools, "a")
	t.Setenv("PATH", "")

	require.NoError(t, UpdateEnvPath(&Config{ToolsPath: tools}))

	assert.Equal(t, pathList(tools, filepath.Join(tools, "a")), os.Getenv("PATH"))
}

func TestUpdateEnvPath_MissingToolsDirectory(t *testing.T) {
	t.Setenv("PATH", systemPATHEntry)

	require.NoError(t, UpdateEnvPath(&Config{ToolsPath: filepath.Join(t.TempDir(), "missing")}))
	require.NoError(t, UpdateEnvPath(&Config{}))

	assert.Equal(t, systemPATHEntry, os.Getenv("PATH"))
}

func TestUpdateEnvPath_RootDaemonLeavesOutWhatOthersCanChange(t *testing.T) {
	tools := givenDir(t, t.TempDir(), "tools")
	givenDir(t, tools, "root")
	tenant := givenDir(t, tools, "tenant")
	givenRootDaemon(t, tenant)
	hook := givenLog(t)
	t.Setenv("PATH", systemPATHEntry)

	require.NoError(t, UpdateEnvPath(&Config{ToolsPath: tools}))

	assert.Equal(t, pathList(systemPATHEntry, tools, filepath.Join(tools, "root")), os.Getenv("PATH"))
	require.Len(t, warnings(hook), 1)
	assert.Contains(t, warnings(hook)[0], tenant+" is not added to PATH")
	assert.Contains(t, warnings(hook)[0], tenant+" is owned by uid 1002")
}

// Root takes a program from a directory on PATH under every name it finds
// nowhere before it. The sticky bit keeps others from replacing what root put
// in a directory such as /tmp, not from adding programs of their own.
func TestUpdateEnvPath_RootDaemonLeavesOutWhatOthersCanAddTo(t *testing.T) {
	tools := givenDir(t, t.TempDir(), "tools")
	sticky := givenDir(t, tools, "sticky")
	givenRootDaemon(t)
	rootOnlyCreatable = func(path string) error {
		if path == sticky {
			return &fsutil.NonRootWritableError{Path: sticky, Reason: "writable by others"}
		}

		return rootOnlyWritable(path)
	}
	hook := givenLog(t)
	t.Setenv("PATH", systemPATHEntry)

	require.NoError(t, UpdateEnvPath(&Config{ToolsPath: tools}))

	assert.Equal(t, pathList(systemPATHEntry, tools), os.Getenv("PATH"))
	require.Len(t, warnings(hook), 1)
	assert.Contains(t, warnings(hook)[0], sticky+" is not added to PATH")
	assert.Contains(t, warnings(hook)[0], sticky+" is writable by others")
}

func TestUpdateEnvPath_NonRootDaemonAddsWhatOthersCanChange(t *testing.T) {
	tools := givenDir(t, t.TempDir(), "tools")
	givenNonRootDaemon(t)
	t.Setenv("PATH", systemPATHEntry)

	require.NoError(t, UpdateEnvPath(&Config{ToolsPath: tools}))

	assert.Equal(t, pathList(systemPATHEntry, tools), os.Getenv("PATH"))
}

func TestToolsDir(t *testing.T) {
	assert.Equal(t, filepath.Join("/srv/gameap", "tools"), (&Config{WorkPath: "/srv/gameap"}).ToolsDir())
	assert.Equal(t, "/opt/tools", (&Config{WorkPath: "/srv/gameap", ToolsPath: "/opt/tools"}).ToolsDir())
}

func TestEnsureToolsDir(t *testing.T) {
	t.Run("missing directory is created", func(t *testing.T) {
		givenNonRootDaemon(t)
		cfg := &Config{ToolsPath: filepath.Join(t.TempDir(), "gameap", "tools")}

		dir, err := cfg.EnsureToolsDir()

		require.NoError(t, err)
		assert.Equal(t, cfg.ToolsPath, dir)
		assert.DirExists(t, dir)
	})

	t.Run("root daemon refuses a directory others can change", func(t *testing.T) {
		workPath := givenDir(t, t.TempDir(), "gameap")
		givenRootDaemon(t, workPath)
		cfg := &Config{WorkPath: workPath, ToolsPath: givenDir(t, workPath, "tools")}

		_, err := cfg.EnsureToolsDir()

		var nonRoot *fsutil.NonRootWritableError
		require.ErrorAs(t, err, &nonRoot)
		assert.Contains(t, err.Error(), "tools directory "+cfg.ToolsPath+" cannot be used")
	})

	t.Run("root daemon creates nothing below a directory others can change", func(t *testing.T) {
		workPath := givenDir(t, t.TempDir(), "gameap")
		givenRootDaemon(t, workPath)
		cfg := &Config{ToolsPath: filepath.Join(workPath, "plugins", "tools")}

		_, err := cfg.EnsureToolsDir()

		var nonRoot *fsutil.NonRootWritableError
		require.ErrorAs(t, err, &nonRoot)
		assert.NoDirExists(t, filepath.Join(workPath, "plugins"))
	})

	t.Run("file in place of the directory", func(t *testing.T) {
		givenNonRootDaemon(t)
		cfg := &Config{ToolsPath: givenFile(t, t.TempDir(), "tools")}

		_, err := cfg.EnsureToolsDir()

		require.ErrorIs(t, err, ErrNotADirectory)
	})
}

// gameapctl puts the tools directory inside the work directory, or makes them
// one and the same, and the work directory belongs to the user the game
// servers run as. A root daemon must not run tools from there.
func TestRelocateUnsafeToolsPath(t *testing.T) {
	tests := []struct {
		name string
		// arrange returns the configuration of the daemon and the directory
		// that belongs to the tenant.
		arrange    func(t *testing.T, base string) (*Config, string)
		wantReason string
	}{
		{
			name: "tools directory inside work_path",
			arrange: func(t *testing.T, base string) (*Config, string) {
				t.Helper()

				workPath := givenDir(t, base, "srv", "gameap")

				return &Config{WorkPath: workPath, ToolsPath: givenDir(t, workPath, "tools")}, workPath
			},
			wantReason: "it is inside work_path",
		},
		{
			name: "tools directory that is work_path",
			arrange: func(t *testing.T, base string) (*Config, string) {
				t.Helper()

				workPath := givenDir(t, base, "srv", "gameap")

				return &Config{WorkPath: workPath, ToolsPath: workPath + string(filepath.Separator)}, workPath
			},
			wantReason: "it is inside work_path",
		},
		{
			name: "missing tools directory inside work_path",
			arrange: func(t *testing.T, base string) (*Config, string) {
				t.Helper()

				workPath := givenDir(t, base, "srv", "gameap")

				return &Config{WorkPath: workPath, ToolsPath: filepath.Join(workPath, "tools")}, workPath
			},
			wantReason: "it is inside work_path",
		},
		{
			name: "tools directory of another user",
			arrange: func(t *testing.T, base string) (*Config, string) {
				t.Helper()

				tools := givenDir(t, base, "opt", "tools")

				return &Config{WorkPath: givenDir(t, base, "srv", "gameap"), ToolsPath: tools}, tools
			},
			wantReason: "is owned by uid 1002",
		},
		{
			name: "missing tools directory below a directory of another user",
			arrange: func(t *testing.T, base string) (*Config, string) {
				t.Helper()

				home := givenDir(t, base, "home", "gameap")

				return &Config{
					WorkPath:  givenDir(t, base, "srv", "gameap"),
					ToolsPath: filepath.Join(home, "tools"),
				}, home
			},
			wantReason: "refusing to create",
		},
		{
			name: "relative tools directory",
			arrange: func(t *testing.T, base string) (*Config, string) {
				t.Helper()

				return &Config{WorkPath: givenDir(t, base, "srv", "gameap"), ToolsPath: "tools"}, ""
			},
			wantReason: "it is not an absolute path",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			cfg, tenantDir := tt.arrange(t, base)
			if tenantDir != "" {
				givenFile(t, tenantDir, "amxxpc")
			}
			cfg.StatePath = filepath.Join(base, "var", "lib", "gameap-daemon")
			configured := cfg.ToolsPath
			if tenantDir != "" {
				givenRootDaemon(t, tenantDir)
			} else {
				givenRootDaemon(t)
			}
			hook := givenLog(t)

			err := RelocateUnsafeToolsPath(cfg)

			require.NoError(t, err)
			assert.Equal(t, filepath.Join(cfg.StatePath, "tools"), cfg.ToolsPath)
			assert.Equal(t, cfg.ToolsPath, cfg.ToolsDir())
			assert.DirExists(t, cfg.ToolsPath)
			assert.Equal(t, configured, cfg.ConfiguredToolsPath())
			require.Len(t, warnings(hook), 1)
			warning := warnings(hook)[0]
			assert.Contains(t, warning, "tools_path "+configured+" is not used, ")
			assert.Contains(t, warning, tt.wantReason)
			assert.Contains(t, warning, "Tools are kept in "+cfg.ToolsPath+" instead.")
			assert.Contains(t, warning, "no longer on PATH; re-run the plugin setup on this node")
			if tenantDir != "" && filepath.Clean(configured) == tenantDir {
				assert.Contains(t, warning, `Found there: "amxxpc"`)
			}

			require.NoError(t, RelocateUnsafeToolsPath(cfg), "moving it again")
			assert.Equal(t, filepath.Join(cfg.StatePath, "tools"), cfg.ToolsPath)
			assert.Equal(t, configured, cfg.ConfiguredToolsPath())
			assert.Len(t, warnings(hook), 1)
		})
	}
}

// givenConfigWithoutToolsPath returns the configuration of a daemon that does
// not set tools_path, as Load gives it.
func givenConfigWithoutToolsPath(t *testing.T, workPath, statePath string) *Config {
	t.Helper()

	cfg := givenValidConfig(t)
	cfg.WorkPath = workPath
	cfg.StatePath = statePath
	cfg.ProcessManager.Name = "tmux"
	require.NoError(t, cfg.Init())
	require.Empty(t, cfg.ConfiguredToolsPath())

	return cfg
}

// A daemon that runs as root and does not set tools_path keeps its tools in
// state_path from the start, and says nothing about it: the default, the tools
// directory in work_path, is no place for tools that run as root, and the
// warning about it on every start told nothing an operator could act on.
func TestRelocateUnsafeToolsPath_NotSet(t *testing.T) {
	tests := []struct {
		name    string
		arrange func(t *testing.T, workPath string)
	}{
		{name: "no tools directory in work_path", arrange: func(*testing.T, string) {}},
		{name: "empty tools directory in work_path", arrange: func(t *testing.T, workPath string) {
			t.Helper()
			givenDir(t, workPath, "tools")
		}},
		{name: "file in place of the tools directory in work_path", arrange: func(t *testing.T, workPath string) {
			t.Helper()
			givenFile(t, workPath, "tools")
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			workPath := givenDir(t, base, "srv", "gameap")
			tt.arrange(t, workPath)
			givenRootDaemon(t, workPath)
			hook := givenLog(t)
			cfg := givenConfigWithoutToolsPath(t, workPath, filepath.Join(base, "state"))

			require.NoError(t, RelocateUnsafeToolsPath(cfg))

			assert.Equal(t, filepath.Join(base, "state", "tools"), cfg.ToolsPath)
			assert.Equal(t, cfg.ToolsPath, cfg.ToolsDir())
			assert.DirExists(t, cfg.ToolsPath)
			assert.Empty(t, cfg.ConfiguredToolsPath())
			assert.Empty(t, warnings(hook))

			dir, err := cfg.EnsureToolsDir()
			require.NoError(t, err)
			assert.Equal(t, cfg.ToolsPath, dir)
		})
	}
}

// Daemons that did not set tools_path kept their tools in work_path. Those are
// no longer on PATH: the warning lists them, and tells how to make it stop.
func TestRelocateUnsafeToolsPath_NotSetWithToolsLeftInWorkPath(t *testing.T) {
	base := t.TempDir()
	workPath := givenDir(t, base, "srv", "gameap")
	old := givenDir(t, workPath, "tools")
	givenFile(t, old, "fastdl.sh")
	givenDir(t, old, "amxmodx")
	givenRootDaemon(t, workPath)
	hook := givenLog(t)
	cfg := givenConfigWithoutToolsPath(t, workPath, filepath.Join(base, "state"))

	require.NoError(t, RelocateUnsafeToolsPath(cfg))

	assert.Equal(t, filepath.Join(base, "state", "tools"), cfg.ToolsPath)
	assert.Empty(t, cfg.ConfiguredToolsPath())
	require.Len(t, warnings(hook), 1)
	warning := warnings(hook)[0]
	assert.Contains(t, warning, "tools_path is not set, and tools are kept in "+cfg.ToolsPath+".")
	assert.Contains(t, warning, "The tools in "+old+", where they were kept before, are no longer on PATH")
	assert.Contains(t, warning, "re-run the plugin setup on this node")
	assert.Contains(t, warning, `Found there: "amxmodx`+string(filepath.Separator)+`", "fastdl.sh".`)
	assert.Contains(t, warning, "To stop this warning, remove "+old+" once its tools are installed again, "+
		"or set tools_path to a directory outside work_path that only root can change")

	require.NoError(t, RelocateUnsafeToolsPath(cfg), "doing it again")
	assert.Equal(t, filepath.Join(base, "state", "tools"), cfg.ToolsPath)
	assert.Len(t, warnings(hook), 1)
}

// The warning about a tools_path that is not used says how to make it stop.
func TestRelocateUnsafeToolsPath_SaysHowToStopTheWarning(t *testing.T) {
	base := t.TempDir()
	workPath := givenDir(t, base, "srv", "gameap")
	tools := givenDir(t, workPath, "tools")
	givenRootDaemon(t, workPath)
	hook := givenLog(t)
	cfg := &Config{WorkPath: workPath, ToolsPath: tools, StatePath: filepath.Join(base, "state")}

	require.NoError(t, RelocateUnsafeToolsPath(cfg))

	require.Len(t, warnings(hook), 1)
	assert.Contains(t, warnings(hook)[0], "Found there: nothing.")
	assert.Contains(t, warnings(hook)[0], "To stop this warning, set tools_path to a directory outside work_path "+
		"that only root can change, or remove tools_path from the configuration")
}

func TestRelocateUnsafeToolsPath_NonRootDaemonWithoutToolsPath(t *testing.T) {
	base := t.TempDir()
	workPath := givenDir(t, base, "srv", "gameap")
	givenFile(t, givenDir(t, workPath, "tools"), "fastdl.sh")
	givenNonRootDaemon(t)
	hook := givenLog(t)
	cfg := givenConfigWithoutToolsPath(t, workPath, filepath.Join(base, "state"))

	require.NoError(t, RelocateUnsafeToolsPath(cfg))

	assert.Equal(t, filepath.Join(workPath, "tools"), cfg.ToolsDir())
	assert.Empty(t, cfg.ConfiguredToolsPath())
	assert.Empty(t, warnings(hook))
	assert.NoDirExists(t, cfg.StatePath)
}

func TestRelocateUnsafeToolsPath_ListsWhatTheOldDirectoryHolds(t *testing.T) {
	base := t.TempDir()
	workPath := givenDir(t, base, "srv", "gameap")
	tools := givenDir(t, workPath, "tools")
	givenFile(t, tools, "fastdl.sh")
	givenDir(t, tools, "amxmodx")
	givenFile(t, tools, "name\nwith a new line")
	givenRootDaemon(t, workPath)
	hook := givenLog(t)
	cfg := &Config{WorkPath: workPath, ToolsPath: tools, StatePath: filepath.Join(base, "state")}

	require.NoError(t, RelocateUnsafeToolsPath(cfg))

	require.Len(t, warnings(hook), 1)
	assert.Contains(
		t, warnings(hook)[0],
		`Found there: "amxmodx`+string(filepath.Separator)+`", "fastdl.sh", "name\nwith a new line"`,
	)
}

// Whoever can write to the old tools directory decides how many entries it
// holds, and the warning is made at every start: it reads a few of them, not
// all.
func TestRelocateUnsafeToolsPath_ReadsAFewOfManyEntries(t *testing.T) {
	tests := []struct {
		name    string
		entries int
		more    string
	}{
		{name: "all of them read", entries: maxListedEntries + 10, more: `"tool-0029", and 10 more.`},
		{
			name:    "more of them than are read",
			entries: maxReadEntries + 50,
			more:    ", and at least " + strconv.Itoa(maxReadEntries+1-maxListedEntries) + " more.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			workPath := givenDir(t, base, "srv", "gameap")
			tools := givenDir(t, workPath, "tools")
			for i := range tt.entries {
				givenFile(t, tools, fmt.Sprintf("tool-%04d", i))
			}
			givenRootDaemon(t, workPath)
			hook := givenLog(t)
			cfg := &Config{WorkPath: workPath, ToolsPath: tools, StatePath: filepath.Join(base, "state")}

			require.NoError(t, RelocateUnsafeToolsPath(cfg))

			require.Len(t, warnings(hook), 1)
			assert.Contains(t, warnings(hook)[0], tt.more)
			assert.Equal(t, maxListedEntries, strings.Count(warnings(hook)[0], `"tool-`))
		})
	}
}

func TestRelocateUnsafeToolsPath_ToolsDirectoryOfRootIsKept(t *testing.T) {
	base := t.TempDir()
	workPath := givenDir(t, base, "srv", "gameap")
	givenRootDaemon(t, workPath)
	hook := givenLog(t)

	for _, tools := range []string{givenDir(t, base, "opt", "tools"), filepath.Join(base, "opt", "missing", "tools")} {
		cfg := &Config{WorkPath: workPath, ToolsPath: tools, StatePath: filepath.Join(base, "state")}

		require.NoError(t, RelocateUnsafeToolsPath(cfg))

		assert.Equal(t, tools, cfg.ToolsPath)
		assert.Equal(t, tools, cfg.ConfiguredToolsPath())
		assert.DirExists(t, tools)
	}

	assert.Empty(t, warnings(hook))
	assert.NoDirExists(t, filepath.Join(base, "state"))
}

func TestRelocateUnsafeToolsPath_NonRootDaemonIsLeftAlone(t *testing.T) {
	base := t.TempDir()
	workPath := givenDir(t, base, "srv", "gameap")
	tools := filepath.Join(workPath, "tools")
	givenNonRootDaemon(t)
	cfg := &Config{WorkPath: workPath, ToolsPath: tools, StatePath: filepath.Join(base, "state")}

	require.NoError(t, RelocateUnsafeToolsPath(cfg))

	assert.Equal(t, tools, cfg.ToolsPath)
	assert.Equal(t, tools, cfg.ConfiguredToolsPath())
	assert.NoDirExists(t, tools)
	assert.NoDirExists(t, cfg.StatePath)
}

// A tools_path others can change stays out of use when the tools directory
// cannot be moved either: the tools directory is the one in state_path all the
// same, which get-tool refuses for as long as the move cannot be made.
func TestRelocateUnsafeToolsPath_StatePathOthersCanChange(t *testing.T) {
	base := t.TempDir()
	workPath := givenDir(t, base, "srv", "gameap")
	statePath := givenDir(t, base, "state")
	tools := givenDir(t, workPath, "tools")
	givenRootDaemon(t, workPath, statePath)
	cfg := &Config{WorkPath: workPath, ToolsPath: tools, StatePath: statePath}

	err := RelocateUnsafeToolsPath(cfg)

	var nonRoot *fsutil.NonRootWritableError
	require.ErrorAs(t, err, &nonRoot)
	assert.Equal(t, statePath, nonRoot.Path)
	assert.Contains(t, err.Error(), "tools_path "+tools+" cannot be used, it is inside work_path")
	assert.Equal(t, filepath.Join(statePath, "tools"), cfg.ToolsDir())
	assert.Equal(t, tools, cfg.ConfiguredToolsPath())
	assert.NoDirExists(t, filepath.Join(statePath, "tools"))

	_, err = cfg.EnsureToolsDir()
	require.ErrorAs(t, err, &nonRoot)
	assert.Equal(t, statePath, nonRoot.Path)

	require.Error(t, RelocateUnsafeToolsPath(cfg), "moving it again")
	assert.Equal(t, filepath.Join(statePath, "tools"), cfg.ToolsDir())
	assert.Equal(t, tools, cfg.ConfiguredToolsPath())
}
