package urnettools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Up proxies with no traffic record must not be called fine when others earn.
func TestProxyDoctorPlatform_EarningVerdictCountsUnknownRows(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(3, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), []platformTrafficRow{{1, "198.51.100.1:1080", "1.0 KB / 0 B"}})
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(3, false, 1, 0, 0), platformReplyWith("slow", 0))
	f.useServer(srv)
	out, err := f.run()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "Verdict: All fine") || strings.Contains(out, "Verdict: Traffic is fine") {
		t.Errorf("a proxy with no traffic record must not be called fine:\n%s", out)
	}
	if !strings.Contains(out, "2 with no traffic record") {
		t.Errorf("the traffic block must name the two proxies with no record:\n%s", out)
	}
	report := f.runJSON()
	if report.Verdict.Status != "unknown" {
		t.Errorf("verdict status = %q, want unknown (text %q)", report.Verdict.Status, report.Verdict.Text)
	}
	if !strings.Contains(report.Verdict.Text, "2") || !strings.Contains(report.Verdict.Text, "traffic record") {
		t.Errorf("verdict must mention the 2 proxies with no traffic record: %q", report.Verdict.Text)
	}
}

// A failed run must leave the same 5 minute gap as a finished one, and the
// account request must count in the window.
func TestProxyDoctorPlatform_FailedRunLeavesGapAndAccountCounts(t *testing.T) {
	t.Run("failed account request counts in the window", func(t *testing.T) {
		f := newDoctorPlatformFixture(t, true)
		f.seedIdle(2, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
		srv := newPlatformTestServer(t, f.token,
			func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) },
			platformReplyWith("slow", 0))
		f.useServer(srv)
		if _, err := f.run(); err != nil {
			t.Fatal(err)
		}
		if got := srv.RequestCount(); got != 1 {
			t.Fatalf("first failed run sent %d requests, want 1", got)
		}
		path := filepath.Join(f.stateDir, proxyDoctorPlatformCacheFile)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("failed run did not save the window: %v", err)
		}
		var mem doctorPlatformMemory
		if err := json.Unmarshal(b, &mem); err != nil {
			t.Fatal(err)
		}
		if mem.WindowCount != 1 || mem.WindowStart.IsZero() {
			t.Errorf("failed account request must count in the window: count=%d start=%v", mem.WindowCount, mem.WindowStart)
		}
		f.clock.Advance(10 * time.Second)
		if _, err := f.run(); err != nil {
			t.Fatal(err)
		}
		if got := srv.RequestCount(); got != 1 {
			t.Errorf("a second run 10s after a failed run sent %d requests, want 0 new", got-1)
		}
		f.clock.Advance(6 * time.Minute)
		if _, err := f.run(); err != nil {
			t.Fatal(err)
		}
		if got := srv.RequestCount(); got <= 1 {
			t.Errorf("after the gap a run must ask again, total requests %d", got)
		}
	})

	t.Run("client error run leaves a gap", func(t *testing.T) {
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
		if _, err := f.run(); err != nil {
			t.Fatal(err)
		}
		before := srv.RequestCount()
		failing.Store(false)
		f.clock.Advance(10 * time.Second)
		if _, err := f.run(); err != nil {
			t.Fatal(err)
		}
		if got := srv.RequestCount(); got != before {
			t.Errorf("a run 10s after a failed run sent %d new requests, want 0", got-before)
		}
	})
}

// The window count and answers must reach disk while a run is still going.
func TestProxyDoctorPlatform_ProgressIsSavedDuringRun(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(3, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(3, false, 1, 0, 0), platformReplyWith("slow", 0))
	f.useServer(srv)
	var (
		found bool
		snap  doctorPlatformMemory
		waits int
	)
	f.clock.SetSleepHook(func(context.Context, time.Duration) bool {
		// the first wait is before the first proxy has been asked
		if waits++; waits == 1 || found {
			return true
		}
		b, err := os.ReadFile(filepath.Join(f.stateDir, proxyDoctorPlatformCacheFile))
		if err != nil {
			return true
		}
		if json.Unmarshal(b, &snap) == nil {
			found = true
		}
		return true
	})
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("no memory file was written before the run finished")
	}
	if snap.WindowCount < 2 {
		t.Errorf("saved window count mid-run = %d, want at least 2 (account and first proxy)", snap.WindowCount)
	}
	if snap.WindowStart.IsZero() {
		t.Error("saved window start is zero")
	}
	if len(snap.Answers) < 1 {
		t.Errorf("saved answers mid-run = %d, want at least 1", len(snap.Answers))
	}
}

// A local problem verdict must not exit 0.
func TestProxyDoctorPlatform_LocalProblemExitsNonZero(t *testing.T) {
	t.Run("stopped provider", func(t *testing.T) {
		f := newDoctorPlatformFixture(t, true)
		f.seedIdle(2, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
		stubDoctorProvider(t, f.stateDir, false, nil)
		out, err := f.run()
		doctorWantExit(t, err, 2)
		wantDoctorVerdict(t, out, "Local problem", "provider is not running")
		if len(doctorWarningLines(out)) == 0 {
			t.Errorf("a local problem must carry a warning line:\n%s", out)
		}
		report := f.runJSON()
		if report.Verdict.Status != "local_problem" {
			t.Errorf("verdict status = %q, want local_problem", report.Verdict.Status)
		}
		if len(report.Warnings) == 0 || !strings.Contains(strings.Join(report.Warnings, " "), "not running") {
			t.Errorf("json warnings must name the stopped provider: %+v", report.Warnings)
		}
	})

	t.Run("no proxies loaded", func(t *testing.T) {
		f := newDoctorPlatformFixture(t, true)
		out, err := f.run()
		doctorWantExit(t, err, 2)
		wantDoctorVerdict(t, out, "No proxies are loaded")
		if len(doctorWarningLines(out)) == 0 {
			t.Errorf("a local problem must carry a warning line:\n%s", out)
		}
	})
}

// A stopped provider with no discovered row (macOS, Windows, or Linux outside
// a service) must not be asked about from its stale up rows.
func TestProxyDoctorPlatform_StoppedProviderWithoutDiscoveredRowIsNotAsked(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	f.seedIdle(2, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
	doctorControlSocketAnswers = func(string) bool { return false }
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(2, false, 1, 0, 0), platformReplyWith("slow", 0))
	f.useServer(srv)
	out, err := f.run()
	if srv.RequestCount() != 0 {
		t.Fatalf("a stopped provider with no discovered row must not be asked, got %d requests", srv.RequestCount())
	}
	if !strings.Contains(out, "provider is not running") {
		t.Errorf("the report must say the provider is not running:\n%s", out)
	}
	report := f.runJSON()
	if report.ProviderRunning == nil || *report.ProviderRunning {
		t.Errorf("provider must be reported not running: %+v", report.ProviderRunning)
	}
	if report.Verdict.Status != "local_problem" {
		t.Errorf("verdict status = %q, want local_problem", report.Verdict.Status)
	}
	_ = err
}

// Saved answers up to 6 hours old must state their age in the verdict.
func TestProxyDoctorVerdict_ShowsAgeOfSavedPlatformAnswers(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	// The report time follows the platform clock in this test.
	origNow := proxyDoctorNow
	proxyDoctorNow = f.clock.Now
	t.Cleanup(func() { proxyDoctorNow = origNow })
	f.seedIdle(2, func(i int) string { return fmt.Sprintf("198.51.100.%d:1080", i) })
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(2, false, 1, 0, 0), platformReplyWith("withheld", 0))
	f.useServer(srv)
	if _, err := f.run(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(f.stateDir, "proxy_traffic.state"))
	if err != nil {
		t.Fatal(err)
	}
	old := doctorLine(string(b), " Updated: ")
	f.clock.Advance(5*time.Hour + 2*time.Minute)
	f.writeFile("proxy_traffic.state", strings.Replace(string(b), old, " Updated: "+f.clock.Now().Format(time.RFC3339), 1))
	f.setTerminal(false)
	out, err := f.run()
	if err != nil {
		t.Fatal(err)
	}
	verdict := doctorLine(out, "Verdict: ")
	if !strings.Contains(verdict, "newest platform answer was 5h ago") {
		t.Errorf("verdict must say how old the saved answers are: %q", verdict)
	}
}

// SIGTERM stops a run like Ctrl-C, so the signal context listens to both.
func TestProxyDoctorPlatform_SignalContextListensForTerm(t *testing.T) {
	seen := map[os.Signal]bool{}
	for _, s := range proxyDoctorPlatformSignals {
		seen[s] = true
	}
	if !seen[os.Interrupt] || !seen[syscall.SIGTERM] {
		t.Errorf("signals = %v, want os.Interrupt and syscall.SIGTERM", proxyDoctorPlatformSignals)
	}
}
