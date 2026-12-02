//go:build windows

package config

import (
	"os/user"
	"testing"

	"github.com/gameap/gameapctl/pkg/oscore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// givenDACL replaces the DACL of path with the one sddl describes, plus full
// control for the user running the tests, so that the test can remove path.
func givenDACL(t *testing.T, path, sddl string) {
	t.Helper()

	u, err := user.Current()
	require.NoError(t, err)

	if sddl != "D:NO_ACCESS_CONTROL" {
		sddl += "(A;OICI;FA;;;" + u.Uid + ")"
	}

	sd, err := windows.SecurityDescriptorFromString(sddl)
	require.NoError(t, err)

	dacl, _, err := sd.DACL()
	require.NoError(t, err)

	err = windows.SetNamedSecurityInfo(
		path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil,
	)
	require.NoError(t, err)
}

func TestReadFileDACL(t *testing.T) {
	tests := []struct {
		name string
		sddl string
		want []string
	}{
		{
			// icacls C:\gameap /grant NetworkService:(OI)(CI)F
			name: "full control for NetworkService",
			sddl: "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;NS)(A;OICI;0x1200a9;;;BU)",
			want: []string{oscore.WindowsNetworkServiceAccount},
		},
		{
			name: "SYSTEM and Administrators alone",
			sddl: "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)",
			want: []string{},
		},
		{
			name: "users may add files and directories",
			sddl: "D:P(A;OICI;FA;;;SY)(A;OICI;0x1200a9;;;BU)(A;CI;0x6;;;BU)",
			want: []string{`BUILTIN\Users`},
		},
		{
			name: "modify for the children of the directory only",
			sddl: "D:P(A;OICI;FA;;;SY)(A;OICIIO;0x1301bf;;;AU)",
			want: []string{},
		},
		{
			name: "no DACL",
			sddl: "D:NO_ACCESS_CONTROL",
			want: []string{"Everyone"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			givenDACL(t, dir, tt.sddl)

			dacl, err := readFileDACL(dir)

			require.NoError(t, err)
			assert.Equal(t, tt.want, trusteeNames(writersAmong(dacl, serverTrustees)))
		})
	}
}

func TestReadFileDACL_MissingPath(t *testing.T) {
	_, err := readFileDACL(t.TempDir() + `\missing`)

	require.Error(t, err)
}

func TestAccountSID(t *testing.T) {
	networkService, err := windows.StringToSid(networkServiceSID)
	require.NoError(t, err)

	// The names of the well-known accounts are localized.
	name, domain, _, err := networkService.LookupAccount("")
	require.NoError(t, err)

	sid, err := accountSID(domain + `\` + name)

	require.NoError(t, err)
	assert.Equal(t, networkServiceSID, sid)

	_, err = accountSID("gameap-daemon-test-missing-account")
	require.Error(t, err)
}
