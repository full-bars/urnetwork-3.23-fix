package connect

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type testRefusalLogger struct {
	Logger
	stateLock sync.Mutex
	lines     []string
}

func (self *testRefusalLogger) Infof(format string, args ...any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lines = append(self.lines, fmt.Sprintf(format, args...))
}

func (self *testRefusalLogger) count(part string) (n int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(slices.DeleteFunc(slices.Clone(self.lines), func(line string) bool {
		return !strings.Contains(line, part)
	}))
}

// Two loops of one slot share the refusal: the slot is named once when its login
// is refused, and once when a post is accepted again. The reporters' own steps
// are driven with no loop.
func TestExtenderTokenRefusalLogsOncePerSlot(t *testing.T) {
	log := &testRefusalLogger{Logger: loggerOrDefault(nil)}
	byJwt := testRemovedJwt
	status := http.StatusUnauthorized
	postCount := 0
	settings := DefaultExtenderPingReporterSettings()
	settings.Label = "proxy[3]"
	settings.TokenRefusal = NewExtenderTokenRefusal()
	settings.ByJwt = func() string { return byJwt }
	settings.Post = func(context.Context, *ExtenderPingReportArgs) (*ExtenderPingReportResult, error) {
		postCount += 1
		if status != http.StatusOK {
			return nil, &HttpStatusError{StatusCode: status, Status: http.StatusText(status)}
		}
		return &ExtenderPingReportResult{}, nil
	}
	ctx := context.Background()
	first := &ExtenderPingReporter{ctx: ctx, settings: settings, log: log}
	second := &ExtenderPingReporter{ctx: ctx, settings: settings, log: log}
	batch := []*ExtenderPingReport{{}}

	// a 403 is a normal failure: it is retried and says nothing of the login
	status = http.StatusForbidden
	if first.post(batch) == nil || first.post(batch) == nil || log.count("refused this slot's login") != 0 {
		t.Fatal("a 403 refused the login")
	}

	status, postCount = http.StatusUnauthorized, 0
	for _, reporter := range []*ExtenderPingReporter{first, second, first} {
		if err := reporter.post(batch); err != nil {
			t.Fatalf("a batch was kept for a refused token: %s", err)
		}
	}
	if postCount != 1 || log.count("proxy[3]: the platform refused this slot's login") != 1 {
		t.Fatalf("posts = %d, lines = %q", postCount, log.lines)
	}
	// the daily retry of the same token is not news
	settings.TokenRefusal.Observe(byJwt, &HttpStatusError{StatusCode: http.StatusUnauthorized}, time.Now())
	first.post(batch)
	if log.count("refused this slot's login") != 1 {
		t.Fatalf("lines = %q", log.lines)
	}

	// an answer to a post sent before the refusal is not a recovery
	settings.TokenRefusal.announceAccepted(log, "proxy[3]", time.Now().Add(-time.Hour))
	if log.count("login is accepted again") != 0 {
		t.Fatalf("lines = %q", log.lines)
	}

	byJwt, status = testSignedInJwt, http.StatusOK
	first.post(batch)
	second.post(batch)
	if log.count("proxy[3]: this slot's login is accepted again") != 1 {
		t.Fatalf("lines = %q", log.lines)
	}
}

// An answer about an older token that arrives after the newer one was refused
// does not lift the newer refusal.
func TestExtenderTokenRefusalKeepsANewerRefusal(t *testing.T) {
	refused := &HttpStatusError{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"}
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	tokenRefusal := NewExtenderTokenRefusal()
	tokenRefusal.Observe("renewed", refused, now)
	tokenRefusal.Observe("old", refused, now.Add(time.Second))
	for _, byJwt := range []string{"old", "renewed"} {
		if !tokenRefusal.Refused(byJwt, now.Add(time.Minute)) {
			t.Fatalf("%q is no longer refused", byJwt)
		}
	}
	if tokenRefusal.Refused("another", now.Add(time.Minute)) {
		t.Fatal("a token the operator has not refused is held")
	}
	if tokenRefusal.Refused("renewed", now.Add(ExtenderTokenRefusalTimeout)) {
		t.Fatal("a refusal outlived its day")
	}

	// each token's refusal is logged once, whatever order the answers come in
	log := &testRefusalLogger{Logger: loggerOrDefault(nil)}
	for _, byJwt := range []string{"renewed", "old", "renewed", "old"} {
		tokenRefusal.announceRefused(log, "direct", byJwt)
	}
	if log.count("refused this slot's login") != 2 {
		t.Fatalf("lines = %q", log.lines)
	}
}

// The memory of refused tokens is bounded, and the newest are the ones kept.
func TestExtenderTokenRefusalIsBounded(t *testing.T) {
	refused := &HttpStatusError{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"}
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	tokenRefusal := NewExtenderTokenRefusal()
	for i := range 100 {
		tokenRefusal.Observe(fmt.Sprintf("token-%d", i), refused, now.Add(time.Duration(i)*time.Second))
	}
	later := now.Add(time.Hour)
	if count := len(tokenRefusal.refusals); count != extenderTokenRefusalMaxCount {
		t.Fatalf("%d refusals kept", count)
	}
	if !tokenRefusal.Refused("token-99", later) || tokenRefusal.Refused("token-0", later) {
		t.Fatal("the newest refusals were not the ones kept")
	}
}
