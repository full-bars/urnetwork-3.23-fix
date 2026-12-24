package urnettools

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// seedIdle writes n up proxies with zero billable bytes and a saved client
// identity each, and returns the client id of every proxy key. addr names the
// proxy address for index i (1-based).
func (f *doctorPlatformFixture) seedIdle(n int, addr func(i int) string) map[string]string {
	f.t.Helper()
	proxies := map[string]map[string]any{}
	store := map[string]map[string]any{}
	ids := map[string]string{}
	var rows []platformTrafficRow
	for i := 1; i <= n; i++ {
		key := addr(i)
		id := fmt.Sprintf("c0000000-0000-0000-0000-%012d", i)
		ids[key] = id
		proxies[key] = platformProxyEntry(i, "up", "")
		store[key] = platformStoreEntry(id, testPlatformNetworkID)
		rows = append(rows, platformTrafficRow{i, key, "0 B / 0 B"})
	}
	writePlatformState(f.t, f.stateDir, "", proxies)
	writePlatformTraffic(f.t, f.stateDir, f.clock.Now(), rows)
	writePlatformClientStore(f.t, f.stateDir, store)
	return ids
}

func platformReplyWith(code string, appearances int64) func(string, int, http.ResponseWriter, *http.Request) {
	return func(clientID string, _ int, w http.ResponseWriter, r *http.Request) {
		writePlatformJSON(w, http.StatusOK, platformStatusBody(clientID, code, platformAdmissionPass(), platformAppearances(appearances)))
	}
}

// A download token can sit in the path of a proxy list URL.
func TestProxyDoctorPlatform_SourceURLPathIsNeverShownOrSaved(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	key := "198.51.100.12:1080"
	f.seedIdle(1, func(int) string { return key })
	writePlatformURLState(t, f.stateDir, []string{"https://u:p@lists.example/list/download/pathsecret/feed?k=querysecret"},
		map[string]any{key: map[string]any{"probe_ok": true}})
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(1, false, 1, 0, 0), platformReplyWith("slow", 0))
	f.useServer(srv)
	out, err := f.run()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "https://lists.example") {
		t.Errorf("the source host must still be named:\n%s", out)
	}
	saved, err := os.ReadFile(filepath.Join(f.stateDir, proxyDoctorPlatformCacheFile))
	if err != nil {
		t.Fatal(err)
	}
	jsonOut, _ := f.run("--json")
	for name, text := range map[string]string{"text": out, "json": jsonOut, "saved file": string(saved)} {
		for _, secret := range []string{"pathsecret", "querysecret", "u:p", "/list/"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s leaks %q:\n%s", name, secret, text)
			}
		}
	}
}

func TestProxyDoctorPlatform_StoppedProviderIsNotAsked(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(3, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
	stubDoctorProvider(t, f.stateDir, false, nil)
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(3, false, 1, 0, 0), platformReplyWith("not_connected", 0))
	f.useServer(srv)
	out, _ := f.run()
	if srv.RequestCount() != 0 {
		t.Fatalf("a stopped provider must not cause requests, got %d", srv.RequestCount())
	}
	if !strings.Contains(out, "provider is not running") {
		t.Errorf("the report must say the provider is not running:\n%s", out)
	}
	if strings.Contains(out, "client limits") {
		t.Errorf("a stopped provider must not get login advice:\n%s", out)
	}
}

// The wait counts from when the 429 arrived, not from the start of the run.
func TestProxyDoctorPlatform_RetryAfterCountsFromArrival(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(2, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
	start := f.clock.Now()
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(2, false, 1, 0, 0),
		func(_ string, _ int, w http.ResponseWriter, r *http.Request) {
			f.clock.Advance(400 * time.Second)
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
		})
	f.useServer(srv)
	// Count calls here, not at the server: the http client of this process
	// also holds a throttled login back, which a second real run does not.
	var calls atomic.Int32
	origGet := proxyDoctorPlatformGet
	proxyDoctorPlatformGet = func(ctx context.Context, s *connect.ClientStrategy, u, jwt string) ([]byte, error) {
		calls.Add(1)
		return origGet(ctx, s, u, jwt)
	}
	t.Cleanup(func() { proxyDoctorPlatformGet = origGet })
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	f.clock.Advance(start.Add(700 * time.Second).Sub(f.clock.Now()))
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != before {
		t.Fatal("asked again before the Retry-After wait was over")
	}
}

func TestProxyDoctorPlatform_ThrottleWithoutRetryAfterStillWaits(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(2, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(2, false, 1, 0, 0),
		func(_ string, _ int, w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		})
	f.useServer(srv)
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	before := srv.RequestCount()
	f.clock.Advance(6 * time.Minute)
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if srv.RequestCount() != before {
		t.Fatal("a 429 with no Retry-After must hold the next run too")
	}
}

func TestProxyDoctorPlatform_FailedRunIsNotReplayed(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(f *doctorPlatformFixture, failing *atomic.Bool)
	}{
		{"server errors", func(*doctorPlatformFixture, *atomic.Bool) {}},
		{"interrupted", func(f *doctorPlatformFixture, failing *atomic.Bool) {
			failing.Store(false)
			ctx, cancel := context.WithCancel(context.Background())
			proxyDoctorPlatformSignalContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
			f.clock.SetSleepHook(func(context.Context, time.Duration) bool { cancel(); return false })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDoctorPlatformFixture(t, true)
			f.seedIdle(4, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
			var failing atomic.Bool
			failing.Store(true)
			srv := newPlatformTestServer(t, f.token, platformServeGeneral(4, false, 1, 0, 0),
				func(id string, n int, w http.ResponseWriter, r *http.Request) {
					if failing.Load() {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					platformReplyWith("slow", 0)(id, n, w, r)
				})
			f.useServer(srv)
			tc.fail(f, &failing)
			if _, err := f.run(); err != nil {
				t.Fatal(err)
			}
			failing.Store(false)
			f.clock.SetSleepHook(nil)
			proxyDoctorPlatformSignalContext = func() (context.Context, context.CancelFunc) {
				return context.WithCancel(context.Background())
			}
			// A failed run leaves the same 5 minute gap as a finished one.
			f.clock.Advance(6 * time.Minute)
			b, _ := os.ReadFile(filepath.Join(f.stateDir, "proxy_traffic.state"))
			old := doctorLine(string(b), " Updated: ")
			f.writeFile("proxy_traffic.state", strings.Replace(string(b), old, " Updated: "+f.clock.Now().Format(time.RFC3339), 1))
			before := srv.RequestCount()
			out, err := f.run()
			if err != nil {
				t.Fatal(err)
			}
			if srv.RequestCount() == before {
				t.Fatalf("the unfinished run was replayed instead of asking again:\n%s", out)
			}
			if strings.Contains(out, "Ctrl-C") || strings.Contains(out, "times in a row") {
				t.Errorf("the second run must not repeat the first failure:\n%s", out)
			}
		})
	}
}

// Shadow and off modes do not enforce the memory cap, so an old one is no
// problem to report.
func TestProxyDoctor_UnenforcedOldOOMCapDoesNotWarn(t *testing.T) {
	for _, mode := range []string{"", "shadow", "off"} {
		t.Run("mode="+mode, func(t *testing.T) {
			_, stateDir := setupDoctorFixtureHome(t)
			seedDoctorPool(t, stateDir, 1, 1, 0)
			if mode != "" {
				setDoctorOOMMode(t, stateDir, mode)
			}
			writeDoctorJSON(t, filepath.Join(stateDir, "oom_cap.json"), map[string]any{
				"cap": 40, "since_unix": proxyDoctorNow().Add(-8 * 24 * time.Hour).Unix(),
			})
			out, err := runDoctorCapture(t)
			doctorWantExit(t, err, 0)
			if len(doctorWarningLines(out)) != 0 {
				t.Errorf("an unenforced cap must not warn:\n%s", out)
			}
		})
	}
}

func setDoctorOOMMode(t *testing.T, stateDir, mode string) {
	t.Helper()
	writeDoctorJSON(t, filepath.Join(stateDir, "provider_state.json"), map[string]any{
		"version": 2, "values": map[string]string{"oom_cap": mode},
	})
}

func TestDockerProxyDoctorExecFlags(t *testing.T) {
	for _, tc := range []struct {
		name          string
		args          []string
		stdin, stdout bool
		want          []string
	}{
		{"terminal", nil, true, true, []string{"exec", "-it"}},
		{"terminal output, piped input", nil, false, true, []string{"exec", "-t"}},
		{"piped output", nil, true, false, []string{"exec"}},
		{"json long", []string{"--json"}, true, true, []string{"exec"}},
		{"json value", []string{"--json=true"}, true, true, []string{"exec"}},
		{"json short", []string{"-j"}, true, true, []string{"exec"}},
	} {
		if got := dockerProxyDoctorExecFlags(tc.args, tc.stdin, tc.stdout); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

// Unknown traffic is not the same as no idle proxy.
func TestProxyDoctorPlatform_UnknownTrafficIsNotCalledNoIdle(t *testing.T) {
	t.Run("snapshot missing", func(t *testing.T) {
		f := newDoctorPlatformFixture(t, true)
		f.seedIdle(2, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
		if err := os.Remove(filepath.Join(f.stateDir, "proxy_traffic.state")); err != nil {
			t.Fatal(err)
		}
		out, _ := f.run()
		if strings.Contains(out, "All fine") || !strings.Contains(out, "Cannot tell yet") {
			t.Errorf("a missing snapshot means unknown:\n%s", out)
		}
	})
	t.Run("proxy without a row is counted", func(t *testing.T) {
		f := newDoctorPlatformFixture(t, true)
		f.seedIdle(3, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
		writePlatformTraffic(t, f.stateDir, f.clock.Now(), []platformTrafficRow{{1, "198.51.100.1:1080", "0 B / 0 B"}})
		srv := newPlatformTestServer(t, f.token, platformServeGeneral(3, false, 1, 0, 0), platformReplyWith("slow", 0))
		f.useServer(srv)
		out, _ := f.run()
		if !strings.Contains(out, "2 with no traffic record") {
			t.Errorf("the two uncovered proxies must be counted:\n%s", out)
		}
	})
}

func TestProxyDoctorPlatform_OldOrTooYoungCountersAreNotUsed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		updated time.Duration // before now
		started time.Duration // before now
		env     map[string]string
		want    string
		asks    bool
	}{
		{"old snapshot", 40 * time.Minute, 3 * time.Hour, nil, "too old", false},
		{"slow heartbeat is not old", 40 * time.Minute, 3 * time.Hour, map[string]string{"URNETWORK_HEALTH_INTERVAL": "30m"}, "3h", true},
		{"just started", time.Minute, 5 * time.Minute, nil, "started 5m ago", false},
		{"snapshot from before the start", 30 * time.Minute, 20 * time.Minute, map[string]string{"URNETWORK_HEALTH_INTERVAL": "30m"}, "before the provider started", false},
		{"current", time.Minute, 3 * time.Hour, nil, "3h", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDoctorPlatformFixture(t, true)
			f.seedIdle(1, func(int) string { return "198.51.100.1:1080" })
			now := f.clock.Now()
			writeDoctorJSON(t, filepath.Join(f.stateDir, "proxy.state"), map[string]any{
				"version": 2, "started_at": now.Add(-tc.started).Format(time.RFC3339),
				"proxies": map[string]any{"198.51.100.1:1080": platformProxyEntry(1, "up", "")},
			})
			writePlatformTraffic(t, f.stateDir, now.Add(-tc.updated), []platformTrafficRow{{1, "198.51.100.1:1080", "0 B / 0 B"}})
			stubDoctorProvider(t, f.stateDir, true, tc.env)
			srv := newPlatformTestServer(t, f.token, platformServeGeneral(1, false, 1, 0, 0), platformReplyWith("slow", 0))
			f.useServer(srv)
			out, _ := f.run()
			if (srv.RequestCount() > 0) != tc.asks {
				t.Errorf("requests = %d, want asks=%v", srv.RequestCount(), tc.asks)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("missing %q:\n%s", tc.want, out)
			}
		})
	}
}

// 60 proxies of one vendor must not hide 5 of another.
func TestProxyDoctorPlatform_SmallGroupIsSampled(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	ids := f.seedIdle(75, func(i int) string {
		if i > 70 {
			return fmt.Sprintf("203.0.113.%d:1080", i)
		}
		return fmt.Sprintf("198.51.100.%d:1080", i)
	})
	small := map[string]bool{}
	for key, id := range ids {
		if strings.HasPrefix(key, "203.0.113.") {
			small[id] = true
		}
	}
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(75, false, 1, 0, 0),
		func(id string, n int, w http.ResponseWriter, r *http.Request) {
			platformReplyWith("slow", 0)(id, n, w, r)
		})
	f.useServer(srv)
	out, err := f.run()
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, id := range srv.ClientRequestIDs() {
		if small[id] {
			seen++
		}
	}
	if seen < 3 {
		t.Errorf("small group sampled %d times, want at least 3", seen)
	}
	if got := len(srv.ClientRequestIDs()); got != 30 {
		t.Errorf("asked %d, want an early stop at 30", got)
	}
	if !strings.Contains(out, "45 not asked yet") {
		t.Errorf("an early stop must count what was not checked:\n%s", out)
	}
}

// Offered and never offered are different answers, though both carry "none".
func TestProxyDoctorPlatform_EarlyStopKeepsOfferedApart(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(70, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
	var n atomic.Int64
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(70, false, 1, 0, 0),
		func(id string, c int, w http.ResponseWriter, r *http.Request) {
			platformReplyWith("none", (n.Add(1)%2)*4)(id, c, w, r)
		})
	f.useServer(srv)
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if got := len(srv.ClientRequestIDs()); got != 70 {
		t.Errorf("half offered and half not is no single answer: asked %d, want 70", got)
	}
}

// The pool changes all the time on a big box. That must not buy a new run.
func TestProxyDoctorPlatform_ChangedPoolDoesNotSkipTheGap(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	addr := func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) }
	f.seedIdle(3, addr)
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(3, false, 1, 0, 0), platformReplyWith("slow", 0))
	f.useServer(srv)
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	before := srv.RequestCount()
	f.seedIdle(4, addr)
	f.clock.Advance(time.Minute)
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if srv.RequestCount() != before {
		t.Fatalf("one more idle proxy caused %d new requests inside the gap", srv.RequestCount()-before)
	}
	f.clock.Advance(5 * time.Minute)
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if srv.RequestCount() == before {
		t.Fatal("after the gap a run must ask again")
	}
}

// The login goes only where the provider itself sends it.
func TestDoctorPlatformAPIURLFollowsTheProvider(t *testing.T) {
	saved := `{"api_url":"https://saved.example/","connect_url":"wss://saved.example"}`
	for _, tc := range []struct {
		name, network string
		args          []string
		want          string
		wantErr       bool
	}{
		{"flag with equals wins", saved, []string{"provider", "provide", "--api_url=https://flag.example"}, "https://flag.example", false},
		{"flag with a separate value wins", saved, []string{"provider", "provide", "--api_url", "https://flag.example"}, "https://flag.example", false},
		{"saved network", saved, []string{"provider", "provide"}, "https://saved.example", false},
		{"main network", "", []string{"provider", "provide"}, "https://api.bringyour.com", false},
		{"bad flag is not replaced", saved, []string{"provider", "provide", "--api_url=ftp://x"}, "", true},
		{"corrupt saved network is not replaced", "{", nil, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.network != "" {
				if err := os.WriteFile(filepath.Join(dir, "network.json"), []byte(tc.network), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// The provider never reads this file.
			if err := os.WriteFile(filepath.Join(dir, "api_url"), []byte("https://other.example"), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := doctorPlatformAPIURL(dir, tc.args)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("got %q, %v; want %q, error %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
