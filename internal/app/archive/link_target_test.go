package archive

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// linkSink is a sink unpacking into dir by the path rules of Windows, or of
// Unix, whatever the system the test runs on.
func linkSink(t *testing.T, dir string, windows bool) *sink {
	t.Helper()

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	return &sink{root: root, dest: ".", windows: windows}
}

// A symlink target is read by the path rules of the system the archive is
// unpacked on. Windows takes "\" for a separator, and names places of its own
// with a volume, a leading separator or a colon in a name: none of those is in
// the destination. On Unix "\" is part of a name.
func TestSink_CheckLinkTarget_PathRulesOfTheSystem(t *testing.T) {
	t.Parallel()

	const (
		accepted = ""
		volume   = "symlink target names a volume"
		absolute = "absolute symlink target"
		stream   = "symlink target names a file stream"
		escapes  = "symlink target escapes the destination"
	)

	tests := []struct {
		target  string
		windows bool
		want    string
	}{
		{target: `C:\gameap\daemon\gameap-daemon.yaml`, windows: true, want: volume},
		{target: `C:/gameap/daemon/gameap-daemon.exe`, windows: true, want: volume},
		{target: `c:..\..\daemon`, windows: true, want: volume},
		{target: `C:gameap-daemon.yaml`, windows: true, want: volume},
		{target: `\\?\C:\Windows\System32`, windows: true, want: volume},
		{target: `\\.\pipe\gameap`, windows: true, want: volume},
		{target: `\\host\share\game`, windows: true, want: volume},
		{target: `//host/share/game`, windows: true, want: volume},
		{target: `\gameap\daemon\gameap-daemon.yaml`, windows: true, want: absolute},
		{target: `/gameap/daemon`, windows: true, want: absolute},
		{target: `\\\gameap`, windows: true, want: absolute},
		{target: `server.cfg:hidden`, windows: true, want: stream},
		{target: `maps\de_dust2.bsp::$DATA`, windows: true, want: stream},
		{target: `..\..\..\daemon\gameap-daemon.yaml`, windows: true, want: escapes},
		{target: `..\..`, windows: true, want: escapes},
		{target: `maps\..\..\..\server.cfg`, windows: true, want: escapes},
		{target: `..\cfg\server.cfg`, windows: true, want: accepted},
		{target: `maps\de_dust2.bsp`, windows: true, want: accepted},
		{target: `maps/de_dust2.bsp`, windows: true, want: accepted},
		{target: `..\..\..\daemon\gameap-daemon.yaml`, want: accepted},
		{target: `C:\gameap\daemon\gameap-daemon.yaml`, want: accepted},
		{target: `\gameap\daemon`, want: accepted},
		{target: `server.cfg:hidden`, want: accepted},
		{target: `../cfg/server.cfg`, want: accepted},
		{target: `/etc/passwd`, want: absolute},
		{target: `../../etc/passwd`, want: escapes},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/windows=%t", tt.target, tt.windows), func(t *testing.T) {
			t.Parallel()

			s := linkSink(t, t.TempDir(), tt.windows)

			err := s.checkLinkTarget("lib/link", tt.target)

			if tt.want == accepted {
				require.NoError(t, err)

				return
			}

			require.Error(t, err)
			assert.Equal(t, tt.want, err.Error())
		})
	}
}

// ExtractTree leaves out a symlink whose target leads out of the destination
// and reports it. Extract fails the run.
func TestSink_PutSymlink_ATargetOfItsOwnOnWindows(t *testing.T) {
	t.Parallel()

	const target = `C:\gameap\daemon\gameap-daemon.yaml`

	t.Run("left_out_and_reported", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		s := linkSink(t, dir, true)
		s.skipUnsafeLinks = true

		require.NoError(t, s.putSymlink("lib/gameap-daemon.yaml", target))

		assert.Equal(t, []SkippedLink{{
			Name: "lib/gameap-daemon.yaml", Target: target, Reason: "symlink target names a volume",
		}}, s.unsafeLinks)

		_, err := os.Lstat(filepath.Join(dir, "lib", "gameap-daemon.yaml"))
		require.ErrorIs(t, err, os.ErrNotExist, "no link is created")
	})

	t.Run("refused", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		s := linkSink(t, dir, true)

		err := s.putSymlink("lib/gameap-daemon.yaml", target)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `archive entry "lib/gameap-daemon.yaml": symlink target names a volume`)
		assert.True(t, IsSourceError(err))

		_, err = os.Lstat(filepath.Join(dir, "lib", "gameap-daemon.yaml"))
		require.ErrorIs(t, err, os.ErrNotExist, "no link is created")
	})
}

// A target is resolved through the links already in the tree. Windows takes
// off the name before every ".." as the path is written, and Unix the
// directory a link led to, so the two find different places for one target.
// The links the target crosses are read by the same rules as the target.
func TestSink_CheckLinkTarget_ThroughTheLinksOfTheTree(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on windows")
	}

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "a", "b", "c"), 0o755))

	for link, target := range map[string]string{
		"deep":     "a/b/c",
		"up":       `..\..`,
		"a/b/back": `..\..`,
		"drive":    `C:\gameap`,
		"rooted":   `\gameap`,
		"stream":   `cfg:hidden`,
		"chained":  "deep",
	} {
		require.NoError(t, os.Symlink(target, filepath.Join(dir, link)))
	}

	const (
		accepted = ""
		escapes  = "symlink target escapes the destination"
	)

	tests := []struct {
		target  string
		windows bool
		want    string
	}{
		// Unix: deep is a/b/c, three levels up from there is the destination.
		{target: "deep/../../../x", want: accepted},
		// Windows: deep/../../../x is ../../x, whatever deep leads to.
		{target: "deep/../../../x", windows: true, want: escapes},
		{target: `deep\..\..\..\x`, windows: true, want: escapes},
		{target: "deep/../x", want: accepted},
		{target: "deep/../x", windows: true, want: accepted},
		{target: "chained/../../../x", want: accepted},
		{target: "chained/x", windows: true, want: accepted},
		{target: "deep/../../../../x", want: escapes},
		// Windows: up leads two levels above the directory holding it, and so
		// does back, from a/b. On Unix "..\.." is a name.
		{target: "up/x", windows: true, want: escapes},
		{target: `a\b\back\x`, windows: true, want: accepted},
		{target: "up/x", want: accepted},
		{target: "drive/daemon", windows: true, want: "symlink target crosses a symlink to a volume"},
		{target: "rooted/daemon", windows: true, want: "symlink target crosses an absolute symlink"},
		{target: "stream", windows: true, want: "symlink target crosses a symlink to a file stream"},
		{target: "drive/daemon", want: accepted},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/windows=%t", tt.target, tt.windows), func(t *testing.T) {
			t.Parallel()

			s := linkSink(t, dir, tt.windows)

			err := s.checkLinkTarget("link", tt.target)

			if tt.want == accepted {
				require.NoError(t, err)

				return
			}

			require.Error(t, err)
			assert.Equal(t, tt.want, err.Error())
		})
	}
}
