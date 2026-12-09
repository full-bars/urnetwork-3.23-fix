package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The new claim's sequence is one past the maximum over every source that can
// carry a sequence: the receipt high-water mark, every receipt, every name on
// disk and every superseded-key record. Skipping any one of them lets a live
// record or name be reused, which either wedges the queue or drops a newer
// queued value.
func TestClaimSeqIsOnePastEverySequenceSource(t *testing.T) {
	const id = "00112233445566778899aabbccddeeff"
	cases := []struct {
		name       string
		applied    *controlAppliedClaims
		diskSeq    uint64
		keyRecords []supersededKeyOp
		want       uint64
	}{
		{name: "empty state starts at one", want: 1},
		{name: "high-water mark", applied: &controlAppliedClaims{HighWater: 5}, want: 6},
		{name: "receipt above the high-water mark", applied: &controlAppliedClaims{HighWater: 0, Receipts: []controlClaimReceipt{{Seq: 7, ID: id}}}, want: 8},
		{name: "on-disk name", diskSeq: 9, want: 10},
		{name: "superseded-key record", keyRecords: []supersededKeyOp{{Key: "node_name", Seq: 11}}, want: 12},
		{
			name:       "maximum over every source",
			applied:    &controlAppliedClaims{HighWater: 5, Receipts: []controlClaimReceipt{{Seq: 7, ID: id}}},
			diskSeq:    9,
			keyRecords: []supersededKeyOp{{Key: "node_name", Seq: 11}},
			want:       12,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			queue := writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"x"}]`)
			if tc.diskSeq != 0 {
				// Provably malformed: it carries a sequence but holds no
				// batch, so it never blocks the fresh claim.
				if err := os.WriteFile(controlClaimPath(dir, tc.diskSeq, id), []byte("{trunc"), 0o600); err != nil {
					t.Fatalf("write malformed claim: %v", err)
				}
			}
			claim, err := claimControlQueue(queue, tc.applied, tc.keyRecords)
			if err != nil {
				t.Fatalf("claimControlQueue: %v", err)
			}
			if claim.Seq != tc.want {
				t.Fatalf("claim seq = %d, want %d (one past the maximum over every source)", claim.Seq, tc.want)
			}
		})
	}
}

// A key record at sequence S outlives the file that set S (a lower claimed file
// survives), so the next claim must not reuse a sequence at or below S: a new
// claim there would be declared dead by the record and its newer queued value
// would be dropped.
func TestKeyRecordSeqReuseDropsNewerQueuedValue(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs non-root for EACCES")
	}
	_, dir := queueTestHome(t)
	stubLiveSideEffect(t)
	// seq 1: provably malformed (skipped, never removed, never receipted).
	if err := os.WriteFile(controlClaimPath(dir, 1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), []byte("{trunc"), 0o600); err != nil {
		t.Fatal(err)
	}
	// seq 2: unreadable, so the plan stops (unprovable).
	c2 := controlClaimPath(dir, 2, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if err := os.WriteFile(c2, []byte(`[{"op":"set","key":"node_name","value":"old"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(c2, 0); err != nil {
		t.Fatal(err)
	}
	state := newControlState()
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "sock"}); !resp.OK {
		t.Fatalf("set refused: %+v", resp)
	}
	t.Logf("records after socket set: %+v", state.supersededKeys)
	// The operator removes the stuck file the log told them about.
	_ = os.Chmod(c2, 0o600)
	if err := os.Remove(c2); err != nil {
		t.Fatal(err)
	}
	// A CLI set made after the acknowledged socket write: it is newer.
	if err := appendQueuedOpLikeClient(filepath.Join(dir, controlQueueFile), pendingOp{Op: "set", Key: "node_name", Value: "cli"}); err != nil {
		t.Fatal(err)
	}
	restarted, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	mergePendingOverrides(restarted)
	if v, _ := restarted.get("node_name"); v != "cli" {
		t.Errorf("newer CLI node_name=cli was dropped by a stale key record; got %q (records %+v)", v, restarted.supersededKeys)
	}
}

// The same reuse with the lower surviving claim being a landed file kept by a
// permanent archive failure (the F2 design). The refused op is an unknown key
// rather than an invalid value, so this case stays independent of the queue's
// value validation.
func TestKeyRecordSeqReuseWithKeptLandedFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs non-root for EACCES")
	}
	_, dir := queueTestHome(t)
	stubLiveSideEffect(t)
	if err := os.Mkdir(filepath.Join(dir, pendingOverridesRejectedFile), 0o700); err != nil {
		t.Fatal(err)
	}
	writeQueueFile(t, dir, `[{"op":"set","key":"not-a-real-key","value":"x"}]`)
	state := newControlState()
	mergePendingOverrides(state) // claim 1 committed, kept for its refusal
	c2 := controlClaimPath(dir, 2, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if err := os.WriteFile(c2, []byte(`[{"op":"set","key":"node_name","value":"old"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(c2, 0); err != nil {
		t.Fatal(err)
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "sock"}); !resp.OK {
		t.Fatalf("set refused: %+v", resp)
	}
	t.Logf("records after socket set: %+v receipts %+v", state.supersededKeys, state.claimReceipts())
	_ = os.Chmod(c2, 0o600)
	if err := os.Remove(c2); err != nil {
		t.Fatal(err)
	}
	if err := appendQueuedOpLikeClient(filepath.Join(dir, controlQueueFile), pendingOp{Op: "set", Key: "node_name", Value: "cli"}); err != nil {
		t.Fatal(err)
	}
	restarted, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	mergePendingOverrides(restarted)
	if v, _ := restarted.get("node_name"); v != "cli" {
		t.Errorf("newer CLI node_name=cli was dropped by a stale key record; got %q (records %+v)", v, restarted.supersededKeys)
	}
}
