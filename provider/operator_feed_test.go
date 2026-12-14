package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func newTestFeed() *operatorFeedStore { return &operatorFeedStore{} }

func TestOperatorFeedKeepsNewestAndNumbersEntries(t *testing.T) {
	f := newTestFeed()
	now := time.Unix(1000, 0)
	for i := 0; i < operatorFeedKeep+10; i++ {
		f.add("info", fmt.Sprintf("entry %d", i), now)
	}
	got := f.recent(operatorFeedSnapshot)
	if len(got) != operatorFeedSnapshot {
		t.Fatalf("recent returned %d entries, want %d", len(got), operatorFeedSnapshot)
	}
	last := got[len(got)-1]
	if last.Seq != uint64(operatorFeedKeep+10) || last.Text != fmt.Sprintf("entry %d", operatorFeedKeep+9) {
		t.Fatalf("newest entry = %+v", last)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Seq != got[i-1].Seq+1 {
			t.Fatalf("entries are not consecutive and oldest first: %d then %d", got[i-1].Seq, got[i].Seq)
		}
	}
	if all := f.recent(1000); len(all) != operatorFeedKeep {
		t.Fatalf("the feed holds %d entries, want the %d it keeps", len(all), operatorFeedKeep)
	}
}

func TestOperatorFeedCleansTextAndLevel(t *testing.T) {
	f := newTestFeed()
	f.add("bogus", "line one\nline two "+strings.Repeat("x", 400), time.Unix(1, 0))
	e := f.recent(1)[0]
	if e.Level != "info" {
		t.Fatalf("unknown level became %q, want info", e.Level)
	}
	if strings.Contains(e.Text, "\n") || len(e.Text) > operatorTextMax {
		t.Fatalf("text was not cleaned: %d bytes, newline=%v", len(e.Text), strings.Contains(e.Text, "\n"))
	}
}

func TestControlActionsAreRecordedWithoutSecrets(t *testing.T) {
	saved := operatorFeed
	operatorFeed = newTestFeed()
	t.Cleanup(func() { operatorFeed = saved })

	// Read-only commands are polled all day and must not enter the feed.
	for _, cmd := range []string{"snapshot", "traffic", "get", "status", "internals", "history", "version"} {
		noteControlAction(controlRequest{Cmd: cmd, Key: "h3"}, controlResponse{OK: true})
	}
	if got := operatorFeed.recent(10); len(got) != 0 {
		t.Fatalf("read-only commands were recorded: %+v", got)
	}

	noteControlAction(controlRequest{Cmd: "set", Key: "h3", Value: "off"}, controlResponse{OK: true})
	noteControlAction(controlRequest{Cmd: "set", Key: "proxy_url", Value: "https://user:pass@example.com/list.txt"}, controlResponse{OK: true})
	noteControlAction(controlRequest{Cmd: "set", Key: "gogc", Value: "banana"}, controlResponse{OK: false, Error: "gogc: must be a number"})
	noteControlAction(controlRequest{Cmd: "clear", Key: "node_name"}, controlResponse{OK: true})
	noteControlAction(controlRequest{Cmd: "set", Key: "bad key/with spaces", Value: "on"}, controlResponse{OK: true})

	got := operatorFeed.recent(10)
	want := []struct{ level, text string }{
		{"info", "control: set h3=off"},
		{"info", "control: set proxy_url"},
		{"warn", "control: set gogc=banana failed: gogc: must be a number"},
		{"info", "control: clear node_name"},
		{"info", "control: set ?=on"},
	}
	if len(got) != len(want) {
		t.Fatalf("recorded %d entries, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Level != w.level || got[i].Text != w.text {
			t.Fatalf("entry %d = %s %q, want %s %q", i, got[i].Level, got[i].Text, w.level, w.text)
		}
	}
	for _, e := range got {
		if strings.Contains(e.Text, "pass") || strings.Contains(e.Text, "example.com") {
			t.Fatalf("a secret reached the feed: %q", e.Text)
		}
	}
}

// A failed set with a non-plain value (such as a proxy URL with credentials)
// must store a fixed refusal reason instead of the validator error that quotes
// the rejected value.
func TestFailedControlSetWithSecretValueDoesNotLeakToFeed(t *testing.T) {
	saved := operatorFeed
	operatorFeed = newTestFeed()
	t.Cleanup(func() { operatorFeed = saved })

	req := controlRequest{
		Cmd:   "set",
		Key:   "metrics_listen",
		Value: "https://alice:s3cr3tpass@proxy.example.com:8443",
	}
	resp := controlResponse{
		OK:    false,
		Error: `invalid metrics_listen "https://alice:s3cr3tpass@proxy.example.com:8443"`,
	}
	noteControlAction(req, resp)

	got := operatorFeed.recent(5)
	if len(got) != 1 {
		t.Fatalf("recorded %d entries, want 1", len(got))
	}
	if got[0].Level != "warn" || got[0].Text != "control: set metrics_listen failed: the value was refused" {
		t.Fatalf("entry = %s %q, want warn %q", got[0].Level, got[0].Text, "control: set metrics_listen failed: the value was refused")
	}
	for _, secret := range []string{"alice", "s3cr3tpass", "proxy.example.com"} {
		if strings.Contains(got[0].Text, secret) {
			t.Fatalf("secret %q leaked into feed entry: %q", secret, got[0].Text)
		}
	}
	if !strings.Contains(resp.Error, "s3cr3tpass") {
		t.Fatalf("response error for requesting client was altered: %q", resp.Error)
	}
}
