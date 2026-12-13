package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// setControlHome points the control socket at a fresh home for one test.
func setControlHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir() reads this on Windows
	path, err := controlSocketPath()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// holdSocket plays the old provider of a restart: it listens on path and
// accepts connections until released.
func holdSocket(t *testing.T, path string) (release func()) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("hold socket: %v", err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	return func() { ln.Close() }
}

// The provider that starts while the old one is still shutting down must not
// give up the control socket. It retries, and binds once the old listener is
// gone, so urtop and urnet-tools reach it without a second restart.
func TestControlSocketBinder_BindsAfterOldHolderReleases(t *testing.T) {
	path := setControlHome(t)
	release := holdSocket(t, path)

	b, err := newControlSocketBinder(newControlState())
	if err != nil {
		t.Fatalf("a live holder must not be a start error: %v", err)
	}
	t.Cleanup(func() { b.close() })

	b.mu.Lock()
	bound := b.ln != nil
	b.mu.Unlock()
	if bound {
		t.Fatal("bound the socket while another process still held it")
	}
	b.step()
	b.mu.Lock()
	bound = b.ln != nil
	b.mu.Unlock()
	if bound {
		t.Fatal("stole the socket from a live holder on retry")
	}

	release()
	b.step()
	b.mu.Lock()
	bound = b.ln != nil
	b.mu.Unlock()
	if !bound {
		t.Fatal("did not bind after the old holder released the socket")
	}
	if !controlSocketAnswers(path) {
		t.Fatal("bound socket does not answer")
	}
}

// A socket file with nothing behind it, left by a process that was killed, is
// replaced on the first start. A bound socket that stops answering or loses
// its file is bound again on the next upkeep round.
func TestControlSocketBinder_RebindsWhenSocketStopsAnswering(t *testing.T) {
	path := setControlHome(t)
	b, err := newControlSocketBinder(newControlState())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.close() })
	if !controlSocketAnswers(path) {
		t.Fatal("first bind does not answer")
	}

	// The file vanishes while the provider runs.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if controlSocketAnswers(path) {
		t.Fatal("removed socket file still answers")
	}
	b.step()
	if !controlSocketAnswers(path) {
		t.Fatal("did not bind again after the socket file vanished")
	}

	// A healthy socket is left alone: the same listener keeps serving.
	b.mu.Lock()
	before := b.ln
	b.mu.Unlock()
	b.step()
	b.mu.Lock()
	after := b.ln
	b.mu.Unlock()
	if before != after {
		t.Fatal("a healthy socket was rebound")
	}
}

// A stale file from a killed process is removed and the socket binds at once.
func TestControlSocketBinder_ReplacesStaleFileOnStart(t *testing.T) {
	path := setControlHome(t)
	release := holdSocket(t, path)
	// Closing the listener unlinks the file, so write a dead file by hand.
	release()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := newControlSocketBinder(newControlState())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.close() })
	if !controlSocketAnswers(path) {
		t.Fatal("did not replace a stale socket file")
	}
}

// A binder that never got the socket must not delete the file of the process
// that holds it, and a closed binder never binds.
func TestControlSocketBinder_CleanupLeavesForeignSocketAlone(t *testing.T) {
	path := setControlHome(t)
	release := holdSocket(t, path)
	t.Cleanup(release)

	cleanup, err := startControlSocket(context.Background(), newControlState())
	if err != nil {
		t.Fatalf("startControlSocket with a live holder: %v", err)
	}
	cleanup()
	if !controlSocketAnswers(path) {
		t.Fatal("cleanup of an unbound provider removed the holder's socket")
	}

	b := &controlSocketBinder{state: newControlState(), path: path}
	b.close()
	release()
	b.step()
	if b.ln != nil {
		t.Fatal("a closed binder bound the socket")
	}
}

// The restored socket serves real requests, not just connections.
func TestControlSocketBinder_ServesAfterRebind(t *testing.T) {
	path := setControlHome(t)
	release := holdSocket(t, path)
	state := newControlState()
	b, err := newControlSocketBinder(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.close() })
	release()
	b.step()
	if !controlSocketAnswers(path) {
		t.Fatal("not bound")
	}
	resp, err := dialControlSocket(controlRequest{Cmd: "set", Key: "node_name", Value: "chi-1"})
	if err != nil || !resp.OK {
		t.Fatalf("set after rebind: ok=%v err=%v", resp.OK, err)
	}
	resp, err = dialControlSocket(controlRequest{Cmd: "get", Key: "node_name"})
	if err != nil || resp.Value != "chi-1" {
		t.Fatalf("get after rebind: %q err=%v", resp.Value, err)
	}
}

// A bind that happens after startup repeats what the startup bind does: socket
// mutations are held back from before the bind, the queued overrides are merged,
// and only then are mutations released. A failed attempt merges nothing.
func TestControlSocketBinder_DelayedBindMergesQueueUnderTheHold(t *testing.T) {
	path := setControlHome(t)
	release := holdSocket(t, path)
	b, err := newControlSocketBinder(newControlState())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.close() })
	var events []string
	b.hold = func() func() {
		events = append(events, "hold")
		return func() { events = append(events, "release") }
	}
	b.afterBind = func() { events = append(events, "merge") }

	b.step() // holder still there: nothing to merge
	release()
	b.step()

	want := []string{"hold", "release", "hold", "merge", "release"}
	if len(events) != len(want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events = %v, want %v", events, want)
		}
	}
}

// Closing the old listener of a rebind must not unlink a socket another
// process bound at the same path in the meantime.
func TestControlSocketBinder_RebindLeavesReplacementSocketAlone(t *testing.T) {
	path := setControlHome(t)
	b, err := newControlSocketBinder(newControlState())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.close() })
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	release := holdSocket(t, path) // the replacement
	t.Cleanup(release)

	b.mu.Lock()
	old := b.ln
	b.mu.Unlock()
	if b.rebind(old) {
		t.Fatal("rebind took a socket from a live holder")
	}
	if !controlSocketAnswers(path) {
		t.Fatal("closing the displaced listener removed the replacement socket")
	}
}
