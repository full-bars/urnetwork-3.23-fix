package connect

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestTransportTimesKeepsEarliestUntilTheLastEqualTimeLeaves(t *testing.T) {
	var times transportTimes
	early := time.Unix(100, 0)
	late := early.Add(time.Minute)
	last := times.add(late)
	first := times.add(early)
	second := times.add(early)
	times.remove(first)
	if got := times.first(); got != early {
		t.Fatalf("earliest = %v, want %v", got, early)
	}
	times.remove(second)
	if got := times.first(); got != late {
		t.Fatalf("earliest after removal = %v, want %v", got, late)
	}
	times.remove(last)
	if got := times.first(); !got.IsZero() {
		t.Fatalf("earliest after all removals = %v, want zero", got)
	}
}

func TestH3CarrierObservationsFollowConnectionAndRetryLifetimes(t *testing.T) {
	var c h3FamilyCounters
	disconnect := c.connected()
	clearRetry := c.trackRetry(time.Minute)
	c.noteError(fmt.Errorf("private route detail: %w", context.Canceled))
	s := c.observations()
	if c.up.Load() != 1 || s.Oldest.IsZero() || !s.NextRetry.After(s.Oldest) || s.LastErrorClass != "canceled" {
		t.Fatalf("observations while live = %+v, up %d", s, c.up.Load())
	}
	disconnect()
	clearRetry()
	s = c.observations()
	if c.up.Load() != 0 || !s.Oldest.IsZero() || !s.NextRetry.IsZero() || s.LastErrorClass != "canceled" {
		t.Fatalf("observations after cleanup = %+v, up %d", s, c.up.Load())
	}
}

func TestH1PlusUpgradeObservationsKeepTheLatestClass(t *testing.T) {
	var stats H1PlusStats
	RecordH1PlusSelection(&stats, time.Second, context.DeadlineExceeded)
	RecordH1PlusSelection(&stats, time.Second, context.Canceled)
	ws, plus := stats.UpgradeObservations()
	if ws != (H1UpgradeObservation{}) || plus.Attempts != 2 || plus.Failures != 2 || plus.LastErrorClass != "canceled" {
		t.Fatalf("upgrade observations: ws=%+v plus=%+v", ws, plus)
	}
}

func TestWebSocketUpgradeObservationsWithFailedStubDial(t *testing.T) {
	dialer := &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, context.DeadlineExceeded
		},
	}
	var stats H1PlusStats
	_, err := DialH1Messages(context.Background(), "ws://example.invalid", nil, dialer, H1FramerProtocol, 4096, false, &stats)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("dial error = %v, want deadline exceeded", err)
	}
	ws, plus := stats.UpgradeObservations()
	want := H1UpgradeObservation{Attempts: 1, Failures: 1, LastErrorClass: "timeout"}
	if ws != want || plus != (H1UpgradeObservation{}) {
		t.Fatalf("upgrade observations: ws=%+v plus=%+v, want ws=%+v", ws, plus, want)
	}
}
