//go:build unix

package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
)

// A failed MAINPID notify leaves systemd believing the retiring parent still
// owns the unit. A clean exit(0) then makes systemd stop the unit and the
// successor with it, so the parent must exit non-zero for Restart=on-failure.
func TestHotSwapParentExitsNonZeroWhenMainPIDNotifyFails(t *testing.T) {
	t.Setenv("INVOCATION_ID", "service-invocation-12345")
	// A path nothing listens on: the notify dial fails.
	t.Setenv("NOTIFY_SOCKET", filepath.Join(t.TempDir(), "missing.sock"))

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

	getpidFunc = func() int { return 9999 }
	parentExited := make(chan int, 1)
	exitFunc = func(code int) { parentExited <- code }

	spawnCandidateFunc = func(exe string, args []string) (*HotswapParentSession, error) {
		return &HotswapParentSession{
			parentFd: parentFile,
			Reader:   bufio.NewReader(parentFile),
			Writer:   parentFile,
		}, nil
	}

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
		childErr <- writeHotswapMessage(childFile, HotswapMessage{
			Type: HotswapMsgAck,
			PID:  10000,
		})
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := runHotSwapParentHandoff(ctx, cancel, docopt.Opts{}); err != nil {
		t.Fatalf("runHotSwapParentHandoff returned error: %v", err)
	}
	if err := <-childErr; err != nil {
		t.Fatalf("child simulation error: %v", err)
	}

	cancel()
	select {
	case code := <-parentExited:
		if code != 1 {
			t.Fatalf("exit code after a failed MAINPID notify = %d, want 1", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the parent exit")
	}
}
