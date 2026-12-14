package connect

import (
	"errors"
	"os"
	"testing"
)

func TestStatsCatchUpAfterRekeyDuringSave(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	const key = "sol-test-a"
	registerTestProxyWithTraffic(t, 919101, key, 10, 0)

	var replacement *ProxyBandwidth
	write := metricsPersistWrite
	metricsPersistWrite = func(path string, data []byte, mode os.FileMode) error {
		RegisterProxy(919101, "sol-test-b", "sol-test-b")
		replacement = registerTestProxyWithTraffic(t, 919102, key, 0, 0)
		return write(path, data, mode)
	}
	t.Cleanup(func() { metricsPersistWrite = write })
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if got := replacement.TotalRx.Load(); got != 10 {
		t.Fatalf("replacement before catch-up = %d, want 10", got)
	}
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if got := replacement.TotalRx.Load(); got != 10 {
		t.Fatalf("replacement after catch-up = %d, want 10", got)
	}
}

func TestStatsRekeysDuringSave(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "failure"}[fail], func(t *testing.T) {
			saveCounters(t)
			resetMetricsPersist(t)
			if err := RestoreMetricsCounters(testStorePath(t)); err != nil {
				t.Fatal(err)
			}
			const key = "round2-a"
			registerTestProxyWithTraffic(t, 919201, key, 10, 4)
			original := metricsPersistWrite
			failed := errors.New("save failed")
			var replacement *ProxyBandwidth
			metricsPersistWrite = func(path string, data []byte, mode os.FileMode) error {
				RegisterProxy(919201, "round2-b", "round2-b")
				replacement = registerTestProxyWithTraffic(t, 919202, key, 0, 0)
				RegisterProxy(919202, "round2-c", "round2-c")
				replacement = registerTestProxyWithTraffic(t, 919203, key, 0, 0)
				if fail {
					return failed
				}
				return original(path, data, mode)
			}
			t.Cleanup(func() { metricsPersistWrite = original })
			err := FlushMetricsCounters()
			if fail {
				if !errors.Is(err, failed) {
					t.Fatalf("flush: %v", err)
				}
				if replacement.persisted[key].known.TotalRx != 0 {
					t.Fatalf("failed save marked bytes durable: %+v", replacement.persisted[key].known)
				}
				metricsPersistWrite = original
				if err := FlushMetricsCounters(); err != nil {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if err := CatchUpMetricsCounters(); err != nil {
				t.Fatal(err)
			}
			if got := replacement.TotalRx.Load(); got != 10 {
				t.Fatalf("rx = %d, want 10", got)
			}
			if got := replacement.BillableTx.Load(); got != 4 {
				t.Fatalf("billable tx = %d, want 4", got)
			}
		})
	}
}
