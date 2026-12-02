//go:build linux || darwin

package fsutil

import (
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testTenant = 54321

var longAgo = time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)

// tenantOwns gives names to the game server user. Run as anyone but root, the
// test user is that user. Root's files are never the game server's.
func tenantOwns(t *testing.T, names ...string) {
	t.Helper()

	if os.Geteuid() != 0 {
		return
	}

	for _, name := range names {
		require.NoError(t, os.Lchown(name, testTenant, testTenant))
	}
}

// givenTenantDir is a directory of the game server user holding server.cfg,
// which has a second name, second.cfg, both the tenant's own, a symlink to it,
// a directory, a FIFO and a file the daemon wrote for the tenant and gave to
// the game server user, which has a name only.
func givenTenantDir(t *testing.T) (dir string, root *os.Root) {
	t.Helper()

	dir = t.TempDir()

	cfg := filepath.Join(dir, "server.cfg")
	require.NoError(t, os.WriteFile(cfg, []byte("hostname own"), 0o644))
	require.NoError(t, os.Chtimes(cfg, longAgo, longAgo))
	require.NoError(t, os.Link(cfg, filepath.Join(dir, "second.cfg")))
	require.NoError(t, os.Symlink("server.cfg", filepath.Join(dir, "cfg-link")))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "logs"), 0o755))
	require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "console.log"), 0o666))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "map.bsp.tmp_1"), []byte("half"), 0o600))

	tenantOwns(t, dir, cfg, filepath.Join(dir, "cfg-link"), filepath.Join(dir, "logs"),
		filepath.Join(dir, "console.log"), filepath.Join(dir, "map.bsp.tmp_1"))

	return dir, openTestRoot(t, dir)
}

// leftWithTheTenantsNameOnly gives a file of the node, of owner and with mode,
// the name name in dir, as the tenant does with fs.protected_hardlinks off,
// and has the node put a new file in place of its own then, as it does with
// /etc/shadow on every change of a user. The name in dir is the only one left
// of the old file, which still holds what the one of the node did. The file
// returned is open at it.
func leftWithTheTenantsNameOnly(t *testing.T, dir, name string, owner int, mode os.FileMode) *os.File {
	t.Helper()

	node := filepath.Join(t.TempDir(), "shadow")
	require.NoError(t, os.WriteFile(node, []byte("root:!:0:0"), 0o600))
	require.NoError(t, os.Chown(node, owner, owner))
	require.NoError(t, os.Chmod(node, mode))
	require.NoError(t, os.Chtimes(node, longAgo, longAgo))
	require.NoError(t, os.Link(node, filepath.Join(dir, name)))

	old, err := os.Open(node)
	require.NoError(t, err)
	t.Cleanup(func() { _ = old.Close() })

	require.NoError(t, os.WriteFile(node+"+", []byte("root:$6$changed:0:0"), 0o600))
	require.NoError(t, os.Rename(node+"+", node))

	info, err := old.Stat()
	require.NoError(t, err)
	require.EqualValues(t, 1, info.Sys().(*syscall.Stat_t).Nlink, "the name in dir is the only one left")

	return old
}

type openFileState struct {
	content  string
	mode     os.FileMode
	uid, gid uint32
	mtime    time.Time
}

func stateOfOpen(t *testing.T, file *os.File) openFileState {
	t.Helper()

	info, err := file.Stat()
	require.NoError(t, err)

	content := make([]byte, info.Size())
	_, err = file.ReadAt(content, 0)
	require.NoError(t, err)

	st := info.Sys().(*syscall.Stat_t)

	return openFileState{content: string(content), mode: info.Mode(), uid: st.Uid, gid: st.Gid, mtime: info.ModTime()}
}

// withinSeconds runs op, which may not wait on a FIFO.
func withinSeconds(t *testing.T, op func()) {
	t.Helper()

	done := make(chan struct{})

	go func() {
		defer close(done)

		op()
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the operation waits on the FIFO")
	}
}

func TestOpenOwnFile(t *testing.T) {
	t.Parallel()

	_, root := givenTenantDir(t)

	for _, name := range []string{"server.cfg", "second.cfg", "cfg-link"} {
		file, info, err := OpenOwnFile(root, Tenant{}, name)
		require.NoError(t, err, name)

		content := make([]byte, 64)
		n, err := file.Read(content)
		require.NoError(t, err)
		assert.Equal(t, "hostname own", string(content[:n]), name)
		assert.EqualValues(t, n, info.Size())
		require.NoError(t, file.Close())
	}

	// The panel answers a directory asked for as a file with 400, and any
	// other entry that is no regular file with 403.
	for name, want := range map[string]struct {
		text   string
		status int
	}{
		"logs":        {`"logs" is a directory: not a regular file: operation not permitted`, http.StatusBadRequest},
		"console.log": {`"console.log" is a FIFO: not a regular file: operation not permitted`, http.StatusForbidden},
	} {
		withinSeconds(t, func() {
			file, _, err := OpenOwnFile(root, Tenant{}, name)
			require.ErrorIs(t, err, ErrNotRegularFile)
			assert.EqualError(t, err, want.text)
			assert.Equal(t, want.status, panelStatus(err.Error()))
			assert.Nil(t, file)
		})
	}

	_, _, err := OpenOwnFile(root, Tenant{}, "missing.cfg")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestOpenToAppend(t *testing.T) {
	t.Parallel()

	dir, root := givenTenantDir(t)

	file, info, err := OpenToAppend(root, Tenant{}, "map.bsp.tmp_1")
	require.NoError(t, err)
	assert.EqualValues(t, 4, info.Size())

	content := make([]byte, 8)
	n, err := file.Read(content)
	require.NoError(t, err)
	assert.Equal(t, "half", string(content[:n]))

	_, err = file.Write([]byte(" more"))
	require.NoError(t, err)
	require.NoError(t, file.Close())

	appended, err := os.ReadFile(filepath.Join(dir, "map.bsp.tmp_1"))
	require.NoError(t, err)
	assert.Equal(t, "half more", string(appended))

	// The daemon's own file has no other name, nor is it reached through a
	// symlink: its name is known to the tenant.
	for _, name := range []string{"server.cfg", "cfg-link", "logs", "console.log"} {
		withinSeconds(t, func() {
			file, _, err := OpenToAppend(root, Tenant{}, name)
			require.Error(t, err, name)
			assert.Nil(t, file)
		})
	}

	_, _, err = OpenToAppend(root, Tenant{}, "missing.bsp.tmp_1")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestChangeInRoot(t *testing.T) {
	t.Parallel()

	t.Run("mode", func(t *testing.T) {
		t.Parallel()

		dir, root := givenTenantDir(t)

		require.NoError(t, ChmodInRoot(root, Tenant{}, "cfg-link", 0o600))
		require.NoError(t, ChmodInRoot(root, Tenant{}, "logs", 0o700))

		assertMode(t, filepath.Join(dir, "server.cfg"), 0o600)
		assertMode(t, filepath.Join(dir, "logs"), 0o700)

		// A daemon that is not root cannot open its file of mode 0, and goes by
		// its name then.
		require.NoError(t, os.Chmod(filepath.Join(dir, "map.bsp.tmp_1"), 0))
		require.NoError(t, ChmodInRoot(root, Tenant{}, "map.bsp.tmp_1", 0o640))
		assertMode(t, filepath.Join(dir, "map.bsp.tmp_1"), 0o640)
	})

	t.Run("owner", func(t *testing.T) {
		t.Parallel()

		_, root := givenTenantDir(t)

		require.NoError(t, ChownInRoot(root, Tenant{}, "second.cfg", -1, os.Getgid()))
		require.NoError(t, ChownInRoot(root, Tenant{}, "logs", -1, os.Getgid()))
	})

	t.Run("times", func(t *testing.T) {
		t.Parallel()

		dir, root := givenTenantDir(t)
		require.NoError(t, os.Chtimes(filepath.Join(dir, "logs"), longAgo, longAgo))

		require.NoError(t, TouchInRoot(root, Tenant{}, "cfg-link"))
		require.NoError(t, TouchInRoot(root, Tenant{}, "logs"))

		for _, name := range []string{"server.cfg", "logs"} {
			info, err := os.Stat(filepath.Join(dir, name))
			require.NoError(t, err)
			assert.WithinDuration(t, time.Now(), info.ModTime(), time.Minute, name)
		}

		content, err := os.ReadFile(filepath.Join(dir, "server.cfg"))
		require.NoError(t, err)
		assert.Equal(t, "hostname own", string(content))
	})

	t.Run("times_of_a_file_not_there_yet", func(t *testing.T) {
		t.Parallel()

		dir, root := givenTenantDir(t)
		require.NoError(t, os.Symlink("logs/latest.log", filepath.Join(dir, "latest-link")))

		require.NoError(t, TouchInRoot(root, Tenant{}, "new.cfg"))
		require.NoError(t, TouchInRoot(root, Tenant{}, "latest-link"))

		for _, name := range []string{"new.cfg", "logs/latest.log"} {
			info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(name)))
			require.NoError(t, err, name)
			assert.True(t, info.Mode().IsRegular(), name)
			assert.Zero(t, info.Size(), name)
		}
	})

	t.Run("refused", func(t *testing.T) {
		t.Parallel()

		dir, root := givenTenantDir(t)
		fifo := filepath.Join(dir, "console.log")

		before, err := os.Lstat(fifo)
		require.NoError(t, err)

		withinSeconds(t, func() {
			require.ErrorIs(t, ChmodInRoot(root, Tenant{}, "console.log", 0o600), ErrNotRegularFile)
			require.ErrorIs(t, ChownInRoot(root, Tenant{}, "console.log", -1, os.Getgid()), ErrNotRegularFile)
			require.ErrorIs(t, TouchInRoot(root, Tenant{}, "console.log"), ErrNotRegularFile)
		})

		after, err := os.Lstat(fifo)
		require.NoError(t, err)
		assert.Equal(t, before.Mode(), after.Mode())
		assert.Equal(t, before.ModTime(), after.ModTime())

		require.ErrorIs(t, ChmodInRoot(root, Tenant{}, "missing.cfg", 0o600), os.ErrNotExist)
	})
}

func assertMode(t *testing.T, name string, want os.FileMode) {
	t.Helper()

	info, err := os.Stat(name)
	require.NoError(t, err)
	assert.Equal(t, want, info.Mode().Perm(), name)
}

// With fs.protected_hardlinks off, and on macOS at all times, the tenant can
// give a file of the node, or of another user, a name in its directory. It is
// told from the tenant's own files with several names by its owner.
func TestOwnFileAsRoot_HardLinkToAFileOfTheNode(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving files away requires root")
	}

	t.Parallel()

	for name, owner := range map[string]int{"root": 0, "another_user": 4242} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir, root := givenTenantDir(t)

			node := filepath.Join(t.TempDir(), "shadow")
			require.NoError(t, os.WriteFile(node, []byte("root:!:0:0"), 0o600))
			require.NoError(t, os.Chown(node, owner, owner))
			require.NoError(t, os.Chtimes(node, longAgo, longAgo))
			require.NoError(t, os.Link(node, filepath.Join(dir, "x")))

			before, err := os.Stat(node)
			require.NoError(t, err)

			_, _, err = OpenOwnFile(root, Tenant{}, "x")
			require.ErrorIs(t, err, ErrForeignHardLink)
			require.ErrorIs(t, ChmodInRoot(root, Tenant{}, "x", 0o666), ErrForeignHardLink)
			require.ErrorIs(t, ChownInRoot(root, Tenant{}, "x", testTenant, testTenant), ErrForeignHardLink)
			require.ErrorIs(t, ChownInRoot(root, Tenant{}, "x", 0, testTenant), ErrForeignHardLink)
			require.ErrorIs(t, TouchInRoot(root, Tenant{}, "x"), ErrForeignHardLink)

			after, err := os.Stat(node)
			require.NoError(t, err)
			assert.Equal(t, before.Mode(), after.Mode())
			assert.Equal(t, before.ModTime(), after.ModTime())
			assert.Equal(t, before.Sys().(*syscall.Stat_t).Uid, after.Sys().(*syscall.Stat_t).Uid)
			assert.Equal(t, before.Sys().(*syscall.Stat_t).Gid, after.Sys().(*syscall.Stat_t).Gid)

			content, err := os.ReadFile(node)
			require.NoError(t, err)
			assert.Equal(t, "root:!:0:0", string(content))
		})
	}
}

// The mode of a copy is the one of the file it holds. The tenant can put a
// file in place of the one the walk looked at, a private one, before the copy
// opens it.
func TestCopyTree_ModeOfTheFileOpened(t *testing.T) {
	t.Parallel()

	stand := givenCopyStand(t)
	src := filepath.Join(stand.src, "game.cfg")

	seen, err := os.Lstat(src)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), seen.Mode().Perm())

	require.NoError(t, os.Remove(src))
	require.NoError(t, os.WriteFile(src, []byte("rcon_password secret"), 0o600))

	c := &copier{srcRoot: openTestRoot(t, stand.src), dstRoot: openTestRoot(t, stand.dst)}
	require.NoError(t, c.entry("game.cfg", "game.cfg", seen))

	assertMode(t, filepath.Join(stand.dst, "game.cfg"), 0o600)
}

// The installer copies from the repository of the operator, where root's files
// may have more names than one. The file manager copies from a directory of
// the tenant's, where a file with more names than one is the tenant's own or a
// file of the node.
func TestCopyTreeAsRoot_OwnFilesOnly(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving files away requires root")
	}

	t.Parallel()

	for name, tt := range map[string]struct {
		owner        int
		ownFilesOnly bool
		wantErr      bool
	}{
		"root_file_of_the_repository":    {owner: 0},
		"root_file_of_the_tenant":        {owner: 0, ownFilesOnly: true, wantErr: true},
		"another_users_file_of_a_tenant": {owner: 4242, ownFilesOnly: true, wantErr: true},
		"tenant_file_of_the_tenant":      {owner: testTenant, ownFilesOnly: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenCopyStand(t)
			cfg := filepath.Join(stand.src, "game.cfg")
			require.NoError(t, os.Chown(stand.src, testTenant, testTenant))
			require.NoError(t, os.Chown(cfg, tt.owner, tt.owner))
			require.NoError(t, os.Link(cfg, filepath.Join(t.TempDir(), "second-name")))

			err := CopyTree(openTestRoot(t, stand.src), ".", openTestRoot(t, stand.dst), ".",
				CopyOptions{OwnFilesOnly: tt.ownFilesOnly})

			if !tt.wantErr {
				require.NoError(t, err)
				stand.assertCopied(t)

				return
			}

			require.ErrorIs(t, err, ErrForeignHardLink)
			assert.True(t, IsSourceError(err))

			entries, err := os.ReadDir(stand.dst)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestResolveInRoot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "cfg"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cfg", "server.cfg"), []byte("hostname"), 0o644))

	for name, target := range map[string]string{
		"cfg-link":   "cfg",
		"server.cfg": "cfg/server.cfg",
		"chain":      "cfg-link/../server.cfg",
		"cfg/parent": "..",
		"dangling":   "logs/new.log",
		"up":         "../..",
		"abs":        "/etc/passwd",
		"loop":       "loop",
	} {
		require.NoError(t, os.Symlink(target, filepath.Join(dir, filepath.FromSlash(name))))
	}

	root := openTestRoot(t, dir)

	tests := map[string]struct {
		name    string
		want    string
		wantErr error
	}{
		"plain":                   {name: "cfg/server.cfg", want: "cfg/server.cfg"},
		"root_itself":             {name: ".", want: "."},
		"dot_dot_inside":          {name: "cfg/../cfg/./server.cfg", want: "cfg/server.cfg"},
		"link_to_a_directory":     {name: "cfg-link/server.cfg", want: "cfg/server.cfg"},
		"link_to_a_file":          {name: "server.cfg", want: "cfg/server.cfg"},
		"links_to_links":          {name: "chain", want: "cfg/server.cfg"},
		"link_to_its_parent":      {name: "cfg/parent/cfg/server.cfg", want: "cfg/server.cfg"},
		"dangling_link":           {name: "dangling", want: "logs/new.log"},
		"missing":                 {name: "logs/new.log", want: "logs/new.log"},
		"leading_out_by_dot_dot":  {name: "../x", wantErr: errPathEscapes},
		"link_leading_out":        {name: "up/x", wantErr: errPathEscapes},
		"absolute_link":           {name: "abs", wantErr: errPathEscapes},
		"link_leading_to_itself":  {name: "loop", wantErr: syscall.ELOOP},
		"dot_dot_past_a_dangling": {name: "dangling/../../cfg/server.cfg", wantErr: os.ErrNotExist},
		"dot_dot_past_a_missing":  {name: "logs/../cfg/server.cfg", wantErr: os.ErrNotExist},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := ResolveInRoot(root, tt.name)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)

				// os.Root refuses the name as well.
				_, rootErr := root.Stat(tt.name)
				require.Error(t, rootErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)

			if seen, err := root.Stat(tt.name); err == nil {
				resolved, err := root.Lstat(got)
				require.NoError(t, err)
				assert.True(t, os.SameFile(seen, resolved), "os.Root leads %q to %q as well", tt.name, got)
			}
		})
	}
}

// PutFile takes the place of what stands under the name, which is not
// written through.
func TestPutFile_InPlaceOfWhatStandsThere(t *testing.T) {
	t.Parallel()

	for name, given := range map[string]func(t *testing.T, name, node string){
		"hard_link": func(t *testing.T, name, node string) {
			t.Helper()
			require.NoError(t, os.Link(node, name))
		},
		"symlink": func(t *testing.T, name, node string) {
			t.Helper()
			require.NoError(t, os.Symlink(node, name))
		},
		"fifo": func(t *testing.T, name, _ string) {
			t.Helper()
			require.NoError(t, syscall.Mkfifo(name, 0o666))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			node := filepath.Join(t.TempDir(), "shadow")
			require.NoError(t, os.WriteFile(node, []byte("root:!:0:0"), 0o600))
			given(t, filepath.Join(dir, "server.cfg"), node)

			withinSeconds(t, func() {
				err := PutFile(openTestRoot(t, dir), "server.cfg", ".test-", 0o600, func(file *os.File) error {
					_, err := file.Write([]byte("hostname"))

					return err
				})
				require.NoError(t, err)
			})

			content, err := os.ReadFile(node)
			require.NoError(t, err)
			assert.Equal(t, "root:!:0:0", string(content))

			info, err := os.Lstat(filepath.Join(dir, "server.cfg"))
			require.NoError(t, err)
			assert.True(t, info.Mode().IsRegular())
			assert.EqualValues(t, 1, info.Sys().(*syscall.Stat_t).Nlink)

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Len(t, entries, 1)
		})
	}
}

// The node puts a new file in place of one of its own by renaming it over the
// old one, as it does with /etc/shadow on every change of a user. A name the
// tenant gave the old file is the only one left of it then. The file is not
// read for the tenant unless anyone may read it, and it is changed in no case:
// anyone may read a library processes of the node may map still, which, made
// writable for the tenant or given to the tenant, would let the tenant change
// what they run.
func TestOwnFileAsRoot_FileOfTheNodeLeftWithTheTenantsNameOnly(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving files away requires root")
	}

	t.Parallel()

	for name, tt := range map[string]struct {
		owner    int
		mode     os.FileMode
		readable bool
	}{
		"private_file_of_root":                 {owner: 0, mode: 0o600},
		"file_of_root_its_group_may_read":      {owner: 0, mode: 0o640},
		"private_file_of_another_user":         {owner: 4242, mode: 0o600},
		"library_of_root_anyone_may_read":      {owner: 0, mode: 0o755, readable: true},
		"file_of_another_user_anyone_may_read": {owner: 4242, mode: 0o644, readable: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir, root := givenTenantDir(t)
			old := leftWithTheTenantsNameOnly(t, dir, "x", tt.owner, tt.mode)
			before := stateOfOpen(t, old)

			file, _, err := OpenOwnFile(root, Tenant{}, "x")
			copyErr := CopyTree(root, "x", openTestRoot(t, t.TempDir()), "x", CopyOptions{OwnFilesOnly: true})

			if tt.readable {
				require.NoError(t, err)
				require.NoError(t, file.Close())
				require.NoError(t, copyErr)
			} else {
				require.ErrorIs(t, err, ErrForeignFile)
				require.ErrorIs(t, copyErr, ErrForeignFile)
				assert.True(t, IsSourceError(copyErr))
			}

			require.ErrorIs(t, ChmodInRoot(root, Tenant{}, "x", 0o666), ErrForeignFile)
			require.ErrorIs(t, ChownInRoot(root, Tenant{}, "x", testTenant, testTenant), ErrForeignFile)
			require.ErrorIs(t, TouchInRoot(root, Tenant{}, "x"), ErrForeignFile)

			_, _, err = OpenToAppend(root, Tenant{}, "x")
			require.ErrorIs(t, err, ErrForeignFile)

			seen, err := root.Lstat("x")
			require.NoError(t, err)

			rewritten, err := OpenToRewrite(root, Tenant{}, "x", seen)
			require.NoError(t, err)
			assert.Nil(t, rewritten, "a new file is put in place of it instead")

			// Written with no owner asked for, the new file is given to no
			// other user: it holds what the tenant wrote.
			require.NoError(t, PutFile(root, "x", ".test-", 0o644, func(out *os.File) error {
				KeepOwner(root, Tenant{}, out, seen)

				return nil
			}))

			written, err := root.Lstat("x")
			require.NoError(t, err)
			assert.Zero(t, written.Sys().(*syscall.Stat_t).Uid)

			assert.Equal(t, before, stateOfOpen(t, old))
		})
	}
}

// A game server root runs has a directory of root's, whose tenant has the run
// of the node anyway, and so does the node itself. A file with one name is
// read, changed and written in place there, whoever's it is, a private one of
// root's as well. A hard link to a file of root's is refused as anywhere.
func TestOwnFileAsRoot_FilesInADirectoryOfRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the files of root are made by root")
	}

	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server.cfg"), []byte("hostname"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rcon.cfg"), []byte("rcon_password"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ftp.cfg"), []byte("password"), 0o600))
	require.NoError(t, os.Chown(filepath.Join(dir, "ftp.cfg"), 4242, 4242))

	node := filepath.Join(t.TempDir(), "shadow")
	require.NoError(t, os.WriteFile(node, []byte("root:!:0:0"), 0o600))
	require.NoError(t, os.Link(node, filepath.Join(dir, "x")))

	root := openTestRoot(t, dir)

	for _, name := range []string{"server.cfg", "rcon.cfg", "ftp.cfg"} {
		file, _, err := OpenOwnFile(root, Tenant{}, name)
		require.NoError(t, err, name)
		require.NoError(t, file.Close())

		require.NoError(t, ChmodInRoot(root, Tenant{}, name, 0o640), name)
		require.NoError(t, TouchInRoot(root, Tenant{}, name), name)

		file, _, err = OpenToAppend(root, Tenant{}, name)
		require.NoError(t, err, name)
		require.NoError(t, file.Close())

		seen, err := root.Lstat(name)
		require.NoError(t, err)

		file, err = OpenToRewrite(root, Tenant{}, name, seen)
		require.NoError(t, err, name)
		require.NotNil(t, file, name)
		require.NoError(t, file.Close())
	}

	_, _, err := OpenOwnFile(root, Tenant{}, "x")
	require.ErrorIs(t, err, ErrForeignHardLink)
	require.ErrorIs(t, ChmodInRoot(root, Tenant{}, "x", 0o644), ErrForeignHardLink)
}

// A file of the game server user's with no other name is written in place: a
// game server goes on writing into a log it holds open. Anything else is put a
// new file in place of.
func TestOpenToRewrite(t *testing.T) {
	t.Parallel()

	dir, root := givenTenantDir(t)

	seen, err := root.Lstat("map.bsp.tmp_1")
	require.NoError(t, err)

	file, err := OpenToRewrite(root, Tenant{}, "map.bsp.tmp_1", seen)
	require.NoError(t, err)
	require.NotNil(t, file)

	info, err := file.Stat()
	require.NoError(t, err)
	assert.True(t, os.SameFile(seen, info))
	require.NoError(t, file.Close())

	withMode := func(t *testing.T, name string, mode os.FileMode) os.FileInfo {
		t.Helper()

		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh"), 0o755))
		tenantOwns(t, path)
		require.NoError(t, os.Chmod(path, mode))

		info, err := root.Lstat(name)
		require.NoError(t, err)
		require.Equal(t, mode, info.Mode(), "the test host keeps the mode")

		return info
	}

	for name, given := range map[string]func(t *testing.T) (string, os.FileInfo){
		"file_with_a_second_name": func(t *testing.T) (string, os.FileInfo) {
			t.Helper()

			info, err := root.Lstat("server.cfg")
			require.NoError(t, err)

			return "server.cfg", info
		},
		"setuid_file": func(t *testing.T) (string, os.FileInfo) {
			t.Helper()

			return "start.sh", withMode(t, "start.sh", 0o755|os.ModeSetuid)
		},
		"setgid_file": func(t *testing.T) (string, os.FileInfo) {
			t.Helper()

			return "update.sh", withMode(t, "update.sh", 0o755|os.ModeSetgid)
		},
		"another_file_put_in_place_of_the_one_seen": func(t *testing.T) (string, os.FileInfo) {
			t.Helper()

			seen, err := root.Lstat("map.bsp.tmp_1")
			require.NoError(t, err)

			other := filepath.Join(dir, "other.bsp")
			require.NoError(t, os.WriteFile(other, []byte("other"), 0o600))
			tenantOwns(t, other)
			require.NoError(t, os.Rename(other, filepath.Join(dir, "map.bsp.tmp_1")))

			return "map.bsp.tmp_1", seen
		},
	} {
		t.Run(name, func(t *testing.T) {
			name, seen := given(t)

			file, err := OpenToRewrite(root, Tenant{}, name, seen)
			require.NoError(t, err)
			assert.Nil(t, file)
		})
	}
}

// A copy the file manager makes of a file of the tenant's is the tenant's: a
// private one of root's would not be read for the tenant.
func TestCopyTreeAsRoot_CopyOfAFileOfTheTenantIsTheTenants(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving files away requires root")
	}

	t.Parallel()

	dir, root := givenTenantDir(t)
	tenant := Tenant{uid: testTenant, gid: testTenant, known: true}

	require.NoError(t, CopyTree(root, "map.bsp.tmp_1", root, "map.bsp",
		CopyOptions{OwnFilesOnly: true, SrcTenant: tenant, DstTenant: tenant}))

	info, err := os.Stat(filepath.Join(dir, "map.bsp"))
	require.NoError(t, err)
	assert.EqualValues(t, testTenant, info.Sys().(*syscall.Stat_t).Uid)
	assert.EqualValues(t, testTenant, info.Sys().(*syscall.Stat_t).Gid)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	file, _, err := OpenOwnFile(root, tenant, "map.bsp")
	require.NoError(t, err)
	require.NoError(t, file.Close())
}

// The owner of a new file the file manager copies is taken from where it is
// written, as the one of a directory the copy makes there is: a copy of a file
// of one game server user into the directory of another is the other's, not
// one the first could change there, a script the other game server runs among
// them. A copy written by a request of the node outside of the directories of
// the game servers stays root's, and so does a copy of a file that was not the
// tenant's.
func TestCopyTreeAsRoot_TheOwnerOfACopyIsTakenFromWhereItIsWritten(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving files away requires root")
	}

	t.Parallel()

	const otherTenant = testTenant + 1

	tenantA := Tenant{uid: testTenant, gid: testTenant, known: true}
	tenantB := Tenant{uid: otherTenant, gid: otherTenant + 100, known: true}

	tests := map[string]struct {
		srcOwner  int
		srcTenant Tenant
		dstTenant Tenant
		wantUID   uint32
		wantGID   uint32
		// dirUID is the owner of the directory the copy makes for the file.
		dirUID uint32
	}{
		"into_the_directory_of_another_game_server": {
			srcOwner: testTenant, srcTenant: tenantA, dstTenant: tenantB,
			wantUID: otherTenant, wantGID: otherTenant + 100, dirUID: otherTenant,
		},
		"into_the_directory_of_the_same_game_server": {
			srcOwner: testTenant, srcTenant: tenantA, dstTenant: tenantA,
			wantUID: testTenant, wantGID: testTenant, dirUID: testTenant,
		},
		"into_a_directory_of_the_node": {srcOwner: testTenant, srcTenant: tenantA},
		"into_the_directory_of_a_game_server_root_runs": {
			srcOwner: testTenant, srcTenant: tenantA, dstTenant: Tenant{known: true},
		},
		"of_a_file_of_root_that_anyone_may_read": {
			srcOwner: 0, srcTenant: tenantA, dstTenant: tenantB, dirUID: otherTenant,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenCopyStand(t)
			cfg := filepath.Join(stand.src, "game.cfg")
			require.NoError(t, os.Chown(stand.src, testTenant, testTenant))
			require.NoError(t, os.Chown(cfg, tt.srcOwner, tt.srcOwner))

			err := CopyTree(openTestRoot(t, stand.src), "game.cfg", openTestRoot(t, stand.dst), "cfg/game.cfg",
				CopyOptions{OwnFilesOnly: true, SrcTenant: tt.srcTenant, DstTenant: tt.dstTenant})
			require.NoError(t, err)

			copied := filepath.Join(stand.dst, "cfg", "game.cfg")

			info, err := os.Lstat(copied)
			require.NoError(t, err)
			assert.Equal(t, tt.wantUID, info.Sys().(*syscall.Stat_t).Uid)
			assert.Equal(t, tt.wantGID, info.Sys().(*syscall.Stat_t).Gid)

			content, err := os.ReadFile(copied)
			require.NoError(t, err)
			assert.Equal(t, "from repository", string(content))
			assert.Equal(t, tt.dirUID, ownerUID(t, filepath.Join(stand.dst, "cfg")), "the directory made for the copy")
		})
	}
}

// A file the file manager copies in place of another keeps the owner and the
// group of that one where it is a file of the user of the directory, as
// writing into it did. In place of anything else it is owned as a new file is:
// a symlink or a FIFO of that user, a file of the game server user it copies
// from, which a copy made before gave that user, a file of anyone else, or a
// name of a file of the node give it no owner, and it is never given theirs.
func TestCopyTreeAsRoot_TheOwnerOfACopyInPlaceOfAnotherEntry(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving files away requires root")
	}

	t.Parallel()

	const (
		otherTenant = testTenant + 1
		anotherUser = testTenant + 2
	)

	tenantA := Tenant{uid: testTenant, gid: testTenant, known: true}
	tenantB := Tenant{uid: otherTenant, gid: otherTenant + 100, known: true}

	fileOf := func(uid, gid int) func(t *testing.T, stand copyStand, name string) {
		return func(t *testing.T, _ copyStand, name string) {
			t.Helper()

			require.NoError(t, os.WriteFile(name, []byte("old"), 0o644))
			require.NoError(t, os.Chown(name, uid, gid))
		}
	}

	symlinkOf := func(uid int) func(t *testing.T, stand copyStand, name string) {
		return func(t *testing.T, _ copyStand, name string) {
			t.Helper()

			require.NoError(t, os.Symlink("real.cfg", name))
			require.NoError(t, os.Lchown(name, uid, uid))
		}
	}

	tests := map[string]struct {
		src, dst Tenant
		// dstOwner is the owner of the directory the copy writes in.
		dstOwner int
		// replaced puts what the copy takes the place of under name.
		replaced         func(t *testing.T, stand copyStand, name string)
		wantUID, wantGID uint32
	}{
		"file_of_the_user_of_the_directory": {
			src: tenantA, dst: tenantB, dstOwner: otherTenant, replaced: fileOf(otherTenant, 4242),
			wantUID: otherTenant, wantGID: 4242,
		},
		"symlink_of_the_user_of_the_directory": {
			src: tenantA, dst: tenantB, dstOwner: otherTenant, replaced: symlinkOf(otherTenant),
			wantUID: otherTenant, wantGID: otherTenant + 100,
		},
		"fifo_of_the_user_of_the_directory": {
			src: tenantA, dst: tenantB, dstOwner: otherTenant,
			replaced: func(t *testing.T, _ copyStand, name string) {
				t.Helper()

				require.NoError(t, syscall.Mkfifo(name, 0o666))
				require.NoError(t, os.Chown(name, otherTenant, otherTenant))
			},
			wantUID: otherTenant, wantGID: otherTenant + 100,
		},
		"file_of_the_game_server_user_it_copies_from": {
			src: tenantA, dst: tenantB, dstOwner: otherTenant, replaced: fileOf(testTenant, testTenant),
			wantUID: otherTenant, wantGID: otherTenant + 100,
		},
		"file_of_another_user": {
			src: tenantA, dst: tenantB, dstOwner: otherTenant, replaced: fileOf(anotherUser, anotherUser),
			wantUID: otherTenant, wantGID: otherTenant + 100,
		},
		"file_of_root": {
			src: tenantA, dst: tenantB, dstOwner: otherTenant, replaced: fileOf(0, 0),
			wantUID: otherTenant, wantGID: otherTenant + 100,
		},
		"hard_link_to_a_file_of_the_node": {
			src: tenantA, dst: tenantB, dstOwner: otherTenant,
			replaced: func(t *testing.T, stand copyStand, name string) {
				t.Helper()

				require.NoError(t, os.Link(stand.node, name))
			},
			wantUID: otherTenant, wantGID: otherTenant + 100,
		},
		"symlink_in_the_directory_of_the_same_game_server": {
			src: tenantB, dst: tenantB, dstOwner: otherTenant, replaced: symlinkOf(otherTenant),
			wantUID: otherTenant, wantGID: otherTenant + 100,
		},
		"symlink_in_a_directory_of_the_node": {
			src: tenantA, dstOwner: 0, replaced: symlinkOf(0),
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenCopyStand(t)
			require.NoError(t, os.Chown(stand.src, int(tt.src.uid), int(tt.src.gid)))
			require.NoError(t, os.Chown(filepath.Join(stand.src, "game.cfg"), int(tt.src.uid), int(tt.src.gid)))
			require.NoError(t, os.Chown(stand.dst, tt.dstOwner, tt.dstOwner))

			copied := filepath.Join(stand.dst, "game.cfg")
			tt.replaced(t, stand, copied)

			err := CopyTree(openTestRoot(t, stand.src), "game.cfg", openTestRoot(t, stand.dst), "game.cfg",
				CopyOptions{OwnFilesOnly: true, SrcTenant: tt.src, DstTenant: tt.dst})
			require.NoError(t, err)

			stand.assertCopied(t)
			stand.assertNodeUntouched(t)

			info, err := os.Lstat(copied)
			require.NoError(t, err)
			assert.Equal(t, tt.wantUID, info.Sys().(*syscall.Stat_t).Uid)
			assert.Equal(t, tt.wantGID, info.Sys().(*syscall.Stat_t).Gid)
		})
	}
}

// The panel tells a request it refuses from a failure of the node by the words
// of the message, see gameap-api internal/daemon/file_errors.go.
func TestRefusalsAreToldFromFailuresOfTheNode(t *testing.T) {
	t.Parallel()

	assert.Contains(t, NotRegular("console.log", os.ModeNamedPipe).Error(), "operation not permitted")
	assert.Contains(t, NotRegular("null", os.ModeDevice|os.ModeCharDevice).Error(), "operation not permitted")
	assert.Contains(t, ErrForeignHardLink.Error(), "permission denied")
	assert.Contains(t, ErrForeignFile.Error(), "permission denied")
}
