//go:build windows

package config

import (
	"runtime"
	"unsafe"

	"github.com/pkg/errors"
	"golang.org/x/sys/windows"
)

// everyoneFullControl is what a file without a DACL, or with a NULL one,
// grants: Windows lets everyone do anything with it.
var everyoneFullControl = aclEntry{aceType: aceTypeAccessAllowed, mask: accessGenericAll, sid: everyoneSID}

// readFileDACL returns the entries of the DACL of the file or directory path.
func readFileDACL(path string) ([]aclEntry, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read the security descriptor of %s", path)
	}

	if sd == nil {
		return []aclEntry{everyoneFullControl}, nil
	}

	dacl, _, err := sd.DACL()

	switch {
	case errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND):
		return []aclEntry{everyoneFullControl}, nil
	case err != nil:
		return nil, errors.Wrapf(err, "failed to read the DACL of %s", path)
	case dacl == nil:
		return []aclEntry{everyoneFullControl}, nil
	}

	entries := make([]aclEntry, 0, dacl.AceCount)

	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE

		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return nil, errors.Wrapf(err, "failed to read entry %d of the DACL of %s", i, path)
		}

		entry := aclEntry{aceType: ace.Header.AceType, flags: ace.Header.AceFlags, mask: uint32(ace.Mask)}

		// Allow and deny entries keep the SID right after the mask, the
		// object entries put GUIDs in between.
		if entry.aceType == windows.ACCESS_ALLOWED_ACE_TYPE || entry.aceType == windows.ACCESS_DENIED_ACE_TYPE {
			entry.sid = (*windows.SID)(unsafe.Pointer(&ace.SidStart)).String()
		}

		entries = append(entries, entry)
	}

	// The entries lie in the security descriptor, a Go value.
	runtime.KeepAlive(sd)

	return entries, nil
}

// accountSID returns the SID of the account name in its string form.
func accountSID(name string) (string, error) {
	sid, _, _, err := windows.LookupSID("", name)
	if err != nil {
		return "", errors.Wrapf(err, "failed to look up the account %s", name)
	}

	return sid.String(), nil
}
