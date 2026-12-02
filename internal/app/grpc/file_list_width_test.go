package grpc

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A listing answers with no more than fsutil.MaxListedEntries entries, whose
// paths and names are no longer than maxListedPathBytes in all: the entry that
// would take it past either fails it, and is named.
func TestListing_TheBounds(t *testing.T) {
	t.Parallel()

	info, err := os.Stat(t.TempDir())
	require.NoError(t, err)

	t.Run("entries", func(t *testing.T) {
		t.Parallel()

		var listed listing

		for i := range fsutil.MaxListedEntries {
			require.NoError(t, listed.add(fmt.Sprintf("/f%06d", i), info))
		}

		err := listed.add("/one-more", info)

		require.Error(t, err)
		assert.Equal(t, `the listing has more than 100000 entries, at "/one-more"`, err.Error())
		assert.Len(t, listed.files, fsutil.MaxListedEntries)
	})

	t.Run("paths", func(t *testing.T) {
		t.Parallel()

		var listed listing

		name := func(i int) string { return fmt.Sprintf("/%06d%s", i, strings.Repeat("n", 3993)) }
		each := len(name(0)) + len(info.Name())
		fit := maxListedPathBytes / each

		for i := range fit {
			require.NoError(t, listed.add(name(i), info))
		}

		err := listed.add(name(fit), info)

		require.Error(t, err)
		assert.Equal(t,
			fmt.Sprintf(`the paths of the listing are longer than 64 MiB in all, at "%s"`, fsutil.ShortPath(name(fit))),
			err.Error(),
		)
		assert.Len(t, listed.files, fit)
		assert.Equal(t, name(fit-1), listed.files[fit-1].GetPath())
	})
}
