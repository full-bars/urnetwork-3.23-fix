package main

import (
	"net"
	"strconv"
	"testing"
)

// A queued `clear metrics` is applied by the listen-time merge, which runs
// before main.go's startEnvMetrics. With URNETWORK_METRICS=auto the clear
// starts the listener on the first free auto port; the env startup then bound
// a second listener on the next port and serveMetrics took over the ownership
// pointers, leaving the first one serving and unreachable. A later
// `metrics off` closed only the second, so the endpoint stayed up.
//
// The clear still has to land on the startup default (round 2), so the fix is
// for the env startup to reuse a listener that is already running.
func TestQueuedClearThenEnvStartLeavesOneMetricsListener(t *testing.T) {
	withTempHome(t)
	firstPort := stubMetricsAuto(t, noTailscale)
	// The bug needs a second free auto port for the second bind to succeed;
	// stubMetricsAuto leaves one, so add one the same way it is chosen.
	secondPort := firstPort
	for secondPort == firstPort {
		_, secondPortStr, err := net.SplitHostPort(freeLoopbackAddr(t))
		if err != nil {
			t.Fatalf("second free port: %v", err)
		}
		secondPort, err = strconv.Atoi(secondPortStr)
		if err != nil {
			t.Fatalf("second free port: %v", err)
		}
	}
	if secondPort == 0 || secondPort == firstPort {
		t.Fatalf("second auto port = %d, want a free port other than %d", secondPort, firstPort)
	}
	metricsAutoPorts = append(metricsAutoPorts, secondPort)
	t.Setenv("URNETWORK_METRICS", "auto")
	var replacedListener net.Listener
	t.Cleanup(func() {
		_ = applyMetricsLive("off")
		if replacedListener != nil {
			_ = replacedListener.Close()
		}
		ClearCoordinatorClosers()
	})

	// This is what applyMergedOverrideEffects runs for a queued clear.
	if err := applyLiveDefault("metrics"); err != nil {
		t.Fatalf("queued clear: %v", err)
	}
	cleared := metricsServer
	if cleared == nil {
		t.Fatal("a queued clear with URNETWORK_METRICS=auto did not start /metrics")
	}
	addrs := metricsServedAddrs()
	if len(addrs) != 1 {
		t.Fatalf("queued clear serves %d addresses, want 1: %v", len(addrs), addrs)
	}

	replacedListener = metricsListener
	startEnvMetrics(false)

	if metricsServer != cleared {
		t.Error("env startup bound a second /metrics listener instead of reusing the running one: the first one is now unreachable and a later off closes only the second")
	}
	if got := metricsServedAddrs(); len(got) != 1 {
		t.Errorf("after env startup /metrics serves %d addresses, want 1: %v", len(got), got)
	}

	if err := applyMetricsLive("off"); err != nil {
		t.Fatalf("metrics off: %v", err)
	}
	if metricsServer != nil {
		t.Error("metrics off left the server registered")
	}
	// The endpoint the clear started must really be closed, not stranded.
	conn, derr := net.Dial("tcp", addrs[0])
	if derr == nil {
		conn.Close()
		t.Errorf("metrics off left /metrics serving on %s: the first listener outlived the stop", addrs[0])
	}
	if firstPort == secondPort {
		t.Fatalf("test setup reused one port for both binds (%d)", firstPort)
	}
}
