package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// heldWhyFixture is a tracker with an injected clock, a fake platform and a
// temporary state file. Nothing in it sleeps.
type heldWhyFixture struct {
	t       *testing.T
	tracker *heldWhyTracker
	server  *httptest.Server
	path    string

	mu       sync.Mutex
	now      time.Time
	requests []string
	status   int
	header   http.Header
	body     func(clientId string) string
}

func newHeldWhyFixture(t *testing.T) *heldWhyFixture {
	t.Helper()
	f := &heldWhyFixture{t: t, now: time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC), status: http.StatusOK}
	f.body = func(clientId string) string {
		return heldWhyBody(clientId, "failed", "network_checks")
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		clientId := r.URL.Query().Get("client_id")
		if r.URL.Path != "/network/provider-status" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got, want := r.Header.Get("Authorization"), "Bearer jwt-"+clientId; got != want {
			t.Errorf("a client must be asked with its own token")
		}
		f.requests = append(f.requests, clientId)
		for k, v := range f.header {
			w.Header()[k] = v
		}
		w.WriteHeader(f.status)
		fmt.Fprint(w, f.body(clientId))
	}))
	t.Cleanup(f.server.Close)
	f.path = filepath.Join(t.TempDir(), heldWhyFileName)
	f.tracker = newHeldWhyTracker()
	f.tracker.now = func() time.Time { return f.now }
	f.tracker.get = plainGet
	f.tracker.path = func() (string, error) { return f.path, nil }
	f.tracker.jwt = func(proxyKey, clientId string) (string, bool) { return "jwt-" + clientId, true }
	return f
}

func heldWhyBody(clientId, status, cause string) string {
	return fmt.Sprintf(`{"providers":[{"client_id":%q,"reason":"client_limit","check_trial":{"status":%q,"cause":%q,"next_trial_time":"2030-01-01T18:00:00Z"}}]}`, clientId, status, cause)
}

// hold registers a slot and puts it in a client limit hold.
func (f *heldWhyFixture) hold(clientId, proxyKey string, proxyId int) context.CancelFunc {
	f.t.Helper()
	backoff := connect.NewClientLimitBackoff()
	backoff.Restore(time.Now().Add(10 * time.Minute))
	ctx, cancel := context.WithCancel(context.Background())
	strategy := connect.NewClientStrategyWithDefaults(ctx)
	f.t.Cleanup(cancel)
	f.tracker.watch(ctx, clientId, proxyKey, proxyId, backoff, strategy)
	return cancel
}

func (f *heldWhyFixture) step() {
	f.tracker.step(context.Background(), f.server.URL)
}

func (f *heldWhyFixture) advance(d time.Duration) {
	f.now = f.now.Add(d)
}

func (f *heldWhyFixture) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func TestHeldWhyAsksOneAtATimeAndNotAgainWithinFiveMinutes(t *testing.T) {
	f := newHeldWhyFixture(t)
	f.hold("a", "proxy-a:1080", 1)
	f.hold("b", "proxy-b:1080", 2)

	f.step()
	if got := f.requestCount(); got != 1 {
		t.Fatalf("one step made %d requests, want 1", got)
	}
	f.step()
	if got := f.requestCount(); got != 1 {
		t.Fatalf("a second request came without a gap: %d", got)
	}
	f.advance(heldWhyGap)
	f.step()
	if got := f.requestCount(); got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
	f.advance(heldWhyReask - heldWhyGap - time.Second)
	f.step()
	if got := f.requestCount(); got != 2 {
		t.Fatalf("asked again within 5 minutes: %d", got)
	}
	f.advance(time.Minute)
	f.step()
	if got := f.requestCount(); got != 3 {
		t.Fatalf("requests = %d, want 3", got)
	}
}

func TestHeldWhyAsksOnlyHeldClients(t *testing.T) {
	f := newHeldWhyFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.tracker.watch(ctx, "idle", "proxy-a:1080", 1, connect.NewClientLimitBackoff(), connect.NewClientStrategyWithDefaults(ctx))
	f.step()
	if got := f.requestCount(); got != 0 {
		t.Fatalf("asked about a client that is not held: %d", got)
	}
	if f.tracker.counts() != nil {
		t.Fatal("counts must be nil while nothing is held")
	}
}

func TestHeldWhyCountsPerCauseWithDirectApart(t *testing.T) {
	f := newHeldWhyFixture(t)
	causes := map[string]string{"a": "network_checks", "b": "reliability", "c": "", "d": "network_checks"}
	f.body = func(clientId string) string { return heldWhyBody(clientId, "failed", causes[clientId]) }
	f.hold("a", "proxy-a:1080", 1)
	f.hold("b", "proxy-b:1080", 2)
	f.hold("c", "proxy-c:1080", 3)
	f.hold("d", "direct", 0)
	for range causes {
		f.step()
		f.advance(heldWhyGap)
	}
	got := f.tracker.counts()
	want := SnapshotHeldWhy{NetworkChecks: 1, Reliability: 1, Unknown: 1, Direct: heldCauseNetworkChecks}
	if got == nil || *got != want {
		t.Fatalf("counts = %+v, want %+v", got, want)
	}
	line := f.tracker.logLine()
	for _, part := range []string{"4 clients", "2 network checks", "1 reliability", "1 unknown"} {
		if !strings.Contains(line, part) {
			t.Errorf("log line %q lacks %q", line, part)
		}
	}
	if again := f.tracker.logLine(); again != "" {
		t.Fatalf("a second summary came at once: %q", again)
	}
	f.advance(heldWhyLogEvery)
	if f.tracker.logLine() == "" {
		t.Fatal("no summary after 5 minutes")
	}
}

func TestHeldWhyIsSilentForAServerWithoutTheFields(t *testing.T) {
	f := newHeldWhyFixture(t)
	f.body = func(clientId string) string {
		return fmt.Sprintf(`{"providers":[{"client_id":%q,"reason":"not_connected"}]}`, clientId)
	}
	f.hold("a", "proxy-a:1080", 1)
	f.step()
	if f.requestCount() != 1 {
		t.Fatal("the client was not asked about")
	}
	if f.tracker.counts() != nil || f.tracker.logLine() != "" {
		t.Fatal("a server without check_trial must add no output")
	}
	if _, err := os.Stat(f.path); !os.IsNotExist(err) {
		t.Fatalf("a state file was written: %v", err)
	}
}

func TestHeldWhyWaitsAfter429(t *testing.T) {
	f := newHeldWhyFixture(t)
	f.status = http.StatusTooManyRequests
	f.header = http.Header{"Retry-After": []string{"1200"}}
	f.hold("a", "proxy-a:1080", 1)
	f.hold("b", "proxy-b:1080", 2)
	f.step()
	f.advance(19 * time.Minute)
	f.step()
	if got := f.requestCount(); got != 1 {
		t.Fatalf("asked during the Retry-After wait: %d", got)
	}
	f.advance(2 * time.Minute)
	f.status = http.StatusOK
	f.header = nil
	f.step()
	if got := f.requestCount(); got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
}

func TestHeldWhyBacksOffAfterRepeatedErrors(t *testing.T) {
	f := newHeldWhyFixture(t)
	f.status = http.StatusInternalServerError
	for i, clientId := range []string{"a", "b", "c", "d", "e"} {
		f.hold(clientId, "proxy-"+clientId+":1080", i+1)
	}
	for range 3 {
		f.step()
		f.advance(heldWhyGap)
	}
	f.step()
	if got := f.requestCount(); got != 3 {
		t.Fatalf("requests = %d, want 3 and then a pause", got)
	}
	f.advance(heldWhyBackoffMin)
	f.step()
	if got := f.requestCount(); got != 4 {
		t.Fatalf("requests = %d, want 4", got)
	}
	f.advance(heldWhyBackoffMin)
	f.step()
	if got := f.requestCount(); got != 4 {
		t.Fatalf("the pause did not grow: %d", got)
	}
}

func TestHeldWhyStateFileHasNoSecretsAndGoesAway(t *testing.T) {
	f := newHeldWhyFixture(t)
	release := f.hold("a", "10.0.0.1:1080\x1fsecretuser", 7)
	f.step()
	b, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secretuser", "jwt-a", `"a"`} {
		if strings.Contains(string(b), secret) {
			t.Errorf("state file holds %q: %s", secret, b)
		}
	}
	var file heldWhyFile
	if err := json.Unmarshal(b, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Clients) != 1 {
		t.Fatalf("clients = %+v", file.Clients)
	}
	c := file.Clients[0]
	if c.Proxy != "10.0.0.1:1080" || c.ProxyId != 7 || c.Cause != heldCauseNetworkChecks || c.CheckStatus != "failed" || c.NextTrialTime != "2030-01-01T18:00:00Z" {
		t.Fatalf("client = %+v", c)
	}

	release()
	f.advance(heldWhyWriteGap)
	f.step()
	if _, err := os.Stat(f.path); !os.IsNotExist(err) {
		t.Fatalf("the state file stayed after the last hold ended: %v", err)
	}
	f.advance(heldWhyReask)
	f.step()
	if len(f.tracker.sources) != 0 || len(f.tracker.records) != 0 {
		t.Fatalf("an ended slot is still remembered: %d sources, %d records", len(f.tracker.sources), len(f.tracker.records))
	}
}

// plainGet is one request to the fake platform. The real strategy may race
// several dialers, which would make the request count vary.
func plainGet(ctx context.Context, _ *connect.ClientStrategy, requestUrl, byJwt string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestUrl, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+byJwt)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		seconds, _ := strconv.Atoi(response.Header.Get("Retry-After"))
		return nil, &connect.HttpStatusError{StatusCode: response.StatusCode, Status: response.Status, RetryAfter: time.Duration(seconds) * time.Second}
	}
	return body, nil
}
