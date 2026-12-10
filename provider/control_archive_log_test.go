package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A permanent archive failure (a directory at the archive path) used to cost one
// attempt and one archive log line per kept file on every drain, so a
// long-running provider with a broken archive drowned its log. The drain probes
// the archive once, so the volume stays flat however many files are kept and
// however often a socket mutation drains.
func TestPermanentArchiveFailureLogsOncePerDrain(t *testing.T) {
	_, dir := queueTestHome(t)
	stubLiveSideEffect(t)
	if err := os.Mkdir(filepath.Join(dir, pendingOverridesRejectedFile), 0o700); err != nil {
		t.Fatal(err)
	}
	state := newControlState()
	const kept = 8
	// The whole run is one process, so the one notice must cover the setup
	// drains and the two drains below alike.
	log := captureOutput(t, func() {
		for i := 0; i < kept; i++ {
			writeQueueFile(t, dir, `[{"op":"set","key":"not-a-real-key","value":"x"}]`)
			mergePendingOverrides(state)
		}
		// Every kept file is retried again on each of these drains.
		mergePendingOverrides(state)
		mergePendingOverrides(state)
	})

	claims, err := listControlClaims(dir)
	if err != nil {
		t.Fatalf("listControlClaims: %v", err)
	}
	if len(claims) != kept {
		t.Fatalf("kept claimed files = %d, want %d", len(claims), kept)
	}

	const notice = "keeping the claimed override files whose refusals are not archived yet"
	if n := strings.Count(log, "not appending"); n != 0 {
		t.Errorf("%d \"not appending\" lines over %d setup drains and two more; the drain must try the archive once", n, kept)
	}
	if n := strings.Count(log, notice); n != 1 {
		t.Errorf("%d archive notices over %d setup drains and two more, want exactly one per process: %s", n, kept, log)
	}
	if n := strings.Count(log, "keeping the claimed queue file"); n != 0 {
		t.Errorf("%d per-file retry lines in a permanently broken archive; the one notice replaces them: %s", n, log)
	}

	// The refused values were neither archived nor applied, and every file is
	// still kept for the next attempt once the archive is fixed.
	if state.claimReceipts() == nil || len(state.claimReceipts().Receipts) != kept {
		t.Errorf("claim receipts after the drains = %+v, want %d", state.claimReceipts(), kept)
	}
	if st, err := os.Stat(filepath.Join(dir, pendingOverridesRejectedFile)); err != nil || !st.IsDir() {
		t.Fatalf("the archive path changed: %v", err)
	}
}
