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

func unitFileAccount(Provider, string) (*fileAccount, error) { return nil, nil }

func dropToProcessOwner(*exec.Cmd, int) error { return nil }

func dropToTreeOwner(*exec.Cmd, Provider, string) bool { return false }

func checkRootProcess(Provider) error { return nil }

func installAccount(p Provider, _ *fileAccount) string { return p.User }

func isProviderBuild(string) bool { return true }
