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

// A lower traffic epoch that is dated after this process's own last write is
// a stale flush by a live peer, not an explicit older store, so the committed
// traffic totals and their start date must survive it.
func TestLifetimePostLaterStaleWriteIsRejected(t *testing.T) {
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

	zero, epoch := uint64(0), uint64(1)
	stale := persistedLifetimeMetrics{
		PQEOpens:      10,
		TrafficSince:  time.Unix(1, 0).UTC().Format(time.RFC3339),
		TrafficApprox: true,
		MovedBytes:    &zero,
		TrafficEpoch:  &epoch,
		SavedAt:       time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
	}
	blob, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0600); err != nil {
		t.Fatal(err)
	}
	lm.Add(1, 0, 0, 0, 0, 0, 0)
	lm.Flush()

	got := loadLifetimeMetrics(path)
	if got.PQEOpens != 16 || got.MovedBytes != 5000 || got.trafficEpoch != 2 || !got.TrafficSince.Equal(date) || got.TrafficSinceApprox {
		t.Fatalf("got pqe=%d moved=%d epoch=%d since=%v approx=%v; want 16, 5000, 2, %v, false",
			got.PQEOpens, got.MovedBytes, got.trafficEpoch, got.TrafficSince, got.TrafficSinceApprox, date)
	}
}

// A clean process that rejects a lower-epoch record as stale must keep its own
// commit timestamp. Adopting the rejected record's timestamp makes the same
// record precede the next flush's guard, which then persists the very rollback
// the rejection prevented.
func TestLifetimePostRejectedStaleTrafficKeepsTheCommitTimestamp(t *testing.T) {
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

	zero, epoch := uint64(0), uint64(1)
	stale := persistedLifetimeMetrics{
		PQEOpens:      10,
		TrafficSince:  time.Unix(1, 0).UTC().Format(time.RFC3339),
		TrafficApprox: true,
		MovedBytes:    &zero,
		TrafficEpoch:  &epoch,
		SavedAt:       time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
	}
	blob, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0600); err != nil {
		t.Fatal(err)
	}
	lm.syncTrafficEpoch()
	lm.Flush()

	got := loadLifetimeMetrics(path)
	if got.PQEOpens != 15 || got.MovedBytes != 5000 || got.trafficEpoch != 2 || !got.TrafficSince.Equal(date) || got.TrafficSinceApprox {
		t.Fatalf("got pqe=%d moved=%d epoch=%d since=%v approx=%v; want 15, 5000, 2, %v, false",
			got.PQEOpens, got.MovedBytes, got.trafficEpoch, got.TrafficSince, got.TrafficSinceApprox, date)
	}
}

// The skip-rewrite path adopts the state the disk already holds, so it must
// adopt that record's timestamp too. Keeping an older local timestamp makes a
// restore saved after it look like a stale write, which breaks the documented
// older-record restoration contract.
func TestLifetimePostSkippedRewriteAdoptsTheDiskTimestamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	lm.Add(15, 0, 0, 0, 0, 0, 0)
	lm.Flush()
	if err := lm.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	lm.AddMoved(5000)
	lm.Flush()

	// A peer rewrites the same totals under a later timestamp: the bytes
	// differ, the merge already holds, so the flush skips the rewrite.
	persisted, _, exists, err := readLifetimeMetricsFile(path)
	if err != nil || !exists {
		t.Fatalf("read store: exists=%v err=%v", exists, err)
	}
	peerSavedAt := time.Now().UTC().Add(2 * time.Minute)
	persisted.SavedAt = peerSavedAt.Format(time.RFC3339)
	blob, err := json.MarshalIndent(persisted, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0600); err != nil {
		t.Fatal(err)
	}
	lm.uncertainCommit = true
	lm.dirty = true
	lm.Flush()
	if want := peerSavedAt.Truncate(time.Second); !lm.lastSavedAt.Equal(want) {
		t.Fatalf("skipped rewrite kept lastSavedAt %v, want the disk timestamp %v", lm.lastSavedAt, want)
	}

	// A store restored from a backup saved before the disk's timestamp is
	// explicit older state, and its totals must be adopted as written.
	restoredEpoch, restoredMoved := uint64(0), uint64(0)
	restored := persistedLifetimeMetrics{
		PQEOpens:     15,
		MovedBytes:   &restoredMoved,
		TrafficEpoch: &restoredEpoch,
		SavedAt:      time.Now().UTC().Add(time.Minute).Format(time.RFC3339),
	}
	blob, err = json.Marshal(restored)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0600); err != nil {
		t.Fatal(err)
	}
	lm.dirty = true
	lm.Flush()

	got := loadLifetimeMetrics(path)
	if got.MovedBytes != 0 || got.trafficEpoch != 0 {
		t.Fatalf("restored record was not adopted: moved=%d epoch=%d, want 0, 0", got.MovedBytes, got.trafficEpoch)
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

// A writer that lands later in the same second as this process's commit must
// not read as a restore, whether it keeps whole seconds (an older build) or
// finer ones.
func TestLifetimePostSameSecondStaleWriteIsNotARestore(t *testing.T) {
	dates := map[string]func(time.Time) string{
		"whole seconds": func(at time.Time) string { return at.UTC().Format(time.RFC3339) },
		"finer seconds": func(at time.Time) string { return at.Add(time.Nanosecond).UTC().Format(time.RFC3339Nano) },
	}
	for name, date := range dates {
		for _, path := range []string{"flush", "sync"} {
			t.Run(name+" "+path, func(t *testing.T) {
				file := filepath.Join(t.TempDir(), "lifetime.json")
				lm := loadLifetimeMetrics(file)
				if err := lm.ResetTraffic(); err != nil {
					t.Fatal(err)
				}
				if err := lm.ResetTraffic(); err != nil {
					t.Fatal(err)
				}
				lm.AddMoved(5000)
				lm.Flush()
				// a fixed fraction keeps the case independent of the clock
				lm.mu.Lock()
				lm.lastSavedAt = lm.lastSavedAt.Truncate(time.Second).Add(500 * time.Millisecond)
				at := lm.lastSavedAt
				lm.mu.Unlock()

				moved, epoch := uint64(4000), uint64(1)
				blob, err := json.Marshal(persistedLifetimeMetrics{
					MovedBytes:   &moved,
					TrafficEpoch: &epoch,
					SavedAt:      date(at),
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, blob, 0600); err != nil {
					t.Fatal(err)
				}
				if path == "sync" {
					lm.syncTrafficEpoch()
				} else {
					lm.AddMoved(1)
				}
				lm.Flush()

				got := loadLifetimeMetrics(file)
				if got.MovedBytes < 5000 || got.trafficEpoch != 2 {
					t.Fatalf("got moved=%d epoch=%d, want at least 5000 at epoch 2", got.MovedBytes, got.trafficEpoch)
				}
			})
		}
	}
}

// Within the same traffic epoch, billable and moved totals are monotonic just
// like indices 0..5. A lower-value record at an equal epoch (from a restore,
// hand edit or lagging peer) must be floored to the committed minimums on both
// syncTrafficEpoch and Flush.
func TestLifetimeTrafficFloorAtEqualEpoch(t *testing.T) {
	for _, mode := range []string{"clean", "dirty"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "lifetime.json")
			lm := loadLifetimeMetrics(path)
			lm.Add(15, 0, 0, 0, 0, 0, 3000)
			lm.AddMoved(9000)
			lm.Flush()

			persisted, _, exists, err := readLifetimeMetricsFile(path)
			if err != nil || !exists {
				t.Fatalf("read store: exists=%v err=%v", exists, err)
			}
			lowerMoved := uint64(2000)
			persisted.PQEOpens = 10
			persisted.BillableBytes = 1000
			persisted.MovedBytes = &lowerMoved
			// Keep the same traffic_epoch and a plausible saved_at.
			persisted.SavedAt = time.Now().UTC().Add(-time.Second).Format(time.RFC3339)
			blob, err := json.Marshal(persisted)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, blob, 0o600); err != nil {
				t.Fatal(err)
			}

			switch mode {
			case "clean":
				lm.syncTrafficEpoch()
				b, m := lm.TrafficTotals()
				if b != 3000 || m != 9000 {
					t.Fatalf("after syncTrafficEpoch: billable=%d moved=%d, want 3000 / 9000", b, m)
				}
				lm.Flush()
			case "dirty":
				lm.Add(0, 0, 0, 0, 0, 0, 250)
				lm.AddMoved(500)
				lm.Flush()
			}

			got := loadLifetimeMetrics(path)
			wantBillable, wantMoved := uint64(3000), uint64(9000)
			if mode == "dirty" {
				wantBillable, wantMoved = 3250, 9500
			}
			if got.PQEOpens != 15 || got.BillableBytes != wantBillable || got.MovedBytes != wantMoved {
				t.Fatalf("persisted pqe=%d billable=%d moved=%d, want 15 / %d / %d",
					got.PQEOpens, got.BillableBytes, got.MovedBytes, wantBillable, wantMoved)
			}
		})
	}
}
