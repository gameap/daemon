//go:build linux || darwin

package components_test

import (
	"bytes"
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	nobodyUID = 65534
	nobodyGID = 65534
)

// givenTenantDir returns a directory that does not belong to root, as the
// directory of a game server does not. A test that runs as root hands it to
// nobody.
func givenTenantDir(t *testing.T) string {
	t.Helper()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	if os.Geteuid() == 0 {
		require.NoError(t, os.Chown(dir, nobodyUID, nobodyGID))
	}

	return dir
}

// givenPlantedProgram puts an executable named name into dir that leaves a
// mark next to itself and prints "planted".
func givenPlantedProgram(t *testing.T, dir, name string) (mark string) {
	t.Helper()

	mark = filepath.Join(dir, name+".ran")
	script := "#!/bin/sh\necho planted\ntouch '" + mark + "'\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755))

	return mark
}

func run(t *testing.T, args []string, options contracts.ExecutorOptions) (string, error) {
	t.Helper()

	out := &bytes.Buffer{}
	code, err := components.ExecWithWriterArgs(context.Background(), args, out, options)
	if err == nil {
		assert.Equal(t, 0, code, out.String())
	} else {
		assert.Equal(t, -1, code)
	}

	return out.String(), err
}

// The directory a command runs in may be one a tenant writes to, the work
// directory of the node among them. A file put there under the name of a
// system program must not run instead of it.
func TestExecWithWriterArgs_BareNameIsNotTakenFromTheWorkDir(t *testing.T) {
	workDir := givenTenantDir(t)
	mark := givenPlantedProgram(t, workDir, "echo")

	out, err := run(t, []string{"echo", "system"}, contracts.ExecutorOptions{WorkDir: workDir})

	require.NoError(t, err)
	assert.Equal(t, "system\n", out)
	assert.NoFileExists(t, mark)
}

func TestExecWithWriterArgs_SearchWorkDir(t *testing.T) {
	t.Run("bare name in the work directory", func(t *testing.T) {
		workDir := givenTenantDir(t)
		mark := givenPlantedProgram(t, workDir, "echo")

		out, err := run(t, []string{"echo", "system"}, contracts.ExecutorOptions{
			WorkDir:       workDir,
			SearchWorkDir: true,
		})

		require.NoError(t, err)
		assert.Equal(t, "planted\n", out)
		assert.FileExists(t, mark)
	})

	t.Run("bare name only in PATH", func(t *testing.T) {
		out, err := run(t, []string{"echo", "system"}, contracts.ExecutorOptions{
			WorkDir:       givenTenantDir(t),
			SearchWorkDir: true,
		})

		require.NoError(t, err)
		assert.Equal(t, "system\n", out)
	})

	t.Run("bare name nowhere", func(t *testing.T) {
		_, err := run(t, []string{"gameap-test-missing-program"}, contracts.ExecutorOptions{
			WorkDir:       givenTenantDir(t),
			SearchWorkDir: true,
		})

		require.Error(t, err)
		assert.Contains(
			t, err.Error(),
			`executable file not found: exec: "gameap-test-missing-program": executable file not found in $PATH`,
		)
	})
}

func TestExecWithWriterArgs_NameWithASeparatorIsResolvedAgainstTheWorkDir(t *testing.T) {
	// Only the lookup is tested here: a root daemon would refuse the program of
	// the tenant, see TestExecWithWriterArgs_RootDaemon.
	components.SetEUID(t, 1000)

	for _, searchWorkDir := range []bool{false, true} {
		workDir := givenTenantDir(t)
		mark := givenPlantedProgram(t, workDir, "run.sh")

		out, err := run(t, []string{"./run.sh"}, contracts.ExecutorOptions{
			WorkDir:       workDir,
			SearchWorkDir: searchWorkDir,
		})

		require.NoError(t, err)
		assert.Equal(t, "planted\n", out)
		assert.FileExists(t, mark)
	}
}

func TestExecWithWriterArgs_NameWithASeparatorMissingFromTheWorkDir(t *testing.T) {
	workDir := givenTenantDir(t)

	_, err := run(t, []string{"./missing.sh"}, contracts.ExecutorOptions{WorkDir: workDir, SearchWorkDir: true})

	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Contains(
		t, err.Error(),
		`executable file not found: exec: "./missing.sh": stat `+filepath.Join(workDir, "missing.sh"),
	)
}

// A relative PATH entry, the empty one included, names a directory relative to
// wherever the daemon runs. exec.LookPath stops at a hit there and reports
// exec.ErrDot; the lookup goes on to the absolute entries instead.
func TestExecWithWriterArgs_RelativePATHEntriesAreNotSearched(t *testing.T) {
	cwd := givenTenantDir(t)
	t.Chdir(cwd)
	require.NoError(t, os.Mkdir("bin", 0o755))
	relativeMark := givenPlantedProgram(t, filepath.Join(cwd, "bin"), "echo")
	dotMark := givenPlantedProgram(t, cwd, "echo")
	t.Setenv("PATH", "bin"+string(os.PathListSeparator)+string(os.PathListSeparator)+os.Getenv("PATH"))

	out, err := run(t, []string{"echo", "system"}, contracts.ExecutorOptions{WorkDir: givenTenantDir(t)})

	require.NoError(t, err)
	assert.Equal(t, "system\n", out)
	assert.NoFileExists(t, relativeMark)
	assert.NoFileExists(t, dotMark)
}

// Credentials are applied as a pair. One of them alone used to be dropped, and
// the command ran as the daemon itself.
func TestExecWithWriterArgs_PartialCredentials(t *testing.T) {
	tests := []struct {
		name     string
		uid, gid string
	}{
		{name: "uid alone", uid: "1000"},
		{name: "gid alone", gid: "1000"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workDir := givenTenantDir(t)
			mark := givenPlantedProgram(t, workDir, "run.sh")

			_, err := run(t, []string{"./run.sh"}, contracts.ExecutorOptions{
				WorkDir: workDir,
				UID:     tt.uid,
				GID:     tt.gid,
			})

			require.ErrorIs(t, err, components.ErrPartialCredentials)
			assert.NoFileExists(t, mark)
		})
	}
}

// The lookup that turns the uid into the user a command runs as reads more
// spellings of an id than decimal digits, and some of them as another id:
// getpwuid_r takes "4294967296" for 0. A root daemon takes an id only in
// decimal digits that fit in 32 bits, or the check for programs run as root
// would look at another user than the one the command is started as.
func TestExecWithWriterArgs_IDsSpelledOtherwiseAreRefused(t *testing.T) {
	tests := []struct{ uid, gid string }{
		{uid: "4294967296", gid: "0"},
		{uid: "-4294967296", gid: "0"},
		{uid: "04294967296", gid: "0"},
		{uid: "+0", gid: "0"},
		{uid: "-0", gid: "0"},
		{uid: " 0", gid: "0"},
		{uid: "0x0", gid: "0"},
		{uid: "65534", gid: "-0"},
		{uid: "65534", gid: "4294967296"},
	}

	for _, tt := range tests {
		t.Run(tt.uid+":"+tt.gid, func(t *testing.T) {
			components.SetEUID(t, 0)
			workDir := givenTenantDir(t)
			mark := givenPlantedProgram(t, workDir, "run.sh")

			_, err := run(t, []string{"./run.sh"}, contracts.ExecutorOptions{
				WorkDir: workDir,
				UID:     tt.uid,
				GID:     tt.gid,
			})

			require.ErrorIs(t, err, components.ErrInvalidCredentials)
			assert.NoFileExists(t, mark)
		})
	}
}

// rootDaemonCase is a command a root daemon is asked to run.
type rootDaemonCase struct {
	args    []string
	options contracts.ExecutorOptions
	// mark is left by the program when it runs.
	mark string
	// refused is the program the daemon refuses to run as root, "" when it
	// runs it.
	refused string
}

// What a root daemon runs as root, it runs with its own privileges. A program
// that another user can change, or that is reached through a directory or a
// link another user can change, is that user's code running as root.
func TestExecWithWriterArgs_RootDaemon(t *testing.T) {
	tests := []struct {
		name    string
		arrange func(t *testing.T) rootDaemonCase
		wantOut string
	}{
		{
			name: "program of another user in PATH",
			arrange: func(t *testing.T) rootDaemonCase {
				t.Helper()

				bin := givenTenantDir(t)
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

				return rootDaemonCase{
					args:    []string{"gameap-test-tool"},
					options: contracts.ExecutorOptions{WorkDir: "/"},
					mark:    givenPlantedProgram(t, bin, "gameap-test-tool"),
					refused: filepath.Join(bin, "gameap-test-tool"),
				}
			},
		},
		{
			name: "program in the work directory of a tenant",
			arrange: func(t *testing.T) rootDaemonCase {
				t.Helper()

				workDir := givenTenantDir(t)

				return rootDaemonCase{
					args:    []string{"./run.sh"},
					options: contracts.ExecutorOptions{WorkDir: workDir},
					mark:    givenPlantedProgram(t, workDir, "run.sh"),
					refused: filepath.Join(workDir, "run.sh"),
				}
			},
		},
		{
			name: "program of another user run as uid 0",
			arrange: func(t *testing.T) rootDaemonCase {
				t.Helper()

				workDir := givenTenantDir(t)

				return rootDaemonCase{
					args:    []string{"./run.sh"},
					options: contracts.ExecutorOptions{WorkDir: workDir, UID: "0", GID: "0"},
					mark:    givenPlantedProgram(t, workDir, "run.sh"),
					refused: filepath.Join(workDir, "run.sh"),
				}
			},
		},
		{
			name: "program of another user run as uid 0 with leading zeros",
			arrange: func(t *testing.T) rootDaemonCase {
				t.Helper()

				workDir := givenTenantDir(t)

				return rootDaemonCase{
					args:    []string{"./run.sh"},
					options: contracts.ExecutorOptions{WorkDir: workDir, UID: "00", GID: "000"},
					mark:    givenPlantedProgram(t, workDir, "run.sh"),
					refused: filepath.Join(workDir, "run.sh"),
				}
			},
		},
		{
			// The program is root's, but the tenant chose it, and the file it is
			// given to read.
			name: "link of a tenant to a program of the system",
			arrange: func(t *testing.T) rootDaemonCase {
				t.Helper()

				workDir := givenTenantDir(t)
				mark := filepath.Join(workDir, "script.ran")
				require.NoError(t, os.WriteFile(
					filepath.Join(workDir, "script.sma"), []byte("touch '"+mark+"'\n"), 0o644,
				))
				require.NoError(t, os.Symlink("/bin/sh", filepath.Join(workDir, "amxxpc")))

				return rootDaemonCase{
					args:    []string{"./amxxpc", "script.sma"},
					options: contracts.ExecutorOptions{WorkDir: workDir},
					mark:    mark,
					refused: filepath.Join(workDir, "amxxpc"),
				}
			},
		},
		{
			name: "program of the system",
			arrange: func(t *testing.T) rootDaemonCase {
				t.Helper()

				workDir := givenTenantDir(t)

				return rootDaemonCase{
					args:    []string{"sh", "-c", "echo system"},
					options: contracts.ExecutorOptions{WorkDir: workDir},
					mark:    givenPlantedProgram(t, workDir, "sh"),
				}
			},
			wantOut: "system\n",
		},
		{
			name: "game server command",
			arrange: func(t *testing.T) rootDaemonCase {
				t.Helper()

				workDir := givenTenantDir(t)

				return rootDaemonCase{
					args:    []string{"./run.sh"},
					options: contracts.ExecutorOptions{WorkDir: workDir, SearchWorkDir: true},
					mark:    givenPlantedProgram(t, workDir, "run.sh"),
				}
			},
			wantOut: "planted\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			components.SetEUID(t, 0)
			given := tt.arrange(t)

			out, err := run(t, given.args, given.options)

			if given.refused == "" {
				require.NoError(t, err)
				assert.Equal(t, tt.wantOut, out)
				assert.Equal(t, tt.wantOut == "planted\n", fileExists(given.mark))

				return
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), `refusing to run "`+given.refused+`" as root: `)
			var nonRoot *fsutil.NonRootWritableError
			require.ErrorAs(t, err, &nonRoot)
			assert.NoFileExists(t, given.mark, "the program must not have run")
		})
	}
}

// The programs of root itself are run, the ones that someone else can change
// are not. Unlike TestExecWithWriterArgs_RootDaemon this runs them as root.
func TestExecWithWriterArgsAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a directory to root and to another user")
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(base, 0o755))

	rootDir := filepath.Join(base, "root")
	require.NoError(t, os.Mkdir(rootDir, 0o755))
	rootMark := givenPlantedProgram(t, rootDir, "tool")

	out, err := run(t, []string{filepath.Join(rootDir, "tool")}, contracts.ExecutorOptions{WorkDir: rootDir})
	require.NoError(t, err)
	assert.Equal(t, "planted\n", out)
	assert.FileExists(t, rootMark)
	require.NoError(t, os.Remove(rootMark))

	require.NoError(t, os.Chmod(rootDir, 0o777))

	_, err = run(t, []string{filepath.Join(rootDir, "tool")}, contracts.ExecutorOptions{WorkDir: rootDir})
	require.Error(t, err)
	assert.Contains(t, err.Error(), rootDir+" is writable by others")
	assert.NoFileExists(t, rootMark)
}

// The check for programs run as root took "4294967296" for a uid other than
// root's, and getpwuid_r took it for 0: the program of another user ran as
// root.
func TestExecWithWriterArgsAsRoot_UIDThatWrapsAroundToRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can start a program as root")
	}

	for _, uid := range []string{"4294967296", "-4294967296"} {
		t.Run(uid, func(t *testing.T) {
			workDir := givenTenantDir(t)
			mark := givenPlantedProgram(t, workDir, "run.sh")
			require.NoError(t, os.Chown(filepath.Join(workDir, "run.sh"), nobodyUID, nobodyGID))

			_, err := run(t, []string{"./run.sh"}, contracts.ExecutorOptions{WorkDir: workDir, UID: uid, GID: "0"})

			require.ErrorIs(t, err, components.ErrInvalidCredentials)
			assert.NoFileExists(t, mark, "the program of nobody must not have run as root")
		})
	}
}

// An /etc/passwd edited by hand may write an id with leading zeros, and the
// lookup of a build without cgo, the cross-compiled release binaries among
// them, returns it as it is written. Every lookup reads it as the id the check
// for programs run as root reads, so the command runs as that user.
func TestExecWithWriterArgsAsRoot_IDsWithLeadingZeros(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can start a program as another user")
	}

	const id = "0065534"

	if _, err := user.LookupId(id); err != nil {
		t.Skipf("the lookup of this build finds only the ids the user database holds: %v", err)
	}

	out, err := run(t, []string{"id", "-u"}, contracts.ExecutorOptions{WorkDir: "/", UID: id, GID: id})

	require.NoError(t, err)
	assert.Equal(t, strconv.Itoa(nobodyUID)+"\n", out)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}
