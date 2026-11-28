//go:build windows

package vault

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// restrictSecretFileACL applies a protected owner-only DACL (current user + SYSTEM)
// on Windows so `.master.key` files stored outside %USERPROFILE% never inherit
// read access for "Authenticated Users" or "BUILTIN\Users".
func restrictSecretFileACL(path string) error {
	tok := windows.GetCurrentProcessToken()
	usr, err := tok.GetTokenUser()
	if err != nil || usr == nil || usr.User.Sid == nil {
		return fmt.Errorf("vault: query current user SID: %w", err)
	}
	sysSID, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return fmt.Errorf("vault: create SYSTEM SID: %w", err)
	}

	entries := []windows.EXPLICIT_ACCESS{
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.SET_ACCESS,
			Inheritance:       windows.NO_INHERITANCE,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_USER,
				TrusteeValue: windows.TrusteeValueFromSID(usr.User.Sid),
			},
		},
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.SET_ACCESS,
			Inheritance:       windows.NO_INHERITANCE,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
				TrusteeValue: windows.TrusteeValueFromSID(sysSID),
			},
		},
	}

	// Note: windows.ACLFromEntries copies the ACL into Go-managed memory and frees the
	// Win32 LocalAlloc buffer internally, so callers must NOT call LocalFree on acl.
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return fmt.Errorf("vault: build owner-only ACL: %w", err)
	}

	return windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		acl,
		nil,
	)
}
