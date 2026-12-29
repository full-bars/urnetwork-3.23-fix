package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func tcpBlockedReading(running bool, since time.Time, holder string) extenderControlReading {
	r := extenderControlReading{Known: true, Running: running, TcpHolder: holder}
	if !since.IsZero() {
		r.TcpBlockedSinceMs = since.UnixMilli()
	}
	return r
}

func TestExtenderBlockedClause(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	webRtcReading := tcpBlockedReading(true, now.Add(-16*time.Minute), "nginx (pid 12)")
	webRtcReading.Ports = []extenderPortReading{{Name: connect.ExtenderCarrierWebRtc, Up: true}}
	for _, tc := range []struct {
		name    string
		reading extenderControlReading
		want    string
	}{
		{"extender off", tcpBlockedReading(false, now.Add(-3*time.Hour), "nginx"), ""},
		{"unknown build", extenderControlReading{Running: true, TcpBlockedSinceMs: now.Add(-3 * time.Hour).UnixMilli()}, ""},
		{"bound", tcpBlockedReading(true, time.Time{}, ""), ""},
		{"blocked 10m", tcpBlockedReading(true, now.Add(-10*time.Minute), "nginx"), ""},
		{"blocked exactly 15m", tcpBlockedReading(true, now.Add(-15*time.Minute), "nginx"), ""},
		{"blocked 16m with holder", tcpBlockedReading(true, now.Add(-16*time.Minute), `nginx (pid 12)`), "Extender not listed: tcp 443 held by nginx (pid 12) for 16m."},
		{"blocked 80m no holder", tcpBlockedReading(true, now.Add(-80*time.Minute), ""), "Extender not listed: tcp 443 blocked for 1h20m."},
		{"blocked 16m with webrtc offering", webRtcReading, "Extender on webrtc: tcp 443 held by nginx (pid 12) for 16m."},
	} {
		if got := extenderBlockedClause(tc.reading, now); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

// The role records when tcp 443 first failed, and keeps that time across the
// repeated failures of the retry loop.
func TestExtenderRoleRecordsTcpBlockedSince(t *testing.T) {
	importantLogHook = func(string) {}
	t.Cleanup(func() { importantLogHook = nil })
	r := &extenderRole{listenErrors: map[string]string{}, carriers: map[string]bool{}}
	if !r.snapshot().TcpBlockedSince.IsZero() {
		t.Fatal("a role that never failed must report no block")
	}
	r.recordListenError("tcp", errors.New("listen tcp :443: bind: address already in use"))
	first := r.snapshot().TcpBlockedSince
	if first.IsZero() {
		t.Fatal("the first bind failure must start the block clock")
	}
	r.recordListenError("tcp", errors.New("listen tcp :443: bind: address already in use (again)"))
	if got := r.snapshot().TcpBlockedSince; !got.Equal(first) {
		t.Fatalf("a repeated failure moved the block start from %v to %v", first, got)
	}
	reading := extenderControlReading{Known: true, Running: true, TcpBlockedSinceMs: first.UnixMilli()}
	if !strings.Contains(extenderBlockedClause(reading, first.Add(time.Hour)), "tcp 443 blocked for 1h00m") {
		t.Fatal("the clause must follow the recorded start")
	}
}
