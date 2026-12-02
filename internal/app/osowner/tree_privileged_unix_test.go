//go:build linux || darwin

package osowner

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// privilegedFile writes, as root, a file of uid at name with mode, which a
// hand-over is not told it wrote. The mode is set after the owner: a chown
// takes the set-user-ID and the set-group-ID bits away.
func privilegedFile(t *testing.T, name string, uid int, mode os.FileMode) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o755))
	require.NoError(t, os.WriteFile(name, []byte("#!/bin/sh\nid\n"), 0o755))
	require.NoError(t, os.Chown(name, uid, uid))
	require.NoError(t, os.Chmod(name, mode))
}

// removedNames returns the names of the entries taken away from the tree.
func removedNames(report Report) []string {
	var names []string

	for _, entry := range report.Skipped {
		if entry.Removed {
			names = append(names, entry.Name)
		}
	}

	return names
}

// A file of another user the hand-over leaves as it is would keep its mode in
// a directory of the user it hands the tree to, who could run it from then on:
// one of root's that is set-user-ID in a directory only root could enter
// before is root for the user. Where hard links are not protected, such a file
// is not given away, and is removed instead. Where they are, it is given away,
// and runs with the rights of the user alone: the chown takes its set-user-ID
// bit.
func TestChownTreeAsRoot_SetUserIDFileOfRootWithOneName(t *testing.T) {
	requireRoot(t)

	for _, protected := range []bool{false, true} {
		t.Run(fmt.Sprintf("protected=%t", protected), func(t *testing.T) {
			tree := t.TempDir()
			locked := filepath.Join(tree, "locked")
			require.NoError(t, os.Mkdir(locked, 0o700))

			su := filepath.Join(locked, "su")
			privilegedFile(t, su, 0, 0o755|os.ModeSetuid)

			skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, Handover{HardLinksProtected: protected})
			require.NoError(t, err)

			assert.Equal(t, ownership{uid: testOwner, gid: testOwner, mode: os.ModeDir | 0o700}, ownershipOf(t, locked))

			if protected {
				assert.Empty(t, skipped)
				assert.Equal(t, ownership{uid: testOwner, gid: testOwner, mode: 0o755}, ownershipOf(t, su))

				return
			}

			assert.NoFileExists(t, su)
			assert.Equal(t, []Skipped{{
				Name: "locked/su", Reason: removedReason("it is set-user-ID", reasonNotWritten), Removed: true,
			}}, skipped.Skipped)
			assert.Contains(t, skipped.Skipped[0].Reason, "only this name of it is removed")
		})
	}
}

// A set-user-ID file with more names than one in the tree, or with another
// outside of it, is no file to change: its mode and owner are those of every
// name it has. Its name in the tree is removed, and the file stays as it is
// under any other. Where hard links are protected, the name left in the tree
// once the other is removed is the only one of the file, which is given away
// and loses the set-user-ID bit.
func TestChownTreeAsRoot_SetUserIDFileWithMoreNames(t *testing.T) {
	requireRoot(t)

	for _, protected := range []bool{false, true} {
		t.Run(fmt.Sprintf("protected=%t", protected), func(t *testing.T) {
			base := t.TempDir()
			tree := filepath.Join(base, "tree")
			require.NoError(t, os.Mkdir(tree, 0o755))

			node := filepath.Join(base, "su")
			privilegedFile(t, node, 0, 0o755|os.ModeSetuid)
			require.NoError(t, os.Mkdir(filepath.Join(tree, "bin"), 0o700))
			require.NoError(t, os.Link(node, filepath.Join(tree, "bin", "su")))

			ping := filepath.Join(tree, "a", "ping")
			privilegedFile(t, ping, 0, 0o755|os.ModeSetuid)
			require.NoError(t, os.Mkdir(filepath.Join(tree, "b"), 0o700))
			require.NoError(t, os.Link(ping, filepath.Join(tree, "b", "ping")))

			skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, Handover{HardLinksProtected: protected})
			require.NoError(t, err)

			assert.Equal(t, ownership{uid: 0, gid: 0, mode: 0o755 | os.ModeSetuid}, ownershipOf(t, node),
				"the file of the node keeps its owner and its mode")
			assert.NoFileExists(t, filepath.Join(tree, "bin", "su"))

			var left []string

			for _, name := range []string{"a/ping", "b/ping"} {
				if _, err := os.Lstat(filepath.Join(tree, filepath.FromSlash(name))); err == nil {
					left = append(left, name)
				}
			}

			if !protected {
				assert.Empty(t, left)
				assert.ElementsMatch(t, []string{"bin/su", "a/ping", "b/ping"}, removedNames(skipped))

				return
			}

			require.Len(t, left, 1)
			assert.Equal(t, ownership{uid: testOwner, gid: testOwner, mode: 0o755},
				ownershipOf(t, filepath.Join(tree, filepath.FromSlash(left[0]))))

			removed := "a/ping"
			if left[0] == "a/ping" {
				removed = "b/ping"
			}

			assert.ElementsMatch(t, []string{"bin/su", removed}, removedNames(skipped))

			for _, entry := range skipped.Skipped {
				assert.Equal(t, removedReason("it is set-user-ID", reasonHardLinked), entry.Reason, entry.Name)
			}
		})
	}
}

// What a file runs with beyond the rights of whoever runs it decides whether a
// file the hand-over leaves as it is goes: set-user-ID, whoever it belongs to,
// and set-group-ID where its group may run it. A file set-group-ID that its
// group may not run, which Linux takes for one to lock, runs with nothing more,
// and stays as any other. Where hard links are protected, each of them has one
// name and is given away, without the set-user-ID bit, and without the
// set-group-ID one where its group may run it.
func TestChownTreeAsRoot_PrivilegedFilesLeftAloneAreRemoved(t *testing.T) {
	requireRoot(t)

	tests := map[string]struct {
		uid  int
		mode os.FileMode
		// privilege is what the file runs with, nothing for one that stays.
		privilege string
	}{
		"set_user_id_of_root":                {mode: 0o755 | os.ModeSetuid, privilege: "it is set-user-ID"},
		"set_user_id_of_another_user":        {uid: 4242, mode: 0o755 | os.ModeSetuid, privilege: "it is set-user-ID"},
		"set_group_id_with_group_execute":    {mode: 0o755 | os.ModeSetgid, privilege: "it is set-group-ID"},
		"set_group_id_without_group_execute": {mode: 0o644 | os.ModeSetgid},
		"without_privileges":                 {mode: 0o755},
	}

	for _, protected := range []bool{false, true} {
		for name, tt := range tests {
			t.Run(fmt.Sprintf("protected=%t/%s", protected, name), func(t *testing.T) {
				tree := t.TempDir()
				file := filepath.Join(tree, "locked", "game")
				privilegedFile(t, file, tt.uid, tt.mode)
				require.NoError(t, os.Chmod(filepath.Dir(file), 0o700))

				skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, Handover{HardLinksProtected: protected})
				require.NoError(t, err)

				assert.Equal(t, testOwner, ownershipOf(t, filepath.Dir(file)).uid)

				switch {
				case protected:
					assert.Empty(t, skipped)

					got := ownershipOf(t, file)
					assert.Equal(t, testOwner, got.uid)
					assert.Equal(t, tt.mode.Perm(), got.mode.Perm())
					assert.Zero(t, got.mode&os.ModeSetuid, "the chown takes the set-user-ID bit")

					if tt.privilege != "" {
						assert.Zero(t, got.mode&os.ModeSetgid, "the chown takes the set-group-ID bit")
					}
				case tt.privilege == "":
					assert.Equal(t, []Skipped{{Name: "locked/game", Reason: reasonNotWritten}}, skipped.Skipped)
					assert.Equal(t, ownership{uid: tt.uid, gid: tt.uid, mode: tt.mode}, ownershipOf(t, file))
				default:
					assert.NoFileExists(t, file)
					assert.Equal(t, []Skipped{{
						Name: "locked/game", Reason: removedReason(tt.privilege, reasonNotWritten), Removed: true,
					}}, skipped.Skipped)
				}
			})
		}
	}
}

// A file the hand-over gives away is the user's from then on, and runs with the
// rights of the user alone: the chown takes its set-user-ID and set-group-ID
// bits, whether the daemon wrote it or it was the user's already.
func TestChownTreeAsRoot_AFileGivenAwayLosesItsPrivileges(t *testing.T) {
	requireRoot(t)

	tree := t.TempDir()
	written := NewWritten()

	for name, mode := range map[string]os.FileMode{"suid": 0o755 | os.ModeSetuid, "sgid": 0o755 | os.ModeSetgid} {
		file := filepath.Join(tree, name)
		writeNoted(t, written, file)
		require.NoError(t, os.Chmod(file, mode))
	}

	privilegedFile(t, filepath.Join(tree, "own"), testOwner, 0o755|os.ModeSetuid)

	skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, Handover{Written: written})
	require.NoError(t, err)
	assert.Empty(t, skipped)

	for _, name := range []string{"suid", "sgid", "own"} {
		assert.Equal(t, ownership{uid: testOwner, gid: testOwner, mode: 0o755}, ownershipOf(t, filepath.Join(tree, name)), name)
	}
}

// A directory is given away after what it holds. A file in it that is not to
// stay is taken away while the directory is still root's: the user, who could
// rename the file elsewhere in its tree before, cannot reach it.
func TestChownTreeAsRoot_ADirectoryIsGivenAwayAfterWhatItHolds(t *testing.T) {
	requireRoot(t)

	tree := t.TempDir()
	locked := filepath.Join(tree, "locked")
	require.NoError(t, os.Mkdir(locked, 0o700))
	privilegedFile(t, filepath.Join(locked, "su"), 0, 0o755|os.ModeSetuid)

	var owners []int

	lookedAt = func(child string) {
		if child == "su" {
			owners = append(owners, ownershipOf(t, locked).uid, ownershipOf(t, tree).uid)
		}
	}
	t.Cleanup(func() { lookedAt = nil })

	skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, Handover{})
	require.NoError(t, err)

	assert.Equal(t, []int{0, 0}, owners, "the directories that hold it are root's while it is looked at")
	assert.Equal(t, []string{"locked/su"}, removedNames(skipped))
	assert.Equal(t, testOwner, ownershipOf(t, locked).uid)
	assert.Equal(t, testOwner, ownershipOf(t, tree).uid)
}

// A file is removed by the name it was looked at under only while that name
// still stands for it: what the user put in its place meanwhile is left as it
// is, and the file is reported as replaced.
func TestWalkTreeAsRoot_ANameReplacedBeforeItIsRemoved(t *testing.T) {
	requireRoot(t)

	base := t.TempDir()
	tree := filepath.Join(base, "tree")
	require.NoError(t, os.Mkdir(tree, 0o755))

	su := filepath.Join(tree, "su")
	privilegedFile(t, su, 0, 0o755|os.ModeSetuid)
	require.NoError(t, os.WriteFile(filepath.Join(base, "game"), []byte("game"), 0o644))

	skipped, err := walkTree(openRoot(t, tree), func(_ int, _ *unix.Stat_t, name *walkedPath) (verdict, error) {
		if name.String() != "su" {
			return verdict{}, nil
		}

		require.NoError(t, os.Rename(filepath.Join(base, "game"), su))

		return verdict{reason: "it is not to stay", remove: true}, nil
	})
	require.NoError(t, err)

	assert.Equal(t, []Skipped{{Name: "su", Reason: reasonReplaced}}, skipped.Skipped)

	content, err := os.ReadFile(su)
	require.NoError(t, err)
	assert.Equal(t, "game", string(content), "what stands under the name now stays")
}
