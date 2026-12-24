package urnettools

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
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

// openDiagRoot opens <state dir>/diag, where bundles live. With create it is
// made when missing, and handed to the owner of the state directory when an
// earlier root run left it with root, so the provider can still use it.
func openDiagRoot(p Provider, create bool) (*stateDirHandle, error) {
	if !diagToolIsRoot() {
		path := filepath.Join(p.StateDir, "diag")
		if create {
			if err := os.MkdirAll(path, 0o700); err != nil {
				return nil, err
			}
		}
		return openDiagOwnDir(path)
	}
	state, err := openDiagState(p)
	if err != nil {
		return nil, err
	}
	defer state.Close()
	root, err := state.openDir("diag")
	if create && errors.Is(err, fs.ErrNotExist) {
		return state.mkdirOwned("diag")
	}
	if err != nil {
		return nil, err
	}
	if create {
		if err := root.handToOwner(); err != nil {
			root.Close()
			return nil, err
		}
	}
	return root, nil
}

// diagBundle is an open bundle directory and the directory that holds it.
// Everything the tool adds to a bundle goes through these two handles, so a
// path that changes later cannot redirect a write or a change of owner.
type diagBundle struct {
	parent *stateDirHandle
	dir    *stateDirHandle
	name   string
	// accountHome is the home directory of the provider's account. A share
	// archive replaces it, because it carries the account name.
	accountHome string
}

func (b *diagBundle) Close() {
	b.dir.Close()
	b.parent.Close()
}

// openDiagReplyBundle opens the bundle a provider named in its reply. Only the
// bundle name is taken from the reply: the directory must be <state dir>/diag.
func openDiagReplyBundle(p Provider, replyDir string) (*diagBundle, error) {
	clean := filepath.Clean(replyDir)
	if filepath.Base(filepath.Dir(clean)) != "diag" {
		return nil, fmt.Errorf("%q is not a bundle in %s", replyDir, filepath.Join(p.StateDir, "diag"))
	}
	parent, err := openDiagRoot(p, false)
	if err != nil {
		return nil, err
	}
	name := filepath.Base(clean)
	dir, err := parent.openDir(name)
	if err != nil {
		parent.Close()
		return nil, err
	}
	return &diagBundle{parent: parent, dir: dir, name: name, accountHome: diagHomeForUser(p.User)}, nil
}

// newDiagBundle makes a new bundle directory in parent. A second bundle in the
// same second gets a suffix. It takes ownership of parent on success.
func newDiagBundle(parent *stateDirHandle, name string) (*diagBundle, error) {
	for i := 1; i <= 10; i++ {
		candidate := name
		if i > 1 {
			candidate = fmt.Sprintf("%s-%d", name, i)
		}
		dir, err := parent.mkdirOwned(candidate)
		if err == nil {
			return &diagBundle{parent: parent, dir: dir, name: candidate}, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("every bundle name near %s already exists", filepath.Join(parent.Path(), name))
}

// newStuckDiagBundle makes the bundle directory for a provider that did not
// answer. When the state directory cannot be used it falls back to the working
// directory and returns why. That bundle stays with the user who ran the tool.
func newStuckDiagBundle(p Provider, stamp string) (bundle *diagBundle, fallback error, err error) {
	defer func() {
		if bundle != nil {
			bundle.accountHome = diagHomeForUser(p.User)
		}
	}()
	parent, stateErr := openDiagRoot(p, true)
	if stateErr == nil {
		if bundle, stateErr = newDiagBundle(parent, stamp+"-stuck"); stateErr == nil {
			return bundle, nil, nil
		}
		parent.Close()
	}
	parent, err = openStateDirHandle(".")
	if err != nil {
		return nil, stateErr, err
	}
	parent.keepCreatorOwnership()
	bundle, err = newDiagBundle(parent, "diag-stuck-"+stamp)
	if err != nil {
		parent.Close()
		return nil, stateErr, err
	}
	return bundle, stateErr, nil
}

// diagWriteNew writes body to the new file name in dir.
func diagWriteNew(dir *stateDirHandle, name, body string) error {
	f, err := dir.createExclusive(name)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, body)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// diagTempName returns a name in dir that nobody can predict, for a file that
// is renamed into place once it is complete.
func diagTempName(prefix string) string { return "." + prefix + "-" + rand.Text() + ".tmp" }

// diagReplaceFile writes body to a temporary file in dir and renames it to
// name. The rename replaces a symlink at name, never its target.
func diagReplaceFile(dir *stateDirHandle, name, body string) error {
	tmp := diagTempName("diag-write")
	err := diagWriteNew(dir, tmp, body)
	if err == nil {
		err = dir.rename(tmp, name)
	}
	if err != nil {
		_ = dir.unlink(tmp)
	}
	return err
}
