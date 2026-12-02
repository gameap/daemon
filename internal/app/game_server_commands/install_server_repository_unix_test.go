//go:build linux || darwin

package gameservercommands

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests of this file are about the local repository, which the daemon reads
// with its own privileges, and about the entries of a tree that are not handed
// to the game server user.

// givenLocalRepository lays out a local repository with an archive and a
// directory in it, in a directory named without the links of the node, and
// returns that directory.
func givenLocalRepository(t *testing.T) string {
	t.Helper()

	base := repositoryTempDir(t)
	repository := filepath.Join(base, "repository")

	archive, err := os.ReadFile(localRepositoryFixture(t, "game.tar.gz"))
	require.NoError(t, err)

	require.NoError(t, os.MkdirAll(filepath.Join(repository, "game"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repository, "game.tar.gz"), archive, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repository, "game", "server.cfg"), []byte("hostname"), 0o644))

	return base
}

// A local repository is read as root, by its path. Whoever can put a symlink on
// that path would have the daemon read, and hand to the game server, any file
// or directory of the node.
func TestInstallator_LocalRepositoryBehindASymlink(t *testing.T) {
	t.Parallel()

	rules := map[string]struct {
		rule func(path string) *installationRule
		name string
	}{
		"archive":   {rule: localArchiveRule, name: "game.tar.gz"},
		"directory": {rule: localDirectoryRule, name: "game"},
	}

	links := map[string]func(t *testing.T, base, name string) string{
		"repository_is_a_link": func(t *testing.T, base, name string) string {
			t.Helper()

			link := filepath.Join(base, "linked-"+name)
			require.NoError(t, os.Symlink(filepath.Join(base, "repository", name), link))

			return link
		},
		"link_on_the_way": func(t *testing.T, base, name string) string {
			t.Helper()

			require.NoError(t, os.Symlink("repository", filepath.Join(base, "linked")))

			return filepath.Join(base, "linked", name)
		},
	}

	for ruleName, rule := range rules {
		for linkName, link := range links {
			t.Run(ruleName+"/"+linkName, func(t *testing.T) {
				t.Parallel()

				stand := givenInstallStand(t)
				base := givenLocalRepository(t)

				err := stand.install("installer", rule.rule(link(t, base, rule.name)))

				require.Error(t, err)
				assert.Contains(t, err.Error(), "configure the path with its symlinks resolved")
				assert.Equal(t, 1, strings.Count(err.Error(), "symlinks are not followed on the way to it"), err.Error())
				assert.Contains(t, stand.output.String(), "symlinks are not followed on the way to it")

				entries, err := os.ReadDir(stand.serverDir)
				require.NoError(t, err)
				assert.Empty(t, entries, "nothing is installed from behind the link")
			})
		}
	}
}

// A local repository behind a link of the node, such as /srv on an OSTree
// system, is one more source that failed: the installation goes on to the next
// one, and only its output tells that the repository was passed over.
func TestInstallator_LocalRepositoryBehindALinkOfTheNodeFallsThrough(t *testing.T) {
	t.Parallel()

	for kind := range installatorKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()

			stand := givenInstallStand(t)
			base := repositoryTempDir(t)

			archive, err := os.ReadFile(localRepositoryFixture(t, "game.tar.gz"))
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Join(base, "var", "srv", "repository"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(base, "var", "srv", "repository", "game.tar.gz"), archive, 0o644))
			require.NoError(t, os.Symlink(filepath.Join("var", "srv"), filepath.Join(base, "srv")))

			remote := givenRemoteRepository(t, filepath.Dir(localRepositoryFixture(t, "game.zip")))

			err = stand.install(
				kind,
				localArchiveRule(filepath.Join(base, "srv", "repository", "game.tar.gz")),
				remoteRule(remote+"/game.zip"),
			)

			require.NoError(t, err, stand.output.String())
			assert.Contains(t, stand.output.String(), `"srv" is a symlink on the way to`)
			assert.Contains(t, stand.output.String(), "symlinks are not followed on the way to it")
			assert.FileExists(t, filepath.Join(stand.serverDir, "game_file_from_zip"))
			assert.NoFileExists(t, filepath.Join(stand.serverDir, "game_file_from_tar_gz"))
		})
	}
}

// A repository that cannot be opened for any other reason is not taken for one
// behind a symlink.
func TestInstallator_LocalRepositoryThatIsNotThere(t *testing.T) {
	t.Parallel()

	for name, rule := range map[string]*installationRule{
		"archive":   localArchiveRule(filepath.Join(repositoryTempDir(t), "absent", "game.tar.gz")),
		"directory": localDirectoryRule(filepath.Join(repositoryTempDir(t), "absent", "game")),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenInstallStand(t)

			err := stand.install("installer", rule)

			require.Error(t, err)
			require.ErrorIs(t, err, os.ErrNotExist)
			assert.Contains(t, err.Error(), "failed to open the local repository "+map[string]string{
				"archive": "file", "directory": "directory",
			}[name]+` "`+rule.SourceValue+`"`)
			assert.NotContains(t, err.Error(), "symlink")
		})
	}
}

// The same repositories, named without the link, are installed from.
func TestInstallator_LocalRepositoryWithoutSymlinks(t *testing.T) {
	t.Parallel()

	stand := givenInstallStand(t)
	base := givenLocalRepository(t)

	require.NoError(t, stand.install("installer", localArchiveRule(filepath.Join(base, "repository", "game.tar.gz"))))
	assertInstalledFile(t, filepath.Join(stand.serverDir, "game_file_from_tar_gz"), "game_file_from_tar_gz\n", 0o644)

	require.NoError(t, stand.install("updater", localDirectoryRule(filepath.Join(base, "repository", "game"))))
	assertInstalledFile(t, filepath.Join(stand.serverDir, "server.cfg"), "hostname", 0o644)

	assert.NotContains(t, stand.output.String(), "Warning")
}

func TestNonRootChanger_UserDirectory(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("the directories of root are no directories of another user")
	}

	repository := filepath.Join(repositoryTempDir(t), "repository")
	require.NoError(t, os.Mkdir(repository, 0o755))

	dir, how, found := nonRootChanger(repository)

	require.True(t, found)
	assert.Equal(t, "belongs to the user with uid "+strconv.Itoa(os.Geteuid()), how)
	assert.Contains(t, repository, dir, "the directory is one on the way to the repository")
}

func TestNonRootChangerAsRoot(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("the directories of a repository belong to root only where root creates them")
	}

	tests := []struct {
		name string
		// prepare changes the repository at base/repository, and returns the
		// path to look at.
		prepare func(t *testing.T, base string) string
		wantDir string
		wantHow string
	}{
		{
			name: "directories_of_root",
			prepare: func(_ *testing.T, base string) string {
				return filepath.Join(base, "repository")
			},
		},
		{
			name: "repository_writable_by_everyone",
			prepare: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Chmod(filepath.Join(base, "repository"), 0o777))

				return filepath.Join(base, "repository", "game.tar.gz")
			},
			wantDir: "repository",
			wantHow: "is writable by every user",
		},
		{
			name: "archive_of_another_user",
			prepare: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Chown(filepath.Join(base, "repository", "game.tar.gz"), 1001, 0))

				return filepath.Join(base, "repository", "game.tar.gz")
			},
			wantDir: "repository/game.tar.gz",
			wantHow: "belongs to the user with uid 1001",
		},
		{
			name: "repository_writable_by_a_group_of_users",
			prepare: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Chown(filepath.Join(base, "repository"), 0, 1001))
				require.NoError(t, os.Chmod(filepath.Join(base, "repository"), 0o775))

				return filepath.Join(base, "repository", "game")
			},
			wantDir: "repository",
			wantHow: "is writable by the group with gid 1001",
		},
		{
			name: "repository_writable_by_the_group_of_root",
			prepare: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Chmod(filepath.Join(base, "repository"), 0o775))

				return filepath.Join(base, "repository", "game")
			},
		},
		{
			name: "sticky_directory_on_the_way",
			prepare: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Chmod(base, 0o777|os.ModeSticky))

				return filepath.Join(base, "repository")
			},
		},
		{
			name: "sticky_repository",
			prepare: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Chmod(filepath.Join(base, "repository"), 0o777|os.ModeSticky))

				return filepath.Join(base, "repository")
			},
			wantDir: "repository",
			wantHow: "is writable by every user",
		},
		{
			name: "link_on_the_way_is_left_to_the_open",
			prepare: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Chmod(filepath.Join(base, "repository"), 0o777))
				require.NoError(t, os.Symlink("repository", filepath.Join(base, "linked")))

				return filepath.Join(base, "linked", "game.tar.gz")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			base := givenLocalRepository(t)

			dir, how, found := nonRootChanger(tt.prepare(t, base))

			if tt.wantHow == "" {
				assert.False(t, found, "%s %s", dir, how)

				return
			}

			require.True(t, found)
			assert.Equal(t, filepath.Join(base, filepath.FromSlash(tt.wantDir)), dir)
			assert.Equal(t, tt.wantHow, how)
		})
	}
}

func TestInstallatorAsRoot_WarnsOfALocalRepositoryOthersCanChange(t *testing.T) {
	t.Parallel()

	for ruleName, rule := range map[string]func(base string) *installationRule{
		"archive": func(base string) *installationRule {
			return localArchiveRule(filepath.Join(base, "repository", "game.tar.gz"))
		},
		"directory": func(base string) *installationRule {
			return localDirectoryRule(filepath.Join(base, "repository", "game"))
		},
	} {
		t.Run(ruleName, func(t *testing.T) {
			t.Parallel()

			stand := givenInstallStand(t)
			requireRootAndTenant(t, stand)

			base := givenLocalRepository(t)
			require.NoError(t, os.Chown(filepath.Join(base, "repository"), 1001, 1001))

			err := stand.install("installer", rule(base))

			require.NoError(t, err)
			assert.Contains(
				t, stand.output.String(),
				"Warning: local repository "+filepath.Join(base, "repository")+"/"+
					map[string]string{"archive": "game.tar.gz", "directory": "game"}[ruleName]+
					" can be changed by a user other than root, "+filepath.Join(base, "repository")+
					" belongs to the user with uid 1001",
			)
		})
	}
}

// With fs.protected_hardlinks off, a tenant can give a file of the node a name
// in the server directory. The installation does not hand that file to the
// game server user, and says so.
func TestInstallatorAsRoot_HardLinkInTheServerDirIsLeftAlone(t *testing.T) {
	t.Parallel()

	stand := givenInstallStand(t)
	uid, gid := requireRootAndTenant(t, stand)
	stand.handOver(t, uid, gid)

	require.NoError(t, os.Link(stand.secret, filepath.Join(stand.serverDir, "linked.cfg")))

	err := stand.install("updater", localArchiveRule(localRepositoryFixture(t, "game.tar.gz")))

	require.NoError(t, err)
	stand.assertOutsideUntouched(t)
	assert.Zero(t, ownershipOf(t, stand.secret).uid, "the file of the node stays root's")
	assert.Zero(t, ownershipOf(t, stand.secret).gid, "the file of the node stays root's")
	assert.Contains(
		t, stand.output.String(),
		`Warning: "linked.cfg" in the server directory was not given to gameap-user: it has more names than this one`,
	)
	assert.Equal(t, uid, ownershipOf(t, filepath.Join(stand.serverDir, "game_file_from_tar_gz")).uid)
}

// The same for the steamcmd directory, which the group of the game servers can
// write to: a file of the node given a name in it is not shared with them.
func TestInstallatorAsRoot_HardLinkInTheSteamCMDDirIsLeftAlone(t *testing.T) {
	t.Parallel()

	stand := givenInstallStand(t)
	requireRootAndTenant(t, stand)
	stand.resolveLinks(t)

	stand.cfg.SteamCMDPath = filepath.Join(stand.cfg.WorkPath, "steamcmd")
	require.NoError(t, os.Mkdir(stand.cfg.SteamCMDPath, 0o755))
	require.NoError(t, os.Link(stand.secret, filepath.Join(stand.cfg.SteamCMDPath, "linked.cfg")))

	before := ownershipOf(t, stand.secret)

	err := stand.install("installer", steamRule())

	require.NoError(t, err)
	stand.assertOutsideUntouched(t)
	assert.Equal(t, before, ownershipOf(t, stand.secret), "the file of the node keeps its group and mode")
	assert.Contains(
		t, stand.output.String(),
		`Warning: "linked.cfg" in the steamcmd directory `+stand.cfg.SteamCMDPath+
			" was not shared with the game server group: it has more names than this one",
	)
}
