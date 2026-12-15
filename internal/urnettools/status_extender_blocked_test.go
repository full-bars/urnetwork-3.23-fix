package urnettools

import (
	"strings"
	"testing"
	"time"
)

func extenderRowText(t *testing.T, e ExtenderReading, now time.Time) string {
	t.Helper()
	orig := statusNow
	statusNow = func() time.Time { return now }
	defer func() { statusNow = orig }()
	for _, row := range makeStatusRows(Provider{}, nil, e, nil) {
		if row.Name == "Extender" {
			return row.Text
		}
	}
	t.Fatal("no Extender row")
	return ""
}

func TestStatusExtenderRowSaysWhyTcp443IsBlocked(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	base := ExtenderReading{Known: true, Running: true, RoleState: "tcp_unavailable"}

	// blocked for more than 15 minutes: one clause with the holder
	e := base
	e.TcpBlockedSinceMs = now.Add(-80 * time.Minute).UnixMilli()
	e.TcpHolder = "nginx (pid 12)"
	if got, want := extenderRowText(t, e, now), "unavailable: not listed, tcp 443 held by nginx (pid 12) for 1h20m"; got != want {
		t.Errorf("got %q want %q", got, want)
	}

	// a short block keeps the old text
	e.TcpBlockedSinceMs = now.Add(-5 * time.Minute).UnixMilli()
	if got := extenderRowText(t, e, now); got != "unavailable" {
		t.Errorf("short block: got %q", got)
	}

	// the extender off gives no clause even with a stale block time
	off := ExtenderReading{Known: true, Running: false, Setting: "off", TcpBlockedSinceMs: now.Add(-3 * time.Hour).UnixMilli(), TcpHolder: "nginx"}
	if got := extenderRowText(t, off, now); got != "off" || strings.Contains(got, "tcp 443") {
		t.Errorf("extender off: got %q", got)
	}
}

func TestStatusBriefKeepsExtenderWordWithClause(t *testing.T) {
	if got := statusBriefExtender("unavailable: not listed, tcp 443 blocked for 1h20m"); got != "unavailable" {
		t.Fatalf("brief word = %q", got)
	}
}
