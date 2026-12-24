package main

import (
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

const clientLimitCloseLine = "[t]h1 connection closed by the platform: client limit exceeded"

// The reader of the log pipe takes the important log's lock for each important
// line. The synced events.log write must not hold it, or a slow disk stalls the
// reader and then every log write of the provider.
func TestClientLimitSummaryWritesEventsLogOutsideTheImportantLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var importantMu sync.Mutex
	var important strings.Builder
	calls, held := 0, 0
	critLogInCriticalSection = func() {
		calls++
		if !importantMu.TryLock() {
			held++
			return
		}
		importantMu.Unlock()
	}
	t.Cleanup(func() { critLogInCriticalSection = nil })

	var summary clientLimitSummary
	flush := func() {
		summary.flush(time.Unix(0, 0), &importantMu, func() io.Writer {
			if importantMu.TryLock() {
				importantMu.Unlock()
				t.Error("the important log was read without its lock")
			}
			return &important
		})
	}
	flush()
	if calls != 0 {
		t.Fatal("a flush with nothing counted wrote to events.log")
	}
	summary.observe([]byte(clientLimitCloseLine))
	flush()
	summary.observe([]byte(clientLimitCloseLine))
	summary.observe([]byte(clientLimitCloseLine))
	flush()
	if calls != 2 || held != 0 {
		t.Errorf("events.log writes = %d, want 2; under the important lock = %d, want 0", calls, held)
	}
	path, err := critLogPath()
	if err != nil {
		t.Fatal(err)
	}
	events, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"important log": important.String(), "events.log": string(events)} {
		for _, want := range []string{"last_minute=1 process_total=1\n", "last_minute=2 process_total=3\n"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q:\n%s", name, want, text)
			}
		}
	}
}

// A flush at exit that finds nothing new still waits for a minute flush that is
// writing, so the exit cannot cut that line off.
func TestClientLimitSummaryFlushWaitsForTheOneBefore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writing, release := make(chan struct{}), make(chan struct{})
	critLogInCriticalSection = func() {
		close(writing)
		<-release
	}
	t.Cleanup(func() { critLogInCriticalSection = nil })

	var summary clientLimitSummary
	var importantMu sync.Mutex
	none := func() io.Writer { return nil }
	summary.observe([]byte(clientLimitCloseLine))
	first := make(chan struct{})
	go func() {
		defer close(first)
		summary.flush(time.Unix(0, 0), &importantMu, none)
	}()
	<-writing
	if summary.flushMu.TryLock() {
		summary.flushMu.Unlock()
		t.Error("a second flush would not wait for the first")
	}
	close(release)
	<-first
	summary.flush(time.Unix(0, 0), &importantMu, none)
}

func TestClientLimitLogCounter(t *testing.T) {
	var c clientLimitLogCounter
	c.observe([]byte("[t]h1 connection closed by the platform: client limit exceeded; dials hold until 2026-12-05T00:44:06Z"))
	c.observe([]byte("[t]h3 connection closed by the platform: client limit exceeded for a provide intent the client no longer declares"))
	c.observe([]byte("[t]client limit hold: closing connection"))
	if got := c.drain(); got != 2 {
		t.Fatalf("got %d closes, want 2", got)
	}
	if got := c.drain(); got != 0 {
		t.Fatalf("got %d after drain, want 0", got)
	}
}
