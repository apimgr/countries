//go:build windows

package updater

import (
	"fmt"

	"golang.org/x/sys/windows"
)

func copyFileSecurity(sourcePath, destinationPath string) error {
	security, err := windows.GetNamedSecurityInfo(sourcePath, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.GROUP_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read installed binary security descriptor: %w", err)
	}
	if security == nil {
		return fmt.Errorf("installed binary has no security descriptor")
	}
	owner, _, err := security.Owner()
	if err != nil {
		return fmt.Errorf("read installed binary owner: %w", err)
	}
	group, _, err := security.Group()
	if err != nil {
		return fmt.Errorf("read installed binary group: %w", err)
	}
	dacl, _, err := security.DACL()
	if err != nil {
		return fmt.Errorf("read installed binary access rules: %w", err)
	}
	control, _, err := security.Control()
	if err != nil {
		return fmt.Errorf("read installed binary access flags: %w", err)
	}
	securityInformation := windows.SECURITY_INFORMATION(windows.OWNER_SECURITY_INFORMATION | windows.GROUP_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION)
	if control&windows.SE_DACL_PROTECTED != 0 {
		securityInformation |= windows.PROTECTED_DACL_SECURITY_INFORMATION
	} else {
		securityInformation |= windows.UNPROTECTED_DACL_SECURITY_INFORMATION
	}
	if err := windows.SetNamedSecurityInfo(destinationPath, windows.SE_FILE_OBJECT, securityInformation, owner, group, dacl, nil); err != nil {
		return fmt.Errorf("apply installed binary security descriptor: %w", err)
	}
	return nil
}
