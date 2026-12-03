package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLifetimePostStaleRecords(t *testing.T) {
	for _, mode := range []string{"dirty", "clean", "uncertain"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "lifetime.json")
			lm := loadLifetimeMetrics(path)
			lm.Add(15, 0, 0, 0, 0, 0, 0)
			lm.Flush()
			if err := lm.ResetTraffic(); err != nil {
				t.Fatal(err)
			}
			if err := lm.ResetTraffic(); err != nil {
				t.Fatal(err)
			}
			lm.AddMoved(5000)
			lm.Flush()
			date := lm.TrafficSince
			old := persistedLifetimeMetrics{PQEOpens: 10, TrafficSince: time.Unix(1, 0).UTC().Format(time.RFC3339), TrafficApprox: true}
			zero, epoch := uint64(0), uint64(1)
			old.MovedBytes, old.TrafficEpoch = &zero, &epoch
			blob, err := json.Marshal(old)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, blob, 0600); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "dirty":
				lm.Add(1, 0, 0, 0, 0, 0, 0)
				lm.Flush()
			case "clean":
				lm.syncTrafficEpoch()
				lm.Add(1, 0, 0, 0, 0, 0, 0)
				lm.Flush()
			case "uncertain":
				lm.uncertainCommit = true
				lm.dirty = true
				lm.Flush()
			}
			got := loadLifetimeMetrics(path)
			want := uint64(16)
			if mode == "uncertain" {
				want = 15
			}
			if got.PQEOpens != want || got.MovedBytes != 5000 || got.trafficEpoch != 2 || !got.TrafficSince.Equal(date) || got.TrafficSinceApprox {
				t.Fatalf("got pqe=%d moved=%d epoch=%d since=%v approx=%v; want %d, 5000, 2, %v, false", got.PQEOpens, got.MovedBytes, got.trafficEpoch, got.TrafficSince, got.TrafficSinceApprox, want, date)
			}
		})
	}
}

func TestLifetimePostAcceptNewerReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	lm.Add(2, 0, 0, 0, 0, 0, 0)
	lm.AddMoved(5000)
	lm.Flush()
	peer := loadLifetimeMetrics(path)
	if err := peer.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	date := peer.TrafficSince.Truncate(time.Second)
	lm.syncTrafficEpoch()
	if lm.MovedBytes != 0 || lm.trafficEpoch != 1 || !lm.TrafficSince.Equal(date) {
		t.Fatalf("new reset was not adopted: moved=%d epoch=%d since=%v", lm.MovedBytes, lm.trafficEpoch, lm.TrafficSince)
	}
}
