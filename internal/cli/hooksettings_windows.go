//go:build windows

package cli

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// createHookTemporary creates the replacement of a settings file. Other than
// platform.CreateTemp it takes the permissions of its directory: other accounts
// may read these files.
func createHookTemporary(dir, pattern string) (*os.File, error) { return os.CreateTemp(dir, pattern) }

// copyHookAccess gives the file to the access list of from, if that exists. It works
// by path, because a handle of os.CreateTemp has no right to change the list.
func copyHookAccess(from, to string) error {
	sd, err := windows.GetNamedSecurityInfo(from, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var control windows.SECURITY_DESCRIPTOR_CONTROL
	var acl *windows.ACL
	if err == nil {
		control, _, err = sd.Control()
	}
	if err == nil {
		acl, _, err = sd.DACL()
	}
	if err == nil {
		// Decides whether the entries of the directory apply too.
		inheritance := windows.SECURITY_INFORMATION(windows.UNPROTECTED_DACL_SECURITY_INFORMATION)
		if control&windows.SE_DACL_PROTECTED != 0 {
			inheritance = windows.PROTECTED_DACL_SECURITY_INFORMATION
		}
		err = windows.SetNamedSecurityInfo(to, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|inheritance, nil, nil, acl, nil)
	}
	if err != nil {
		return fmt.Errorf("cannot keep the permissions of %s, so it was left as it is: %w", from, err)
	}
	return nil
}
