package urnettools

import (
	"path/filepath"
)

// openDiagState opens p's state directory for diag. Root walks it without
// following symlinks from the account's home and works with the rights of the
// directory's owner. An ordinary user already has only its own rights, so a
// state directory it reaches through a symlink stays usable.
func openDiagState(p Provider) (*stateDirHandle, error) {
	if diagToolIsRoot() {
		home := p.StateHome
		if home == "" {
			home = homeForUser(p.User)
		}
		return openStateDirIn(home, p.StateDir)
	}
	return openDiagOwnDir(p.StateDir)
}

// openDiagOwnDir opens a directory for a tool that runs without root.
func openDiagOwnDir(path string) (*stateDirHandle, error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	h, err := openStateDirHandle(real)
	if err != nil {
		return nil, err
	}
	h.keepCreatorOwnership()
	return h, nil
}
