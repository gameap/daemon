//go:build linux || darwin

package fsutil_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const nobodyUID = 65534

// A test that does not run as root has no root-owned directory of its own: a
// temporary directory belongs to whoever runs the tests.
func TestRootOnlyWritable_DirectoryOfTheUserRunningTheTests(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the directories of root are root's alone")
	}

	dir := t.TempDir()
	tool := filepath.Join(dir, "tool")
	require.NoError(t, os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o700))

	err := fsutil.RootOnlyWritable(tool)

	var nonRoot *fsutil.NonRootWritableError
	require.ErrorAs(t, err, &nonRoot)
	assert.Contains(t, nonRoot.Reason, "owned by uid")
}

func TestRootOnlyWritable_ProgramOfTheSystem(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("there is no sh to check")
	}

	require.NoError(t, fsutil.RootOnlyWritable(sh))
}

// The check stops at the first entry someone else can change, so a missing
// entry is reported only below directories of root.
func TestRootOnlyWritable_MissingPath(t *testing.T) {
	err := fsutil.RootOnlyWritable("/gameap-daemon-test-missing/tool")

	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRootOnlyWritableAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give files to root and to another user")
	}

	tests := []struct {
		name string
		// arrange changes the tree below base, which holds dir/tool, both of
		// root and 0755, and returns the path to check.
		arrange    func(t *testing.T, base string) string
		wantPath   string
		wantReason string
	}{
		{
			name: "tool of root",
			arrange: func(_ *testing.T, base string) string {
				return filepath.Join(base, "dir", "tool")
			},
		},
		{
			name: "directory writable by the group of root",
			arrange: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Chmod(filepath.Join(base, "dir"), 0o775))

				return filepath.Join(base, "dir", "tool")
			},
		},
		{
			name: "sticky directory writable by others",
			arrange: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Chmod(filepath.Join(base, "dir"), 0o777|os.ModeSticky))

				return filepath.Join(base, "dir", "tool")
			},
		},
		{
			name: "link of root to the tool",
			arrange: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Symlink(filepath.Join(base, "dir", "tool"), filepath.Join(base, "link")))

				return filepath.Join(base, "link")
			},
		},
		{
			name: "directory of another user",
			arrange: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Chown(filepath.Join(base, "dir"), nobodyUID, nobodyUID))

				return filepath.Join(base, "dir", "tool")
			},
			wantPath:   "dir",
			wantReason: "owned by uid 65534",
		},
		{
			name: "tool of another user",
			arrange: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Chown(filepath.Join(base, "dir", "tool"), nobodyUID, nobodyUID))

				return filepath.Join(base, "dir", "tool")
			},
			wantPath:   "dir/tool",
			wantReason: "owned by uid 65534",
		},
		{
			name: "directory writable by others",
			arrange: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Chmod(filepath.Join(base, "dir"), 0o777))

				return filepath.Join(base, "dir", "tool")
			},
			wantPath:   "dir",
			wantReason: "writable by others",
		},
		{
			name: "tool writable by the group of another user",
			arrange: func(t *testing.T, base string) string {
				t.Helper()

				tool := filepath.Join(base, "dir", "tool")
				require.NoError(t, os.Chown(tool, 0, nobodyUID))
				require.NoError(t, os.Chmod(tool, 0o775))

				return tool
			},
			wantPath:   "dir/tool",
			wantReason: "writable by group 65534",
		},
		{
			name: "link of another user to the tool",
			arrange: func(t *testing.T, base string) string {
				t.Helper()

				link := filepath.Join(base, "link")
				require.NoError(t, os.Symlink(filepath.Join(base, "dir", "tool"), link))
				require.NoError(t, os.Lchown(link, nobodyUID, nobodyUID))

				return link
			},
			wantPath:   "link",
			wantReason: "a symbolic link owned by uid 65534",
		},
		{
			name: "link of root in a directory of another user",
			arrange: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Mkdir(filepath.Join(base, "tenant"), 0o755))
				link := filepath.Join(base, "tenant", "sh")
				require.NoError(t, os.Symlink(filepath.Join(base, "dir", "tool"), link))
				require.NoError(t, os.Chown(filepath.Join(base, "tenant"), nobodyUID, nobodyUID))

				return link
			},
			wantPath:   "tenant",
			wantReason: "owned by uid 65534",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, os.Chmod(base, 0o755))
			require.NoError(t, os.Mkdir(filepath.Join(base, "dir"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(base, "dir", "tool"), []byte("#!/bin/sh\n"), 0o755))

			path := tt.arrange(t, base)

			err = fsutil.RootOnlyWritable(path)

			if tt.wantReason == "" {
				require.NoError(t, err)

				return
			}

			var nonRoot *fsutil.NonRootWritableError
			require.ErrorAs(t, err, &nonRoot)
			assert.Equal(t, filepath.Join(base, tt.wantPath), nonRoot.Path)
			assert.Equal(t, tt.wantReason, nonRoot.Reason)
		})
	}
}

// A sticky directory others can write to passes for a program in it, but root
// creates nothing in it: others can put their own entries there first.
func TestRootOnlyCreatableAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give files to root and to another user")
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(base, 0o755))

	sticky := filepath.Join(base, "tmp")
	require.NoError(t, os.Mkdir(sticky, 0o755))
	require.NoError(t, os.Chmod(sticky, 0o777|os.ModeSticky))
	inSticky := filepath.Join(sticky, "gameap-daemon")
	require.NoError(t, os.Mkdir(inSticky, 0o755))

	require.NoError(t, fsutil.RootOnlyCreatable(base))
	require.NoError(t, fsutil.RootOnlyCreatable(inSticky))
	require.NoError(t, fsutil.RootOnlyWritable(sticky))

	var nonRoot *fsutil.NonRootWritableError
	require.ErrorAs(t, fsutil.RootOnlyCreatable(sticky), &nonRoot)
	assert.Equal(t, sticky, nonRoot.Path)
	assert.Equal(t, "writable by others", nonRoot.Reason)
}

// The steamcmd directory a daemon that runs as root shares with the group of
// the game servers may be theirs to change, as long as only root can put
// another directory in its place.
func TestRootOnlyReachableAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give files to root and to another user")
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(base, 0o755))

	shared := filepath.Join(base, "steamcmd")
	require.NoError(t, os.Mkdir(shared, 0o755))
	require.NoError(t, os.Chown(shared, 0, nobodyUID))
	require.NoError(t, os.Chmod(shared, 0o775|os.ModeSetgid))

	tenant := filepath.Join(base, "tenant")
	require.NoError(t, os.Mkdir(tenant, 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(tenant, "steamcmd"), 0o755))
	require.NoError(t, os.Chown(tenant, nobodyUID, nobodyUID))

	sticky := filepath.Join(base, "tmp")
	require.NoError(t, os.Mkdir(sticky, 0o755))
	require.NoError(t, os.Chmod(sticky, 0o777|os.ModeSticky))
	require.NoError(t, os.Mkdir(filepath.Join(sticky, "steamcmd"), 0o755))
	require.NoError(t, os.Chown(filepath.Join(sticky, "steamcmd"), nobodyUID, nobodyUID))

	require.NoError(t, fsutil.RootOnlyReachable(shared))

	var nonRoot *fsutil.NonRootWritableError

	require.ErrorAs(t, fsutil.RootOnlyWritable(shared), &nonRoot)
	assert.Equal(t, "writable by group 65534", nonRoot.Reason)

	require.ErrorAs(t, fsutil.RootOnlyReachable(filepath.Join(tenant, "steamcmd")), &nonRoot)
	assert.Equal(t, tenant, nonRoot.Path)

	require.ErrorAs(t, fsutil.RootOnlyReachable(filepath.Join(sticky, "steamcmd")), &nonRoot)
	assert.Equal(t, filepath.Join(sticky, "steamcmd"), nonRoot.Path)
	assert.Equal(t, "owned by uid 65534", nonRoot.Reason)
}
