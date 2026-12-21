package main

import (
	"bufio"
	"context"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// TestVersionResponseReportsInstanceAndPID pins the takeover-proof
// identity fields on a normal boot: the "version" reply carries this
// process image's instance and pid, and no takeover has happened.
func TestVersionResponseReportsInstanceAndPID(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	// A previous test may have stamped a takeover; restore a clean slate
	// and put the prior value back afterwards.
	origTakeover := hotSwapTakeoverAtUnixNano.Load()
	hotSwapTakeoverAtUnixNano.Store(0)
	t.Cleanup(func() { hotSwapTakeoverAtUnixNano.Store(origTakeover) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	resp, err := dialControlSocket(controlRequest{Cmd: "version"})
	if err != nil {
		t.Fatalf("dial version: %v", err)
	}
	if !resp.OK {
		t.Fatalf("version response not OK: %+v", resp)
	}
	if resp.InstanceID == "" {
		t.Error("InstanceID is empty, want this process image's instance")
	}
	if resp.PID != os.Getpid() {
		t.Errorf("PID = %d, want %d", resp.PID, os.Getpid())
	}
	if resp.TookOverHotSwap {
		t.Error("TookOverHotSwap = true on a normal boot, want false")
	}
	if !resp.TakeoverAt.IsZero() {
		t.Errorf("TakeoverAt = %v on a normal boot, want zero", resp.TakeoverAt)
	}
}

// TestVersionResponseReportsTakeoverAfterMark pins the successor side:
// once this process completes a HotSwap takeover and binds the socket,
// the version reply reports the takeover flag and its time, under the
// same instance the process booted with.
func TestVersionResponseReportsTakeoverAfterMark(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	origTakeover := hotSwapTakeoverAtUnixNano.Load()
	hotSwapTakeoverAtUnixNano.Store(0)
	t.Cleanup(func() { hotSwapTakeoverAtUnixNano.Store(origTakeover) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	before, err := dialControlSocket(controlRequest{Cmd: "version"})
	if err != nil {
		t.Fatalf("dial version (before mark): %v", err)
	}
	if before.InstanceID == "" {
		t.Fatal("InstanceID is empty before mark")
	}

	markStart := time.Now().Add(-time.Second)
	markHotSwapTakeover()
	markEnd := time.Now().Add(time.Second)

	after, err := dialControlSocket(controlRequest{Cmd: "version"})
	if err != nil {
		t.Fatalf("dial version (after mark): %v", err)
	}
	if !after.OK {
		t.Fatalf("version response not OK: %+v", after)
	}
	if after.InstanceID != before.InstanceID {
		t.Errorf("InstanceID changed on mark: %q -> %q", before.InstanceID, after.InstanceID)
	}
	if !after.TookOverHotSwap {
		t.Error("TookOverHotSwap = false after markHotSwapTakeover, want true")
	}
	if after.TakeoverAt.Before(markStart) || after.TakeoverAt.After(markEnd) {
		t.Errorf("TakeoverAt = %v, want within [%v, %v]", after.TakeoverAt, markStart, markEnd)
	}
}

// The raw "version" reply omits takeover_at while no takeover is stamped, so
// existing control clients see the same JSON shape as before this field.
func TestVersionResponseOmitsZeroTakeoverAt(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()
	origTakeover := hotSwapTakeoverAtUnixNano.Load()
	hotSwapTakeoverAtUnixNano.Store(0)
	t.Cleanup(func() { hotSwapTakeoverAtUnixNano.Store(origTakeover) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	sockPath, err := controlSocketPath()
	if err != nil {
		t.Fatalf("controlSocketPath: %v", err)
	}
	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("{\"cmd\":\"version\"}\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(line, `"instance_id"`) || !strings.Contains(line, `"ok":true`) {
		t.Fatalf("version reply missing expected fields: %s", line)
	}
	if strings.Contains(line, `"takeover_at"`) {
		t.Fatalf("zero takeover_at must be omitted from the reply: %s", line)
	}
}
