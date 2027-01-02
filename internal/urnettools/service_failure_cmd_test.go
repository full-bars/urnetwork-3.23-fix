//go:build linux

package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeProviderService puts a fake systemctl first on PATH and makes one
// provider of the current user the only discovered one. show is the output of
// `systemctl show`, controlExit the exit code of start and restart.
func fakeProviderService(t *testing.T, show string, controlExit string) Provider {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"*--value*) echo loaded ;;\n" +
		"*show*) cat \"$FAKE_SHOW\" ;;\n" +
		"*start*) exit \"$FAKE_EXIT\" ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	showPath := filepath.Join(dir, "show")
	if err := os.WriteFile(showPath, []byte(show), 0o644); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "urnetwork")
	if err := os.WriteFile(binary, []byte("not a program"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	t.Setenv("HOME", dir)
	t.Setenv("FAKE_SHOW", showPath)
	t.Setenv("FAKE_EXIT", controlExit)

	p := Provider{Unit: "urnetwork-plainerr.service", User: currentUserName(), Binary: binary, StateDir: dir, Version: "v1"}
	oldSystemd, oldStatus, oldUpdate := discoverSystemdFn, discoverStatusFn, updateDiscoverFn
	one := func() []Provider { return []Provider{p} }
	discoverSystemdFn, discoverStatusFn, updateDiscoverFn = one, one, one
	t.Cleanup(func() {
		discoverSystemdFn, discoverStatusFn, updateDiscoverFn = oldSystemd, oldStatus, oldUpdate
	})
	return p
}

const showExecFailure = "LoadState=loaded\nActiveState=failed\nSubState=failed\nResult=exit-code\nExecMainStatus=203\n"
const showHealthy = "LoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nExecMainStatus=0\n"
const execWords = "can't run on this machine"

func TestStartSaysWhyTheServiceFailed(t *testing.T) {
	fakeProviderService(t, showExecFailure, "1")
	var err error
	out := captureStdout(t, func() { err = cmdStart(nil, true, false) })
	if err == nil {
		t.Fatal("start must still fail")
	}
	if !strings.Contains(out, execWords) || !strings.Contains(out, "next: ") {
		t.Fatalf("start gave no reason:\n%s", out)
	}
}

// systemd accepts a Type=simple start and the process can die right after.
func TestRestartSaysWhyWhenSystemctlSucceedsButTheServiceFailed(t *testing.T) {
	fakeProviderService(t, showExecFailure, "0")
	var err error
	out := captureStdout(t, func() { err = cmdRestart(nil, true, false) })
	if err != nil {
		t.Fatalf("the exit status must not change: %v", err)
	}
	if !strings.Contains(out, execWords) {
		t.Fatalf("restart gave no reason:\n%s", out)
	}
}

func TestStartSaysPermissionFromSystemctlExitCode(t *testing.T) {
	fakeProviderService(t, showHealthy, "4")
	out := captureStdout(t, func() { _ = cmdStart(nil, true, false) })
	want := "why: systemctl refused the request (exit code 4).\n" +
		"next: if the systemctl message above says access is denied, run the same command with sudo.\n"
	if !strings.Contains(out, want) {
		t.Fatalf("exit code 4 message:\n%s", out)
	}
}

func TestStatusSaysWhyTheServiceFailed(t *testing.T) {
	for _, args := range [][]string{{"--plain"}, {"--summary", "--plain"}} {
		fakeProviderService(t, showExecFailure, "0")
		out := captureStdout(t, func() { _ = cmdStatus(args) })
		if !strings.Contains(out, execWords) {
			t.Fatalf("status %v gave no reason:\n%s", args, out)
		}
	}
}

func TestHealthyServiceAddsNothing(t *testing.T) {
	fakeProviderService(t, showHealthy, "0")
	out := captureStdout(t, func() {
		_ = cmdStart(nil, true, false)
		_ = cmdStatus([]string{"--plain"})
	})
	if strings.Contains(out, "why: ") {
		t.Fatalf("a healthy service got a failure message:\n%s", out)
	}
}

// The download fails (no network in the sandbox) and the service is down.
func TestUpdateSaysWhyTheServiceFailed(t *testing.T) {
	fakeProviderService(t, showExecFailure, "0")
	var err error
	out := captureStdout(t, func() {
		err = cmdUpdate([]string{"--tag", "v9999.1.1-1", "--digest", strings.Repeat("0", 64), "--url", "http://127.0.0.1:1/x"}, true, false)
	})
	if err == nil {
		t.Fatalf("update should fail:\n%s", out)
	}
	if !strings.Contains(out, "the provider service is also failing:\nwhy: ") || !strings.Contains(out, execWords) {
		t.Fatalf("update gave no separate reason (err %v):\n%s", err, out)
	}
}

func TestFailedUpdateOfAHealthyServiceAddsNothing(t *testing.T) {
	fakeProviderService(t, showHealthy, "0")
	var err error
	out := captureStdout(t, func() {
		err = cmdUpdate([]string{"--tag", "v9999.1.1-1", "--digest", strings.Repeat("0", 64), "--url", "http://127.0.0.1:1/x"}, true, false)
	})
	if err == nil {
		t.Fatalf("update should fail:\n%s", out)
	}
	if strings.Contains(out, "also failing") || strings.Contains(out, "why: ") {
		t.Fatalf("a healthy service got a failure message:\n%s", out)
	}
}
