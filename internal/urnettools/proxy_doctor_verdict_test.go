package urnettools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func doctorLine(out, prefix string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	return ""
}

func wantDoctorVerdict(t *testing.T, out string, wants ...string) {
	t.Helper()
	verdict := doctorLine(out, "Verdict: ")
	for _, want := range wants {
		if !strings.Contains(verdict, want) {
			t.Errorf("verdict %q lacks %q", verdict, want)
		}
	}
	if next := doctorLine(out, "Do next: "); len(next) < len("Do next: ")+5 {
		t.Errorf("the verdict must come with a next step, got %q", next)
	}
}

// The case that started this: every proxy is up, none has traffic, and the
// platform has nothing against any of them.
func TestProxyDoctorVerdict_AllUpNoTrafficNothingWrong(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(20, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(20, false, 7, 0, 0), platformReplyWith("none", 0))
	f.useServer(srv)
	out, err := f.run()
	doctorWantExit(t, err, 0)
	wantDoctorVerdict(t, out, "20 of 20 up proxies have no billable traffic since the provider started 2h ago",
		"Nothing found wrong with 20 of the 20 idle ones", "demand, which cannot be seen from here")
	if !strings.Contains(out, "What cannot be known from here") {
		t.Errorf("the report must say what it cannot know:\n%s", out)
	}
	assertPlatformOutputClean(t, out, f.token)
}

func TestProxyDoctorVerdict_LargestClassLeadsAndHeldIsNeverHidden(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replies []string // per proxy, repeated
		status  string
		wants   []string
	}{
		{"mostly held", []string{"slow", "withheld", "slow", "none"}, "platform_reason", []string{"holds back 6 of the 8", "too slow (4)"}},
		{"mostly waiting", []string{"warming_up", "warming_up", "slow", "warming_up"}, "still_measured", []string{"6 of the 8", "It holds back 2."}},
		{"mostly fine", []string{"none", "none", "none", "slow"}, "nothing_wrong", []string{"wrong with 6 of the 8", "It holds back 2."}},
		{"unknown reasons", []string{"brand_new"}, "unknown", []string{"no clear reason"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDoctorPlatformFixture(t, true)
			ids := f.seedIdle(8, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
			reply := map[string]string{}
			for i := 1; i <= 8; i++ {
				reply[ids[fmt.Sprintf("198.51.100.%d:1080", i)]] = tc.replies[(i-1)%len(tc.replies)]
			}
			srv := newPlatformTestServer(t, f.token, platformServeGeneral(8, false, 1, 0, 0),
				func(id string, n int, w http.ResponseWriter, r *http.Request) {
					platformReplyWith(reply[id], 0)(id, n, w, r)
				})
			f.useServer(srv)
			out, _ := f.run()
			wantDoctorVerdict(t, out, tc.wants...)
			if got := f.runJSON().Verdict.Status; got != tc.status {
				t.Errorf("status = %q, want %q", got, tc.status)
			}
		})
	}
}

func TestProxyDoctorVerdict_NamesProxiesThatAreDown(t *testing.T) {
	f := newDoctorPlatformFixture(t, false)
	f.seedIdle(1, func(int) string { return "198.51.100.1:1080" })
	writePlatformState(t, f.stateDir, "", map[string]map[string]any{
		"198.51.100.1:1080": platformProxyEntry(1, "up", ""),
		"198.51.100.2:1080": platformProxyEntry(2, "offline", ""),
	})
	out, _ := f.run()
	wantDoctorVerdict(t, out, "1 of 1 up proxies", "1 more is not up, see below.")
}

func TestProxyDoctorVerdict_LocalProblems(t *testing.T) {
	t.Run("stopped", func(t *testing.T) {
		f := newDoctorPlatformFixture(t, true)
		f.seedIdle(2, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
		stubDoctorProvider(t, f.stateDir, false, nil)
		out, _ := f.run()
		wantDoctorVerdict(t, out, "Local problem", "provider is not running")
	})
	t.Run("no proxies", func(t *testing.T) {
		f := newDoctorPlatformFixture(t, true)
		out, _ := f.run()
		wantDoctorVerdict(t, out, "No proxies are loaded")
	})
	t.Run("known but not running", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedDoctorPool(t, stateDir, 0, 3, 0)
		out, _ := runDoctorCapture(t)
		wantDoctorVerdict(t, out, "None of the 3 known proxies is running")
	})
}

// A pool larger than one run is covered by later runs, without asking twice.
func TestProxyDoctorPlatform_LaterRunsCoverTheRest(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(230, func(i int) string { return fmt.Sprintf("198.51.%d.%d:1080", 100+i%2, i) })
	n := 0
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(230, false, 1, 0, 0),
		func(id string, c int, w http.ResponseWriter, r *http.Request) {
			n++
			platformReplyWith([]string{"slow", "withheld", "none"}[n%3], 0)(id, c, w, r)
		})
	f.useServer(srv)
	for i, want := range []string{"99 of 230", "198 of 230", "230 of 230"} {
		out, err := f.run()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, want+" idle proxies checked") {
			t.Fatalf("run %d: want %q:\n%s", i+1, want, out)
		}
		f.clock.Advance(5 * time.Minute)
		// The provider keeps its snapshot current.
		b, _ := os.ReadFile(filepath.Join(f.stateDir, "proxy_traffic.state"))
		old := doctorLine(string(b), " Updated: ")
		f.writeFile("proxy_traffic.state", strings.Replace(string(b), old, " Updated: "+f.clock.Now().Format(time.RFC3339), 1))
	}
	ids := srv.ClientRequestIDs()
	seen := map[string]bool{}
	for _, id := range ids[:230] {
		if seen[id] {
			t.Fatal("a proxy was asked twice while others had no answer")
		}
		seen[id] = true
	}
	// The last run has room left and renews the oldest answers with it.
	if len(ids) != 297 || ids[230] != ids[0] {
		t.Errorf("asked %d in all, then %q; want 297 and the oldest first %q", len(ids), ids[230], ids[0])
	}
}

func TestProxyDoctorPlatform_OldAnswersAreForgotten(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	addr := func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) }
	f.seedIdle(2, addr)
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(2, false, 1, 0, 0), platformReplyWith("slow", 0))
	f.useServer(srv)
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(7 * time.Hour)
	f.seedIdle(2, addr)
	if got := f.runJSON().Platform; got.CheckedCount != 0 || len(got.Causes) != 0 {
		t.Errorf("answers from 7 hours ago must not be shown: %+v", got)
	}
}

// Stopping and starting again must not get around the limit.
func TestProxyDoctorPlatform_InterruptedRunsShareOneLimit(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(150, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
	n := 0
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(150, false, 1, 0, 0),
		func(id string, c int, w http.ResponseWriter, r *http.Request) {
			n++
			platformReplyWith([]string{"slow", "withheld"}[n%2], 0)(id, c, w, r)
		})
	f.useServer(srv)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proxyDoctorPlatformSignalContext = func() (context.Context, context.CancelFunc) { return ctx, func() {} }
	sleeps := 0
	f.clock.SetSleepHook(func(context.Context, time.Duration) bool {
		if sleeps++; sleeps == 40 {
			cancel()
			return false
		}
		return true
	})
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	proxyDoctorPlatformSignalContext = func() (context.Context, context.CancelFunc) {
		return context.WithCancel(context.Background())
	}
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if got := len(srv.ClientRequestIDs()); got != 99 {
		t.Errorf("two runs within 5 minutes asked %d clients, want 99 (100 requests with the account)", got)
	}
}

func TestProxyDoctorPlatform_ProxyUnknownToThePlatformIsAnAnswer(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(5, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(0, false, 1, 0, 0),
		func(_ string, _ int, w http.ResponseWriter, r *http.Request) {
			writePlatformJSON(w, http.StatusOK, map[string]any{"providers": []any{}, "error": map[string]any{"message": doctorPlatformNotFoundMessage}})
		})
	f.useServer(srv)
	out, _ := f.run()
	if got := len(srv.ClientRequestIDs()); got != 5 {
		t.Errorf("asked %d, want all 5", got)
	}
	wantDoctorVerdict(t, out, "holds back 5 of the 5", "does not list them as providers (5)")
}

func TestClassifyDoctorPlatformStatusUsesDetailOnlyWhenItFitsTheCode(t *testing.T) {
	for _, tc := range []struct{ reason, code, want string }{
		{"egress_no_success", "egress_failing", "egress_no_success"},
		{"egress_low_success", "egress_failing", "egress_low_success"},
		{"egress_unprobed", "warming_up", "egress_unprobed"},
		{"speed_test_missing", "warming_up", "speed_test_missing"},
		{"not_eligible", "withheld", "withheld"},
		{"some_new_reason", "slow", "slow"},
		{"egress_unprobed", "slow", "slow"},
		{"not_offered", "not_offered", "unknown_reason"},
		{"slow", "", "unknown_reason"},
	} {
		if got, _ := classifyDoctorPlatformStatus(doctorPlatformProviderStatus{Reason: tc.reason, ReasonCode: tc.code}); got != tc.want {
			t.Errorf("%s/%s = %q, want %q", tc.reason, tc.code, got, tc.want)
		}
	}
	for name, c := range doctorPlatformCauses {
		if c.class == "" || c.short == "" || c.line == "" || c.action == "" {
			t.Errorf("cause %q has an empty field", name)
		}
	}
}

func TestProxyDoctorPlatform_LoginFollowsTheProviderFlag(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(1, func(int) string { return "198.51.100.1:1080" })
	saved := newPlatformTestServer(t, f.token, platformServeGeneral(1, false, 1, 0, 0), platformReplyWith("slow", 0))
	flag := newPlatformTestServer(t, f.token, platformServeGeneral(1, false, 1, 0, 0), platformReplyWith("slow", 0))
	f.useServer(saved)
	stubDoctorProvider(t, f.stateDir, true, nil)
	readProcessArgs = func(int) []string { return []string{"provider", "provide", "--api_url=" + flag.srv.URL} }
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if saved.RequestCount() != 0 || flag.RequestCount() != 2 {
		t.Errorf("saved network got %d requests and the flag's got %d, want 0 and 2", saved.RequestCount(), flag.RequestCount())
	}
}

func TestProxyDoctorPlatform_EmptyCommandLineSendsNothing(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(1, func(int) string { return "198.51.100.1:1080" })
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(1, false, 1, 0, 0), platformReplyWith("slow", 0))
	f.useServer(srv)
	stubDoctorProvider(t, f.stateDir, true, nil)
	readProcessArgs = func(int) []string { return processArgsFromOutput("\r\n") }
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if got := srv.RequestCount(); got != 0 {
		t.Errorf("an unreadable command line still sent %d requests", got)
	}
}

func TestProxyDoctor_LongListsAreCutInTextOnly(t *testing.T) {
	_, stateDir := setupDoctorFixtureHome(t)
	seedDoctorPool(t, stateDir, 1, 60, 0)
	out, _ := runDoctorCapture(t)
	if got := strings.Count(out, "[not yet launched]"); got != doctorTextListMax {
		t.Errorf("text lists %d, want %d", got, doctorTextListMax)
	}
	if !strings.Contains(out, "... and 39 more") {
		t.Errorf("the cut must be counted:\n%s", out)
	}
	jsonOut, _ := runDoctorCapture(t, "--json")
	var report ProxyDoctorReport
	if err := json.Unmarshal([]byte(jsonOut), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.CachedMissing) != 59 {
		t.Errorf("json lists %d, want all 59", len(report.CachedMissing))
	}
}
