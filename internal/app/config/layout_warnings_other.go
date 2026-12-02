//go:build !windows

package config

import "github.com/pkg/errors"

// errNoDACLs is what reading a DACL or the SID of an account gives where there
// are none. The checks that do it run on Windows alone.
var errNoDACLs = errors.New("DACLs and SIDs exist on Windows only")

func readFileDACL(string) ([]aclEntry, error) {
	return nil, errNoDACLs
}

func accountSID(string) (string, error) {
	return "", errNoDACLs
}
