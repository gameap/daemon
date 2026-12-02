//go:build linux || darwin

package archive

import (
	"archive/tar"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The mode a tar has for the destination itself is told to DestMode, each
// time the tar lists it, and the destination is not given it, neither while
// the archive is unpacked nor once it is through. An installation that hands
// the tree over afterwards gives the mode then: a server directory that an
// installation container left locked to root stays closed to the other users
// of the node meanwhile, although the archive opens it. Without DestMode the
// destination takes the mode as soon as the tar lists it.
func TestExtractTree_DestModeIsToldInsteadOfGiven(t *testing.T) {
	t.Parallel()

	entries := []tarEntry{
		{name: "./", typeflag: tar.TypeDir, mode: 0o755},
		{name: "./hlds_run", body: "#!/bin/sh", mode: 0o755},
		{name: "./", typeflag: tar.TypeDir, mode: 0o750},
		{name: "./cstrike/server.cfg", body: "hostname"},
	}

	destModes := map[string]bool{"told": true, "given": false}

	for name, told := range destModes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenTreeStand(t)
			require.NoError(t, os.Chmod(stand.dir, 0o700))

			var (
				modes   []os.FileMode
				written = map[string]os.FileMode{}
			)

			opts := TreeOptions{hook: func(at hookPoint, target string) {
				if at != fileWritten {
					return
				}

				info, err := os.Stat(stand.dir)
				require.NoError(t, err)

				written[target] = info.Mode().Perm()
			}}

			if told {
				opts.DestMode = func(perm os.FileMode) { modes = append(modes, perm) }
			}

			_, err := stand.extract(t, opts, entries...)
			require.NoError(t, err)

			info, err := os.Stat(stand.dir)
			require.NoError(t, err)

			if !told {
				assert.Equal(t, map[string]os.FileMode{"hlds_run": 0o755, "cstrike/server.cfg": 0o750}, written)
				assert.Equal(t, os.FileMode(0o750), info.Mode().Perm(), "the mode the tar lists it with last")

				return
			}

			assert.Equal(t, []os.FileMode{0o755, 0o750}, modes)
			assert.Equal(t, map[string]os.FileMode{"hlds_run": 0o700, "cstrike/server.cfg": 0o700}, written,
				"the destination keeps its mode while the archive is unpacked into it")
			assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "the destination keeps its mode once it is through")
		})
	}
}

// A directory entry that is the destination under another name, through a
// symlink the tree holds, one the archive makes or one on the way back up, is
// an entry for the destination as well: its mode is told, and the
// destination keeps its mode and its owner while the archive is unpacked into
// it and once it is through. A destination locked to root that an
// installation container left with a link to itself in it stays closed so.
func TestExtractTree_DestModeIsToldForTheDestinationUnderAnotherName(t *testing.T) {
	t.Parallel()

	ways := map[string]struct {
		plant   func(t *testing.T, dir string)
		entries []tarEntry
	}{
		"symlink_of_the_tree": {
			plant: func(t *testing.T, dir string) {
				t.Helper()

				require.NoError(t, os.Symlink(".", filepath.Join(dir, "cstrike")))
			},
			entries: []tarEntry{
				{name: "./", typeflag: tar.TypeDir, mode: 0o755},
				{name: "./cstrike/", typeflag: tar.TypeDir, mode: 0o750},
				{name: "./cstrike/server.cfg", body: "hostname"},
			},
		},
		"symlink_the_archive_makes": {
			entries: []tarEntry{
				{name: "./", typeflag: tar.TypeDir, mode: 0o755},
				{name: "./cstrike", typeflag: tar.TypeSymlink, linkname: "."},
				{name: "./cstrike/", typeflag: tar.TypeDir, mode: 0o750},
				{name: "./cstrike/server.cfg", body: "hostname"},
			},
		},
		"symlink_back_up": {
			plant: func(t *testing.T, dir string) {
				t.Helper()

				require.NoError(t, os.Mkdir(filepath.Join(dir, "cstrike"), 0o755))
				require.NoError(t, os.Symlink("..", filepath.Join(dir, "cstrike", "up")))
			},
			entries: []tarEntry{
				{name: "./", typeflag: tar.TypeDir, mode: 0o755},
				{name: "./cstrike/up/", typeflag: tar.TypeDir, mode: 0o750},
				{name: "./cstrike/up/server.cfg", body: "hostname"},
			},
		},
	}

	for name, way := range ways {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenTreeStand(t)
			if way.plant != nil {
				way.plant(t, stand.dir)
			}
			require.NoError(t, os.Chmod(stand.dir, 0o700))

			var (
				modes   []os.FileMode
				written []os.FileMode
			)

			_, err := stand.extract(t, TreeOptions{
				DestMode: func(perm os.FileMode) { modes = append(modes, perm) },
				hook: func(at hookPoint, _ string) {
					if at != fileWritten {
						return
					}

					info, err := os.Stat(stand.dir)
					require.NoError(t, err)

					written = append(written, info.Mode().Perm())
				},
			}, way.entries...)
			require.NoError(t, err)

			assert.Equal(t, []os.FileMode{0o755, 0o750}, modes, "the destination under another name is told")
			assert.Equal(t, []os.FileMode{0o700}, written,
				"the destination keeps its mode while the archive is unpacked into it")

			info, err := os.Stat(stand.dir)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "the destination keeps its mode once it is through")
			assert.EqualValues(t, os.Getuid(), info.Sys().(*syscall.Stat_t).Uid, "the destination keeps its owner")

			content, err := os.ReadFile(filepath.Join(stand.dir, "server.cfg"))
			require.NoError(t, err)
			assert.Equal(t, "hostname", string(content))
		})
	}
}

// A destination its owner may not write into, as one an earlier tar listed
// with 0555, is opened to its owner alone for the run once the tar lists it:
// a daemon that is not root could not unpack into it otherwise. It takes its
// mode back once the run is through, also where the run fails, and the mode
// the tar has for it is told, for the caller to give.
func TestExtractTree_DestModeOpensADestinationClosedToItsOwnerForTheRun(t *testing.T) {
	t.Parallel()

	runs := map[string]struct {
		entries []tarEntry
		fails   bool
	}{
		"that_goes_through": {
			entries: []tarEntry{
				{name: "./", typeflag: tar.TypeDir, mode: 0o555},
				{name: "./hlds_run", body: "#!/bin/sh", mode: 0o755},
			},
		},
		"that_fails": {
			entries: []tarEntry{
				{name: "./", typeflag: tar.TypeDir, mode: 0o555},
				{name: "./hlds_run", body: "#!/bin/sh", mode: 0o755},
				{name: "./cstrike/", typeflag: tar.TypeDir},
				{name: "./cstrike", body: "a file where a directory stands"},
			},
			fails: true,
		},
	}

	modes := map[string]os.FileMode{
		"0555":         0o555,
		"0555_setgid":  0o555 | os.ModeSetgid,
		"0500_private": 0o500,
	}

	for runName, run := range runs {
		for modeName, mode := range modes {
			t.Run(runName+"/"+modeName, func(t *testing.T) {
				t.Parallel()

				stand := givenTreeStand(t)
				t.Cleanup(func() { _ = os.Chmod(stand.dir, 0o755) })

				require.NoError(t, os.Chmod(stand.dir, mode))

				before, err := os.Stat(stand.dir)
				require.NoError(t, err)

				if before.Mode()&os.ModeSetgid != mode&os.ModeSetgid {
					t.Skip("the set-group-ID bit of a directory is not kept for this user here")
				}

				var (
					told    []os.FileMode
					written []os.FileMode
				)

				_, err = stand.extract(t, TreeOptions{
					DestMode: func(perm os.FileMode) { told = append(told, perm) },
					hook: func(at hookPoint, _ string) {
						if at != fileWritten {
							return
						}

						info, err := os.Stat(stand.dir)
						require.NoError(t, err)

						written = append(written, info.Mode()&(os.ModePerm|os.ModeSetgid))
					},
				}, run.entries...)

				assert.Equal(t, []os.FileMode{0o555}, told)
				assert.Equal(t, []os.FileMode{mode | 0o700}, written,
					"the destination is open to its owner alone while the archive is unpacked into it")

				info, statErr := os.Stat(stand.dir)
				require.NoError(t, statErr)
				assert.Equal(t, mode, info.Mode()&(os.ModePerm|os.ModeSetgid),
					"the destination takes its mode back once the run is through")

				if !run.fails {
					require.NoError(t, err)

					content, err := os.ReadFile(filepath.Join(stand.dir, "hlds_run"))
					require.NoError(t, err)
					assert.Equal(t, "#!/bin/sh", string(content))

					return
				}

				require.Error(t, err)

				_, statErr = os.Lstat(filepath.Join(stand.dir, "hlds_run"))
				assert.ErrorIs(t, statErr, os.ErrNotExist, "a run that fails takes away what it created")
			})
		}
	}
}
