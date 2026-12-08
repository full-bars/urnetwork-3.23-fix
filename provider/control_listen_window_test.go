package main

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestControlSocketStartAppliesQueueQueuedBeforeListen covers the window
// between the startup merge and the control socket listening. A set sent there
// finds no socket, so urnet-tools queues it and reports success; without the
// second read the provider would not apply it until the next restart.
func TestControlSocketStartAppliesQueueQueuedBeforeListen(t *testing.T) {
	// A unix socket path is capped near 108 bytes, and the default scratch
	// TMPDIR is deeper than that: use a short base for this one test.
	short, err := os.MkdirTemp("/tmp", "ctrlq")
	if err != nil {
		t.Fatalf("short temp dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	t.Setenv("HOME", short)
	t.Setenv("USERPROFILE", short)
	home := short
	state := newControlState()
	path := writePendingOverrides(t, home, `[{"op":"set","key":"node_name","value":"nyc-7"}]`)

	cleanup, err := startControlSocket(context.Background(), state)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	t.Cleanup(cleanup)

	applyQueueOnceControlSocketListens(state, time.Time{})

	if v, ok := state.get("node_name"); !ok || v != "nyc-7" {
		t.Fatalf("op queued before the socket listened was not applied: %q %v", v, ok)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("queue not consumed when the socket started listening: %v", err)
	}
}

// TestMergeToListenWindowMeasurement measures the provider's work between
// consuming the queue and listening: the window where a queued command used to
// wait for the next restart. It prints the number instead of asserting one, and
// every startup logs its own ("control socket listening <d> after the queue
// merge") so a slow host shows the real gap.
func TestMergeToListenWindowMeasurement(t *testing.T) {
	home := withTempHome(t)
	state := newControlState()
	writePendingOverrides(t, home, `[{"op":"set","key":"node_name","value":"nyc-7"}]`)

	start := time.Now()
	queueMergedAt := start
	mergePendingOverrides(state)
	applyPersistedRuntimeTuning(state)
	initPersistentErrors()
	initMetricsCountersPersistence(false)
	initAuditRing()
	recordProcessStart(false, false)
	cleanup, err := startControlSocket(context.Background(), state)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	elapsed := time.Since(start)
	applyQueueOnceControlSocketListens(state, queueMergedAt)
	cleanup()

	t.Logf("merge-to-listen window: %s", elapsed.Round(time.Microsecond))
}
