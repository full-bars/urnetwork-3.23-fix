package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/urnetwork/connect/extender"
)

// providerTestExecEnv makes the test binary behave as the provider itself, so
// the start-up tests exercise the real main() in a child process instead of a
// re-implementation. It must run before the temporary HOME below.
const providerTestExecEnv = "URNETWORK_PROVIDER_TEST_EXEC"

// The provider writes state, snapshots and event logs under ~/.urnetwork, and
// several code paths log through importantLogf (which also appends to the disk
// events.log). Tests that forget withTempHome used to write those into the
// developer's REAL home: stray client-JWT snapshots, [proxy][url] cap eviction
// lines and [oomcap] acknowledgements in a live provider's events.log.
//
// Point HOME at a throwaway directory for the whole test binary, before any test
// runs, so an un-isolated test can no longer touch real state. withTempHome still
// gives each test its own directory on top of this.
func TestMain(m *testing.M) {
	if execArgs := os.Getenv(providerTestExecEnv); execArgs != "" {
		if signer := os.Getenv("URNETWORK_TEST_OPERATOR_SIGNER"); signer != "" {
			operatorListSigner = common.HexToAddress(signer)
		}
		os.Args = append([]string{"provider"}, strings.Split(execArgs, "\x1f")...)
		main()
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "urnetwork-provider-test-home-*")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", dir)
	os.Setenv("USERPROFILE", dir)
	// no test asks a real router to forward a port: the ones that exercise the
	// mapping set their own router and settings
	os.Setenv(portMappingEnv, "0")
	// globalClientJWTStore, lifetimeStore and globalProxyEarningsStore are built
	// at package init from the real home, before TestMain runs; replace them all
	// so an un-isolated test can never read or write the developer's real state.
	globalClientJWTStore = newClientJWTStore(filepath.Join(dir, ".urnetwork", ".client_jwts.json"))
	lifetimeStore = loadLifetimeMetrics(filepath.Join(dir, ".urnetwork", "lifetime_metrics.json"))
	globalProxyEarningsStore = newProxyEarningsStore(filepath.Join(dir, ".urnetwork", "proxy_earnings.json"))
	// an extender role in a test verifies no borrowed name, so none dials a
	// real site; the camouflage tests install their own verification
	configureExtenderCamouflageRole = func(settings *extender.ExtenderCamouflageRoleSettings) {
		settings.VerifyBorrowName = func(context.Context, string, string) bool { return false }
		settings.After = func(time.Duration) <-chan time.Time { return nil }
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
