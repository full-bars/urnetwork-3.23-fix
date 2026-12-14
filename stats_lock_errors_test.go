package connect

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStatsFindingLockOpenErrorIsNotBusy(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+metricsStoreLockSuffix, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Time{}
	waits := 0
	metricsPersistNow = func() time.Time { return now }
	metricsPersistWait = func(d time.Duration) { waits++; now = now.Add(d) }
	t.Cleanup(func() { metricsPersistNow = time.Now; metricsPersistWait = time.Sleep })
	for _, f := range []func() error{FlushMetricsCounters, CatchUpMetricsCounters} {
		err := f()
		if err == nil || errors.Is(err, errMetricsCountersBusy) {
			t.Fatalf("open error = %v, want non-busy error", err)
		}
		var pe *os.PathError
		if !errors.As(err, &pe) {
			t.Fatalf("lost path error: %v", err)
		}
	}
	if waits != 0 {
		t.Fatalf("waits = %d, want 0", waits)
	}
}

func TestStatsCatchUpWithMissingStoreDirectory(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := filepath.Join(t.TempDir(), "missing", "counters.json")
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatalf("catch-up with missing directory: %v", err)
	}
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	release, err := tryMetricsStoreLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := CatchUpMetricsCounters(); !IsMetricsCountersBusy(err) {
		t.Fatalf("catch-up with held lock and missing file = %v, want busy", err)
	}
}
