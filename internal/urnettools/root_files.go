package urnettools

import (
	"os"
	"path/filepath"
)

// writeHomeFile writes a file below home, the caller's $HOME, and creates its
// directory. sudo can keep the $HOME of the account that called it, always on
// macOS. That account could plant a link at path, so root then writes with the
// account's rights.
func writeHomeFile(home, path string, data []byte, perm, dirPerm os.FileMode) error {
	account := accountForDir(home, "")
	return account.run(func() error {
		if err := os.MkdirAll(filepath.Dir(path), dirPerm); err != nil {
			return err
		}
		if account == nil {
			return os.WriteFile(path, data, perm)
		}
		// A rename also replaces a file an older root run left behind.
		return writeFileAtomic(path, data, perm)
	})
}
