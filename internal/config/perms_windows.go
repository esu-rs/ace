//go:build windows

package config

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ACE types that grant or deny access and share the ACCESS_ALLOWED_ACE layout
// (header, mask, SID). Object ACEs (types 5, 6, 11, and 12) apply to directory
// service objects and are treated as unsupported here.
const (
	aceTypeAccessAllowedCallback = 9
	aceTypeAccessDeniedCallback  = 10
)

var trustedSIDs = sync.OnceValues(func() ([]*windows.SID, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("look up current user: %w", err)
	}
	user, err := tu.User.Sid.Copy()
	if err != nil {
		return nil, err
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return nil, err
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return nil, err
	}
	return []*windows.SID{user, system, admins}, nil
})

var creatorOwnerSID = sync.OnceValues(func() (*windows.SID, error) {
	return windows.CreateWellKnownSid(windows.WinCreatorOwnerSid)
})

func restrictPrivatePath(path string, isDir bool) error {
	trusted, err := trustedSIDs()
	if err != nil {
		return err
	}
	inherit := uint32(windows.NO_INHERITANCE)
	if isDir {
		inherit = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	entries := make([]windows.EXPLICIT_ACCESS, 0, len(trusted))
	for _, sid := range trusted {
		entries = append(entries, windows.EXPLICIT_ACCESS{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       inherit,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		})
	}
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return fmt.Errorf("build private access list: %w", err)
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

func checkPrivatePath(path string, isDir bool) error {
	trusted, err := trustedSIDs()
	if err != nil {
		return err
	}
	creatorOwner, err := creatorOwnerSID()
	if err != nil {
		return fmt.Errorf("create CREATOR OWNER SID: %w", err)
	}
	isTrusted := func(s *windows.SID) bool {
		for _, t := range trusted {
			if s.Equals(t) {
				return true
			}
		}
		return false
	}

	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read access list of %s: %w", path, err)
	}
	defer runtime.KeepAlive(sd)

	user := trusted[0].String()
	perr := &PermissionError{Path: path}
	seen := make(map[string]bool)
	seenExplicit := make(map[string]bool)
	var untrustedExplicit []string
	var needsReset bool

	owner, _, err := sd.Owner()
	switch {
	case err != nil || owner == nil:
		perr.Problems = append(perr.Problems, "it has no owner")
		perr.Fix = append(perr.Fix, []string{"icacls", path, "/setowner", "*" + user})
	case !isTrusted(owner):
		perr.Problems = append(perr.Problems, "it is owned by "+describeSID(owner))
		perr.Fix = append(perr.Fix, []string{"icacls", path, "/setowner", "*" + user})
	}

	dacl, _, err := sd.DACL()
	switch {
	case errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || (err == nil && dacl == nil):
		perr.Problems = append(perr.Problems, "it has no access list, so every account has full access")
	case err != nil:
		return fmt.Errorf("read access list of %s: %w", path, err)
	default:
		for i := 0; i < int(dacl.AceCount); i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if err := windows.GetAce(dacl, uint32(i), &ace); err != nil {
				return fmt.Errorf("read access entry %d of %s: %w", i, path, err)
			}
			inheritOnly := ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0
			switch ace.Header.AceType {
			case windows.ACCESS_DENIED_ACE_TYPE, aceTypeAccessDeniedCallback:
				continue
			case windows.ACCESS_ALLOWED_ACE_TYPE, aceTypeAccessAllowedCallback:
				sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
				if isTrusted(sid) || (inheritOnly && sid.Equals(creatorOwner)) {
					continue
				}
				s := sid.String()
				if !seen[s] {
					seen[s] = true
					perr.Problems = append(perr.Problems, "it grants access to "+describeSID(sid))
				}
				if ace.Header.AceFlags&windows.INHERITED_ACE == 0 && !seenExplicit[s] {
					seenExplicit[s] = true
					untrustedExplicit = append(untrustedExplicit, s)
				}
			default:
				perr.Problems = append(perr.Problems, fmt.Sprintf("it has an access entry of unsupported type %d", ace.Header.AceType))
				needsReset = true
			}
		}
	}
	if len(perr.Problems) == 0 {
		return nil
	}

	// Restrict access in a single icacls command when possible: disable
	// inheritance (/inheritance:r), grant full control to the user, SYSTEM, and
	// Administrators (/grant:r), and remove each untrusted explicit SID by SID
	// (/remove *SID). Avoid /reset before granting because /reset temporarily
	// re-enables broader parent inheritance and can strip the user's WRITE_DAC
	// when Administrators owns the path. Fall back to /reset only when an
	// unsupported ACE type is present that /remove cannot target by SID.
	inherit := ""
	if isDir {
		inherit = "(OI)(CI)"
	}
	grant := []string{"icacls", path, "/inheritance:r", "/grant:r"}
	for _, t := range trusted {
		grant = append(grant, "*"+t.String()+":"+inherit+"F")
	}
	for _, s := range untrustedExplicit {
		grant = append(grant, "/remove", "*"+s)
	}
	if needsReset {
		perr.Fix = append(perr.Fix, []string{"icacls", path, "/reset"}, grant)
	} else {
		perr.Fix = append(perr.Fix, grant)
	}
	return perr
}

func describeSID(sid *windows.SID) string {
	s := sid.String()
	if account, domain, _, err := sid.LookupAccount(""); err == nil && account != "" {
		if domain != "" {
			account = domain + `\` + account
		}
		return account + " (" + s + ")"
	}
	return s
}
