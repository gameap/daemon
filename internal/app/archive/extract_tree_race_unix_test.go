//go:build linux || darwin

package archive

import (
	"archive/tar"
	"context"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/internal/app/osowner"
)

// testTenant is an id no account of a test host has. A daemon that runs as root
// gives the entries to it by number.
const testTenant = 54321

// treeStand is the directory of a game server an archive is unpacked into, and
// a file of the node next to it that no entry may reach.
type treeStand struct {
	dir  string
	root *os.Root
	node string
}

func givenTreeStand(t *testing.T) treeStand {
	t.Helper()

	base := t.TempDir()
	stand := treeStand{dir: filepath.Join(base, "server"), node: filepath.Join(base, "shadow")}

	require.NoError(t, os.Mkdir(stand.dir, 0o755))
	require.NoError(t, os.WriteFile(stand.node, []byte("root:!:0:0"), 0o600))

	root, err := os.OpenRoot(stand.dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	stand.root = root

	return stand
}

// extract unpacks the entries into the stand, and fails the test when that
// does not end in time: a FIFO opened for what it is waits for its other end.
func (s treeStand) extract(t *testing.T, opts TreeOptions, entries ...tarEntry) (*Result, error) {
	t.Helper()

	archive := openArchive(t, buildTarGz(t, entries))
	opts.Owner = osowner.Options{UID: testTenant, GID: testTenant}

	type outcome struct {
		res *Result
		err error
	}

	done := make(chan outcome, 1)

	go func() {
		res, err := ExtractTree(context.Background(), archive, "game.tar.gz", s.root, opts)
		done <- outcome{res: res, err: err}
	}()

	select {
	case got := <-done:
		return got.res, got.err
	case <-time.After(5 * time.Second):
		t.Fatal("the archive waits on an entry of the destination")

		return nil, nil
	}
}

func (s treeStand) assertNodeUntouched(t *testing.T) {
	t.Helper()

	content, err := os.ReadFile(s.node)
	require.NoError(t, err)
	assert.Equal(t, "root:!:0:0", string(content), "the file of the node keeps its content")

	info, err := os.Stat(s.node)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the file of the node keeps its mode")

	st := info.Sys().(*syscall.Stat_t)
	assert.EqualValues(t, os.Getuid(), st.Uid, "the file of the node keeps its owner")
}

// The name of a file entry is free once what stood there is taken away, and
// the tenant of the destination can put something under it again before the
// file is created: a FIFO the run would wait on, or a hard link to a file of
// the node it would write into. The file is created anew or not at all.
func TestExtractTree_NameTakenBeforeTheFileIsCreated(t *testing.T) {
	t.Parallel()

	for name, put := range map[string]func(t *testing.T, s treeStand, path string){
		"fifo": func(t *testing.T, _ treeStand, path string) {
			t.Helper()

			require.NoError(t, syscall.Mkfifo(path, 0o666))
		},
		"hard_link_to_a_file_of_the_node": func(t *testing.T, s treeStand, path string) {
			t.Helper()

			require.NoError(t, os.Link(s.node, path))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenTreeStand(t)
			require.NoError(t, os.WriteFile(filepath.Join(stand.dir, "engine.so"), []byte("old"), 0o644))

			opts := TreeOptions{hook: func(at hookPoint, target string) {
				if at == roomMade && target == "engine.so" {
					put(t, stand, filepath.Join(stand.dir, "engine.so"))
				}
			}}

			res, err := stand.extract(t, opts, tarEntry{name: "engine.so", body: "ELF", mode: 0o755})

			require.Error(t, err)
			assert.Contains(t, err.Error(), "something was put under its name meanwhile")
			assert.Nil(t, res)
			stand.assertNodeUntouched(t)
		})
	}
}

// Once a file is written, its name is the tenant's again. The mode and the
// owner are given to the file itself, not to what stands under its name.
func TestExtractTree_NameReplacedAfterTheFileIsWritten(t *testing.T) {
	t.Parallel()

	stand := givenTreeStand(t)

	opts := TreeOptions{hook: func(at hookPoint, target string) {
		if at != fileWritten || target != "engine.so" {
			return
		}

		path := filepath.Join(stand.dir, "engine.so")
		require.NoError(t, os.Remove(path))
		require.NoError(t, os.Link(stand.node, path))
	}}

	_, err := stand.extract(t, opts, tarEntry{name: "engine.so", body: "ELF", mode: 0o755})
	require.NoError(t, err)

	stand.assertNodeUntouched(t)
}

// A hardlink entry is a copy of a file the archive stored before. What stands
// under the name of that file is read only when it is such a file: a regular
// one, reached without following a symlink, known by no other name.
func TestExtractTree_HardlinkTargetIsNoFileOfTheArchive(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		prepare func(t *testing.T, s treeStand)
		entries []tarEntry
		wantErr error
		want    string
	}{
		{
			name: "target_is_a_symlink_of_the_archive",
			entries: []tarEntry{
				{name: "engine.so", body: "ELF"},
				{name: "engine.link", typeflag: tar.TypeSymlink, linkname: "engine.so"},
			},
			wantErr: fsutil.ErrSymlinkInPath,
		},
		{
			name: "target_lies_below_a_symlink_of_the_archive",
			entries: []tarEntry{
				{name: "bin/", typeflag: tar.TypeDir, mode: 0o755},
				{name: "bin/engine.so", body: "ELF"},
				{name: "lib", typeflag: tar.TypeSymlink, linkname: "bin"},
			},
			wantErr: fsutil.ErrSymlinkInPath,
		},
		{
			name: "target_is_a_fifo_of_the_server",
			prepare: func(t *testing.T, s treeStand) {
				t.Helper()

				require.NoError(t, syscall.Mkfifo(filepath.Join(s.dir, "engine.so"), 0o666))
			},
			want: "is not a regular file",
		},
		{
			name: "target_is_a_hard_link_to_a_file_of_the_node",
			prepare: func(t *testing.T, s treeStand) {
				t.Helper()

				require.NoError(t, os.Link(s.node, filepath.Join(s.dir, "engine.so")))
			},
			want: "has more names than one",
		},
	}

	targets := map[string]string{
		"target_is_a_symlink_of_the_archive":          "engine.link",
		"target_lies_below_a_symlink_of_the_archive":  "lib/engine.so",
		"target_is_a_fifo_of_the_server":              "engine.so",
		"target_is_a_hard_link_to_a_file_of_the_node": "engine.so",
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stand := givenTreeStand(t)
			if tt.prepare != nil {
				tt.prepare(t, stand)
			}

			entries := slices.Concat(tt.entries, []tarEntry{{
				name: "engine_copy.so", typeflag: tar.TypeLink, mode: 0o755, linkname: targets[tt.name],
			}})

			res, err := stand.extract(t, TreeOptions{}, entries...)

			require.Error(t, err)
			assert.Nil(t, res)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				assert.Contains(t, err.Error(), tt.want)
			}

			assert.NoFileExists(t, filepath.Join(stand.dir, "engine_copy.so"))
			stand.assertNodeUntouched(t)
		})
	}
}

// The times of a file go to the file written, whatever its name leads to by
// then: the name is the tenant's to put a link to a file of the node under.
func TestExtractTree_TimesGoToTheFileWritten(t *testing.T) {
	t.Parallel()

	stand := givenTreeStand(t)
	nodeTime := modTime(t, stand.node)
	written := filepath.Join(stand.dir, "written.so")

	opts := TreeOptions{hook: func(at hookPoint, target string) {
		if at != fileWritten || target != "engine.so" {
			return
		}

		path := filepath.Join(stand.dir, "engine.so")
		require.NoError(t, os.Link(path, written))
		require.NoError(t, os.Remove(path))
		require.NoError(t, os.Link(stand.node, path))
	}}

	recorded := time.Date(2004, time.March, 4, 5, 6, 7, 0, time.UTC)
	archive := buildTimedTarGz(t, []timedEntry{
		{name: "engine.so", typeflag: tar.TypeReg, body: "ELF", modified: recorded},
	})

	_, err := ExtractTree(context.Background(), openArchive(t, archive), "game.tar.gz", stand.root, opts)
	require.NoError(t, err)

	assert.True(t, recorded.Equal(modTime(t, written)), "the file written has the time of its entry")
	assert.True(t, nodeTime.Equal(modTime(t, stand.node)), "the file of the node keeps its time")
	stand.assertNodeUntouched(t)
}

// A directory is given its times through a descriptor of its own: a symlink the
// tenant put in its place leads to no file that would take them.
func TestSetDirTimes_NoFileTakesTheTimesOfADirectory(t *testing.T) {
	t.Parallel()

	stand := givenTreeStand(t)
	require.NoError(t, os.Link(stand.node, filepath.Join(stand.dir, "x")))
	require.NoError(t, os.Symlink("x", filepath.Join(stand.dir, "maps")))
	require.NoError(t, os.Mkdir(filepath.Join(stand.dir, "cstrike"), 0o755))

	nodeTime := modTime(t, stand.node)
	recorded := time.Date(2003, time.March, 4, 5, 6, 7, 0, time.UTC)
	times := entryTimes{access: recorded, modified: recorded}

	require.ErrorIs(t, setDirTimes(stand.root, "maps", times), syscall.ENOTDIR)
	assert.True(t, nodeTime.Equal(modTime(t, stand.node)), "the file of the node keeps its time")

	require.NoError(t, setDirTimes(stand.root, "cstrike", times))
	assert.True(t, recorded.Equal(modTime(t, filepath.Join(stand.dir, "cstrike"))))
}

// A hardlink entry copies the file the run stored under its target, also one
// only its owner may read that is not the game server user's: unpacked with no
// owner asked for, the files of a root daemon are root's.
func TestExtractTree_HardlinkToAPrivateFileOfTheArchive(t *testing.T) {
	t.Parallel()

	stand := givenTreeStand(t)
	if os.Geteuid() == 0 {
		require.NoError(t, os.Chown(stand.dir, testTenant, testTenant))
	}

	archive := openArchive(t, buildTarGz(t, []tarEntry{
		{name: "server.key", body: "key", mode: 0o600},
		{name: "server_copy.key", typeflag: tar.TypeLink, mode: 0o600, linkname: "server.key"},
	}))

	res, err := ExtractTree(context.Background(), archive, "game.tar.gz", stand.root, TreeOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), res.FilesProcessed)
	assertRegularFile(t, filepath.Join(stand.dir, "server_copy.key"), "key", 0o600)
}

// The name of a file of the node the tenant gave it is the only one left of
// that file once the node puts a new file in place of its own, as it does with
// /etc/shadow on every change of a user. A hardlink entry copies nothing from
// it for the tenant to read.
func TestExtractTreeAsRoot_HardlinkTargetLeftWithTheTenantsNameOnly(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("a file of the node only root may read is made by root")
	}

	t.Parallel()

	stand := givenTreeStand(t)
	require.NoError(t, os.Chown(stand.dir, testTenant, testTenant))
	require.NoError(t, os.Link(stand.node, filepath.Join(stand.dir, "engine.so")))

	old, err := os.Open(stand.node)
	require.NoError(t, err)
	t.Cleanup(func() { _ = old.Close() })

	require.NoError(t, os.WriteFile(stand.node+"+", []byte("root:$6$changed:0:0"), 0o600))
	require.NoError(t, os.Rename(stand.node+"+", stand.node))

	res, err := stand.extract(t, TreeOptions{}, tarEntry{
		name: "engine_copy.so", typeflag: tar.TypeLink, mode: 0o755, linkname: "engine.so",
	})

	require.Error(t, err)
	assert.Nil(t, res)
	require.ErrorIs(t, err, fsutil.ErrForeignFile)
	assert.NoFileExists(t, filepath.Join(stand.dir, "engine_copy.so"))

	content := make([]byte, 64)
	n, _ := old.ReadAt(content, 0)
	assert.Equal(t, "root:!:0:0", string(content[:n]), "the file of the node keeps its content")
}
