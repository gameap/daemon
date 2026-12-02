package components

import (
	"testing"

	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An /etc/passwd edited by hand may write an id with leading zeros, and the
// lookup of a build without cgo returns it as it is written. No lookup takes
// such an id for another one, so a root daemon takes it for the id it stands
// for, root's included.
func TestRootDaemon_IDsWithLeadingZeros(t *testing.T) {
	tests := []struct {
		name     string
		uid, gid string
		want     bool
	}{
		{name: "root", uid: "0", gid: "0", want: true},
		{name: "root with leading zeros", uid: "00", gid: "000", want: true},
		{name: "another user", uid: "1003", gid: "1003"},
		{name: "another user with leading zeros", uid: "01003", gid: "001003"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			SetEUID(t, 0)

			asRoot, err := runsAsRoot(contracts.ExecutorOptions{UID: tt.uid, GID: tt.gid})

			require.NoError(t, err)
			assert.Equal(t, tt.want, asRoot)
		})
	}
}
