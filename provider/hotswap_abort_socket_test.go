package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"testing"
	"time"
)

// brokenIPCEWriter fails every write, the way a candidate that died between
// READY and TAKEOVER does.
type brokenIPCEWriter struct{ err error }

func (w brokenIPCEWriter) Write(p []byte) (int, error) { return 0, w.err }

// shortHotSwapHome points HOME at a short directory. Unix socket paths are
// capped near 108 bytes, and a deep TMPDIR can make t.TempDir() too long.
func shortHotSwapHome(t *testing.T) string {
	t.Helper()
	base := "/tmp"
	if runtime.GOOS == "windows" {
		base = ""
	}
	dir, err := os.MkdirTemp(base, "hswp")
	if err != nil && base != "" {
		dir, err = os.MkdirTemp("", "hswp")
	}
	if err != nil {
		t.Fatalf("short temp dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	return dir
}

// installControlSocketHandoffHooks wires the control socket the way provide
// does: the commit point closes it, and an aborted handoff rebinds it.
func installControlSocketHandoffHooks(t *testing.T, ctx context.Context) {
	t.Helper()
	var cleanupControlSocket func()
	cleanup, err := startControlSocketAndMergeQueue(ctx, globalControlState, time.Time{})
	if err != nil {
		t.Fatalf("startControlSocketAndMergeQueue: %v", err)
	}
	cleanupControlSocket = cleanup
	setQuiesceHook(func() {
		if cleanupControlSocket != nil {
			cleanupControlSocket()
			cleanupControlSocket = nil
		}
	})
	setReopenHook(func() error {
		if cleanupControlSocket != nil {
			return nil
		}
		cleanup, err := startControlSocketAndMergeQueue(ctx, globalControlState, time.Time{})
		if err != nil {
			return err
		}
		cleanupControlSocket = cleanup
		return nil
	})
	t.Cleanup(func() {
		setQuiesceHook(nil)
		setReopenHook(nil)
		if cleanupControlSocket != nil {
			cleanupControlSocket()
			cleanupControlSocket = nil
		}
	})
}

// The commit point closes the control socket before the candidate confirms
// takeover. An abort after that point leaves the parent serving, so the socket
// has to answer again: urnet-tools cannot reach a provider without it, and the
// updater reads a silent socket as a failed update and skips its rollback.
func TestHandoffBatonRestoresControlSocketOnAbort(t *testing.T) {
	shortHotSwapHome(t)
	resetGlobalControlStateForTest()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	installControlSocketHandoffHooks(t, ctx)

	quiesceControlSocket()
	if _, err := dialControlSocket(controlRequest{Cmd: "version"}); err == nil {
		t.Fatal("control socket still answers after the commit point closed it")
	}

	session := &HotswapParentSession{Writer: brokenIPCEWriter{errors.New("broken pipe")}}
	if err := handoffBatonSendTakeover(session, os.Getpid(), 4246); err == nil {
		t.Fatal("expected an aborted takeover")
	}
	resp, err := dialControlSocket(controlRequest{Cmd: "version"})
	if err != nil || !resp.OK {
		t.Fatalf("control socket after abort = (%+v, %v), want a successful response", resp, err)
	}
}

// A successful takeover hands the socket to the successor, so the parent must
// not bind it again.
func TestHandoffBatonKeepsControlSocketClosedOnSuccess(t *testing.T) {
	shortHotSwapHome(t)
	resetGlobalControlStateForTest()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	installControlSocketHandoffHooks(t, ctx)

	quiesceControlSocket()

	parentConn, candidateConn := net.Pipe()
	defer candidateConn.Close()
	session := &HotswapParentSession{Reader: bufio.NewReader(parentConn), Writer: parentConn}
	go func() {
		_, _ = readHotswapMessage(bufio.NewReader(candidateConn))
		_, _ = io.WriteString(candidateConn, `{"type":"ACK"}`+"\n")
	}()
	if err := handoffBatonSendTakeover(session, os.Getpid(), 4247); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	path, err := controlSocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if conn, err := net.Dial("unix", path); err == nil {
		conn.Close()
		t.Fatal("parent rebound the control socket after a successful takeover")
	}
}
