//go:build windows

package urnettools

import (
	"errors"
	"os"
)

// Windows has no root account, so diag never opens a log on behalf of another
// account there.
var errDiagNoAccount = errors.New("reading a log for another account is not supported on windows")

func diagOpenLogForAccount(string, *stateDirHandle) (*os.File, error) { return nil, errDiagNoAccount }

func diagOpenOutputForAccount(string, *stateDirHandle) (*os.File, error) {
	return nil, errDiagNoAccount
}
