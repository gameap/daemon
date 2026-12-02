//go:build linux || darwin

package processmanager

import (
	"os"
	"os/user"
	"path/filepath"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errTestChown = errors.New("operation not permitted")

type chownCall struct {
	path     string
	uid, gid int
}

// recordChownFile makes the process manager record whom it gives a file to,
// and fail with err, rather than give it, until the test ends.
func recordChownFile(t *testing.T, err error) *[]chownCall {
	t.Helper()

	var calls []chownCall

	original := chownFile
	chownFile = func(f *os.File, uid, gid int) error {
		calls = append(calls, chownCall{path: f.Name(), uid: uid, gid: gid})

		return err
	}

	t.Cleanup(func() { chownFile = original })

	return &calls
}

// nonRootUser returns a user other than root for a game server to run as: the
// user the test runs as, or nobody when that is root.
func nonRootUser(t *testing.T) *user.User {
	t.Helper()

	u, err := user.Current()
	require.NoError(t, err)

	if u.Uid == "0" {
		u, err = user.Lookup("nobody")
		if err != nil {
			t.Skipf("no user nobody: %v", err)
		}
	}

	if _, _, err := userIDs(u.Uid, u.Gid); err != nil {
		t.Skipf("user %s cannot be given a file: %v", u.Username, err)
	}

	return u
}

func TestGiveToUser(t *testing.T) {
	tests := []struct {
		name     string
		euid     int
		uid, gid string
		chownErr error
		want     []chownCall
		wantErr  string
	}{
		{
			name: "a daemon that runs as root gives the file to the user",
			euid: 0, uid: "1000", gid: "1001",
			want: []chownCall{{uid: 1000, gid: 1001}},
		},
		{name: "a file for root stays root's", euid: 0, uid: "0", gid: "0"},
		{name: "a file for a process that runs as the daemon stays the daemon's", euid: 0},
		{name: "a daemon that does not run as root cannot give a file away", euid: 1000, uid: "1001", gid: "1001"},
		{
			name: "a uid that is not a number is an error",
			euid: 0, uid: "-2", gid: "20",
			wantErr: `invalid uid "-2"`,
		},
		{
			name: "a gid that is not a number is an error",
			euid: 0, uid: "1000", gid: "staff",
			wantErr: `invalid gid "staff"`,
		},
		{
			name: "a failed chown is an error",
			euid: 0, uid: "1000", gid: "1000", chownErr: errTestChown,
			want:    []chownCall{{uid: 1000, gid: 1000}},
			wantErr: "failed to give",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setGeteuid(t, tt.euid)
			calls := recordChownFile(t, tt.chownErr)

			path := filepath.Join(t.TempDir(), "file")
			f, err := os.Create(path)
			require.NoError(t, err)

			defer func() { _ = f.Close() }()

			err = giveToUser(f, tt.uid, tt.gid)

			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			}

			if tt.chownErr != nil {
				require.ErrorIs(t, err, tt.chownErr)
			}

			for i := range tt.want {
				tt.want[i].path = path
			}

			assert.Equal(t, tt.want, *calls)
		})
	}
}
