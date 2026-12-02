package osowner

import (
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOptions_IsZero(t *testing.T) {
	tests := []struct {
		name string
		opts Options
		want bool
	}{
		{name: "empty_struct_is_zero", opts: Options{}, want: true},
		{name: "user_set_is_not_zero", opts: Options{User: "gameap"}, want: false},
		{name: "uid_set_is_not_zero", opts: Options{UID: 1000}, want: false},
		{name: "gid_set_is_not_zero", opts: Options{GID: 1000}, want: false},
		{name: "all_zero_values_is_zero", opts: Options{User: "", UID: 0, GID: 0}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.opts.IsZero())
		})
	}
}

func TestResolve_EmptyOptionsReturnsNotOk(t *testing.T) {
	uid, gid, ok, err := Resolve(Options{})

	require.NoError(t, err)
	assert.False(t, ok, "empty options must short-circuit to not-applicable")
	assert.Equal(t, 0, uid)
	assert.Equal(t, 0, gid)
}

func TestApplyToPath_EmptyOptionsIsNoop(t *testing.T) {
	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "file.txt")
	require.NoError(t, os.WriteFile(target, []byte("x"), 0o644))

	err := ApplyToPath(target, Options{})

	require.NoError(t, err)
}

func TestApplyToPath_NonRootDaemonIsNoop(t *testing.T) {
	if isRootUser() {
		t.Skip("requires a daemon that does not run as root")
	}

	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "file.txt")
	require.NoError(t, os.WriteFile(target, []byte("x"), 0o644))

	err := ApplyToPath(target, Options{User: "nonexistentuser_4j2k9c"})

	require.NoError(t, err, "non-root daemon must not even attempt user.Lookup")
}

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	return root
}

func TestApplyRecursiveInRoot_EmptyOptionsIsNoop(t *testing.T) {
	tempDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(tempDir, "a"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "a", "f.txt"), []byte("y"), 0o644))

	err := ApplyRecursiveInRoot(openRoot(t, tempDir), Options{})

	require.NoError(t, err)
}

func TestApplyRecursiveInRoot_NonRootDaemonIsNoop(t *testing.T) {
	if isRootUser() {
		t.Skip("requires a daemon that does not run as root")
	}

	tempDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "f.txt"), []byte("x"), 0o644))

	err := ApplyRecursiveInRoot(openRoot(t, tempDir), Options{User: "nonexistentuser_4j2k9c"})

	require.NoError(t, err, "non-root daemon must not even attempt user.Lookup")
}

func TestMissingSegments_TargetAlreadyExistsReturnsEmpty(t *testing.T) {
	tempDir := t.TempDir()

	segments, err := MissingSegments(tempDir)

	require.NoError(t, err)
	assert.Empty(t, segments, "existing target must have no missing segments")
}

func TestMissingSegments_AllSegmentsMissingReturnsAllInOrder(t *testing.T) {
	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "a", "b", "c")

	segments, err := MissingSegments(target)

	require.NoError(t, err)
	require.Len(t, segments, 3)
	assert.Equal(t, filepath.Join(tempDir, "a"), segments[0],
		"first missing segment must be the shallowest")
	assert.Equal(t, filepath.Join(tempDir, "a", "b"), segments[1])
	assert.Equal(t, target, segments[2],
		"last missing segment must be the deepest (target itself)")
}

func TestMissingSegments_SomeSegmentsExistReturnsOnlyMissing(t *testing.T) {
	tempDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tempDir, "a", "b"), 0o755))
	target := filepath.Join(tempDir, "a", "b", "c", "d")

	segments, err := MissingSegments(target)

	require.NoError(t, err)
	require.Len(t, segments, 2)
	assert.Equal(t, filepath.Join(tempDir, "a", "b", "c"), segments[0])
	assert.Equal(t, target, segments[1])
}

func TestMissingSegments_TargetIsExistingFileReturnsEmpty(t *testing.T) {
	tempDir := t.TempDir()
	target := filepath.Join(tempDir, "existing.txt")
	require.NoError(t, os.WriteFile(target, []byte("z"), 0o644))

	segments, err := MissingSegments(target)

	require.NoError(t, err)
	assert.Empty(t, segments)
}

func TestMissingSegmentsInRoot_TargetAlreadyExistsReturnsEmpty(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()
	require.NoError(t, root.Mkdir("existing", 0o755))

	segments, err := MissingSegmentsInRoot(root, "existing")

	require.NoError(t, err)
	assert.Empty(t, segments)
}

func TestMissingSegmentsInRoot_AllSegmentsMissingReturnsAllInOrder(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()

	segments, err := MissingSegmentsInRoot(root, "a/b/c")

	require.NoError(t, err)
	require.Len(t, segments, 3)
	assert.Equal(t, "a", segments[0], "shallowest missing segment first")
	assert.Equal(t, "a/b", segments[1])
	assert.Equal(t, "a/b/c", segments[2], "deepest (target) last")
}

func TestMissingSegmentsInRoot_SomeSegmentsExistReturnsOnlyMissing(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()
	require.NoError(t, root.MkdirAll("a/b", 0o755))

	segments, err := MissingSegmentsInRoot(root, "a/b/c/d")

	require.NoError(t, err)
	require.Len(t, segments, 2)
	assert.Equal(t, "a/b/c", segments[0])
	assert.Equal(t, "a/b/c/d", segments[1])
}

func TestMissingSegmentsInRoot_RootItselfReturnsEmpty(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()

	segments, err := MissingSegmentsInRoot(root, ".")

	require.NoError(t, err)
	assert.Empty(t, segments)
}

func TestApplyToPathInRoot_EmptyOptionsIsNoop(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()
	require.NoError(t, root.WriteFile("file.txt", []byte("x"), 0o644))

	err = ApplyToPathInRoot(root, "file.txt", Options{})

	require.NoError(t, err)
}

func TestApplyToPathInRoot_NonRootDaemonIsNoop(t *testing.T) {
	if isRootUser() {
		t.Skip("requires a daemon that does not run as root")
	}

	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()
	require.NoError(t, root.WriteFile("file.txt", []byte("x"), 0o644))

	err = ApplyToPathInRoot(root, "file.txt", Options{User: "nonexistentuser_4j2k9c"})

	require.NoError(t, err, "non-root daemon must not even attempt user.Lookup")
}

func TestApplyGroupSharedRecursiveInRoot_EmptyOptionsIsNoop(t *testing.T) {
	tempDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(tempDir, "a"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "a", "f.txt"), []byte("y"), 0o644))

	err := ApplyGroupSharedRecursiveInRoot(openRoot(t, tempDir), Options{})

	require.NoError(t, err)
}

func TestApplyGroupSharedRecursiveInRoot_NonRootDaemonIsNoop(t *testing.T) {
	if isRootUser() {
		t.Skip("requires a daemon that does not run as root")
	}

	tempDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, "f.txt"), []byte("x"), 0o644))

	err := ApplyGroupSharedRecursiveInRoot(openRoot(t, tempDir), Options{
		User:  "nonexistentuser_4j2k9c",
		Group: "nonexistentgroup_4j2k9c",
	})

	require.NoError(t, err, "non-root daemon must not even attempt user/group lookup")
}

func TestApplyGroupSharedRecursiveInRoot_SetsSetgidAndGroupBitsWhenRoot(t *testing.T) {
	if !isRootUser() || runtime.GOOS == "windows" {
		t.Skip("requires root on a unix host")
	}

	grp, err := user.LookupGroupId("0")
	if err != nil {
		t.Skipf("no group with gid 0 to test with: %v", err)
	}

	tempDir := t.TempDir()
	subDir := filepath.Join(tempDir, "sub")
	require.NoError(t, os.Mkdir(subDir, 0o755))
	file := filepath.Join(subDir, "f.txt")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))

	err = ApplyGroupSharedRecursiveInRoot(openRoot(t, tempDir), Options{Group: grp.Name})
	require.NoError(t, err)

	dirInfo, err := os.Stat(subDir)
	require.NoError(t, err)
	assert.NotZero(t, dirInfo.Mode()&os.ModeSetgid, "directory must get the setgid bit")
	assert.Equal(t, os.FileMode(0o070), dirInfo.Mode().Perm()&0o070, "directory must be group rwx")

	fileInfo, err := os.Stat(file)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o060), fileInfo.Mode().Perm()&0o060, "file must be group rw")
}

func TestResolved_WithoutAUserIsReturnedAsItIs(t *testing.T) {
	opts := Options{UID: 1000, GID: 1000}

	got, err := Resolved(opts)

	require.NoError(t, err)
	assert.Equal(t, opts, got)
}

func TestResolved_NonRootDaemonLooksNobodyUp(t *testing.T) {
	if isRootUser() {
		t.Skip("requires a daemon that does not run as root")
	}

	opts := Options{User: "nonexistentuser_4j2k9c"}

	got, err := Resolved(opts)

	require.NoError(t, err, "non-root daemon must not even attempt user.Lookup")
	assert.Equal(t, opts, got)
}
