package fsutil

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// heldPhrase is what the panel tells a refusal of a held game server directory
// by: it answers 409 Conflict to a message that holds it, see gameap-api
// internal/daemon/file_errors.go.
const heldPhrase = "is being installed"

func TestErrServerDirHeld_IsToldByThePanel(t *testing.T) {
	t.Parallel()

	assert.Contains(t, ErrServerDirHeld.Error(), heldPhrase)
}

// While a game server directory is held, a change that reaches into it is
// refused, whichever way the path is spelled and whatever confines it, and so
// is one to a directory that holds it. Other game servers go on, and so does
// reading where the requests are not made for the tenants: those of the file
// manager are, and are refused reading as well, see
// TestHoldServerDir_RequestsForTheTenantsAreRefusedBeforeTheOwner.
func TestHoldServerDir_RefusesChangesThatReachIntoTheDirectory(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)

	release, err := HoldServerDir(context.Background(), workDir, "/servers/a/", func() {
		t.Error("nothing is going on to wait for")
	})
	require.NoError(t, err)

	tests := []struct {
		name    string
		opts    []ConfineOption
		path    string
		target  Target
		refused bool
	}{
		{name: "entry_in_it", path: "servers/a/own.txt", refused: true},
		{name: "tree_below_it", path: "servers/a/sub", target: TargetTree, refused: true},
		{name: "the_directory_itself", path: "servers/a", refused: true},
		{name: "directory_that_holds_it", path: "servers", refused: true},
		{name: "work_directory", path: ".", target: TargetTree, refused: true},
		{name: "path_with_dot_dot", path: "servers/b/../a/own.txt", refused: true},
		{name: "letter_case", path: "servers/A/own.txt", refused: true},
		{
			name: "request_root", path: "servers/a/sub/inner.txt", refused: true,
			opts: []ConfineOption{WithRoot("servers/a")},
		},
		{
			name: "without_known_servers", path: "servers/a/sub/inner.txt", refused: true,
			opts: []ConfineOption{},
		},
		{name: "another_server", path: "servers/b/secret.cfg"},
		{name: "server_with_a_longer_name", path: "servers/ab/other.txt"},
		{name: "node_directory", path: "steamcmd/steamcmd.sh"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opts := tt.opts
			if opts == nil {
				opts = []ConfineOption{WithServerDirs(serverDirs{"servers/a", "servers/b", "servers/ab"})}
			}

			confiner := NewConfiner(workDir, opts...)

			placed, err := confiner.ResolveChange(tt.path, tt.target)
			if tt.refused {
				require.ErrorIs(t, err, ErrServerDirHeld)
				assert.Contains(t, err.Error(), "servers/a: the game server directory is being installed")
				assert.Contains(t, err.Error(), heldPhrase)

				read, err := confiner.Resolve(tt.path, tt.target)
				require.NoError(t, err, "reading goes on")
				require.NoError(t, read.Close())

				return
			}

			require.NoError(t, err)
			require.NoError(t, placed.Close())
		})
	}

	t.Cleanup(func() {
		release()

		placed, err := NewConfiner(workDir).ResolveChange("servers/a/own.txt", TargetEntry)
		require.NoError(t, err, "a released directory takes changes again")
		require.NoError(t, placed.Close())
	})
}

// A hold waits for a change that has begun in the directory before it, as long
// as its context lasts, and tells it waits. Meanwhile it refuses changes to the
// directory, and none in other directories.
func TestHoldServerDir_WaitsForTheChangesGoingOn(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	confiner := NewConfiner(workDir, WithServerDirs(serverDirs{"servers/a", "servers/b"}))

	going, err := confiner.ResolveChange("servers/a/sub/inner.txt", TargetEntry)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	told := 0

	_, err = HoldServerDir(ctx, workDir, "servers/a", func() { told++ })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "gave up waiting for the changes going on in servers/a")
	assert.Equal(t, 1, told)

	other, err := confiner.ResolveChange("servers/a/own.txt", TargetEntry)
	require.NoError(t, err, "a hold that gave up holds nothing")
	require.NoError(t, other.Close())

	waits := make(chan struct{})
	held := make(chan func(), 1)

	go func() {
		release, err := HoldServerDir(context.Background(), workDir, "servers/a", func() { close(waits) })
		assert.NoError(t, err)

		held <- release
	}()

	<-waits

	_, err = confiner.ResolveChange("servers/a/own.txt", TargetEntry)
	require.ErrorIs(t, err, ErrServerDirHeld, "a waiting hold takes no change to the directory")
	assert.Contains(t, err.Error(), heldPhrase)

	elsewhere, err := confiner.ResolveChange("servers/b/secret.cfg", TargetEntry)
	require.NoError(t, err, "a waiting hold refuses nothing in other directories")
	require.NoError(t, elsewhere.Close())

	select {
	case <-held:
		t.Fatal("the hold did not wait for the change going on")
	default:
	}

	require.NoError(t, going.Close())

	select {
	case release := <-held:
		release()
		release()
	case <-time.After(5 * time.Second):
		t.Fatal("the hold still waits once the change is over")
	}
}

// A hold is one of a work directory: the same names in another one are not
// held.
func TestHoldServerDir_OtherWorkDirectory(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	other := confineTree(t)

	release, err := HoldServerDir(context.Background(), workDir, "servers/a", nil)
	require.NoError(t, err)
	t.Cleanup(release)

	placed, err := NewConfiner(other).ResolveChange("servers/a/own.txt", TargetEntry)
	require.NoError(t, err)
	require.NoError(t, placed.Close())
}
