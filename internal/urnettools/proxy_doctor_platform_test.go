package urnettools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testPlatformNetworkID = "019c3c0c-436c-6b8b-68a3-2d21dd48a50c"
	testPlatformTokenSec  = "tokensecret12345"
	testPlatformJWTSecret = "jwtpayloadsecret67890"
)

func testPlatformJWT(networkID, secret string) string {
	payload := fmt.Sprintf(`{"network_name":"testnet","network_id":%q,"exp":1900000000}`, networkID)
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + secret
}

type platformTestClock struct {
	mu        sync.Mutex
	now       time.Time
	waits     []time.Duration
	sleepHook func(context.Context, time.Duration) bool
}

func (c *platformTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *platformTestClock) Sleep(ctx context.Context, d time.Duration) bool {
	c.mu.Lock()
	c.waits = append(c.waits, d)
	c.now = c.now.Add(d)
	hook := c.sleepHook
	c.mu.Unlock()
	if hook != nil {
		return hook(ctx, d)
	}
	return ctx.Err() == nil
}

func (c *platformTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *platformTestClock) Waits() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Duration, len(c.waits))
	copy(out, c.waits)
	return out
}

func (c *platformTestClock) SetSleepHook(hook func(context.Context, time.Duration) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sleepHook = hook
}

type doctorPlatformFixture struct {
	t        *testing.T
	home     string
	stateDir string
	clock    *platformTestClock
	token    string
}

func newDoctorPlatformFixture(t *testing.T, terminal bool) *doctorPlatformFixture {
	t.Helper()
	home, stateDir := setupDoctorFixtureHome(t)
	fixed := time.Date(2026, 12, 6, 22, 55, 0, 0, time.UTC)
	clock := &platformTestClock{now: fixed}

	origNow := proxyDoctorPlatformNow
	proxyDoctorPlatformNow = clock.Now
	t.Cleanup(func() { proxyDoctorPlatformNow = origNow })

	origSleep := proxyDoctorPlatformSleep
	proxyDoctorPlatformSleep = clock.Sleep
	t.Cleanup(func() { proxyDoctorPlatformSleep = origSleep })

	origShuffle := proxyDoctorPlatformShuffle
	proxyDoctorPlatformShuffle = func(n int, swap func(i, j int)) {
		for i := 0; i < n; i++ {
			swap(i, i)
		}
	}
	t.Cleanup(func() { proxyDoctorPlatformShuffle = origShuffle })

	origTerm := proxyDoctorStdoutIsTerminal
	proxyDoctorStdoutIsTerminal = func() bool { return terminal }
	t.Cleanup(func() { proxyDoctorStdoutIsTerminal = origTerm })

	origTimeout := proxyDoctorPlatformRequestTimeout
	proxyDoctorPlatformRequestTimeout = 2 * time.Second
	t.Cleanup(func() { proxyDoctorPlatformRequestTimeout = origTimeout })

	origCtx := proxyDoctorPlatformSignalContext
	proxyDoctorPlatformSignalContext = func() (context.Context, context.CancelFunc) {
		return context.WithCancel(context.Background())
	}
	t.Cleanup(func() { proxyDoctorPlatformSignalContext = origCtx })

	token := testPlatformJWT(testPlatformNetworkID, testPlatformJWTSecret)
	f := &doctorPlatformFixture{t: t, home: home, stateDir: stateDir, clock: clock, token: token}
	f.writeFile("jwt", token)
	return f
}

func (f *doctorPlatformFixture) setTerminal(terminal bool) {
	proxyDoctorStdoutIsTerminal = func() bool { return terminal }
}

func (f *doctorPlatformFixture) writeFile(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.stateDir, name), []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *doctorPlatformFixture) useServer(s *platformTestServer) {
	f.t.Helper()
	f.writeFile("network.json", fmt.Sprintf(`{"api_url":%q,"connect_url":"wss://unused.example"}`, s.srv.URL))
}

func (f *doctorPlatformFixture) run(args ...string) (string, error) {
	return runDoctorCapture(f.t, args...)
}

func (f *doctorPlatformFixture) runJSON() ProxyDoctorReport {
	f.t.Helper()
	out, err := f.run("--json")
	if err != nil {
		// A local warning exit code is still a valid JSON document.
		var busy *string
		_ = busy
		if _, ok := err.(doctorExitError); !ok {
			f.t.Fatalf("proxy doctor --json failed: %v", err)
		}
	}
	var report ProxyDoctorReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		f.t.Fatalf("invalid proxy doctor --json output: %v\n%s", err, out)
	}
	return report
}

type platformTestRequest struct {
	clientID string
	format   string
}

type platformTestServer struct {
	t      *testing.T
	token  string
	srv    *httptest.Server
	mu     sync.Mutex
	reqs   []platformTestRequest
	counts map[string]int
	gen    func(http.ResponseWriter, *http.Request)
	cli    func(clientID string, n int, w http.ResponseWriter, r *http.Request)
}

func newPlatformTestServer(
	t *testing.T,
	token string,
	gen func(http.ResponseWriter, *http.Request),
	cli func(clientID string, n int, w http.ResponseWriter, r *http.Request),
) *platformTestServer {
	t.Helper()
	s := &platformTestServer{t: t, token: token, counts: map[string]int{}, gen: gen, cli: cli}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hello" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path != "/network/provider-status" {
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			t.Errorf("unexpected Authorization header %q", got)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		clientID := q.Get("client_id")
		format := q.Get("format")
		s.mu.Lock()
		s.reqs = append(s.reqs, platformTestRequest{clientID: clientID, format: format})
		n := 0
		if clientID != "" {
			s.counts[clientID]++
			n = s.counts[clientID]
		}
		s.mu.Unlock()
		if clientID == "" {
			if s.gen != nil {
				s.gen(w, r)
			}
			return
		}
		if s.cli != nil {
			s.cli(clientID, n, w, r)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *platformTestServer) Requests() []platformTestRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]platformTestRequest, len(s.reqs))
	copy(out, s.reqs)
	return out
}

func (s *platformTestServer) RequestCount() int {
	return len(s.Requests())
}

func (s *platformTestServer) ClientRequestIDs() []string {
	reqs := s.Requests()
	var ids []string
	for _, req := range reqs {
		if req.clientID != "" {
			ids = append(ids, req.clientID)
		}
	}
	return ids
}

func (s *platformTestServer) CountFor(clientID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[clientID]
}

func writePlatformJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func platformAdmissionPass() map[string]any {
	return map[string]any{
		"connected":       true,
		"location_valid":  true,
		"provide_public":  true,
		"reliability_ok":  true,
		"speed_test_done": true,
		"egress":          "pass",
	}
}

func platformAppearances(total int64) map[string]any {
	minutes := make([]int64, 60)
	minutes[59] = total
	return map[string]any{
		"start_minute":           int64(29900000),
		"bucket_seconds":         60,
		"appearances_per_minute": minutes,
	}
}

func platformStatusBody(clientID, code string, admission, appearances any) map[string]any {
	return map[string]any{
		"providers": []any{
			map[string]any{
				"client_id":   clientID,
				"reason":      code,
				"reason_code": code,
				"reason_text": "remote secret status text",
				"admission":   admission,
				"appearances": appearances,
			},
		},
	}
}

func platformGeneralBody(total int, truncated bool, epoch, usage, unpaid uint64) map[string]any {
	body := map[string]any{
		"providers":     []any{},
		"truncated":     truncated,
		"total_clients": total,
		"provided":      map[string]any{"epoch": epoch, "usage_byte_count": usage, "unpaid_byte_count": unpaid},
	}
	return body
}

func platformServeGeneral(total int, truncated bool, epoch, usage, unpaid uint64) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		writePlatformJSON(w, http.StatusOK, platformGeneralBody(total, truncated, epoch, usage, unpaid))
	}
}

type platformTrafficRow struct {
	index    int
	address  string
	billable string
}

func writePlatformTraffic(t *testing.T, stateDir string, updated time.Time, rows []platformTrafficRow) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintln(&b, "======================================================================================================")
	fmt.Fprintln(&b, " URNETWORK PROXY TRAFFIC REPORT")
	fmt.Fprintf(&b, " Updated: %s\n", updated.UTC().Format(time.RFC3339))
	fmt.Fprintln(&b, "+------------------+-----------------------+---------+---------+-------------------+-------------------+")
	fmt.Fprintln(&b, "| PROXY ID         | IP ADDRESS            | CLIENTS | MAX AGE | BILLABLE (TX/RX)  | TOTAL (TX/RX)     |")
	fmt.Fprintln(&b, "+------------------+-----------------------+---------+---------+-------------------+-------------------+")
	for _, row := range rows {
		fmt.Fprintf(&b, "| proxy[%d]         | %-21s | %-7d | %-7s | %-17s | %-17s |\n",
			row.index, row.address, 0, "-", row.billable, "0 B / 0 B")
	}
	if err := os.WriteFile(filepath.Join(stateDir, "proxy_traffic.state"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writePlatformState(t *testing.T, stateDir, source string, proxies map[string]map[string]any) {
	t.Helper()
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version":    2,
		"source":     source,
		"started_at": "2026-12-06T20:00:00Z",
		"proxies":    proxies,
	})
}

func writePlatformURLState(t *testing.T, stateDir string, sources []string, cache map[string]any) {
	t.Helper()
	state := map[string]any{"sources": sources, "cache": cache}
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy_url.json"), state)
}

func writePlatformClientStore(t *testing.T, stateDir string, entries map[string]map[string]any) {
	t.Helper()
	writeDoctorJSON(t, filepath.Join(stateDir, ".client_jwts.json"), entries)
}

func platformProxyEntry(id int, health, source string) map[string]any {
	return map[string]any{"id": id, "health": health, "source": source}
}

func platformStoreEntry(clientID, networkID string) map[string]any {
	return map[string]any{
		"client_id":     clientID,
		"network_id":    networkID,
		"minted_at":     "2026-12-06T20:00:00Z",
		"by_client_jwt": "clientjwtsecret999",
	}
}

func assertPlatformOutputClean(t *testing.T, out string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(out, secret) {
			t.Errorf("output leaked secret %q:\n%s", secret, out)
		}
	}
	if strings.Contains(strings.ToLower(out), "no demand") {
		t.Errorf("output must never say no demand:\n%s", out)
	}
}

func TestProxyDoctorPlatform_SkipsWhenNoIdle(t *testing.T) {
	t.Run("no up proxies", func(t *testing.T) {
		f := newDoctorPlatformFixture(t, true)
		writePlatformState(t, f.stateDir, "", map[string]map[string]any{
			"198.51.100.10:1080": platformProxyEntry(1, "dead", "file"),
		})
		writePlatformTraffic(t, f.stateDir, f.clock.Now(), []platformTrafficRow{{1, "198.51.100.10:1080", "0 B / 0 B"}})
		srv := newPlatformTestServer(t, f.token, platformServeGeneral(1, false, 1, 0, 0), nil)
		f.useServer(srv)
		out, err := f.run()
		doctorWantExit(t, err, 2) // no up proxy is a local problem
		if srv.RequestCount() != 0 {
			t.Fatalf("no idle proxy must skip platform requests, got %d", srv.RequestCount())
		}
		if !strings.Contains(out, "None of the 1 running proxy is up") || strings.Contains(out, "Platform check") {
			t.Errorf("expected platform skip line:\n%s", out)
		}
	})

	t.Run("all billable", func(t *testing.T) {
		f := newDoctorPlatformFixture(t, true)
		writePlatformState(t, f.stateDir, "", map[string]map[string]any{
			"198.51.100.11:1080": platformProxyEntry(1, "up", "file"),
		})
		writePlatformTraffic(t, f.stateDir, f.clock.Now(), []platformTrafficRow{{1, "198.51.100.11:1080", "1.0 KB / 0 B"}})
		srv := newPlatformTestServer(t, f.token, platformServeGeneral(1, false, 1, 0, 0), nil)
		f.useServer(srv)
		out, err := f.run()
		if err != nil {
			t.Fatalf("proxy doctor failed: %v", err)
		}
		if srv.RequestCount() != 0 {
			t.Fatalf("billable proxy must not trigger requests, got %d", srv.RequestCount())
		}
		if !strings.Contains(out, "Verdict: All fine.") || strings.Contains(out, "Platform check") {
			t.Errorf("expected skip line:\n%s", out)
		}
		assertPlatformOutputClean(t, out, f.token, testPlatformJWTSecret)
	})

	t.Run("missing traffic snapshot", func(t *testing.T) {
		f := newDoctorPlatformFixture(t, true)
		writePlatformState(t, f.stateDir, "", map[string]map[string]any{
			"198.51.100.12:1080": platformProxyEntry(1, "up", "file"),
		})
		srv := newPlatformTestServer(t, f.token, platformServeGeneral(1, false, 1, 0, 0), nil)
		f.useServer(srv)
		out, err := f.run()
		if err != nil {
			t.Fatalf("proxy doctor failed: %v", err)
		}
		if srv.RequestCount() != 0 {
			t.Fatalf("missing traffic snapshot must skip requests, got %d", srv.RequestCount())
		}
		if !strings.Contains(out, "Verdict: Cannot tell yet") || !strings.Contains(out, "traffic snapshot") {
			t.Errorf("expected traffic snapshot skip note:\n%s", out)
		}
	})
}

func TestProxyDoctorPlatform_ChecksIdleAndStreamsGroupedReasons(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	listPath := filepath.Join(f.stateDir, "office-proxies.txt")
	urlSecret := "https://listuser:listpass@lists.example/feed.txt?token=querysecret"
	displayURL := "https://lists.example"
	proxies := map[string]map[string]any{
		"198.51.100.10:1080":        platformProxyEntry(1, "up", "file"),
		"198.51.100.11:1080":        platformProxyEntry(2, "up", "file"),
		"198.51.100.12:1080":        platformProxyEntry(3, "up", "url"),
		"gateway1.example.com:1080": platformProxyEntry(4, "up", ""),
		"gateway2.example.com:1080": platformProxyEntry(5, "up", ""),
		"203.0.113.20:1080":         platformProxyEntry(6, "up", ""),
	}
	writePlatformState(t, f.stateDir, listPath, proxies)
	writePlatformURLState(t, f.stateDir, []string{urlSecret}, map[string]any{
		"198.51.100.12:1080": map[string]any{"probe_ok": true},
	})
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), []platformTrafficRow{
		{1, "198.51.100.10:1080", "0 B / 0 B"},
		{2, "198.51.100.11:1080", "0 B / 0 B"},
		{3, "198.51.100.12:1080", "0 B / 0 B"},
		{4, "gateway1.example.com:1080", "0 B / 0 B"},
		{5, "gateway2.example.com:1080", "0 B / 0 B"},
		{6, "203.0.113.20:1080", "0 B / 0 B"},
	})
	clientIDs := map[string]string{
		"198.51.100.10:1080":        "10000000-0000-0000-0000-000000000001",
		"198.51.100.11:1080":        "10000000-0000-0000-0000-000000000002",
		"198.51.100.12:1080":        "10000000-0000-0000-0000-000000000003",
		"gateway1.example.com:1080": "10000000-0000-0000-0000-000000000004",
		"gateway2.example.com:1080": "10000000-0000-0000-0000-000000000005",
		"203.0.113.20:1080":         "10000000-0000-0000-0000-000000000006",
	}
	store := map[string]map[string]any{}
	for key, id := range clientIDs {
		store[key] = platformStoreEntry(id, testPlatformNetworkID)
	}
	// 203.0.113.20 has no source provenance; keep its store mapping only.
	delete(store, "198.51.100.10:1080")
	store["198.51.100.10:1080"] = platformStoreEntry(clientIDs["198.51.100.10:1080"], testPlatformNetworkID)
	writePlatformClientStore(t, f.stateDir, store)

	statuses := map[string]map[string]any{
		clientIDs["198.51.100.10:1080"]:        platformStatusBody(clientIDs["198.51.100.10:1080"], "egress_failing", platformAdmissionPass(), nil),
		clientIDs["198.51.100.11:1080"]:        platformStatusBody(clientIDs["198.51.100.11:1080"], "none", platformAdmissionPass(), platformAppearances(0)),
		clientIDs["198.51.100.12:1080"]:        platformStatusBody(clientIDs["198.51.100.12:1080"], "reliability_low", platformAdmissionPass(), platformAppearances(0)),
		clientIDs["gateway1.example.com:1080"]: platformStatusBody(clientIDs["gateway1.example.com:1080"], "none", platformAdmissionPass(), platformAppearances(5)),
		clientIDs["gateway2.example.com:1080"]: platformStatusBody(clientIDs["gateway2.example.com:1080"], "slow", platformAdmissionPass(), platformAppearances(0)),
		clientIDs["203.0.113.20:1080"]:         platformStatusBody(clientIDs["203.0.113.20:1080"], "location_invalid", platformAdmissionPass(), platformAppearances(0)),
	}
	srv := newPlatformTestServer(t, f.token,
		platformServeGeneral(250, true, 12, 2<<30, 1<<20),
		func(clientID string, _ int, w http.ResponseWriter, r *http.Request) {
			body, ok := statuses[clientID]
			if !ok {
				writePlatformJSON(w, http.StatusOK, map[string]any{"providers": []any{}, "error": map[string]any{"message": "remote refusal secret"}})
				return
			}
			writePlatformJSON(w, http.StatusOK, body)
		})
	f.useServer(srv)
	out, err := f.run()
	if err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}

	iVerdict, iPlatform, iLocal := strings.Index(out, "Verdict:"), strings.Index(out, "Platform check"), strings.Index(out, "Local details:")
	if iVerdict < 0 || iVerdict > iPlatform || iPlatform > iLocal {
		t.Errorf("order must be verdict, platform, local details (%d, %d, %d):\n%s", iVerdict, iPlatform, iLocal, out)
	}
	reqs := srv.Requests()
	if len(reqs) != 7 {
		t.Fatalf("expected 1 general + 6 client requests, got %d: %+v", len(reqs), reqs)
	}
	if reqs[0].clientID != "" || reqs[0].format != "" {
		t.Errorf("general request = %+v, want no client_id/format", reqs[0])
	}
	for _, req := range reqs[1:] {
		if req.clientID == "" || req.format != "compact" {
			t.Errorf("client request = %+v, want client_id with format=compact", req)
		}
	}
	waits := f.clock.Waits()
	if len(waits) != 6 {
		t.Fatalf("expected 6 pacing waits for 6 client requests, got %v", waits)
	}
	for _, w := range waits {
		if w != time.Second {
			t.Errorf("pacing wait = %s, want 1s", w)
		}
	}

	for _, want := range []string{
		"source list " + listPath,
		"source URL " + displayURL,
		"domain gateway1.example.com",
		"domain gateway2.example.com",
		"address range 203.0.113.0/24",
		"settled epoch (12) counted 2.0 GiB",
		"The platform holds back 4 of the 6 idle ones.",
		"Ready and accepted, but not shown to any client in the last hour.",
		"Ready and shown to clients in the last hour",
		"Too many of the platform's test sites fail",
		"connected too little in the last hour",
		"measured slower than clients need",
		"exits from more than one address",
		"proxy[1] 198.51.100.10:1080",
		"Do: ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
	assertPlatformOutputClean(t, out,
		f.token, testPlatformJWTSecret,
		"remote secret status text", "remote refusal secret",
		"querysecret", "listpass", "listuser",
		"clientjwtsecret999",
	)
	for _, id := range clientIDs {
		assertPlatformOutputClean(t, out, id)
	}
}

func TestProxyDoctorPlatform_EarlyStopDominatesAfter30(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	proxies := map[string]map[string]any{}
	traffic := []platformTrafficRow{}
	store := map[string]map[string]any{}
	statuses := map[string]map[string]any{}
	for i := 1; i <= 70; i++ {
		addr := fmt.Sprintf("198.51.100.%d:1080", i)
		id := fmt.Sprintf("20000000-0000-0000-0000-%012d", i)
		proxies[addr] = platformProxyEntry(i, "up", "file")
		traffic = append(traffic, platformTrafficRow{i, addr, "0 B / 0 B"})
		store[addr] = platformStoreEntry(id, testPlatformNetworkID)
		statuses[id] = platformStatusBody(id, "egress_failing", platformAdmissionPass(), platformAppearances(0))
	}
	writePlatformState(t, f.stateDir, "", proxies)
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), traffic)
	writePlatformClientStore(t, f.stateDir, store)
	srv := newPlatformTestServer(t, f.token,
		platformServeGeneral(70, false, 1, 0, 0),
		func(clientID string, _ int, w http.ResponseWriter, r *http.Request) {
			writePlatformJSON(w, http.StatusOK, statuses[clientID])
		})
	f.useServer(srv)
	out, err := f.run()
	if err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}
	if got := len(srv.ClientRequestIDs()); got != 30 {
		t.Fatalf("early stop should query 30 clients, got %d", got)
	}
	if !strings.Contains(out, "stopped early because nearly all answers were the same") || !strings.Contains(out, "30 of 70 idle proxies checked") {
		t.Errorf("expected early stop detail in output:\n%s", out)
	}
}

func TestProxyDoctorPlatform_RequestBudgetAtMost100(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	proxies := map[string]map[string]any{}
	traffic := []platformTrafficRow{}
	store := map[string]map[string]any{}
	statuses := map[string]map[string]any{}
	codes := []string{"egress_failing", "reliability_low", "slow", "location_invalid", "network_only"}
	for i := 1; i <= 105; i++ {
		addr := fmt.Sprintf("198.51.101.%d:1080", i)
		id := fmt.Sprintf("30000000-0000-0000-0000-%012d", i)
		proxies[addr] = platformProxyEntry(i, "up", "file")
		traffic = append(traffic, platformTrafficRow{i, addr, "0 B / 0 B"})
		store[addr] = platformStoreEntry(id, testPlatformNetworkID)
		statuses[id] = platformStatusBody(id, codes[(i-1)%len(codes)], platformAdmissionPass(), platformAppearances(0))
	}
	writePlatformState(t, f.stateDir, "", proxies)
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), traffic)
	writePlatformClientStore(t, f.stateDir, store)
	srv := newPlatformTestServer(t, f.token,
		platformServeGeneral(105, false, 1, 0, 0),
		func(clientID string, _ int, w http.ResponseWriter, r *http.Request) {
			writePlatformJSON(w, http.StatusOK, statuses[clientID])
		})
	f.useServer(srv)
	out, err := f.run()
	if err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}
	if got := len(srv.ClientRequestIDs()); got != 99 {
		t.Fatalf("request budget should query 99 clients with the account request, got %d", got)
	}
	if got := srv.RequestCount(); got != 100 {
		t.Fatalf("total requests should be 1 general + 99 clients, got %d", got)
	}
	if len(f.clock.Waits()) != 99 {
		t.Errorf("expected 99 pacing waits, got %d", len(f.clock.Waits()))
	}
	if !strings.Contains(out, "at most 100 requests in 5 minutes") || !strings.Contains(out, "6 not asked yet") {
		t.Errorf("expected budget note in output:\n%s", out)
	}
}

func TestProxyDoctorPlatform_PacingAndShuffleUseInjectedClock(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	proxyDoctorPlatformShuffle = func(n int, swap func(i, j int)) {
		for i := 0; i < n/2; i++ {
			swap(i, n-1-i)
		}
	}
	proxies := map[string]map[string]any{}
	traffic := []platformTrafficRow{}
	store := map[string]map[string]any{}
	idsByAddr := map[string]string{}
	statuses := map[string]map[string]any{}
	for i := 1; i <= 4; i++ {
		addr := fmt.Sprintf("198.51.102.%d:1080", i)
		id := fmt.Sprintf("40000000-0000-0000-0000-%012d", i)
		proxies[addr] = platformProxyEntry(i, "up", "file")
		traffic = append(traffic, platformTrafficRow{i, addr, "0 B / 0 B"})
		store[addr] = platformStoreEntry(id, testPlatformNetworkID)
		idsByAddr[addr] = id
		statuses[id] = platformStatusBody(id, "slow", platformAdmissionPass(), platformAppearances(0))
	}
	writePlatformState(t, f.stateDir, "", proxies)
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), traffic)
	writePlatformClientStore(t, f.stateDir, store)
	srv := newPlatformTestServer(t, f.token,
		platformServeGeneral(4, false, 1, 0, 0),
		func(clientID string, _ int, w http.ResponseWriter, r *http.Request) {
			writePlatformJSON(w, http.StatusOK, statuses[clientID])
		})
	f.useServer(srv)
	start := f.clock.Now()
	if _, err := f.run(); err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}
	wantOrder := []string{
		idsByAddr["198.51.102.4:1080"],
		idsByAddr["198.51.102.3:1080"],
		idsByAddr["198.51.102.2:1080"],
		idsByAddr["198.51.102.1:1080"],
	}
	gotOrder := srv.ClientRequestIDs()
	if len(gotOrder) != len(wantOrder) {
		t.Fatalf("client order = %v, want %v", gotOrder, wantOrder)
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("client order = %v, want %v", gotOrder, wantOrder)
		}
	}
	waits := f.clock.Waits()
	if len(waits) != 4 {
		t.Fatalf("expected 4 pacing waits, got %v", waits)
	}
	for _, wait := range waits {
		if wait != time.Second {
			t.Errorf("wait = %s, want 1s", wait)
		}
	}
	if elapsed := f.clock.Now().Sub(start); elapsed != 4*time.Second {
		t.Errorf("injected clock advanced %s, want 4s", elapsed)
	}
}

func TestProxyDoctorPlatform_ThrottleStopsAndHonorsRetryAfter(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	proxies := map[string]map[string]any{}
	traffic := []platformTrafficRow{}
	store := map[string]map[string]any{}
	statuses := map[string]map[string]any{}
	for i := 1; i <= 5; i++ {
		addr := fmt.Sprintf("198.51.103.%d:1080", i)
		id := fmt.Sprintf("50000000-0000-0000-0000-%012d", i)
		proxies[addr] = platformProxyEntry(i, "up", "file")
		traffic = append(traffic, platformTrafficRow{i, addr, "0 B / 0 B"})
		store[addr] = platformStoreEntry(id, testPlatformNetworkID)
		statuses[id] = platformStatusBody(id, "slow", platformAdmissionPass(), platformAppearances(0))
	}
	writePlatformState(t, f.stateDir, "", proxies)
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), traffic)
	writePlatformClientStore(t, f.stateDir, store)
	var handled atomic.Int32
	srv := newPlatformTestServer(t, f.token,
		platformServeGeneral(5, false, 1, 0, 0),
		func(clientID string, n int, w http.ResponseWriter, r *http.Request) {
			if handled.Add(1) == 2 {
				w.Header().Set("Retry-After", "3600")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte("remote throttle text"))
				return
			}
			writePlatformJSON(w, http.StatusOK, statuses[clientID])
		})
	f.useServer(srv)
	out, err := f.run()
	if err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}
	if got := len(srv.ClientRequestIDs()); got != 2 {
		t.Fatalf("throttle should stop after 2 client requests, got %d", got)
	}
	if len(f.clock.Waits()) != 2 {
		t.Fatalf("expected 2 pacing waits before the throttled request, got %v", f.clock.Waits())
	}
	if !strings.Contains(out, "asked for a pause") || !strings.Contains(out, "after 2026-12-06T23:55") {
		t.Errorf("expected throttle wait line:\n%s", out)
	}
	assertPlatformOutputClean(t, out, "remote throttle text", f.token, testPlatformJWTSecret)

	cachePath := filepath.Join(f.stateDir, proxyDoctorPlatformCacheFile)
	info, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("cache file missing after throttle: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("cache mode = %o, want 0600", info.Mode().Perm())
	}
	// The 5 minute cache expires before the 1 hour Retry-After. A new run
	// must honor Retry-After and send nothing.
	f.clock.Advance(6 * time.Minute)
	before := srv.RequestCount()
	out2, err := f.run()
	if err != nil {
		t.Fatalf("second proxy doctor failed: %v", err)
	}
	if srv.RequestCount() != before {
		t.Fatalf("request during Retry-After wait: before=%d after=%d", before, srv.RequestCount())
	}
	if !strings.Contains(out2, "asked for a pause") || !strings.Contains(out2, "after 2026-12-06T23:55") || !strings.Contains(out2, "1 of 5 idle proxies checked") {
		t.Errorf("expected retry-after wait note:\n%s", out2)
	}
}

func TestProxyDoctorPlatform_RepeatedErrorsStop(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	proxies := map[string]map[string]any{}
	traffic := []platformTrafficRow{}
	store := map[string]map[string]any{}
	for i := 1; i <= 6; i++ {
		addr := fmt.Sprintf("198.51.104.%d:1080", i)
		id := fmt.Sprintf("60000000-0000-0000-0000-%012d", i)
		proxies[addr] = platformProxyEntry(i, "up", "file")
		traffic = append(traffic, platformTrafficRow{i, addr, "0 B / 0 B"})
		store[addr] = platformStoreEntry(id, testPlatformNetworkID)
	}
	writePlatformState(t, f.stateDir, "", proxies)
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), traffic)
	writePlatformClientStore(t, f.stateDir, store)
	srv := newPlatformTestServer(t, f.token,
		platformServeGeneral(6, false, 1, 0, 0),
		func(clientID string, n int, w http.ResponseWriter, r *http.Request) {
			http.Error(w, "remote server error text", http.StatusInternalServerError)
		})
	f.useServer(srv)
	out, err := f.run()
	if err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}
	if got := len(srv.ClientRequestIDs()); got != 3 {
		t.Fatalf("three consecutive errors should stop after 3 client requests, got %d", got)
	}
	if !strings.Contains(out, "failed to answer 3 times in a row") {
		t.Errorf("expected repeated errors stop note:\n%s", out)
	}
	assertPlatformOutputClean(t, out, "remote server error text")
}

func TestProxyDoctorPlatform_TimeoutStops(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	proxyDoctorPlatformRequestTimeout = 80 * time.Millisecond
	proxies := map[string]map[string]any{}
	traffic := []platformTrafficRow{}
	store := map[string]map[string]any{}
	for i := 1; i <= 4; i++ {
		addr := fmt.Sprintf("198.51.105.%d:1080", i)
		id := fmt.Sprintf("70000000-0000-0000-0000-%012d", i)
		proxies[addr] = platformProxyEntry(i, "up", "file")
		traffic = append(traffic, platformTrafficRow{i, addr, "0 B / 0 B"})
		store[addr] = platformStoreEntry(id, testPlatformNetworkID)
	}
	writePlatformState(t, f.stateDir, "", proxies)
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), traffic)
	writePlatformClientStore(t, f.stateDir, store)
	srv := newPlatformTestServer(t, f.token,
		platformServeGeneral(4, false, 1, 0, 0),
		func(clientID string, n int, w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
		})
	f.useServer(srv)
	out, err := f.run()
	if err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}
	if got := len(srv.ClientRequestIDs()); got != 3 {
		t.Fatalf("three timeouts should stop after 3 client requests, got %d", got)
	}
	if !strings.Contains(out, "3 timed out") {
		t.Errorf("expected timeout note:\n%s", out)
	}
}

func TestProxyDoctorPlatform_RefusalUnknownMissingEvidenceSeparate(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	proxies := map[string]map[string]any{}
	traffic := []platformTrafficRow{}
	store := map[string]map[string]any{}
	ids := make([]string, 5)
	for i := 1; i <= 4; i++ {
		addr := fmt.Sprintf("198.51.106.%d:1080", i)
		id := fmt.Sprintf("80000000-0000-0000-0000-%012d", i)
		ids[i] = id
		proxies[addr] = platformProxyEntry(i, "up", "file")
		traffic = append(traffic, platformTrafficRow{i, addr, "0 B / 0 B"})
		store[addr] = platformStoreEntry(id, testPlatformNetworkID)
	}
	writePlatformState(t, f.stateDir, "", proxies)
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), traffic)
	writePlatformClientStore(t, f.stateDir, store)
	srv := newPlatformTestServer(t, f.token,
		platformServeGeneral(4, false, 1, 0, 0),
		func(clientID string, _ int, w http.ResponseWriter, r *http.Request) {
			switch clientID {
			case ids[1]:
				writePlatformJSON(w, http.StatusOK, map[string]any{
					"providers": []any{},
					"error":     map[string]any{"message": "remote refusal secret text"},
				})
			case ids[2]:
				writePlatformJSON(w, http.StatusOK, platformStatusBody(clientID, "mystery_code", platformAdmissionPass(), platformAppearances(0)))
			case ids[3]:
				writePlatformJSON(w, http.StatusOK, platformStatusBody(clientID, "none", nil, nil))
			default:
				writePlatformJSON(w, http.StatusOK, platformStatusBody(clientID, "none", platformAdmissionPass(), nil))
			}
		})
	f.useServer(srv)
	out, err := f.run()
	if err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}
	for _, want := range []string{"1 refused", "a reason this version does not know", "its answer was incomplete", "did not say if it was shown"} {
		if !strings.Contains(strings.ToLower(out), want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "not shown to any client") {
		t.Errorf("must not claim eligible/not offered without complete evidence:\n%s", out)
	}
	assertPlatformOutputClean(t, out, "remote refusal secret text", "mystery_code", f.token)
	for i := 1; i <= 4; i++ {
		assertPlatformOutputClean(t, out, ids[i])
	}
}

func TestProxyDoctorPlatform_MappingSanity(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	proxies := map[string]map[string]any{}
	traffic := []platformTrafficRow{}
	for i := 1; i <= 6; i++ {
		addr := fmt.Sprintf("198.51.107.%d:1080", i)
		proxies[addr] = platformProxyEntry(i, "up", "file")
		traffic = append(traffic, platformTrafficRow{i, addr, "0 B / 0 B"})
	}
	writePlatformState(t, f.stateDir, "", proxies)
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), traffic)
	store := map[string]map[string]any{
		"198.51.107.1:1080": platformStoreEntry("90000000-0000-0000-0000-000000000001", testPlatformNetworkID),
		"198.51.107.2:1080": platformStoreEntry("90000000-0000-0000-0000-000000000001", testPlatformNetworkID),                  // duplicate identity
		"198.51.107.3:1080": platformStoreEntry("90000000-0000-0000-0000-000000000003", "019c3c0c-436c-6b8b-68a3-2d21dd48ffff"), // mismatched network
		// 4 has no mapping
		"198.51.107.5:1080": platformStoreEntry("", testPlatformNetworkID), // stale/invalid
		"198.51.107.6:1080": platformStoreEntry("90000000-0000-0000-0000-000000000006", testPlatformNetworkID),
	}
	writePlatformClientStore(t, f.stateDir, store)
	statusByID := map[string]map[string]any{
		"90000000-0000-0000-0000-000000000001": platformStatusBody("90000000-0000-0000-0000-000000000001", "slow", platformAdmissionPass(), platformAppearances(0)),
		"90000000-0000-0000-0000-000000000006": platformStatusBody("90000000-0000-0000-0000-000000000006", "slow", platformAdmissionPass(), platformAppearances(0)),
	}
	srv := newPlatformTestServer(t, f.token,
		platformServeGeneral(6, false, 1, 0, 0),
		func(clientID string, _ int, w http.ResponseWriter, r *http.Request) {
			writePlatformJSON(w, http.StatusOK, statusByID[clientID])
		})
	f.useServer(srv)
	out, err := f.run()
	if err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}
	if got := len(srv.ClientRequestIDs()); got != 2 {
		t.Fatalf("only two unique valid identities should be queried, got %d: %v", got, srv.ClientRequestIDs())
	}
	if srv.CountFor("90000000-0000-0000-0000-000000000001") != 1 {
		t.Errorf("duplicate identity queried more than once")
	}
	for _, want := range []string{"2 with no saved client identity", "1 with an identity of another account", "1 share an identity"} {
		if !strings.Contains(strings.ToLower(out), want) {
			t.Errorf("missing %q in mapping notes:\n%s", want, out)
		}
	}
	assertPlatformOutputClean(t, out, "90000000-0000-0000-0000-000000000001", "90000000-0000-0000-0000-000000000006")
}

func TestProxyDoctorPlatform_JSONAndNonTerminalUseCacheOnly(t *testing.T) {
	f := newDoctorPlatformFixture(t, false)
	addr := "198.51.108.10:1080\x1fsecretuser"
	id := "a0000000-0000-0000-0000-000000000001"
	writePlatformState(t, f.stateDir, "", map[string]map[string]any{
		addr: platformProxyEntry(1, "up", "file"),
	})
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), []platformTrafficRow{{1, "198.51.108.10:1080", "0 B / 0 B"}})
	writePlatformClientStore(t, f.stateDir, map[string]map[string]any{
		addr: platformStoreEntry(id, testPlatformNetworkID),
	})
	srv := newPlatformTestServer(t, f.token,
		platformServeGeneral(1, false, 2, 4096, 0),
		func(clientID string, _ int, w http.ResponseWriter, r *http.Request) {
			writePlatformJSON(w, http.StatusOK, platformStatusBody(clientID, "none", platformAdmissionPass(), platformAppearances(0)))
		})
	f.useServer(srv)

	out, err := f.run()
	if err != nil {
		t.Fatalf("non-terminal proxy doctor failed: %v", err)
	}
	if srv.RequestCount() != 0 {
		t.Fatalf("non-terminal run with empty cache must not request, got %d", srv.RequestCount())
	}
	if !strings.Contains(out, "in a terminal, which asks the platform") {
		t.Errorf("expected cache-only note:\n%s", out)
	}
	report := f.runJSON()
	if srv.RequestCount() != 0 {
		t.Fatalf("--json with empty cache must not request, got %d", srv.RequestCount())
	}
	if report.Platform == nil || report.Platform.Status == "checked" {
		t.Errorf("expected non-fetched platform status in json: %+v", report.Platform)
	}

	f.setTerminal(true)
	out2, err := f.run()
	if err != nil {
		t.Fatalf("terminal proxy doctor failed: %v", err)
	}
	if srv.RequestCount() != 2 {
		t.Fatalf("terminal run should query 1 general + 1 client, got %d", srv.RequestCount())
	}
	if !strings.Contains(out2, "not shown to any client in the last hour") {
		t.Errorf("expected eligible not offered line:\n%s", out2)
	}
	cachePath := filepath.Join(f.stateDir, proxyDoctorPlatformCacheFile)
	cacheBytes, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("cache not written: %v", err)
	}
	info, err := os.Stat(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("cache mode = %o, want 0600", info.Mode().Perm())
	}
	cacheText := string(cacheBytes)
	for _, secret := range []string{f.token, testPlatformJWTSecret, id, "secretuser", "clientjwtsecret999", "remote secret status text", "198.51.108.10"} {
		if strings.Contains(cacheText, secret) {
			t.Errorf("cache leaked secret %q:\n%s", secret, cacheText)
		}
	}

	// Non-terminal run reuses the cache without new requests.
	f.setTerminal(false)
	before := srv.RequestCount()
	out3, err := f.run()
	if err != nil {
		t.Fatalf("cached non-terminal run failed: %v", err)
	}
	if srv.RequestCount() != before {
		t.Fatalf("cached non-terminal run made %d new requests", srv.RequestCount()-before)
	}
	if !strings.Contains(out3, "saved answers only") || !strings.Contains(out3, "not shown to any client in the last hour") {
		t.Errorf("expected cached platform result:\n%s", out3)
	}

	// --json uses the cache without new requests and marks it cached.
	report2 := f.runJSON()
	if srv.RequestCount() != before {
		t.Fatalf("--json cached run made %d new requests", srv.RequestCount()-before)
	}
	if report2.Platform == nil || report2.Platform.StoppedReason != "saved_answers_only" || report2.Platform.CheckedCount != 1 {
		t.Errorf("json platform = %+v, want cached checked platform", report2.Platform)
	}
	jsonBytes, _ := json.Marshal(report2)
	assertPlatformOutputClean(t, string(jsonBytes), f.token, testPlatformJWTSecret, id, "secretuser", "clientjwtsecret999")

	// After 5 minutes the cache expires and a terminal run fetches again.
	f.clock.Advance(6 * time.Minute)
	f.setTerminal(true)
	before = srv.RequestCount()
	if _, err := f.run(); err != nil {
		t.Fatalf("post-expiry run failed: %v", err)
	}
	if got := srv.RequestCount() - before; got != 2 {
		t.Errorf("post-expiry run made %d requests, want 2", got)
	}
}

func TestProxyDoctorPlatform_InterruptKeepsChecked(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	proxyDoctorPlatformSignalContext = func() (context.Context, context.CancelFunc) {
		return ctx, cancel
	}
	proxies := map[string]map[string]any{}
	traffic := []platformTrafficRow{}
	store := map[string]map[string]any{}
	statuses := map[string]map[string]any{}
	for i := 1; i <= 5; i++ {
		addr := fmt.Sprintf("198.51.109.%d:1080", i)
		id := fmt.Sprintf("b0000000-0000-0000-0000-%012d", i)
		proxies[addr] = platformProxyEntry(i, "up", "file")
		traffic = append(traffic, platformTrafficRow{i, addr, "0 B / 0 B"})
		store[addr] = platformStoreEntry(id, testPlatformNetworkID)
		statuses[id] = platformStatusBody(id, "egress_failing", platformAdmissionPass(), platformAppearances(0))
	}
	writePlatformState(t, f.stateDir, "", proxies)
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), traffic)
	writePlatformClientStore(t, f.stateDir, store)
	srv := newPlatformTestServer(t, f.token,
		platformServeGeneral(5, false, 1, 0, 0),
		func(clientID string, _ int, w http.ResponseWriter, r *http.Request) {
			writePlatformJSON(w, http.StatusOK, statuses[clientID])
		})
	f.useServer(srv)
	sleeps := 0
	f.clock.SetSleepHook(func(ctx context.Context, d time.Duration) bool {
		// the first wait is between the account request and the first proxy
		if sleeps++; sleeps == 1 {
			return true
		}
		cancel()
		return false
	})
	out, err := f.run()
	if err != nil {
		t.Fatalf("interrupted proxy doctor failed: %v", err)
	}
	if sleepCount := sleeps; sleepCount != 2 {
		t.Errorf("expected cancellation during second pacing wait, sleeps=%d", sleepCount)
	}
	if got := len(srv.ClientRequestIDs()); got != 1 {
		t.Fatalf("interrupt during wait should keep 1 checked client, got %d", got)
	}
	for _, want := range []string{"Platform check", "Too many of the platform's test sites fail", "stopped with Ctrl-C or SIGTERM", "1 of 5 idle proxies checked"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in interrupted output:\n%s", want, out)
		}
	}
}
