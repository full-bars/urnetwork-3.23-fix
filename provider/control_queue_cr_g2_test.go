package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The queue lock is held while a claimed batch commits. A claimed batch that
// committed before the fresh queue turned out to be unreadable has already
// changed the state file, so its live effects must still reach the running
// provider when the socket mutation is refused. A later drain cannot replay it.
func TestG2CommittedEffectsRunWhenTheFreshQueueCannotBeRewritten(t *testing.T) {
	_, dir := queueTestHome(t)
	calls := stubLiveSideEffect(t)
	claimPath := controlClaimPath(dir, 1, "00112233445566778899aabbccddeeff")
	if err := os.WriteFile(claimPath, []byte(`[{"op":"set","key":"proxy_url_max","value":"7"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A directory where the fresh queue belongs: the plan stops there, and the
	// rewrite that supersedes by key cannot read it either.
	if err := os.Mkdir(filepath.Join(dir, "pending_overrides.json"), 0o700); err != nil {
		t.Fatal(err)
	}

	state := newControlState()
	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "zz"})
	if resp.OK {
		t.Fatalf("expected the mutation to be refused, got %+v", resp)
	}
	if v, _ := state.get("proxy_url_max"); v != "7" {
		t.Fatalf("the claimed value was not committed: %q", v)
	}
	found := false
	for _, c := range calls() {
		if c.Key == "proxy_url_max" && c.Value == "7" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the committed claim's live effect never ran: %+v", calls())
	}
}

// An invalid queued op can never apply, so a socket write for the same key must
// not make it vanish: the claimed-batch path archives it as a refusal and the
// fresh queue has to do the same once the drain can run again.
func TestG2InvalidFreshQueueOpSurvivesSupersessionForRefusal(t *testing.T) {
	_, dir := queueTestHome(t)
	stubLiveSideEffect(t)
	stuck := controlClaimPath(dir, 1, "00112233445566778899aabbccddeeff")
	if err := os.WriteFile(stuck, []byte(`[{"op":"set","key":"node_name","value":"old"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	state := newControlState()
	state.appliedClaims = &controlAppliedClaims{HighWater: 1}
	if err := state.persist(); err != nil {
		t.Fatal(err)
	}
	queue := writeQueueFile(t, dir, `[{"op":"set","key":"proxy_url_max","value":"notanumber"}]`)

	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "11"}); !resp.OK {
		t.Fatalf("set refused: %+v", resp)
	}
	data, err := os.ReadFile(queue)
	if err != nil || !strings.Contains(string(data), "notanumber") {
		t.Fatalf("the invalid queued op was removed without a refusal record (read err %v): %q", err, data)
	}

	// Once the stuck claim is gone the next drain archives the refusal and the
	// socket value stays.
	if err := os.Remove(stuck); err != nil {
		t.Fatal(err)
	}
	mergePendingOverrides(state)
	archive, err := os.ReadFile(filepath.Join(dir, pendingOverridesRejectedFile))
	if err != nil || !strings.Contains(string(archive), "proxy_url_max") {
		t.Fatalf("no refusal archived (err %v): %q", err, archive)
	}
	if v, _ := state.get("proxy_url_max"); v != "11" {
		t.Fatalf("proxy_url_max = %q, want the socket value 11", v)
	}
}

// A refused batch whose archive write fails is kept, and each later drain used
// to retry the same failing write once per kept file and log it every time.
func TestG2KeptFilesShareOneArchiveWriteFailurePerDrain(t *testing.T) {
	_, dir := queueTestHome(t)
	stubLiveSideEffect(t)
	plantArchiveWriteFailure(t, dir)
	state := newControlState()
	for i := 0; i < 3; i++ {
		writeQueueFile(t, dir, fmt.Sprintf(`[{"op":"set","key":"proxy_url_max","value":"bad%d"}]`, i))
		mergePendingOverrides(state)
	}
	claims, err := listControlClaims(dir)
	if err != nil || len(claims) != 3 {
		t.Fatalf("kept claims = %d (err %v), want 3", len(claims), err)
	}
	out := captureTlog(t, func() { mergePendingOverrides(state) })
	if n := strings.Count(out, "failed to write "+pendingOverridesRejectedFile); n > 1 {
		t.Fatalf("one drain logged the same archive write failure %d times:\n%s", n, out)
	}
}

// Replaying a claim whose refusals already landed must leave the archive
// alone, also when the claim had more refusals than the archive keeps.
func TestG2ArchiveRetryAfterTrimIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	queue := filepath.Join(dir, "pending_overrides.json")
	var refusals []rejectedPendingOverride
	for i := 0; i <= maxRejectedPendingOverrides; i++ {
		refusals = append(refusals, rejectedPendingOverride{
			Op: "set", Key: "proxy_url_max", Value: fmt.Sprint(i), Reason: "bad", At: "t", ClaimID: "c1", Index: i,
		})
	}
	if err := recordRejectedPendingOverrides(queue, refusals); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(filepath.Join(dir, pendingOverridesRejectedFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := recordRejectedPendingOverrides(queue, refusals); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(filepath.Join(dir, pendingOverridesRejectedFile))
	if !bytes.Equal(first, second) {
		var a []rejectedPendingOverride
		_ = json.Unmarshal(second, &a)
		t.Fatalf("a retry of the same claim changed the archive; it now starts at index %d and ends at index %d", a[0].Index, a[len(a)-1].Index)
	}
}
