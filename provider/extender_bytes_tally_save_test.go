package main

import (
	"path/filepath"
	"testing"
	"time"
)

// Two saves that overlap must leave the newest totals on disk. The first save
// is held between its snapshot and its write while the totals grow and a second
// save is started. The second must wait for the first, so the older snapshot
// can never be written last.
func TestExtenderBytesTallyOverlappingSavesKeepTheNewestTotals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tally.json")
	tally := newExtenderBytesTally(path)
	tally.Observe(bytesReading(100, 0, 100, 0))

	inHook := make(chan struct{})
	release := make(chan struct{})
	tally.afterSnapshot = func() {
		tally.mu.Lock()
		tally.afterSnapshot = nil
		tally.mu.Unlock()
		close(inHook)
		<-release
	}
	firstDone := make(chan error, 1)
	go func() { firstDone <- tally.Save() }()
	<-inHook

	tally.Observe(bytesReading(300, 0, 300, 0))
	secondDone := make(chan error, 1)
	go func() { secondDone <- tally.Save() }()
	var secondErr error
	secondFinished := false
	select {
	case secondErr = <-secondDone:
		// Without the lock the second save finishes first and the first then
		// writes the older totals over it.
		secondFinished = true
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if !secondFinished {
		select {
		case secondErr = <-secondDone:
		case <-time.After(5 * time.Second):
			t.Fatal("the second save never finished")
		}
	}
	if secondErr != nil {
		t.Fatal(secondErr)
	}

	loaded := newExtenderBytesTally(path)
	if err := loaded.Load(); err != nil {
		t.Fatal(err)
	}
	_, got := loaded.Lifetime()
	if c := got["tcp-443"]; c.IngressBytes != 300 || c.EgressBytes != 300 {
		t.Fatalf("saved totals = %+v, want 300 in and 300 out", c)
	}
}
