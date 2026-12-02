package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultStatePath(t *testing.T) {
	tests := []struct {
		name        string
		goos        string
		programData string
		want        string
	}{
		{name: "linux", goos: "linux", want: "/var/lib/gameap-daemon"},
		{name: "darwin", goos: "darwin", want: "/Library/Application Support/gameap-daemon"},
		{name: "windows", goos: "windows", programData: `D:\ProgramData`, want: `D:\ProgramData\gameap-daemon`},
		{
			name:        "windows with a separator at the end of ProgramData",
			goos:        "windows",
			programData: `D:\ProgramData\`,
			want:        `D:\ProgramData\gameap-daemon`,
		},
		{name: "windows without ProgramData", goos: "windows", want: `C:\ProgramData\gameap-daemon`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getenv := func(key string) string {
				if key == "ProgramData" {
					return tt.programData
				}

				return ""
			}

			assert.Equal(t, tt.want, defaultStatePath(tt.goos, getenv))
		})
	}
}

func TestInit_StatePath(t *testing.T) {
	t.Run("default of the OS", func(t *testing.T) {
		cfg := givenValidConfig(t)

		require.NoError(t, cfg.Init())

		assert.Equal(t, defaultStatePath(runtime.GOOS, os.Getenv), cfg.StatePath)
		assert.Equal(t, cfg.StatePath, cfg.StateDir())
	})

	t.Run("configured", func(t *testing.T) {
		cfg := givenValidConfig(t)
		cfg.StatePath = filepath.Join(t.TempDir(), "state") + string(filepath.Separator)

		require.NoError(t, cfg.Init())

		assert.Equal(t, filepath.Clean(cfg.StatePath), cfg.StatePath)
		assert.Equal(t, cfg.StatePath, cfg.StateDir())
	})

	t.Run("relative", func(t *testing.T) {
		cfg := givenValidConfig(t)
		cfg.StatePath = "state"

		require.ErrorIs(t, cfg.Init(), ErrStatePathNotAbsolute)
	})
}

func TestStateDir_NotConfigured(t *testing.T) {
	assert.Equal(t, defaultStatePath(runtime.GOOS, os.Getenv), (&Config{}).StateDir())
}

func TestEnsureStateSubdir(t *testing.T) {
	t.Run("missing state directory is created", func(t *testing.T) {
		givenNonRootDaemon(t)
		cfg := &Config{StatePath: filepath.Join(t.TempDir(), "var", "lib", "gameap-daemon")}

		dir, err := cfg.EnsureStateSubdir("systemd", 0o700)

		require.NoError(t, err)
		assert.Equal(t, filepath.Join(cfg.StatePath, "systemd"), dir)
		assert.DirExists(t, dir)
	})

	t.Run("existing directory", func(t *testing.T) {
		givenNonRootDaemon(t)
		cfg := &Config{StatePath: t.TempDir()}
		givenFile(t, givenDir(t, cfg.StatePath, "systemd"), "gameap-server-1.service")

		dir, err := cfg.EnsureStateSubdir("systemd", 0o700)

		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(dir, "gameap-server-1.service"))
	})

	t.Run("file in place of the directory", func(t *testing.T) {
		givenNonRootDaemon(t)
		cfg := &Config{StatePath: t.TempDir()}
		givenFile(t, cfg.StatePath, "systemd")

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		require.ErrorIs(t, err, ErrNotADirectory)
	})

	t.Run("file in place of the state directory", func(t *testing.T) {
		givenNonRootDaemon(t)
		cfg := &Config{StatePath: givenFile(t, t.TempDir(), "state")}

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		require.ErrorIs(t, err, ErrNotADirectory)
	})
}

func TestEnsureStateSubdir_InvalidName(t *testing.T) {
	givenNonRootDaemon(t)
	cfg := &Config{StatePath: filepath.Join(t.TempDir(), "state")}

	for _, name := range []string{"", ".", "..", "a/b", "../systemd", "/systemd", filepath.Join("a", "b")} {
		_, err := cfg.EnsureStateSubdir(name, 0o700)

		require.ErrorIs(t, err, ErrInvalidStateSubdir, name)
	}

	assert.NoDirExists(t, cfg.StatePath)
}

// What a root daemon keeps in the state directory, it acts on as root.
func TestEnsureStateSubdir_RootDaemon(t *testing.T) {
	t.Run("state directory of root", func(t *testing.T) {
		givenRootDaemon(t)
		cfg := &Config{StatePath: filepath.Join(t.TempDir(), "state")}

		dir, err := cfg.EnsureStateSubdir("systemd", 0o700)

		require.NoError(t, err)
		assert.DirExists(t, dir)
	})

	t.Run("state directory others can change", func(t *testing.T) {
		statePath := givenDir(t, t.TempDir(), "state")
		givenRootDaemon(t, statePath)
		cfg := &Config{StatePath: statePath}

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		var nonRoot *fsutil.NonRootWritableError
		require.ErrorAs(t, err, &nonRoot)
		assert.Equal(t, statePath, nonRoot.Path)
		assert.Contains(t, err.Error(), "state_path "+statePath+" cannot be used")
		assert.NoDirExists(t, filepath.Join(statePath, "systemd"))
	})

	t.Run("missing state directory below a directory others can change", func(t *testing.T) {
		home := givenDir(t, t.TempDir(), "home")
		givenRootDaemon(t, home)
		cfg := &Config{StatePath: filepath.Join(home, "gameap", "state")}

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		var nonRoot *fsutil.NonRootWritableError
		require.ErrorAs(t, err, &nonRoot)
		assert.Contains(t, err.Error(), "refusing to create "+cfg.StatePath)
		assert.NoDirExists(t, filepath.Join(home, "gameap"))
	})

	t.Run("directory others can change", func(t *testing.T) {
		statePath := t.TempDir()
		systemd := givenDir(t, statePath, "systemd")
		givenRootDaemon(t, systemd)
		cfg := &Config{StatePath: statePath}

		_, err := cfg.EnsureStateSubdir("systemd", 0o700)

		var nonRoot *fsutil.NonRootWritableError
		require.ErrorAs(t, err, &nonRoot)
		assert.Equal(t, systemd, nonRoot.Path)
	})
}
