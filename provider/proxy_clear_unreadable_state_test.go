package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docopt/docopt-go"
)

// An unreadable proxy.state must not swallow the error or prevent URL cache clearing:
// the internal servers and URL cache must be cleared, reload triggered, and the unreadable
// state reported to the operator.
func TestProxyRemoveAllReportsUnreadableStateAndClearsCache(t *testing.T) {
	withTempHome(t)

	// Seed internal config
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ProxyConfig{Servers: map[string]string{"1.2.3.4:1080": ""}}
	writeProxyConfig(cfg)

	// Seed URL cache
	if err := writeProxyURLState(&ProxyURLState{Cache: map[string]ProxyURLEntry{"5.6.7.8:1080": {}}}); err != nil {
		t.Fatal(err)
	}

	// Corrupt proxy.state
	statePath := filepath.Join(home, ".urnetwork", "proxy.state")
	if err := os.WriteFile(statePath, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}

	stderr := captureStderrFD(t)

	reloadPath, err := proxyReloadPath()
	if err != nil {
		t.Fatal(err)
	}
	before, err := readReloadSeq(reloadPath)
	if err != nil {
		t.Fatal(err)
	}
	proxyRemove(docopt.Opts{"--all": true})

	stderrOutput := stderr()

	if !strings.Contains(stderrOutput, "proxy.state not cleared") {
		t.Fatalf("expected stderr to report 'proxy.state not cleared', got:\n%s", stderrOutput)
	}

	// Internal config cleared
	afterCfg := readProxyConfig()
	if len(afterCfg.Servers) != 0 {
		t.Fatalf("internal config not cleared: %v", afterCfg.Servers)
	}

	// URL cache cleared past the unreadable state
	afterURL, err := readProxyURLState()
	if err != nil || len(afterURL.Cache) != 0 {
		t.Fatalf("URL cache not cleared: %v, err=%v", afterURL, err)
	}

	// Reload trigger written
	seq, err := readReloadSeq(reloadPath)
	if err != nil || seq < before+2 {
		t.Fatalf("reload trigger seq = %d (%v), want at least %d (config write and completed clear)", seq, err, before+2)
	}
}

func TestProxyRemoveAllTriggersReloadWhenLockFails(t *testing.T) {
	withTempHome(t)
	release, err := acquireProxyLock()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	proxyRemove(docopt.Opts{"--all": true})
	path, err := proxyReloadPath()
	if err != nil {
		t.Fatal(err)
	}
	seq, err := readReloadSeq(path)
	if err != nil || seq == 0 {
		t.Fatalf("reload trigger seq = %d (%v), want a reload even after lock failure", seq, err)
	}
}

// captureStderrFD collects stderr until the returned func is called. Goroutines
// left in the process log to stderr while a test runs, so reassigning os.Stderr
// races with them. File descriptor 2 is redirected instead where supported.
func captureStderrFD(t *testing.T) func() string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	var restore func()
	if stderrFDRedirectSupported {
		fd := int(os.Stderr.Fd())
		saved, err := saveFD(fd)
		if err != nil {
			t.Fatal(err)
		}
		if err := duplicateFD(int(w.Fd()), fd); err != nil {
			closeFD(saved)
			t.Fatal(err)
		}
		restore = func() {
			_ = duplicateFD(saved, fd)
			closeFD(saved)
		}
	} else {
		oldStderr := os.Stderr
		os.Stderr = w
		restore = func() { os.Stderr = oldStderr }
	}
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(&buf, r)
	}()
	return func() string {
		restore()
		w.Close()
		<-done
		r.Close()
		return buf.String()
	}
}
