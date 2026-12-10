package main

import (
	"os"
	"strings"
	"testing"
)

// `clear metrics` must restore the STARTUP default, which is on unless
// URNETWORK_METRICS disables the endpoint. A flat "off" stopped the listener on
// a node whose next start would bring it back, while the CLI reported the
// change as the default. `set metrics off` stays the explicit disable.
func TestClearMetricsRestoresStartupDefault(t *testing.T) {
	withTempHome(t)
	stubMetricsAuto(t, noTailscale)
	t.Cleanup(func() {
		_ = applyMetricsLive("off")
		ClearCoordinatorClosers()
	})

	// URNETWORK_METRICS unset: a start with no override enables /metrics, so a
	// clear has to leave it on.
	if err := applyMetricsLive("on"); err != nil {
		t.Fatalf("start the listener: %v", err)
	}
	if metricsServer == nil {
		t.Fatal("the listener did not start")
	}
	if err := applyLiveDefault("metrics"); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if metricsServer == nil {
		t.Fatal("a clear with URNETWORK_METRICS unset stopped /metrics; a start with no override leaves it on")
	}

	// URNETWORK_METRICS disables it: the startup default is off, so the clear
	// stops the endpoint, which is what the next start would do.
	t.Setenv("URNETWORK_METRICS", "off")
	if err := applyLiveDefault("metrics"); err != nil {
		t.Fatalf("clear with URNETWORK_METRICS=off: %v", err)
	}
	if metricsServer != nil {
		t.Fatal("a clear with URNETWORK_METRICS=off left /metrics serving; a start would not")
	}
}

// A clear whose live apply failed reported OK:true with the error tucked
// into a field most callers never read, so the CLI printed success.
func TestClearReportsFailureAsFailure(t *testing.T) {
	b, err := readFileString("control_socket.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b, "OK: true, Error:") {
		t.Error("a clear path returns OK:true alongside an Error; callers checking OK see success")
	}
}

func readFileString(name string) (string, error) {
	b, err := os.ReadFile(name)
	return string(b), err
}
