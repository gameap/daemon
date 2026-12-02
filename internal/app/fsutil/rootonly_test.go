package fsutil

import (
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	tenantUID = 1002
	tenantGID = 1002
)

func TestRootOnlyEntry(t *testing.T) {
	tests := []struct {
		name       string
		entry      pathEntry
		wantReason string
	}{
		{name: "directory of root", entry: pathEntry{mode: fs.ModeDir | 0o755}},
		{name: "file of root", entry: pathEntry{mode: 0o755}},
		{name: "directory only root can enter", entry: pathEntry{mode: fs.ModeDir | 0o700}},
		{name: "setuid program of root", entry: pathEntry{mode: fs.ModeSetuid | 0o755}},
		{
			name:       "directory of another user",
			entry:      pathEntry{mode: fs.ModeDir | 0o755, uid: tenantUID, gid: tenantGID},
			wantReason: "owned by uid 1002",
		},
		{
			name:       "file of another user that nobody else can write",
			entry:      pathEntry{mode: 0o500, uid: tenantUID},
			wantReason: "owned by uid 1002",
		},
		{
			name:       "directory of root writable by the group of the tenant",
			entry:      pathEntry{mode: fs.ModeDir | 0o775, gid: tenantGID},
			wantReason: "writable by group 1002",
		},
		{name: "directory of root writable by the group of root", entry: pathEntry{mode: fs.ModeDir | 0o775}},
		{
			name:       "file of root writable by the group of the tenant",
			entry:      pathEntry{mode: 0o775, gid: tenantGID},
			wantReason: "writable by group 1002",
		},
		{
			name:       "directory of root writable by others",
			entry:      pathEntry{mode: fs.ModeDir | 0o777},
			wantReason: "writable by others",
		},
		{name: "sticky directory of root writable by others", entry: pathEntry{mode: fs.ModeDir | fs.ModeSticky | 0o777}},
		{
			name:       "sticky directory of root writable by the group of the tenant",
			entry:      pathEntry{mode: fs.ModeDir | fs.ModeSticky | 0o775, gid: tenantGID},
			wantReason: "writable by group 1002",
		},
		{
			name:       "file of root writable by others",
			entry:      pathEntry{mode: 0o757},
			wantReason: "writable by others",
		},
		{
			name:       "file of root with the sticky bit writable by others",
			entry:      pathEntry{mode: fs.ModeSticky | 0o757},
			wantReason: "writable by others",
		},
		{
			name:       "sticky directory of another user",
			entry:      pathEntry{mode: fs.ModeDir | fs.ModeSticky | 0o777, uid: tenantUID},
			wantReason: "owned by uid 1002",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := rootOnlyEntry("/some/entry", tt.entry)

			if tt.wantReason == "" {
				require.NoError(t, err)

				return
			}

			var nonRoot *NonRootWritableError
			require.ErrorAs(t, err, &nonRoot)
			assert.Equal(t, "/some/entry", nonRoot.Path)
			assert.Equal(t, tt.wantReason, nonRoot.Reason)
			assert.EqualError(t, err, "/some/entry is "+tt.wantReason)
		})
	}
}

// fakeEntries is a file system for resolveRootOnly: directory entries by their
// resolved path, and the targets of the symbolic links among them.
type fakeEntries map[string]fakeEntry

type fakeEntry struct {
	pathEntry

	target string
}

func (f fakeEntries) lstat(name string) (pathEntry, error) {
	entry, ok := f[name]
	if !ok {
		return pathEntry{}, &fs.PathError{Op: "lstat", Path: name, Err: fs.ErrNotExist}
	}

	return entry.pathEntry, nil
}

func (f fakeEntries) readlink(name string) (string, error) {
	return f[name].target, nil
}

func rootDir() fakeEntry {
	return fakeEntry{pathEntry: pathEntry{mode: fs.ModeDir | 0o755}}
}

func rootFile() fakeEntry {
	return fakeEntry{pathEntry: pathEntry{mode: 0o755}}
}

func tenantDir() fakeEntry {
	return fakeEntry{pathEntry: pathEntry{mode: fs.ModeDir | 0o755, uid: tenantUID, gid: tenantGID}}
}

func tenantFile() fakeEntry {
	return fakeEntry{pathEntry: pathEntry{mode: 0o755, uid: tenantUID, gid: tenantGID}}
}

func rootLink(target string) fakeEntry {
	return fakeEntry{pathEntry: pathEntry{mode: fs.ModeSymlink | 0o777}, target: target}
}

func tenantLink(target string) fakeEntry {
	return fakeEntry{pathEntry: pathEntry{mode: fs.ModeSymlink | 0o777, uid: tenantUID, gid: tenantGID}, target: target}
}

// A layout like the one gameapctl leaves on Linux: the work directory belongs
// to the user the game servers run as, the system directories to root.
func givenNode() fakeEntries {
	return fakeEntries{
		"/":                         rootDir(),
		"/bin":                      rootLink("usr/bin"),
		"/usr":                      rootDir(),
		"/usr/bin":                  rootDir(),
		"/usr/bin/sh":               rootLink("dash"),
		"/usr/bin/dash":             rootFile(),
		"/usr/bin/python3":          rootFile(),
		"/usr/lib":                  rootDir(),
		"/usr/lib/helper":           rootFile(),
		"/usr/bin/helper":           rootLink("../lib/helper"),
		"/usr/local":                rootDir(),
		"/usr/local/bin":            rootDir(),
		"/usr/local/bin/tenants":    tenantLink("/usr/bin/dash"),
		"/usr/local/bin/srv-gameap": rootLink("/srv/gameap/tool"),
		"/srv":                      rootDir(),
		"/srv/gameap":               tenantDir(),
		"/srv/gameap/tool":          rootFile(),
		"/srv/gameap/systemctl":     tenantFile(),
		"/srv/gameap/servers":       tenantDir(),
		"/srv/gameap/servers/cs":    tenantDir(),
		"/srv/gameap/servers/cs/sh": tenantLink("/usr/bin/dash"),
		"/tmp":                      fakeEntry{pathEntry: pathEntry{mode: fs.ModeDir | fs.ModeSticky | 0o777}},
		"/tmp/root-tool":            rootFile(),
		"/tmp/tenant-tool":          tenantFile(),
		"/tmp/shared":               fakeEntry{pathEntry: pathEntry{mode: fs.ModeDir | 0o777}},
		"/tmp/shared/tool":          rootFile(),
		"/opt":                      rootDir(),
		"/opt/group":                fakeEntry{pathEntry: pathEntry{mode: fs.ModeDir | 0o775, gid: tenantGID}},
		"/opt/group/tool":           rootFile(),
		"/opt/wheel":                fakeEntry{pathEntry: pathEntry{mode: fs.ModeDir | 0o775}},
		"/opt/wheel/tool":           rootFile(),
		"/var":                      rootDir(),
		"/var/lib":                  rootDir(),
		"/var/lib/gameap-daemon":    rootDir(),
		"/loop-a":                   rootLink("/loop-b"),
		"/loop-b":                   rootLink("/loop-a"),
	}
}

func TestResolveRootOnly(t *testing.T) {
	tests := []struct {
		name         string
		path         string
		wantResolved string
		wantPath     string
		wantReason   string
	}{
		{name: "program of root", path: "/usr/bin/python3", wantResolved: "/usr/bin/python3"},
		{name: "links of root on the way", path: "/bin/sh", wantResolved: "/usr/bin/dash"},
		{name: "relative link that goes up", path: "/usr/bin/helper", wantResolved: "/usr/lib/helper"},
		{name: "directory of root", path: "/var/lib/gameap-daemon", wantResolved: "/var/lib/gameap-daemon"},
		{name: "root directory", path: "/", wantResolved: "/"},
		{name: "path that goes up", path: "/usr/bin/../lib/helper", wantResolved: "/usr/lib/helper"},
		{name: "file of root in a sticky directory", path: "/tmp/root-tool", wantResolved: "/tmp/root-tool"},
		{name: "directory writable by the group of root", path: "/opt/wheel/tool", wantResolved: "/opt/wheel/tool"},
		{
			name:       "program in the work directory of the tenant",
			path:       "/srv/gameap/systemctl",
			wantPath:   "/srv/gameap",
			wantReason: "owned by uid 1002",
		},
		{
			name:       "file of root in the work directory of the tenant",
			path:       "/srv/gameap/tool",
			wantPath:   "/srv/gameap",
			wantReason: "owned by uid 1002",
		},
		{
			name:       "link of root that leads into the work directory of the tenant",
			path:       "/usr/local/bin/srv-gameap",
			wantPath:   "/srv/gameap",
			wantReason: "owned by uid 1002",
		},
		{
			// The program the link leads to is root's, but the tenant chose it.
			name:       "link of the tenant in its server directory to a program of root",
			path:       "/srv/gameap/servers/cs/sh",
			wantPath:   "/srv/gameap",
			wantReason: "owned by uid 1002",
		},
		{
			name:       "link of the tenant in a directory of root",
			path:       "/usr/local/bin/tenants",
			wantPath:   "/usr/local/bin/tenants",
			wantReason: "a symbolic link owned by uid 1002",
		},
		{
			name:       "file of the tenant in a sticky directory",
			path:       "/tmp/tenant-tool",
			wantPath:   "/tmp/tenant-tool",
			wantReason: "owned by uid 1002",
		},
		{
			name:       "directory writable by others without the sticky bit",
			path:       "/tmp/shared/tool",
			wantPath:   "/tmp/shared",
			wantReason: "writable by others",
		},
		{
			name:       "directory writable by the group of the tenant",
			path:       "/opt/group/tool",
			wantPath:   "/opt/group",
			wantReason: "writable by group 1002",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolved, err := resolveRootOnly(givenNode(), tt.path, checkLastEntry)

			if tt.wantReason == "" {
				require.NoError(t, err)
				assert.Equal(t, tt.wantResolved, resolved)

				return
			}

			var nonRoot *NonRootWritableError
			require.ErrorAs(t, err, &nonRoot)
			assert.Equal(t, tt.wantPath, nonRoot.Path)
			assert.Equal(t, tt.wantReason, nonRoot.Reason)
			assert.Empty(t, resolved)
		})
	}
}

func TestResolveRootOnly_RootDirectoryIsChecked(t *testing.T) {
	entries := givenNode()
	entries["/"] = tenantDir()

	_, err := resolveRootOnly(entries, "/usr/bin/python3", checkLastEntry)

	var nonRoot *NonRootWritableError
	require.ErrorAs(t, err, &nonRoot)
	assert.Equal(t, "/", nonRoot.Path)
}

func TestResolveRootOnly_MissingEntry(t *testing.T) {
	_, err := resolveRootOnly(givenNode(), "/usr/bin/missing", checkLastEntry)

	require.ErrorIs(t, err, fs.ErrNotExist)
	assert.Contains(t, err.Error(), "failed to check /usr/bin/missing")
}

func TestResolveRootOnly_LinkLoop(t *testing.T) {
	_, err := resolveRootOnly(givenNode(), "/loop-a/tool", checkLastEntry)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "/loop-a/tool leads through more than 255 symbolic links")
}

func TestResolveRootOnly_EntryBelowAFile(t *testing.T) {
	entries := givenNode()

	_, err := resolveRootOnly(entries, "/usr/bin/python3/tool", checkLastEntry)

	require.ErrorIs(t, err, fs.ErrNotExist)
}

// The sticky bit keeps others from renaming or removing what root puts in a
// directory, not from adding entries of their own first: a link under the
// name root is about to create a directory by, which root would follow. Root
// creates nothing in a directory others can write to, sticky or not.
func TestResolveRootOnly_DirectoryToCreateIn(t *testing.T) {
	entries := givenNode()
	entries["/tmp/root-dir"] = rootDir()
	entries["/usr/local/tmp"] = rootLink("/tmp")

	tests := []struct {
		name         string
		path         string
		wantResolved string
		wantPath     string
		wantReason   string
	}{
		{name: "directory of root", path: "/var/lib/gameap-daemon", wantResolved: "/var/lib/gameap-daemon"},
		{name: "directory of root in a sticky directory", path: "/tmp/root-dir", wantResolved: "/tmp/root-dir"},
		{name: "directory writable by the group of root", path: "/opt/wheel", wantResolved: "/opt/wheel"},
		{name: "root directory", path: "/", wantResolved: "/"},
		{
			name:       "sticky directory writable by others",
			path:       "/tmp",
			wantPath:   "/tmp",
			wantReason: "writable by others",
		},
		{
			name:       "link of root to a sticky directory",
			path:       "/usr/local/tmp",
			wantPath:   "/tmp",
			wantReason: "writable by others",
		},
		{
			name:       "sticky directory the path goes up into",
			path:       "/tmp/root-dir/..",
			wantPath:   "/tmp",
			wantReason: "writable by others",
		},
		{
			name:       "directory writable by others without the sticky bit",
			path:       "/tmp/shared",
			wantPath:   "/tmp/shared",
			wantReason: "writable by others",
		},
		{
			name:       "directory writable by the group of the tenant",
			path:       "/opt/group",
			wantPath:   "/opt/group",
			wantReason: "writable by group 1002",
		},
		{
			name:       "directory of the tenant",
			path:       "/srv/gameap/servers",
			wantPath:   "/srv/gameap",
			wantReason: "owned by uid 1002",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolved, err := resolveRootOnly(entries, tt.path, createInLastEntry)

			if tt.wantReason == "" {
				require.NoError(t, err)
				assert.Equal(t, tt.wantResolved, resolved)

				return
			}

			var nonRoot *NonRootWritableError
			require.ErrorAs(t, err, &nonRoot)
			assert.Equal(t, tt.wantPath, nonRoot.Path)
			assert.Equal(t, tt.wantReason, nonRoot.Reason)
			assert.Empty(t, resolved)
		})
	}

	t.Run("the sticky directory passes when it is checked", func(t *testing.T) {
		resolved, err := resolveRootOnly(entries, "/tmp", checkLastEntry)

		require.NoError(t, err)
		assert.Equal(t, "/tmp", resolved)
	})

	t.Run("sticky root directory writable by others", func(t *testing.T) {
		entries := givenNode()
		entries["/"] = fakeEntry{pathEntry: pathEntry{mode: fs.ModeDir | fs.ModeSticky | 0o777}}

		_, err := resolveRootOnly(entries, "/", createInLastEntry)

		var nonRoot *NonRootWritableError
		require.ErrorAs(t, err, &nonRoot)
		assert.Equal(t, "/", nonRoot.Path)
		assert.Equal(t, "writable by others", nonRoot.Reason)
	})
}

// The steamcmd directory of a daemon that runs as root is shared with the
// group of the game servers on purpose. It may be theirs to change, as long as
// nobody but root can put another directory in its place.
func TestResolveRootOnly_PlaceOfTheLastEntry(t *testing.T) {
	sharedDir := fakeEntry{pathEntry: pathEntry{mode: fs.ModeDir | fs.ModeSetgid | 0o775, gid: tenantGID}}

	entries := givenNode()
	entries["/opt/steamcmd"] = sharedDir
	entries["/opt/steamcmd/linux32"] = rootDir()
	entries["/opt/tenant-steamcmd"] = tenantDir()
	entries["/srv/gameap/steamcmd"] = sharedDir
	entries["/tmp/root-steamcmd"] = sharedDir
	entries["/tmp/tenant-steamcmd"] = tenantDir()
	entries["/tmp/tenant-link"] = tenantLink("/opt/steamcmd")
	entries["/usr/local/steamcmd"] = rootLink("/opt/steamcmd")
	entries["/usr/local/srv-steamcmd"] = rootLink("/srv/gameap/steamcmd")

	tests := []struct {
		name         string
		path         string
		wantResolved string
		wantPath     string
		wantReason   string
	}{
		{name: "shared directory of root", path: "/opt/steamcmd", wantResolved: "/opt/steamcmd"},
		{name: "shared directory with a trailing slash", path: "/opt/steamcmd/", wantResolved: "/opt/steamcmd"},
		{name: "directory of the tenant in a directory of root", path: "/opt/tenant-steamcmd", wantResolved: "/opt/tenant-steamcmd"},
		{name: "link of root to a shared directory", path: "/usr/local/steamcmd", wantResolved: "/opt/steamcmd"},
		{name: "shared directory of root in a sticky directory", path: "/tmp/root-steamcmd", wantResolved: "/tmp/root-steamcmd"},
		{
			name:       "shared directory in the work directory of the tenant",
			path:       "/srv/gameap/steamcmd",
			wantPath:   "/srv/gameap",
			wantReason: "owned by uid 1002",
		},
		{
			name:       "link of root to a directory in the work directory of the tenant",
			path:       "/usr/local/srv-steamcmd",
			wantPath:   "/srv/gameap",
			wantReason: "owned by uid 1002",
		},
		{
			// The tenant may rename its own entry in a sticky directory.
			name:       "directory of the tenant in a sticky directory",
			path:       "/tmp/tenant-steamcmd",
			wantPath:   "/tmp/tenant-steamcmd",
			wantReason: "owned by uid 1002",
		},
		{
			name:       "link of the tenant in a sticky directory",
			path:       "/tmp/tenant-link",
			wantPath:   "/tmp/tenant-link",
			wantReason: "a symbolic link owned by uid 1002",
		},
		{
			name:       "entry below the shared directory",
			path:       "/opt/steamcmd/linux32",
			wantPath:   "/opt/steamcmd",
			wantReason: "writable by group 1002",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolved, err := resolveRootOnly(entries, tt.path, placeLastEntry)

			if tt.wantReason == "" {
				require.NoError(t, err)
				assert.Equal(t, tt.wantResolved, resolved)

				return
			}

			var nonRoot *NonRootWritableError
			require.ErrorAs(t, err, &nonRoot)
			assert.Equal(t, tt.wantPath, nonRoot.Path)
			assert.Equal(t, tt.wantReason, nonRoot.Reason)
		})
	}

	t.Run("the same entry is refused when it is checked", func(t *testing.T) {
		_, err := resolveRootOnly(entries, "/opt/steamcmd", checkLastEntry)

		var nonRoot *NonRootWritableError
		require.ErrorAs(t, err, &nonRoot)
		assert.Equal(t, "writable by group 1002", nonRoot.Reason)
	})
}
