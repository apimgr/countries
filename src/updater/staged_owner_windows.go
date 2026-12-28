//go:build windows

package updater

import (
	"errors"
	"os"
)

func verifyStagedOwner(_ os.FileInfo, expectedUID int) error {
	if expectedUID >= 0 {
		return errors.New("Windows staged update owner validation requires an account SID")
	}
	return nil
}
