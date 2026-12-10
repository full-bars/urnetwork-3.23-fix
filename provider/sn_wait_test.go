package main

// Tests for the claim wait estimate and its two readers. Every number below is
// fixed: no clock, no chain and no sleep decides a result.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClaimOpenTime(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	if _, ok := claimOpenTime(0, 100, now); ok {
		t.Fatal("an unknown finalize block produced a date")
	}
	if _, ok := claimOpenTime(100, 0, now); ok {
		t.Fatal("an unknown current block produced a date")
	}
	open, ok := claimOpenTime(100, 100, now)
	if !ok || !open.Equal(now) {
		t.Fatalf("a passed finalize block = %v, %v; want now", open, ok)
	}
	// 100 blocks at 12 seconds is 20 minutes
	open, ok = claimOpenTime(200, 100, now)
	if !ok || !open.Equal(now.Add(20*time.Minute)) {
		t.Fatalf("100 blocks ahead = %v, %v", open, ok)
	}
	// 14,400 blocks is 2 days, the finalize offset
	open, _ = claimOpenTime(14_500, 100, now)
	if !open.Equal(now.Add(48 * time.Hour)) {
		t.Fatalf("14400 blocks ahead = %v", open)
	}
}

func TestPreviousEpochFinalizeBlock(t *testing.T) {
	// the open epoch is 41; its claim opens at epoch 40's finalize, one epoch
	// length (50,400 blocks) before the open epoch's finalize
	if got, ok := previousEpochFinalizeBlock(41, 50_400, 5_123_456); !ok || got != 5_073_056 {
		t.Fatalf("previous finalize = %d, %v", got, ok)
	}
	// a server without the epoch length cannot be dated
	if _, ok := previousEpochFinalizeBlock(41, 0, 5_123_456); ok {
		t.Fatal("a missing epoch length produced a block")
	}
	if _, ok := previousEpochFinalizeBlock(41, 50_400, 50_400); ok {
		t.Fatal("a finalize block below one epoch produced a block")
	}
	// the first epochs used a different length, so the subtraction is unsafe
	if _, ok := previousEpochFinalizeBlock(1, 50_400, 60_000); ok {
		t.Fatal("an early epoch produced a block")
	}
}

func TestAboutDuration(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{
		{10 * time.Minute, "under an hour"},
		{59 * time.Minute, "under an hour"},
		{31 * time.Hour, "31 hours"},
		{47*time.Hour + 30*time.Minute, "2 days"},
		{48 * time.Hour, "2 days"},
		{78 * time.Hour, "3 days and 6 hours"},
	} {
		if got := aboutDuration(c.d); got != c.want {
			t.Errorf("aboutDuration(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

func TestClaimWaitLines(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	lines := claimWaitLines(40, 5_073_056, 5_070_896, now)
	joined := strings.Join(lines, "\n")
	// 2,160 blocks ahead is 7 hours and 12 minutes
	for _, want := range []string{
		"claim for epoch 40 is not open yet.",
		"finalizes at block 5073056",
		"about 2 days after it ends",
		"about 2026-12-09 19:12 UTC",
		"About 7 hours from now.",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q:\n%s", want, joined)
		}
	}
	// without the current block the block number is still stated
	lines = claimWaitLines(40, 5_073_056, 0, now)
	joined = strings.Join(lines, "\n")
	if !strings.Contains(joined, "block 5073056") || strings.Contains(joined, "from now") {
		t.Fatalf("unknown block produced a date:\n%s", joined)
	}
	// without the schedule only the general rule is stated
	lines = claimWaitLines(40, 0, 0, now)
	joined = strings.Join(lines, "\n")
	if strings.Contains(joined, "block 0") || !strings.Contains(joined, "about 2 days after it ends") {
		t.Fatalf("unknown schedule produced a block:\n%s", joined)
	}
	if lines := noFinishedEpochLines(); !strings.Contains(strings.Join(lines, "\n"), "No epoch has finished yet") {
		t.Fatalf("no-epoch text = %v", lines)
	}
}

func newFakeSettlementRpc(t *testing.T, chainId string, block string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			Id     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		result := ""
		switch call.Method {
		case "eth_chainId":
			result = chainId
		case "eth_blockNumber":
			result = block
		default:
			t.Errorf("unexpected method %s", call.Method)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
	}))
	t.Cleanup(server.Close)
	return server
}

func TestEthRpcBlockNumber(t *testing.T) {
	good := newFakeSettlementRpc(t, "0x3c4", "0x4d2f10")
	if block, err := ethRpcBlockNumber(t.Context(), good.URL, 964); err != nil || block != 5_058_320 {
		t.Fatalf("block = %d, %v", block, err)
	}
	// a chain id mismatch is refused before the block is read
	if _, err := ethRpcBlockNumber(t.Context(), good.URL, 945); err == nil {
		t.Fatal("a wrong chain supplied a block")
	}
	// a zero chain id skips the check, for an endpoint whose id is unknown
	if block, err := ethRpcBlockNumber(t.Context(), good.URL, 0); err != nil || block != 5_058_320 {
		t.Fatalf("unchecked block = %d, %v", block, err)
	}
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)
	if _, err := ethRpcBlockNumber(t.Context(), failing.URL, 0); err == nil {
		t.Fatal("a failing endpoint produced a block")
	}
}

// claimBlockNumber tries each endpoint once and falls back to the settlement
// endpoint the epoch route published.
func TestClaimBlockNumberFallback(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	t.Cleanup(bad.Close)
	good := newFakeSettlementRpc(t, "0x3c4", "0x64")
	if got := claimBlockNumber(t.Context(), []string{bad.URL}, good.URL, 964); got != 100 {
		t.Fatalf("fallback block = %d", got)
	}
	if got := claimBlockNumber(t.Context(), nil, "", 964); got != 0 {
		t.Fatalf("no endpoint = %d", got)
	}
}

// printClaimWait prints the wait for an epoch that is not final, and stays
// quiet when the chain says it is.
func TestPrintClaimWait(t *testing.T) {
	epochStatus := &snEpochStatus{Epoch: 41, ChainID: 964, TEpochBlocks: 50_400, FinalizeBlock: 5_123_456, RpcUrl: newFakeSettlementRpc(t, "0x3c4", "0x4d0000").URL}
	out := captureOutput(t, func() {
		printClaimWait(t.Context(), 40, epochStatus, nil)
	})
	for _, want := range []string{"claim for epoch 40 is not open yet.", "finalizes at block 5073056", "from now"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	// the chain is past the finalize block: no wait text
	past := &snEpochStatus{Epoch: 41, ChainID: 964, TEpochBlocks: 50_400, FinalizeBlock: 5_100_000, RpcUrl: newFakeSettlementRpc(t, "0x3c4", "0x500000").URL}
	if out := captureOutput(t, func() { printClaimWait(t.Context(), 40, past, nil) }); strings.TrimSpace(out) != "" {
		t.Fatalf("a final epoch printed a wait:\n%s", out)
	}
	// an epoch the route does not describe keeps to the general rule: without
	// its finalize block the command cannot say the claim is not open
	out = captureOutput(t, func() {
		printClaimWait(t.Context(), 12, &snEpochStatus{Epoch: 41, ChainID: 964, TEpochBlocks: 50_400, FinalizeBlock: 5_123_456}, nil)
	})
	if !strings.Contains(out, "The epoch finalizes about 2 days after it ends.") || strings.Contains(out, "block 5") || strings.Contains(out, "not open yet") {
		t.Fatalf("other epoch text:\n%s", out)
	}
}
