//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect"
)

func TestHotSwapPreflightValidation(t *testing.T) {
	// Setup isolated HOME
	tempHome := t.TempDir()
	origHome := os.Getenv("HOME")
	defer os.Setenv("HOME", origHome)
	os.Setenv("HOME", tempHome)

	urDir := filepath.Join(tempHome, ".urnetwork")
	if err := os.MkdirAll(urDir, 0700); err != nil {
		t.Fatal(err)
	}

	// 1. Missing JWT should fail
	dummyOpts := docopt.Opts{}
	err := runHotSwapChildPreflight(dummyOpts, "https://127.0.0.1:443")
	if err == nil {
		t.Errorf("expected error on missing JWT, got nil")
	}

	// 2. Expired JWT should fail
	expiredToken := createFakeJWT(time.Now().Add(-1 * time.Hour).Unix())
	jwtPath := filepath.Join(urDir, "jwt")
	if err := os.WriteFile(jwtPath, []byte(expiredToken), 0600); err != nil {
		t.Fatal(err)
	}

	err = runHotSwapChildPreflight(dummyOpts, "https://127.0.0.1:443")
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("expired")) {
		t.Errorf("expected token expired error, got: %v", err)
	}

	// 3. Valid future JWT with local listener should pass
	validToken := createFakeJWT(time.Now().Add(24 * time.Hour).Unix())
	if err := os.WriteFile(jwtPath, []byte(validToken), 0600); err != nil {
		t.Fatal(err)
	}

	// Start a mock API listener to verify dial
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	mockApiUrl := "http://" + listener.Addr().String()
	err = runHotSwapChildPreflight(dummyOpts, mockApiUrl)
	if err != nil {
		t.Errorf("expected valid preflight to succeed, got: %v", err)
	}
}

func TestHotSwapHandshakeSuccess(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentSock := os.NewFile(uintptr(fds[0]), "parent")
	childSock := os.NewFile(uintptr(fds[1]), "child")
	defer parentSock.Close()
	defer childSock.Close()

	// Setup isolated HOME with valid JWT
	tempHome := t.TempDir()
	origHome := os.Getenv("HOME")
	defer os.Setenv("HOME", origHome)
	os.Setenv("HOME", tempHome)

	urDir := filepath.Join(tempHome, ".urnetwork")
	_ = os.MkdirAll(urDir, 0700)
	validToken := createFakeJWT(time.Now().Add(48 * time.Hour).Unix())
	_ = os.WriteFile(filepath.Join(urDir, "jwt"), []byte(validToken), 0600)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	mockApiUrl := "http://" + listener.Addr().String()

	childDone := make(chan error, 1)

	// Run child handshake in goroutine
	go func() {
		childDone <- runHotSwapChildHandshake(childSock, docopt.Opts{}, mockApiUrl)
	}()

	// Parent side verification
	parentReader := bufio.NewReader(parentSock)

	// 1. Parent reads READY
	msg, err := readHotswapMessage(parentReader)
	if err != nil {
		t.Fatalf("parent read READY: %v", err)
	}
	if msg.Type != HotswapMsgReady {
		t.Fatalf("expected READY, got %s (err=%s)", msg.Type, msg.Error)
	}

	// 2. Parent sends TAKEOVER
	if err := writeHotswapMessage(parentSock, HotswapMessage{
		Type: HotswapMsgTakeover,
		PID:  os.Getpid(),
	}); err != nil {
		t.Fatalf("parent send TAKEOVER: %v", err)
	}

	// 3. Child completes handshake
	select {
	case err := <-childDone:
		if err != nil {
			t.Fatalf("child handshake failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for child handshake")
	}

	// 4. Child sends ACK
	if err := runHotSwapChildAck(childSock); err != nil {
		t.Fatalf("child send ACK: %v", err)
	}

	ackMsg, err := readHotswapMessage(parentReader)
	if err != nil {
		t.Fatalf("parent read ACK: %v", err)
	}
	if ackMsg.Type != HotswapMsgAck {
		t.Fatalf("expected ACK, got %s", ackMsg.Type)
	}
}

func TestHotSwapHandshakeChildFailure(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentSock := os.NewFile(uintptr(fds[0]), "parent")
	childSock := os.NewFile(uintptr(fds[1]), "child")
	defer parentSock.Close()
	defer childSock.Close()

	// Empty HOME with no JWT should trigger ERROR message
	tempHome := t.TempDir()
	origHome := os.Getenv("HOME")
	defer os.Setenv("HOME", origHome)
	os.Setenv("HOME", tempHome)

	childDone := make(chan error, 1)
	go func() {
		childDone <- runHotSwapChildHandshake(childSock, docopt.Opts{}, "https://127.0.0.1:443")
	}()

	parentReader := bufio.NewReader(parentSock)
	msg, err := readHotswapMessage(parentReader)
	if err != nil {
		t.Fatalf("parent read message: %v", err)
	}
	if msg.Type != HotswapMsgError {
		t.Fatalf("expected ERROR message, got %s", msg.Type)
	}
	if msg.Error == "" {
		t.Errorf("expected error message content, got empty string")
	}

	select {
	case err := <-childDone:
		if err == nil {
			t.Fatal("expected child handshake to return error, got nil")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for child handshake to fail")
	}
}

func TestYieldCoordinatorSession(t *testing.T) {
	ClearCoordinatorClosers()
	called1 := false
	called2 := false
	RegisterCoordinatorCloser(func() {
		called1 = true
	})
	RegisterCoordinatorCloser(func() {
		called2 = true
	})

	yieldCoordinatorSession()

	if !called1 || !called2 {
		t.Errorf("expected all coordinator closers to be called: called1=%v called2=%v", called1, called2)
	}

	// Clearing closers
	ClearCoordinatorClosers()
	called1 = false
	called2 = false
	yieldCoordinatorSession()
	if called1 || called2 {
		t.Errorf("expected no closers to be called after clearing")
	}
}

func TestNotifySystemdMainPID(t *testing.T) {
	tempDir := t.TempDir()
	sockPath := filepath.Join(tempDir, "notify.sock")

	l, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sockPath, Net: "unixgram"})
	if err != nil {
		t.Fatalf("listen unixgram: %v", err)
	}
	defer l.Close()

	origNotify := os.Getenv("NOTIFY_SOCKET")
	defer os.Setenv("NOTIFY_SOCKET", origNotify)
	os.Setenv("NOTIFY_SOCKET", sockPath)

	if err := notifySystemdMainPID(45678); err != nil {
		t.Fatalf("notifySystemdMainPID: %v", err)
	}

	buf := make([]byte, 128)
	n, err := l.Read(buf)
	if err != nil {
		t.Fatalf("read notify socket: %v", err)
	}

	got := string(buf[:n])
	want := "MAINPID=45678\n"
	if got != want {
		t.Errorf("got notify payload %q, want %q", got, want)
	}
}

func TestHotSwapCanaryHandshake(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentSock := os.NewFile(uintptr(fds[0]), "parent")
	childSock := os.NewFile(uintptr(fds[1]), "child")
	defer parentSock.Close()
	defer childSock.Close()

	tempHome := t.TempDir()
	origHome := os.Getenv("HOME")
	defer os.Setenv("HOME", origHome)
	os.Setenv("HOME", tempHome)

	urDir := filepath.Join(tempHome, ".urnetwork")
	_ = os.MkdirAll(urDir, 0700)
	validToken := createFakeJWT(time.Now().Add(48 * time.Hour).Unix())
	_ = os.WriteFile(filepath.Join(urDir, "jwt"), []byte(validToken), 0600)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	mockApiUrl := "http://" + listener.Addr().String()

	origExit := exitFunc
	exitCalled := make(chan int, 1)
	exitFunc = func(code int) {
		exitCalled <- code
	}
	defer func() { exitFunc = origExit }()

	childDone := make(chan error, 1)
	go func() {
		childDone <- runHotSwapChildHandshake(childSock, docopt.Opts{}, mockApiUrl)
	}()

	parentReader := bufio.NewReader(parentSock)
	msg, err := readHotswapMessage(parentReader)
	if err != nil {
		t.Fatalf("parent read READY: %v", err)
	}
	if msg.Type != HotswapMsgReady {
		t.Fatalf("expected READY, got %s", msg.Type)
	}

	// Send CANARY_DONE from parent
	if err := writeHotswapMessage(parentSock, HotswapMessage{
		Type: HotswapMsgCanaryDone,
		PID:  1,
	}); err != nil {
		t.Fatalf("parent send CANARY_DONE: %v", err)
	}

	select {
	case code := <-exitCalled:
		if code != 0 {
			t.Errorf("expected exit code 0 on CANARY_DONE, got %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for canary exit on CANARY_DONE")
	}
}

func TestHotSwapParentPID1ExecveSuccess(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentFile := os.NewFile(uintptr(fds[0]), "parent")
	childFile := os.NewFile(uintptr(fds[1]), "child")
	defer parentFile.Close()
	defer childFile.Close()

	origGetpid := getpidFunc
	origExecInPlace := execInPlaceFunc
	origSpawn := spawnCandidateFunc
	defer func() {
		getpidFunc = origGetpid
		execInPlaceFunc = origExecInPlace
		spawnCandidateFunc = origSpawn
	}()

	getpidFunc = func() int { return 1 } // simulate Docker PID 1

	execCalled := make(chan struct{}, 1)
	execInPlaceFunc = func(exe string, args []string, env []string) error {
		// Verify URNETWORK_HOTSWAP is stripped from cleanEnv
		for _, e := range env {
			if e == EnvHotSwap+"=1" {
				t.Errorf("cleanEnv should not contain %s", EnvHotSwap)
			}
		}
		execCalled <- struct{}{}
		return nil
	}

	ring := &AuditRing{path: t.TempDir() + "/audit.json"}
	prevRing := globalAuditRing
	globalAuditRing = ring
	defer func() { globalAuditRing = prevRing }()
	prevPersist := lastAuditPersist
	defer func() { lastAuditPersist = prevPersist }()

	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		return &HotswapParentSession{
			childCmd: nil,
			parentFd: parentFile,
			Reader:   bufio.NewReader(parentFile),
			Writer:   parentFile,
		}, nil
	}

	coordinatorYielded := false
	ClearCoordinatorClosers()
	RegisterCoordinatorCloser(func() {
		coordinatorYielded = true
	})

	// Simulate candidate announcing READY on childFile
	childDone := make(chan struct{})
	go func() {
		defer close(childDone)
		childReader := bufio.NewReader(childFile)
		_ = writeHotswapMessage(childFile, HotswapMessage{
			Type:    HotswapMsgReady,
			PID:     2,
			Version: "v3.23.0-fix.31.0",
		})
		// Candidate waits for CANARY_DONE
		resp, _ := readHotswapMessage(childReader)
		if resp.Type != HotswapMsgCanaryDone {
			t.Errorf("candidate expected CANARY_DONE, got %s", resp.Type)
		}
	}()

	err = runHotSwapParentHandoff(context.Background(), func() {}, docopt.Opts{})
	if err != nil {
		t.Fatalf("runHotSwapParentHandoff returned error: %v", err)
	}

	select {
	case <-execCalled:
		// success
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-place execve call")
	}

	select {
	case <-childDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for candidate goroutine to finish")
	}

	if !coordinatorYielded {
		t.Errorf("expected coordinator session to be yielded before execve")
	}
	assertHotSwapEntryRecorded(t, ring, "docker execve branch")
}

func TestHotSwapParentPID1PreflightFailurePreservesProcess(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentFile := os.NewFile(uintptr(fds[0]), "parent")
	childFile := os.NewFile(uintptr(fds[1]), "child")
	defer parentFile.Close()
	defer childFile.Close()

	origGetpid := getpidFunc
	origExecInPlace := execInPlaceFunc
	origSpawn := spawnCandidateFunc
	defer func() {
		getpidFunc = origGetpid
		execInPlaceFunc = origExecInPlace
		spawnCandidateFunc = origSpawn
	}()

	getpidFunc = func() int { return 1 }

	execCalled := false
	execInPlaceFunc = func(exe string, args []string, env []string) error {
		execCalled = true
		return nil
	}

	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		return &HotswapParentSession{
			childCmd: nil,
			parentFd: parentFile,
			Reader:   bufio.NewReader(parentFile),
			Writer:   parentFile,
		}, nil
	}

	coordinatorYielded := false
	ClearCoordinatorClosers()
	RegisterCoordinatorCloser(func() {
		coordinatorYielded = true
	})

	// Simulate candidate reporting ERROR
	go func() {
		_ = writeHotswapMessage(childFile, HotswapMessage{
			Type:  HotswapMsgError,
			PID:   2,
			Error: "simulated pre-flight failure",
		})
	}()

	err = runHotSwapParentHandoff(context.Background(), func() {}, docopt.Opts{})
	if err == nil {
		t.Fatal("expected error on candidate preflight failure, got nil")
	}

	if execCalled {
		t.Errorf("execve must NOT be called on preflight failure")
	}
	if coordinatorYielded {
		t.Errorf("coordinator must NOT be yielded on preflight failure")
	}
}

func TestHotSwapPreflightPermissionHealing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission healing is unobservable as root (CAP_DAC_OVERRIDE)")
	}

	tempHome := t.TempDir()
	origHome := os.Getenv("HOME")
	defer os.Setenv("HOME", origHome)
	os.Setenv("HOME", tempHome)

	urDir := filepath.Join(tempHome, ".urnetwork")
	_ = os.MkdirAll(urDir, 0700)
	validToken := createFakeJWT(time.Now().Add(48 * time.Hour).Unix())
	jwtPath := filepath.Join(urDir, "jwt")
	_ = os.WriteFile(jwtPath, []byte(validToken), 0600)

	// Restrict permissions to unreadable
	_ = os.Chmod(jwtPath, 0000)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	mockApiUrl := "http://" + listener.Addr().String()

	err = runHotSwapChildPreflight(docopt.Opts{}, mockApiUrl)
	if err != nil {
		t.Fatalf("expected preflight to heal permissions and succeed, got: %v", err)
	}

	fi, err := os.Stat(jwtPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Errorf("expected healed permissions 0600, got %v", fi.Mode().Perm())
	}
}

func TestHotSwapParentStandardBatonSuccess(t *testing.T) {
	t.Setenv("INVOCATION_ID", "")
	t.Setenv("NOTIFY_SOCKET", "")

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentFile := os.NewFile(uintptr(fds[0]), "parent")
	childFile := os.NewFile(uintptr(fds[1]), "child")
	defer parentFile.Close()
	defer childFile.Close()

	ResetHotSwapStateForTest()
	defer ResetHotSwapStateForTest()

	origGetpid := getpidFunc
	origSpawn := spawnCandidateFunc
	origExit := exitFunc
	defer func() {
		getpidFunc = origGetpid
		spawnCandidateFunc = origSpawn
		exitFunc = origExit
	}()

	getpidFunc = func() int { return 9999 } // Host non-PID-1
	parentExited := make(chan int, 1)
	exitFunc = func(code int) { parentExited <- code }

	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		return &HotswapParentSession{
			childCmd: nil,
			parentFd: parentFile,
			Reader:   bufio.NewReader(parentFile),
			Writer:   parentFile,
		}, nil
	}

	coordinatorYielded := false
	ClearCoordinatorClosers()
	unreg := RegisterCoordinatorCloser(func() {
		coordinatorYielded = true
	})
	defer unreg()

	// Child simulation: announce READY -> wait TAKEOVER -> send ACK
	childErr := make(chan error, 1)
	go func() {
		childReader := bufio.NewReader(childFile)
		if err := writeHotswapMessage(childFile, HotswapMessage{
			Type:    HotswapMsgReady,
			PID:     10000,
			Version: "v3.23.0-fix.31.0",
		}); err != nil {
			childErr <- err
			return
		}

		msg, err := readHotswapMessage(childReader)
		if err != nil {
			childErr <- err
			return
		}
		if msg.Type != HotswapMsgTakeover {
			childErr <- fmt.Errorf("child expected TAKEOVER, got %s", msg.Type)
			return
		}

		if err := writeHotswapMessage(childFile, HotswapMessage{
			Type: HotswapMsgAck,
			PID:  10000,
		}); err != nil {
			childErr <- err
			return
		}
		childErr <- nil
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err = runHotSwapParentHandoff(ctx, cancel, docopt.Opts{})
	if err != nil {
		t.Fatalf("runHotSwapParentHandoff returned error: %v", err)
	}

	select {
	case err := <-childErr:
		if err != nil {
			t.Fatalf("child simulation error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for child simulation")
	}

	// Cancel context to complete drain sleep immediately in test
	cancel()
	select {
	case code := <-parentExited:
		if code != 0 {
			t.Errorf("expected exit code 0 on drain, got %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for parent exit on drain")
	}

	if !coordinatorYielded {
		t.Errorf("expected coordinator session to be yielded during handoff")
	}
}

func TestHotSwapParentStandardBatonAckTimeoutAborts(t *testing.T) {
	t.Setenv("INVOCATION_ID", "")
	t.Setenv("NOTIFY_SOCKET", "")

	ResetHotSwapStateForTest()
	defer ResetHotSwapStateForTest()

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentFile := os.NewFile(uintptr(fds[0]), "parent")
	childFile := os.NewFile(uintptr(fds[1]), "child")
	defer parentFile.Close()
	defer childFile.Close()

	origGetpid := getpidFunc
	origSpawn := spawnCandidateFunc
	defer func() {
		getpidFunc = origGetpid
		spawnCandidateFunc = origSpawn
	}()

	getpidFunc = func() int { return 9999 }

	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		return &HotswapParentSession{
			childCmd: nil,
			parentFd: parentFile,
			Reader:   bufio.NewReader(parentFile),
			Writer:   parentFile,
		}, nil
	}

	// Child announces READY, receives TAKEOVER, but closes connection post-TAKEOVER (crash)
	go func() {
		childReader := bufio.NewReader(childFile)
		_ = writeHotswapMessage(childFile, HotswapMessage{
			Type:    HotswapMsgReady,
			PID:     10000,
			Version: "v3.23.0-fix.31.0",
		})
		_, _ = readHotswapMessage(childReader)
		// Close childFile to simulate candidate crash post-TAKEOVER
		childFile.Close()
	}()

	err = runHotSwapParentHandoff(context.Background(), func() {}, docopt.Opts{})
	if err == nil {
		t.Fatal("expected error on candidate unconfirmed takeover, got nil")
	}
}

func TestHotSwapParentSystemdMissingNotifySocket(t *testing.T) {
	t.Setenv("INVOCATION_ID", "service-invocation-12345")
	t.Setenv("NOTIFY_SOCKET", "")

	ResetHotSwapStateForTest()
	defer ResetHotSwapStateForTest()

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentFile := os.NewFile(uintptr(fds[0]), "parent")
	childFile := os.NewFile(uintptr(fds[1]), "child")
	defer parentFile.Close()
	defer childFile.Close()

	origGetpid := getpidFunc
	origSpawn := spawnCandidateFunc
	defer func() {
		getpidFunc = origGetpid
		spawnCandidateFunc = origSpawn
	}()

	getpidFunc = func() int { return 9999 }

	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		return &HotswapParentSession{
			childCmd: nil,
			parentFd: parentFile,
			Reader:   bufio.NewReader(parentFile),
			Writer:   parentFile,
		}, nil
	}

	go func() {
		_ = writeHotswapMessage(childFile, HotswapMessage{
			Type:    HotswapMsgReady,
			PID:     10000,
			Version: "v3.23.0-fix.31.0",
		})
	}()

	err = runHotSwapParentHandoff(context.Background(), func() {}, docopt.Opts{})
	if err == nil || !strings.Contains(err.Error(), "zero-downtime hotswap unavailable") {
		t.Fatalf("expected hotswap unavailable error when INVOCATION_ID is set without NOTIFY_SOCKET, got %v", err)
	}
}

func TestRegisterCoordinatorCloserUnregister(t *testing.T) {
	ClearCoordinatorClosers()

	called := false
	unreg := RegisterCoordinatorCloser(func() {
		called = true
	})

	// Before unregister, yield calls closer
	yieldCoordinatorSession()
	if !called {
		t.Fatalf("closer was not called")
	}

	// Unregister
	unreg()
	called = false

	// After unregister, closer is not called
	yieldCoordinatorSession()
	if called {
		t.Fatalf("unregistered closer was unexpectedly called (memory leak)")
	}
}

func TestGetHotSwapChildIPCValidation(t *testing.T) {
	origEnv := os.Getenv(EnvHotSwap)
	defer os.Setenv(EnvHotSwap, origEnv)

	// If env var is not set, returns false
	os.Unsetenv(EnvHotSwap)
	if _, isChild := getHotSwapChildIPC(); isChild {
		t.Errorf("expected isChild=false when %s is unset", EnvHotSwap)
	}

	// If env var is set but the descriptor is not a socket, returns false
	// (F-11). Never touch the real fd 3 here: in the test process it belongs
	// to some live Go object, and closing it behind that object's back makes
	// the owner double-close the number after it has been reused by an
	// unrelated socket (this used to break later tests' loopback listeners).
	os.Setenv(EnvHotSwap, "1")

	// An invalid descriptor number.
	if _, isChild := getHotSwapChildIPCFromFd(1 << 20); isChild {
		t.Errorf("expected isChild=false for an invalid descriptor")
	}

	// A valid descriptor that is not a socket (a regular file we own).
	f, err := os.CreateTemp(t.TempDir(), "notsock")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, isChild := getHotSwapChildIPCFromFd(int(f.Fd())); isChild {
		t.Errorf("expected isChild=false for a non-socket descriptor")
	}
}

func TestSanitizeCandidateArgs(t *testing.T) {
	// auth-provide with positional auth code should become pure "provide"
	got := sanitizeCandidateArgs([]string{"auth-provide", "abc123secret", "--user"})
	want := []string{"provide", "--user"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("auth-provide + code: got %v, want %v", got, want)
	}

	// auth-provide with flag-style next arg should not skip it
	got = sanitizeCandidateArgs([]string{"auth-provide", "-f", "--user"})
	want = []string{"provide", "--user"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("auth-provide + flags: got %v, want %v", got, want)
	}

	// -f flag stripped
	got = sanitizeCandidateArgs([]string{"provide", "-f", "--port", "8080"})
	want = []string{"provide", "--port", "8080"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("-f strip: got %v, want %v", got, want)
	}

	// --user_auth and --password flags stripped, including their positional values (separated form)
	got = sanitizeCandidateArgs([]string{"provide", "--user_auth", "admin", "--password", "secret"})
	want = []string{"provide"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("auth args strip: got %v, want %v", got, want)
	}

	// --user_auth=val form (value attached) is fully stripped
	got = sanitizeCandidateArgs([]string{"provide", "--user_auth=admin", "--password=secret"})
	want = []string{"provide"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("attached auth args strip: got %v, want %v", got, want)
	}

	// Full auth-provide invocation sanitized to pure provide
	got = sanitizeCandidateArgs([]string{"auth-provide", "ABC123secret", "-f", "--user_auth", "admin", "--password", "secret"})
	want = []string{"provide"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("full auth-provide sanitize: got %v, want %v", got, want)
	}

	// Normal args pass through unchanged
	got = sanitizeCandidateArgs([]string{"provide", "--port", "8080", "--user"})
	want = []string{"provide", "--port", "8080", "--user"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("passthrough: got %v, want %v", got, want)
	}
}

func TestClientJWTStoreFlockExclusivity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client_jwts.json")
	store := newClientJWTStore(path)

	// First store acquires lock and writes
	if err := store.Put("proxy-1", clientJWTEntry{
		ByClientJWT: "jwt1",
		ClientID:    testClientId,
		MintedAt:    time.Now(),
	}); err != nil {
		t.Fatalf("Put 1 failed: %v", err)
	}

	// Second store instance acquires its own lock (sequential, not concurrent in same process
	// but verifies the lock file mechanism works and doesn't block)
	store2 := newClientJWTStore(path)
	if err := store2.Put("proxy-2", clientJWTEntry{
		ByClientJWT: "jwt2",
		ClientID:    testClientId,
		MintedAt:    time.Now(),
	}); err != nil {
		t.Fatalf("Put 2 (flock acquire) failed: %v", err)
	}

	// Both entries should be present (store2 loaded store1's data + added its own)
	got, ok := store2.Get("proxy-1")
	if !ok {
		t.Error("expected proxy-1 entry to survive after store2 Put")
	}
	if got.ByClientJWT != "jwt1" {
		t.Errorf("proxy-1 JWT = %q, want jwt1 (stale-map overwrite would have lost this)", got.ByClientJWT)
	}
}

// TestHotSwapSessionWithoutChildIsNotADeadCandidate pins the invariant behind
// the drain-liveness monitor: a session with no child process must never be
// reported as a candidate that died.
//
// Wait returns immediately for such a session, so arming the monitor makes its
// select case ready at once. With ctx.Done() also ready after the drain is
// cancelled, Go picks between two ready cases at random, and picking the
// liveness case turns a healthy handoff into exit(1). That is the flake behind
// TestHotSwapParentStandardBatonSuccess, which failed intermittently in CI and
// was masked by the test job's blanket retry.
func TestHotSwapSessionWithoutChildIsNotADeadCandidate(t *testing.T) {
	if (&HotswapParentSession{}).hasChildProcess() {
		t.Fatal("a session with no childCmd must not report a child process")
	}
	if (&HotswapParentSession{childCmd: &exec.Cmd{}}).hasChildProcess() != true {
		t.Fatal("a session with a childCmd must report a child process")
	}
}

// TestHotSwapParentDrainExitsCleanlyRepeatedly runs the standard baton handoff
// through to the drain exit repeatedly. The failure it guards against is
// probabilistic, so a single pass proves little: before the liveness monitor
// was gated on an actual child process, iterations here would intermittently
// observe exit(1) on a handoff that in fact succeeded.
func TestHotSwapParentDrainExitsCleanlyRepeatedly(t *testing.T) {
	for i := 0; i < 50; i++ {
		if code := runBatonHandoffOnce(t); code != 0 {
			t.Fatalf("iteration %d: expected exit code 0 on drain, got %d", i, code)
		}
	}
}

// runBatonHandoffOnce drives one parent-side baton handoff with a simulated
// candidate and returns the exit code the parent reported on drain.
func runBatonHandoffOnce(t *testing.T) int {
	t.Helper()
	t.Setenv("INVOCATION_ID", "")
	t.Setenv("NOTIFY_SOCKET", "")

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentFile := os.NewFile(uintptr(fds[0]), "parent")
	childFile := os.NewFile(uintptr(fds[1]), "child")
	defer parentFile.Close()
	defer childFile.Close()

	ResetHotSwapStateForTest()
	defer ResetHotSwapStateForTest()

	origGetpid, origSpawn, origExit := getpidFunc, spawnCandidateFunc, exitFunc
	defer func() {
		getpidFunc, spawnCandidateFunc, exitFunc = origGetpid, origSpawn, origExit
	}()

	getpidFunc = func() int { return 9999 }
	parentExited := make(chan int, 1)
	exitFunc = func(code int) { parentExited <- code }
	// childCmd stays nil: this is the shape that used to race the drain select.
	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		return &HotswapParentSession{
			parentFd: parentFile,
			Reader:   bufio.NewReader(parentFile),
			Writer:   parentFile,
		}, nil
	}

	ClearCoordinatorClosers()
	unreg := RegisterCoordinatorCloser(func() {})
	defer unreg()

	childErr := make(chan error, 1)
	go func() {
		childReader := bufio.NewReader(childFile)
		if err := writeHotswapMessage(childFile, HotswapMessage{
			Type: HotswapMsgReady, PID: 10000, Version: "v3.23.0-fix.31.0",
		}); err != nil {
			childErr <- err
			return
		}
		msg, err := readHotswapMessage(childReader)
		if err != nil {
			childErr <- err
			return
		}
		if msg.Type != HotswapMsgTakeover {
			childErr <- fmt.Errorf("child expected TAKEOVER, got %s", msg.Type)
			return
		}
		childErr <- writeHotswapMessage(childFile, HotswapMessage{
			Type: HotswapMsgAck, PID: 10000,
		})
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := runHotSwapParentHandoff(ctx, cancel, docopt.Opts{}); err != nil {
		t.Fatalf("runHotSwapParentHandoff returned error: %v", err)
	}
	select {
	case err := <-childErr:
		if err != nil {
			t.Fatalf("child simulation error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for child simulation")
	}

	cancel()
	select {
	case code := <-parentExited:
		return code
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for parent exit on drain")
	}
	return -1
}

// TestHotSwapParentPID1ExecveSanitizesArgs: the Docker in-place execve must
// drop the auth code and credential flags the same way the spawned canary
// does. Raw os.Args re-ran `auth-provide <consumed code>` and exited.
func TestHotSwapParentPID1ExecveSanitizesArgs(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentFile := os.NewFile(uintptr(fds[0]), "parent")
	childFile := os.NewFile(uintptr(fds[1]), "child")
	defer parentFile.Close()
	defer childFile.Close()

	origArgs := os.Args
	origGetpid := getpidFunc
	origExecInPlace := execInPlaceFunc
	origSpawn := spawnCandidateFunc
	defer func() {
		os.Args = origArgs
		getpidFunc = origGetpid
		execInPlaceFunc = origExecInPlace
		spawnCandidateFunc = origSpawn
	}()

	os.Args = []string{"/app/urnetwork_amd64_stable", "auth-provide", "CONSUMED-CODE", "-f", "--user_auth", "someone", "--password=secret", "--port", "8080"}
	getpidFunc = func() int { return 1 }

	var spawnArgs []string
	execArgs := make(chan []string, 1)
	execInPlaceFunc = func(exe string, args []string, env []string) error {
		execArgs <- args
		return nil
	}
	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		spawnArgs = args
		return &HotswapParentSession{
			childCmd: nil,
			parentFd: parentFile,
			Reader:   bufio.NewReader(parentFile),
			Writer:   parentFile,
		}, nil
	}
	ClearCoordinatorClosers()

	go func() {
		childReader := bufio.NewReader(childFile)
		_ = writeHotswapMessage(childFile, HotswapMessage{Type: HotswapMsgReady, PID: 2, Version: "v3.23.0-fix.31.1"})
		_, _ = readHotswapMessage(childReader)
	}()

	if err := runHotSwapParentHandoff(context.Background(), func() {}, docopt.Opts{}); err != nil {
		t.Fatalf("runHotSwapParentHandoff: %v", err)
	}

	select {
	case got := <-execArgs:
		want := []string{"/app/urnetwork_amd64_stable", "provide", "--port", "8080"}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("execve args = %v, want %v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-place execve call")
	}
	if len(spawnArgs) == 0 {
		t.Fatal("canary spawn was not called")
	}
}

// TestHotSwapParentPID1RestoresStdioBeforeExec: with RAMLOGS on, stdout and
// stderr are a pipe drained by a goroutine that exec discards. They must be
// restored before execve or the new image dies of SIGPIPE on its first write.
func TestHotSwapParentPID1RestoresStdioBeforeExec(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentFile := os.NewFile(uintptr(fds[0]), "parent")
	childFile := os.NewFile(uintptr(fds[1]), "child")
	defer parentFile.Close()
	defer childFile.Close()

	origGetpid, origExec, origSpawn, origRestore := getpidFunc, execInPlaceFunc, spawnCandidateFunc, restoreStdioBeforeExecFunc
	defer func() {
		getpidFunc, execInPlaceFunc, spawnCandidateFunc, restoreStdioBeforeExecFunc = origGetpid, origExec, origSpawn, origRestore
	}()
	getpidFunc = func() int { return 1 }

	var order []string
	var gotEnv []string
	done := make(chan struct{}, 1)
	restoreStdioBeforeExecFunc = func() { order = append(order, "restore") }
	execInPlaceFunc = func(exe string, args []string, env []string) error {
		order = append(order, "exec")
		gotEnv = env
		done <- struct{}{}
		return nil
	}
	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		return &HotswapParentSession{parentFd: parentFile, Reader: bufio.NewReader(parentFile), Writer: parentFile}, nil
	}
	ClearCoordinatorClosers()

	go func() {
		r := bufio.NewReader(childFile)
		_ = writeHotswapMessage(childFile, HotswapMessage{Type: HotswapMsgReady, PID: 2, Version: "v3.23.0-fix.31.1"})
		_, _ = readHotswapMessage(r)
	}()

	if err := runHotSwapParentHandoff(context.Background(), func() {}, docopt.Opts{}); err != nil {
		t.Fatalf("runHotSwapParentHandoff: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for execve")
	}
	if fmt.Sprint(order) != fmt.Sprint([]string{"restore", "exec"}) {
		t.Fatalf("order = %v, want stdio restored before exec", order)
	}
	hasSuccessor := false
	hasHotSwap := false
	for _, e := range gotEnv {
		if e == EnvHotSwapExec+"=1" {
			hasSuccessor = true
		}
		if e == EnvHotSwap+"=1" {
			hasHotSwap = true
		}
	}
	if !hasSuccessor {
		t.Errorf("exec env missing successor marker %s", EnvHotSwapExec)
	}
	if hasHotSwap {
		t.Errorf("exec env must not contain %s", EnvHotSwap)
	}
}

// assertHotSwapEntryRecorded verifies the commit-point audit entry landed
// in the live ring after a handoff ran. A branch that omits
// recordHotSwapAndFlush (or records only on failure paths) fails here.
func assertHotSwapEntryRecorded(t *testing.T, ring *AuditRing, label string) {
	t.Helper()
	entries, _ := ring.Entries(10, "")
	for _, e := range entries {
		if e.Cmd == "hotswap" {
			return
		}
	}
	t.Fatalf("%s: handoff ran but no hotswap audit entry recorded (entries %+v)", label, entries)
}

// The systemd/Unix branch must record the handoff before sending the
// takeover message: this exercises the branch end-to-end (READY ->
// TAKEOVER -> ACK -> drain) and asserts the commit-point entry exists.
func TestHotSwapSystemdBranchRecordsEntry(t *testing.T) {
	// Run this regardless of the ambient environment: the pre-flight gate
	// fires when INVOCATION_ID is set but NOTIFY_SOCKET is empty, and either
	// var can leak into the test process depending on test order (a leaked
	// INVOCATION_ID made this flaky under -shuffle on CI). Pin both to empty
	// so the systemd branch selection below is what drives the flow, and no
	// sdNotify dial leaks through.
	t.Setenv("INVOCATION_ID", "")
	t.Setenv("NOTIFY_SOCKET", "")

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentFile := os.NewFile(uintptr(fds[0]), "parent")
	childFile := os.NewFile(uintptr(fds[1]), "child")
	defer parentFile.Close()
	defer childFile.Close()

	origGetpid, origSpawn, origExit := getpidFunc, spawnCandidateFunc, exitFunc
	defer func() {
		getpidFunc, spawnCandidateFunc, exitFunc = origGetpid, origSpawn, origExit
	}()

	getpidFunc = func() int { return 9999 } // not docker, not PID 1 -> systemd branch
	parentExited := make(chan int, 1)
	exitFunc = func(code int) { parentExited <- code }
	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		return &HotswapParentSession{
			parentFd: parentFile,
			Reader:   bufio.NewReader(parentFile),
			Writer:   parentFile,
		}, nil
	}

	ring := &AuditRing{path: t.TempDir() + "/audit.json"}
	prevRing := globalAuditRing
	globalAuditRing = ring
	defer func() { globalAuditRing = prevRing }()
	prevPersist := lastAuditPersist
	defer func() { lastAuditPersist = prevPersist }()

	ClearCoordinatorClosers()
	unreg := RegisterCoordinatorCloser(func() {})
	defer unreg()

	childErr := make(chan error, 1)
	go func() {
		r := bufio.NewReader(childFile)
		if err := writeHotswapMessage(childFile, HotswapMessage{Type: HotswapMsgReady, PID: 10000, Version: "v3.23.0-fix.31.0"}); err != nil {
			childErr <- err
			return
		}
		msg, err := readHotswapMessage(r)
		if err != nil {
			childErr <- err
			return
		}
		if msg.Type != HotswapMsgTakeover {
			childErr <- fmt.Errorf("child expected TAKEOVER, got %s", msg.Type)
			return
		}
		childErr <- writeHotswapMessage(childFile, HotswapMessage{Type: HotswapMsgAck, PID: 10000})
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := runHotSwapParentHandoff(ctx, cancel, docopt.Opts{}); err != nil {
		t.Fatalf("runHotSwapParentHandoff returned error: %v", err)
	}
	select {
	case err := <-childErr:
		if err != nil {
			t.Fatalf("child simulation error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for child simulation")
	}

	cancel()
	select {
	case code := <-parentExited:
		if code != 0 {
			t.Fatalf("parent exited with code %d, want 0", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for parent exit on drain")
	}

	assertHotSwapEntryRecorded(t, ring, "systemd branch")
}

// An aborted handoff must not leave a phantom "hotswap" audit entry: the
// event is recorded only at each branch's commit point, after every abort
// check (spawn, pre-flight, takeover) has passed.
// A handoff that fails AFTER the child connects (the child reports a
// pre-flight error instead of READY) must abort before the commit point, so
// the audit ring holds no hotswap entry. The spawn-failure abort is covered
// above; this is the READY-stage abort, which runs past the socket pair.
func TestHotSwapAbortedAfterConnectRecordsNoEntry(t *testing.T) {
	t.Setenv("INVOCATION_ID", "")
	t.Setenv("NOTIFY_SOCKET", "")

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentFile := os.NewFile(uintptr(fds[0]), "parent")
	childFile := os.NewFile(uintptr(fds[1]), "child")
	defer parentFile.Close()
	defer childFile.Close()

	origSpawn, origExit := spawnCandidateFunc, exitFunc
	defer func() { spawnCandidateFunc, exitFunc = origSpawn, origExit }()

	getpidFunc = func() int { return 9999 }
	exitFunc = func(code int) {}
	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		return &HotswapParentSession{
			parentFd: parentFile,
			Reader:   bufio.NewReader(parentFile),
			Writer:   parentFile,
		}, nil
	}

	ring := &AuditRing{path: t.TempDir() + "/audit.json"}
	prevRing := globalAuditRing
	globalAuditRing = ring
	defer func() { globalAuditRing = prevRing }()

	childErr := make(chan error, 1)
	go func() {
		childErr <- writeHotswapMessage(childFile, HotswapMessage{Type: HotswapMsgError, Error: "pre-flight failed"})
	}()

	if err := runHotSwapParentHandoff(context.Background(), func() {}, docopt.Opts{}); err == nil {
		t.Fatal("expected handoff to abort on the child's pre-flight error")
	}
	entries, _ := ring.Entries(10, "")
	for _, e := range entries {
		if e.Cmd == "hotswap" {
			t.Fatalf("aborted-after-connect handoff recorded a hotswap entry: %+v", e)
		}
	}
	if err := <-childErr; err != nil {
		t.Fatalf("child write: %v", err)
	}
}

func TestHotSwapAbortedHandoffRecordsNoEntry(t *testing.T) {
	origSpawn := spawnCandidateFunc
	defer func() { spawnCandidateFunc = origSpawn }()

	ring := &AuditRing{path: t.TempDir() + "/audit.json"}
	prevRing := globalAuditRing
	globalAuditRing = ring
	defer func() { globalAuditRing = prevRing }()

	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		return nil, fmt.Errorf("spawn failed")
	}

	if err := runHotSwapParentHandoff(context.Background(), func() {}, docopt.Opts{}); err == nil {
		t.Fatal("expected handoff to abort on spawn failure")
	}
	entries, _ := ring.Entries(10, "")
	for _, e := range entries {
		if e.Cmd == "hotswap" {
			t.Fatalf("aborted handoff recorded a hotswap entry: %+v", e)
		}
	}
}

func TestHotSwapParentPID1ExecveSamplesLifetimeBeforeFlush(t *testing.T) {
	dir, counters, lp := setupLifetimeCollectorTest(t)
	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}
	clientPath := filepath.Join(dir, "client_identities.json")
	now := time.Now()
	tracker, err := loadClientIdentityTracker(clientPath, now)
	if err != nil {
		t.Fatal(err)
	}

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	parentFile := os.NewFile(uintptr(fds[0]), "parent")
	childFile := os.NewFile(uintptr(fds[1]), "child")
	defer parentFile.Close()
	defer childFile.Close()

	origGetpid, origExec, origSpawn := getpidFunc, execInPlaceFunc, spawnCandidateFunc
	oldStore := lifetimeStore
	lifetimeStore = loadLifetimeMetrics(lp)
	clientIdentityService.Lock()
	oldTracker := clientIdentityService.tracker
	oldClientDone := clientIdentityService.done
	oldClientCancel := clientIdentityService.cancel
	clientIdentityService.Unlock()
	var cancel context.CancelFunc
	var clientDone, collectorDone <-chan struct{}
	t.Cleanup(func() {
		// Stop and join both samplers before restoring the globals they read:
		// a worker that outlived the restore would sample the next test's
		// counters through this test's store.
		stopLifetimeTestWorkers(cancel, collectorDone, clientDone)
		ResetHotSwapStateForTest()
		getpidFunc, execInPlaceFunc, spawnCandidateFunc = origGetpid, origExec, origSpawn
		lifetimeStore = oldStore
		connect.SetNATClientObserver(nil)
		clientIdentityService.Lock()
		clientIdentityService.tracker = oldTracker
		clientIdentityService.done = oldClientDone
		clientIdentityService.cancel = oldClientCancel
		clientIdentityService.Unlock()
		lifetimeCollectorMu.Lock()
		lifetimeCollectorDone = nil
		lifetimeCollectorCancel = nil
		lifetimeCollectorMu.Unlock()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clientDone = startClientIdentityServiceWithTracker(ctx, tracker, make(chan time.Time))
	startLifetimeCollector(ctx)
	lifetimeCollectorMu.Lock()
	collectorDone = lifetimeCollectorDone
	lifetimeCollectorMu.Unlock()

	connect.RegisterProxy(77001, "10.9.9.9:1080", "10.9.9.9:1080")
	bw := connect.RegisterProxyBandwidth(77001)
	defer connect.UnregisterProxy(77001)
	bw.BillableRx.Add(800)
	bw.TotalRx.Add(1600)
	tracker.Observe(connect.Id{88}, now.Add(2*time.Second))

	getpidFunc = func() int { return 1 }
	var execBill, execMoved uint64
	var execClients int
	var ctxErrAtExec error
	var reloadErr error
	execInPlaceFunc = func(exe string, args []string, env []string) error {
		ctxErrAtExec = ctx.Err()
		execBill, execMoved = loadLifetimeMetrics(lp).TrafficTotals()
		if os.Getenv("TEST_FORCE_IDENTITY_RELOAD_ERROR") == "1" {
			reloadErr = fmt.Errorf("forced identity reload failure")
			return nil
		}
		reloaded, rerr := loadClientIdentityTracker(clientPath, now)
		if rerr != nil {
			reloadErr = rerr
			return nil
		}
		execClients = reloaded.Snapshot(now.Add(5 * time.Second)).Lifetime
		return nil
	}
	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		return &HotswapParentSession{parentFd: parentFile, Reader: bufio.NewReader(parentFile), Writer: parentFile}, nil
	}
	ClearCoordinatorClosers()

	go func() {
		r := bufio.NewReader(childFile)
		_ = writeHotswapMessage(childFile, HotswapMessage{Type: HotswapMsgReady, PID: 2, Version: "v3.23.0-fix.31.1"})
		_, _ = readHotswapMessage(r)
	}()

	if err := runHotSwapParentHandoff(ctx, cancel, docopt.Opts{}); err != nil {
		t.Fatalf("runHotSwapParentHandoff: %v", err)
	}
	if ctxErrAtExec != nil {
		t.Fatalf("parent ctx was cancelled before in-place exec: %v", ctxErrAtExec)
	}
	if execBill != 800 || execMoved != 1600 {
		t.Fatalf("lifetime totals at exec = %d/%d, want 800/1600", execBill, execMoved)
	}
	if reloadErr != nil {
		t.Fatalf("client identity reload at exec: %v", reloadErr)
	}
	if execClients != 1 {
		t.Fatalf("client identities at exec = %d, want 1", execClients)
	}
}

func TestHotSwapIdentityReloadErrorDiagnostic(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHotSwapParentPID1ExecveSamplesLifetimeBeforeFlush$")
	cmd.Env = append(os.Environ(), "TEST_FORCE_IDENTITY_RELOAD_ERROR=1")
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("expected the injected reload failure")
	}
	if !strings.Contains(string(output), "client identity reload at exec: forced identity reload failure") {
		t.Fatalf("reload error not reported: %s", output)
	}
}
