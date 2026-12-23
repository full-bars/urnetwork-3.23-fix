package main

import (
	"context"
	"io"
	"os"
	"strings"
)

// releaseCheckOffEnv turns the release check off, for an operator who wants
// the provider to make no request to the release feed.
const releaseCheckOffEnv = "URNETWORK_NO_RELEASE_CHECK"

// runChecks says which of the checks of how this provider runs here to make.
type runChecks struct {
	// the state directory is lost with its container or the machine's memory
	state bool
	// a newer release is out and nothing here installs it
	release bool
}

// startRunChecks makes the checks now and starts the release check, until ctx
// ends or the returned stop is called. Warnings go to w as framed blocks.
// Nothing here ever stops the provider, and a check that can't read what it
// needs says nothing.
func startRunChecks(ctx context.Context, w io.Writer, checks runChecks) (stop func()) {
	stateDir, err := providerStateDir()
	if err != nil {
		stateDir = ""
	}
	facts := readHostFacts("/", os.Getenv)
	if checks.state {
		checkStatePersistence(w, "/", os.Getenv, stateDir)
	}
	if checks.release && !releaseCheckDisabled(os.Getenv) {
		return startReleaseCheck(ctx, w, facts.container)
	}
	return func() {}
}

// releaseCheckDisabled reads the opt-out: any value but empty, 0, false or no.
func releaseCheckDisabled(getenv func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv(releaseCheckOffEnv))) {
	case "", "0", "false", "no":
		return false
	}
	return true
}
