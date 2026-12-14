package urnettools

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

func TestControlSocketHint_ThreeCases(t *testing.T) {
	makeStaleSocket := func(t *testing.T, sockPath string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Skipf("cannot bind test unix socket %s: %v", sockPath, err)
		}
		if uln, ok := ln.(*net.UnixListener); ok {
			uln.SetUnlinkOnClose(false)
		}
		if err := ln.Close(); err != nil {
			t.Fatalf("close listener: %v", err)
		}
	}

	cases := []struct {
		name            string
		staleSocket     bool
		providerRunning bool
		wantSubstrings  []string
		wantErrno       syscall.Errno
	}{
		{
			name:            "missing_socket_no_provider",
			staleSocket:     false,
			providerRunning: false,
			wantSubstrings:  []string{"provider is not running", "provider.sock"},
			wantErrno:       syscall.ENOENT,
		},
		{
			name:            "stale_socket_no_provider",
			staleSocket:     true,
			providerRunning: false,
			wantSubstrings:  []string{"provider is not running", "provider.sock"},
			wantErrno:       syscall.ECONNREFUSED,
		},
		{
			name:            "running_provider_missing_socket",
			staleSocket:     false,
			providerRunning: true,
			wantSubstrings:  []string{"provider is running", "control socket", "provider.sock", "does not answer", "Restart the provider to rebind it"},
			wantErrno:       syscall.ENOENT,
		},
		{
			name:            "running_provider_stale_socket",
			staleSocket:     true,
			providerRunning: true,
			wantSubstrings:  []string{"provider is running", "control socket", "provider.sock", "does not answer", "Restart the provider to rebind it"},
			wantErrno:       syscall.ECONNREFUSED,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A short directory keeps the socket path under the sun_path limit (104 bytes on
			// macOS). t.TempDir adds the test name, which pushes the path over it, and connect then
			// fails with EINVAL where this table expects ENOENT or ECONNREFUSED.
			home, err := os.MkdirTemp("", "ush")
			if err != nil {
				t.Fatalf("mkdir temp: %v", err)
			}
			t.Cleanup(func() { os.RemoveAll(home) })
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			stateDir := filepath.Join(home, ".urnetwork")
			sockPath := filepath.Join(stateDir, "provider.sock")
			if len(sockPath) > 100 {
				t.Fatalf("socket path is %d bytes, over the 104 byte sun_path limit of macOS: %s", len(sockPath), sockPath)
			}
			if tc.staleSocket {
				makeStaleSocket(t, sockPath)
			}

			orig := sameUserProviderRunningFn
			sameUserProviderRunningFn = func(gotPath string) bool {
				if gotPath != sockPath {
					t.Errorf("sameUserProviderRunningFn path = %q, want %q", gotPath, sockPath)
				}
				return tc.providerRunning
			}
			t.Cleanup(func() { sameUserProviderRunningFn = orig })

			_, err = dialControlSocket(controlRequest{Cmd: "status"})
			if err == nil {
				t.Fatal("expected dialControlSocket to fail")
			}
			msg := err.Error()
			for _, want := range tc.wantSubstrings {
				if !strings.Contains(msg, want) {
					t.Errorf("error %q missing %q", msg, want)
				}
			}
			if !strings.Contains(msg, sockPath) {
				t.Errorf("error %q missing socket path %q", msg, sockPath)
			}
			if strings.Contains(msg, "—") || strings.Contains(msg, ";") {
				t.Errorf("error %q contains forbidden punctuation", msg)
			}
			if !isSocketUnavailable(err) {
				t.Errorf("isSocketUnavailable(%v) = false, want true", err)
			}
			// Winsock reports 10050, 10061 or 10022 (a long path) here, and none of them equals the
			// Unix errno this table lists, so the errno check holds on Unix systems only.
			if runtime.GOOS != "windows" && !errors.Is(err, tc.wantErrno) {
				t.Errorf("errors.Is(%v, %v) = false, want true", err, tc.wantErrno)
			}

			// Verify top's Fetch + lost() path surfaces the same clear message.
			p := Provider{StateDir: stateDir, Running: tc.providerRunning}
			_, topErr := (socketTopSource{}).Fetch(p)
			if topErr == nil {
				t.Fatal("expected socketTopSource.Fetch to fail")
			}
			m := newTopModel([]Provider{p}, 0, time.Second, tui.DefaultTheme(), time.Now)
			m.apply(0, nil, topErr)
			if m.conn != topDisconnected {
				t.Fatalf("conn = %v, want topDisconnected", m.conn)
			}
			for _, want := range tc.wantSubstrings {
				if !strings.Contains(m.lastErr, want) {
					t.Errorf("top lastErr %q missing %q", m.lastErr, want)
				}
			}
		})
	}
}

func TestSameUserProviderRunning_UsesDiscoverProcesses(t *testing.T) {
	orig := discoverProcessesFn
	t.Cleanup(func() { discoverProcessesFn = orig })

	me := currentUserName()
	if me == "" {
		t.Skip("currentUserName() empty")
	}
	stateDir := filepath.Join("/tmp", "ur-state-test")
	sockPath := filepath.Join(stateDir, "provider.sock")

	discoverProcessesFn = func() []Provider {
		return []Provider{
			{User: me, StateDir: stateDir, PID: 1234, Running: true},
		}
	}
	if !sameUserProviderRunning(sockPath) {
		t.Fatal("expected sameUserProviderRunning = true for matching user and state dir")
	}

	discoverProcessesFn = func() []Provider {
		return []Provider{
			{User: "other-user-never-me", StateDir: stateDir, PID: 1234, Running: true},
		}
	}
	if sameUserProviderRunning(sockPath) {
		t.Fatal("expected sameUserProviderRunning = false for different user")
	}

	discoverProcessesFn = func() []Provider {
		return []Provider{
			{User: me, StateDir: filepath.Join("/tmp", "other-state-dir"), PID: 1234, Running: true},
		}
	}
	if sameUserProviderRunning(sockPath) {
		t.Fatal("expected sameUserProviderRunning = false for different state dir")
	}
}
