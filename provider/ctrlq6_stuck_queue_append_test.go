package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// appendQueuedOpToFile appends ops to a queue file the way urnet-tools does
// when the control socket is unreachable: read the file, append, re-encode, all
// under the queue's cross-process lock. A missing file is an empty queue, which
// is exactly what the client sees after the merge claimed the last one.
func appendQueuedOpToFile(t *testing.T, path string, ops ...pendingOp) {
	t.Helper()
	release, err := acquirePendingOverridesLock(path)
	if err != nil {
		t.Fatalf("lock queue: %v", err)
	}
	defer release()
	var existing []pendingOp
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		if err := json.Unmarshal(data, &existing); err != nil {
			t.Fatalf("parse queue: %v", err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read queue: %v", err)
	}
	encoded, err := json.MarshalIndent(append(existing, ops...), "", "  ")
	if err != nil {
		t.Fatalf("encode queue: %v", err)
	}
	if err := os.WriteFile(path, append(encoded, '\n'), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}
}

// A CLI command whose socket write got ENOENT appends to the queue after the
// merge has already claimed the file. The claim is gone from that path, so the
// append starts a fresh queue that the next read applies after the batch that
// came before it, in order. Nothing the merge applied is in that file, so it
// cannot be replayed over a newer acknowledged value.
func TestStuckQueueRetryKeepsACommandAppendedAfterTheMerge(t *testing.T) {
	home, dir := queueTestHome(t)
	path := writePendingOverrides(t, home, `[{"op":"set","key":"proxy_url_max","value":"7"}]`)

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("merge did not apply the queued op: %q %v", v, ok)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the queue was not claimed: %v", err)
	}

	// urnet-tools could not reach the socket, so it queued its command after
	// the merge claimed the file. The merge never saw this op.
	appendQueuedOpToFile(t, path, pendingOp{Op: "set", Key: "proxy_url_max", Value: "13"})
	if ops := readPendingQueue(t, path); len(ops) != 1 {
		t.Fatalf("queue after the append = %+v, want only the new op", ops)
	}

	// The next read applies the newer batch on top, in sequence order, and
	// leaves nothing behind.
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "13" {
		t.Fatalf("proxy_url_max after the second read = %q (%v), want 13", v, ok)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the appended queue was not claimed: %v", err)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claimed files after both batches = %+v (err %v), want none", claims, err)
	}

	// A restart lands on the last acknowledged value and replays nothing.
	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "13" {
		t.Fatalf("restart proxy_url_max = %q (%v), want the acknowledged 13", v, ok)
	}
}

// A claimed file at or below the receipt high-water mark without a matching
// receipt cannot be told apart from a file whose value was already committed
// under a different id. The merge must leave it alone and say so rather than
// replay it, and it must not claim a newer batch on top of it either: the next
// read has to see the same backlog in the same order.
func TestMergeLeavesAClaimWithoutAReceipt(t *testing.T) {
	home, dir := queueTestHome(t)
	const idA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const idB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	claimPath := controlClaimPath(dir, 1, idA)
	if err := os.WriteFile(claimPath, []byte(`[{"op":"set","key":"proxy_url_max","value":"7"}]`), 0o600); err != nil {
		t.Fatalf("write claimed file: %v", err)
	}
	writePendingOverrides(t, home, `[{"op":"set","key":"node_name","value":"nyc-1"}]`)

	state := newControlState()
	state.appliedClaims = &controlAppliedClaims{HighWater: 1, Receipts: []controlClaimReceipt{{Seq: 1, ID: idB}}}
	mergePendingOverrides(state)

	if v, ok := state.get("proxy_url_max"); ok {
		t.Fatalf("a claim without a matching receipt was replayed as %q", v)
	}
	if _, err := os.Stat(claimPath); err != nil {
		t.Fatalf("the unmatched claimed file was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending_overrides.json")); err != nil {
		t.Fatalf("a newer batch was claimed on top of the backlog: %v", err)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 1 {
		t.Fatalf("claimed files = %+v (err %v), want the one unmatched file", claims, err)
	}

	// With the receipt that proves the batch landed, the next read removes it
	// without applying it again, and only then claims the fresh queue.
	state.dropClaimReceipt(1, idB)
	state.recordClaimReceipt(1, idA)
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); ok {
		t.Fatalf("a receipted claim was replayed as %q", v)
	}
	if v, ok := state.get("node_name"); !ok || v != "nyc-1" {
		t.Fatalf("fresh queue after the receipted claim = %q (%v), want nyc-1", v, ok)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claimed files after the receipted clean-up = %+v (err %v), want none", claims, err)
	}
}
