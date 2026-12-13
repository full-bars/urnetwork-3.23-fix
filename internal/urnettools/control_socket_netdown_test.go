package urnettools

import (
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
)

// Current Windows runners answer a dial to a missing Unix socket path with WSAENETDOWN
// (10050, "A socket operation encountered a dead network"). It must read as "socket
// unavailable", so the settings queue fallback and the "provider is not running" hint work.
func TestIsSocketUnavailableTreatsWinsockNetDownAsUnavailable(t *testing.T) {
	dial := func(inner error) error {
		return &net.OpError{Op: "dial", Net: "unix", Addr: &net.UnixAddr{Name: "provider.sock", Net: "unix"}, Err: &os.SyscallError{Syscall: "connect", Err: inner}}
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"netdown errno", dial(syscall.Errno(10050)), true},
		{"netdown errno bare", syscall.Errno(10050), true},
		{"netdown text only", errors.New("dial unix provider.sock: connect: A socket operation encountered a dead network."), true},
		{"missing file", dial(syscall.ENOENT), true},
		{"refused", dial(syscall.ECONNREFUSED), true},
		{"permission denied is not unavailable", dial(syscall.EACCES), false},
		{"unrelated errno", dial(syscall.Errno(10049)), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isSocketUnavailable(tc.err); got != tc.want {
				t.Fatalf("isSocketUnavailable(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestClassifySocketDialErrorWrapsWinsockNetDown(t *testing.T) {
	orig := sameUserProviderRunningFn
	sameUserProviderRunningFn = func(string) bool { return false }
	t.Cleanup(func() { sameUserProviderRunningFn = orig })

	raw := &net.OpError{Op: "dial", Net: "unix", Err: &os.SyscallError{Syscall: "connect", Err: syscall.Errno(10050)}}
	err := classifySocketDialError("provider.sock", raw)
	var hint *socketHintError
	if !errors.As(err, &hint) {
		t.Fatalf("error %v is not a socket hint", err)
	}
	if !isWinsockNetDown(err) {
		t.Fatalf("the hint error lost its cause: %v", err)
	}
}

// sendSocketRequest returns the hint error, and applySetOverride asks isSocketUnavailable about
// it again to decide on the queue fallback. A runner error that carries only text must survive
// that second question, because the hint text no longer holds the platform wording.
func TestIsSocketUnavailableAcceptsItsOwnHintError(t *testing.T) {
	orig := sameUserProviderRunningFn
	sameUserProviderRunningFn = func(string) bool { return false }
	t.Cleanup(func() { sameUserProviderRunningFn = orig })

	raw := errors.New("dial unix provider.sock: connect: A socket operation encountered a dead network.")
	hint := classifySocketDialError("provider.sock", raw)
	if !isSocketUnavailable(hint) {
		t.Fatalf("isSocketUnavailable(%v) = false, want true so the queue fallback runs", hint)
	}
}
