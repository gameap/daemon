package fsutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPutFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	name := filepath.Join(dir, "server.cfg")
	require.NoError(t, os.WriteFile(name, []byte("old"), 0o644))

	root := openTestRoot(t, dir)

	assertLeft := func(t *testing.T, want string) {
		t.Helper()

		content, err := os.ReadFile(name)
		require.NoError(t, err)
		assert.Equal(t, want, string(content))

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Len(t, entries, 1, "nothing is left of the file while it was written")
	}

	errDiskFull := errors.New("disk full")

	err := PutFile(root, "server.cfg", ".test-", 0o644, func(file *os.File) error {
		_, _ = file.Write([]byte("ha"))

		return errDiskFull
	})
	require.Equal(t, errDiskFull, err, "the error of write is returned as it is")
	assertLeft(t, "old")

	err = PutFile(root, "server.cfg", ".test-", 0o644, func(file *os.File) error {
		_, err := file.Write([]byte("new"))

		return err
	})
	require.NoError(t, err)
	assertLeft(t, "new")

	err = PutFile(root, "missing/server.cfg", ".test-", 0o644, func(*os.File) error {
		t.Error("nothing is written where nothing could be created")

		return nil
	})
	require.ErrorIs(t, err, os.ErrNotExist)
}
