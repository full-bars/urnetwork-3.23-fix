package urnettools

import (
	"os"
	"os/exec"
)

// fileAccount has no use on Windows: the tool keeps the caller's rights.
type fileAccount struct{}

func (a *fileAccount) run(fn func() error) error { return fn() }

func accountForDir(string, string) *fileAccount { return nil }

func accountForBinary(Provider) (*fileAccount, error) { return nil, nil }

func openInstallSource(src, _ string, _ *fileAccount) (*os.File, error) { return os.Open(src) }

func runAsFileOwner(cmd *exec.Cmd, _ string) ([]byte, error) { return cmd.Output() }

func accountRightsHint(err error, _ string, _ *fileAccount) error { return err }

func dropToProcessOwner(*exec.Cmd, int) error { return nil }

func isProviderBuild(string) bool { return true }
