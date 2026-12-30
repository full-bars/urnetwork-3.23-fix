package urnettools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupDoctorFixtureHome(t *testing.T) (homeDir, stateDir string) {
	t.Helper()
	homeDir = t.TempDir()
	stateDir = filepath.Join(homeDir, ".urnetwork")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("URNETWORK_OOM_CAP", "")

	origHome := proxyDoctorHomeDir
	proxyDoctorHomeDir = os.UserHomeDir
	t.Cleanup(func() { proxyDoctorHomeDir = origHome })

	// Pin the zone so the header is deterministic on any test host.
	origZone := proxyDoctorTimeZone
	proxyDoctorTimeZone = func() string { return "Etc/UTC" }
	t.Cleanup(func() { proxyDoctorTimeZone = origZone })

	fixedNow := time.Date(2026, 12, 6, 22, 55, 0, 0, time.UTC)
	origNow := proxyDoctorNow
	proxyDoctorNow = func() time.Time { return fixedNow }
	t.Cleanup(func() { proxyDoctorNow = origNow })

	// Fixtures describe a provider whose control socket answers unless a test
	// says otherwise; discovery is stubbed empty here.
	origSock := doctorControlSocketAnswers
	doctorControlSocketAnswers = func(string) bool { return true }
	t.Cleanup(func() { doctorControlSocketAnswers = origSock })

	// Held-proxy tests make real connections; fixture tests stay offline and
	// the tests that cover held testing install their own runner.
	origHeldTest := doctorHeldTestRunner
	doctorHeldTestRunner = func(ctx context.Context, targets []doctorHeldTarget, opts doctorHeldTestOptions) *ProxyDoctorHeldTests {
		return nil
	}
	t.Cleanup(func() { doctorHeldTestRunner = origHeldTest })

	stubDiscovery(t, nil, nil)
	return homeDir, stateDir
}

func writeDoctorJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func runDoctorCapture(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var err error
	out := captureStdout(t, func() {
		err = Run(append([]string{"proxy", "doctor"}, args...))
	})
	return out, err
}

// doctorExitCode maps the error Run returns to the documented script contract:
// 0 healthy, 2 warnings, 1 anything else (state unreadable or usage error).
func doctorExitCode(err error) int {
	if err == nil {
		return 0
	}
	if s, ok := err.(StatusBriefExit); ok {
		return s.ExitCode()
	}
	return 1
}

func doctorWarningLines(text string) []string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "warning: ") {
			lines = append(lines, strings.TrimPrefix(line, "warning: "))
		}
	}
	return lines
}

func doctorWantExit(t *testing.T, err error, want int) {
	t.Helper()
	if got := doctorExitCode(err); got != want {
		t.Fatalf("proxy doctor exit = %d (err=%v), want %d", got, err, want)
	}
}

func TestProxyDoctor_NoCap_TolerantDecodeAndStoppedProvider(t *testing.T) {
	_, stateDir := setupDoctorFixtureHome(t)

	// Legacy-shaped proxy.state without last_launch_error or last_launch_at.
	// Also verifies doctor works with a stopped provider (no running procs).
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version":    2,
		"started_at": "2026-12-06T20:00:00Z",
		"proxies": map[string]any{
			"192.0.2.1:1080": map[string]any{
				"id":     1,
				"health": "up",
				"source": "url",
			},
			"192.0.2.2:1080": map[string]any{
				"id":     2,
				"health": "offline",
				"source": "url",
			},
		},
	})
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy_url.json"), map[string]any{
		"sources": []string{"https://example.com/list.txt"},
		"cache": map[string]any{
			"192.0.2.1:1080": map[string]any{"probe_ok": true},
			"192.0.2.2:1080": map[string]any{"probe_ok": true},
			"192.0.2.3:1080": map[string]any{"probe_ok": true},
			"192.0.2.4:1080": map[string]any{"probe_ok": false, "probe_fails": 3},
			"192.0.2.5:1080": map[string]any{"probe_ok": false},
		},
		"blacklist": map[string]any{
			"192.0.2.5:1080": "2026-12-06T21:00:00Z",
		},
	})

	out, err := runDoctorCapture(t)
	if err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}

	wants := []string{
		"Time:             2026-12-06T22:55:00Z",
		"Provider started: 2026-12-06T20:00:00Z",
		"Cached URLs:      5",
		"Running proxies:  2 (1 up, 1 not up)",
		"Blacklisted:      1",
		"Binding cap:      no cap set",
		"192.0.2.3:1080  [not yet launched]  no reason recorded",
		"192.0.2.4:1080  [failed]  Failed 3 reachability probe(s).",
		"192.0.2.5:1080  [blacklisted]  Blacklisted at 2026-12-06T21:00:00Z after repeated failures.",
		"192.0.2.2:1080  [offline]  no reason recorded",
		"2 running, 3 cached but not running: 1 failed probe, 1 blacklisted, 1 no reason recorded.",
	}
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in output:\n%s", w, out)
		}
	}
	if strings.Contains(out, "Thrash cap:") {
		t.Errorf("inactive thrash cap must not be reported:\n%s", out)
	}
	if strings.Contains(out, "explains all") {
		t.Errorf("must not claim cap explains missing proxies when no cap is set:\n%s", out)
	}
}

func TestProxyDoctor_CapSources(t *testing.T) {
	baseTime := time.Date(2026, 12, 6, 22, 55, 0, 0, time.UTC)

	seedPool := func(t *testing.T, stateDir string, running, cached int) {
		t.Helper()
		proxies := make(map[string]any, running)
		cache := make(map[string]any, cached)
		for i := 1; i <= cached; i++ {
			addr := fmt.Sprintf("198.51.100.%d:1080", i)
			cache[addr] = map[string]any{"probe_ok": true}
			if i <= running {
				proxies[addr] = map[string]any{
					"id":     i,
					"health": "up",
					"source": "url",
				}
			}
		}
		writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
			"version":    2,
			"started_at": "2026-12-06T20:00:00Z",
			"proxies":    proxies,
		})
		writeDoctorJSON(t, filepath.Join(stateDir, "proxy_url.json"), map[string]any{
			"cache": cache,
		})
	}

	t.Run("operator-trim-explains-all", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedPool(t, stateDir, 33, 99)
		if err := os.WriteFile(filepath.Join(stateDir, "proxy_trim"), []byte("33\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		out, err := runDoctorCapture(t)
		doctorWantExit(t, err, 2)
		for _, w := range []string{
			"Operator trim:    33",
			"Binding cap:      33 (operator trim)",
			"33 running, 66 cached but not running: 66 held by trim cap 33.",
			"The operator trim cap of 33 explains all 66 missing proxies.",
		} {
			if !strings.Contains(out, w) {
				t.Errorf("missing %q in output:\n%s", w, out)
			}
		}
	})

	t.Run("operator-trim-partial-held-and-unrecorded", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedPool(t, stateDir, 33, 99)
		if err := os.WriteFile(filepath.Join(stateDir, "proxy_trim"), []byte("66\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		out, err := runDoctorCapture(t)
		doctorWantExit(t, err, 2)
		if !strings.Contains(out, "33 running, 66 cached but not running: 33 held by trim cap 66, 33 no reason recorded.") {
			t.Errorf("unexpected summary:\n%s", out)
		}
		if strings.Contains(out, "explains all") {
			t.Errorf("partial cap must not claim to explain all missing proxies:\n%s", out)
		}
	})

	t.Run("oom-cap-on-binds", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedPool(t, stateDir, 40, 60)
		// The mode is the provider's persisted control value, never the
		// doctor's own shell environment.
		writeDoctorJSON(t, filepath.Join(stateDir, "provider_state.json"), map[string]any{
			"version": 2,
			"values":  map[string]string{"oom_cap": "on"},
		})
		writeDoctorJSON(t, filepath.Join(stateDir, "oom_cap.json"), map[string]any{"cap": 40})

		out, err := runDoctorCapture(t)
		doctorWantExit(t, err, 2)
		for _, w := range []string{
			"OOM cap:          40 (mode: on)",
			"Binding cap:      40 (OOM cap)",
			"40 running, 20 cached but not running: 20 held by OOM cap 40.",
			"The OOM cap of 40 explains all 20 missing proxies.",
		} {
			if !strings.Contains(out, w) {
				t.Errorf("missing %q in output:\n%s", w, out)
			}
		}
	})

	t.Run("oom-cap-shadow-must-not-bind", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedPool(t, stateDir, 20, 40)
		// Default mode (and explicit shadow) must not enforce oom_cap.json.
		writeDoctorJSON(t, filepath.Join(stateDir, "oom_cap.json"), map[string]any{"cap": 20})

		out, err := runDoctorCapture(t)
		if err != nil {
			t.Fatalf("proxy doctor failed: %v", err)
		}
		for _, w := range []string{
			"OOM cap:          20 (mode: shadow, provider default, not enforced)",
			"Binding cap:      no cap set",
			"20 running, 20 cached but not running: 20 no reason recorded.",
		} {
			if !strings.Contains(out, w) {
				t.Errorf("missing %q in output:\n%s", w, out)
			}
		}
		if strings.Contains(out, "held by OOM cap") || strings.Contains(out, "explains all") {
			t.Errorf("shadow OOM cap must not hold or explain missing proxies:\n%s", out)
		}
	})

	t.Run("oom-cap-off-persisted-does-not-bind", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedPool(t, stateDir, 20, 30)
		// A shell URNETWORK_OOM_CAP is not the provider's value; the persisted
		// kill switch is what the provider honours.
		t.Setenv("URNETWORK_OOM_CAP", "on")
		writeDoctorJSON(t, filepath.Join(stateDir, "oom_cap.json"), map[string]any{"cap": 20})
		writeDoctorJSON(t, filepath.Join(stateDir, "provider_state.json"), map[string]any{
			"version": 2,
			"values":  map[string]string{"oom_cap": "off"},
		})

		out, err := runDoctorCapture(t)
		if err != nil {
			t.Fatalf("proxy doctor failed: %v", err)
		}
		if !strings.Contains(out, "OOM cap:          20 (mode: off, not enforced)") || !strings.Contains(out, "Binding cap:      no cap set") {
			t.Errorf("off kill switch must prevent OOM cap from binding:\n%s", out)
		}
	})

	t.Run("thrash-cap-active-binds-and-expired-omitted", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedPool(t, stateDir, 25, 40)
		writeDoctorJSON(t, filepath.Join(stateDir, "thrash_cap.json"), map[string]any{
			"cap":          25,
			"set_unix":     baseTime.Add(-1 * time.Hour).Unix(),
			"expires_unix": baseTime.Add(23 * time.Hour).Unix(),
		})

		out, err := runDoctorCapture(t)
		doctorWantExit(t, err, 2)
		for _, w := range []string{
			"Thrash cap:       25 (active, expires 2026-12-07T21:55:00Z)",
			"Binding cap:      25 (thrash cap)",
			"25 running, 15 cached but not running: 15 held by thrash cap 25.",
			"The thrash cap of 25 explains all 15 missing proxies.",
		} {
			if !strings.Contains(out, w) {
				t.Errorf("missing %q in output:\n%s", w, out)
			}
		}

		// Expire the thrash cap and confirm it is neither reported nor binding.
		writeDoctorJSON(t, filepath.Join(stateDir, "thrash_cap.json"), map[string]any{
			"cap":          25,
			"set_unix":     baseTime.Add(-25 * time.Hour).Unix(),
			"expires_unix": baseTime.Add(-1 * time.Minute).Unix(),
		})
		outExpired, err := runDoctorCapture(t)
		doctorWantExit(t, err, 0)
		if strings.Contains(outExpired, "Thrash cap:") {
			t.Errorf("expired thrash cap must not be reported:\n%s", outExpired)
		}
		if !strings.Contains(outExpired, "Binding cap:      no cap set") {
			t.Errorf("expired thrash cap must not bind:\n%s", outExpired)
		}
	})

	t.Run("target-pool-size-binds-when-self-heal-on", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedPool(t, stateDir, 15, 30)
		if err := os.WriteFile(filepath.Join(stateDir, "proxy_self_heal"), []byte("on\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeDoctorJSON(t, filepath.Join(stateDir, "proxy_url.json"), map[string]any{
			"cache": func() map[string]any {
				m := make(map[string]any, 30)
				for i := 1; i <= 30; i++ {
					m[fmt.Sprintf("198.51.100.%d:1080", i)] = map[string]any{"probe_ok": true}
				}
				return m
			}(),
			"target_pool_size": 15,
		})

		out, err := runDoctorCapture(t)
		doctorWantExit(t, err, 2)
		for _, w := range []string{
			"TargetPoolSize:   15",
			"Binding cap:      15 (target pool size)",
			"15 running, 15 cached but not running: 15 held by target pool size 15.",
			"The target pool size of 15 explains all 15 missing proxies.",
		} {
			if !strings.Contains(out, w) {
				t.Errorf("missing %q in output:\n%s", w, out)
			}
		}
	})
}

func TestProxyDoctor_LaunchReasonsAndRedaction(t *testing.T) {
	_, stateDir := setupDoctorFixtureHome(t)

	// The target pool size only binds with self-heal on; this test asserts it
	// as the binding cap, so turn self-heal on.
	if err := os.WriteFile(filepath.Join(stateDir, "proxy_self_heal"), []byte("on\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	const (
		secretURLToken = "FAKE_URL_SECRET_TOKEN_98765"
		secretSrcPass  = "FAKE_SRC_PASSWORD_11111"
		secretSrcUser  = "fake_src_user_22222"
		secretCacheUsr = "fake_cache_user_33333"
		secretCachePwd = "FAKE_CACHE_PASSWORD_44444"
		secretKeyUser  = "fake_key_user_55555"
		secretKeyPwd   = "FAKE_KEY_PASSWORD_66666"
		secretKeyPath  = "FAKE_PATH_SECRET_77777"
		secretStateUsr = "fake_state_user_88888"
		secretErrUser  = "fake_err_user_99999"
		secretErrPwd   = "FAKE_ERR_PASSWORD_00000"
	)

	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version":    2,
		"started_at": "2026-12-06T19:30:00Z",
		"proxies": map[string]any{
			"203.0.113.10:8080\x1f" + secretStateUsr: map[string]any{
				"id":                1,
				"health":            "dead",
				"source":            "file",
				"auth_failures":     4,
				"last_launch_error": fmt.Sprintf("launch error: dial tcp http://%s:%s@203.0.113.10:8080: connection refused", secretErrUser, secretErrPwd),
				"last_launch_at":    "2026-12-06T22:50:00Z",
			},
		},
	})
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy_url.json"), map[string]any{
		"sources": []string{
			fmt.Sprintf("https://%s:%s@lists.example.com/token/%s/proxies.txt?key=%s", secretSrcUser, secretSrcPass, secretURLToken, secretURLToken),
		},
		"cache": map[string]any{
			"198.51.100.20:1080": map[string]any{
				"user":     secretCacheUsr,
				"password": secretCachePwd,
				"probe_ok": true,
			},
			fmt.Sprintf("http://%s:%s@198.51.100.21:1080/%s", secretKeyUser, secretKeyPwd, secretKeyPath): map[string]any{
				"probe_ok":    false,
				"probe_fails": 2,
			},
		},
		"target_pool_size": 1,
	})

	textOut, err := runDoctorCapture(t)
	doctorWantExit(t, err, 2)
	jsonOut, err := runDoctorCapture(t, "--json")
	doctorWantExit(t, err, 2)

	secrets := []string{
		secretURLToken, secretSrcPass, secretSrcUser,
		secretCacheUsr, secretCachePwd,
		secretKeyUser, secretKeyPwd, secretKeyPath,
		secretStateUsr, secretErrUser, secretErrPwd,
		"\x1f",
	}
	for _, output := range []string{textOut, jsonOut} {
		for _, sec := range secrets {
			if strings.Contains(output, sec) {
				t.Errorf("secret %q leaked in output:\n%s", sec, output)
			}
		}
	}

	// Masked addresses and redacted launch reason must remain useful.
	for _, want := range []string{
		"198.51.100.20:1080",
		"198.51.100.21:1080",
		"203.0.113.10:8080",
		"launch error: dial tcp http://203.0.113.10:8080: connection refused.",
	} {
		if !strings.Contains(textOut, want) {
			t.Errorf("expected %q in text output:\n%s", want, textOut)
		}
	}

	var decoded ProxyDoctorReport
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, jsonOut)
	}
	if decoded.CacheCount != 2 || decoded.RunningCount != 1 || decoded.NotUpCount != 1 {
		t.Errorf("unexpected decoded counts: %+v", decoded)
	}
	if decoded.Caps.BindingCap != 1 || decoded.Caps.BindingSource != "target pool size" {
		t.Errorf("unexpected binding cap in json: %+v", decoded.Caps)
	}
	if len(decoded.RunningNotUp) != 1 || decoded.RunningNotUp[0].LastLaunchAt != "2026-12-06T22:50:00Z" {
		t.Errorf("unexpected running_not_up in json: %+v", decoded.RunningNotUp)
	}
}

func TestProxyDoctor_HeldPlaceholdersAreCachedNotRunning(t *testing.T) {
	_, stateDir := setupDoctorFixtureHome(t)

	// The provider records a cap-held or shed proxy as a state entry with an
	// empty health and a last launch error. Neither was launched.
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version":    2,
		"started_at": "2026-12-06T20:00:00Z",
		"proxies": map[string]any{
			"192.0.2.10:1080": map[string]any{
				"id":     1,
				"health": "up",
				"source": "url",
			},
			"192.0.2.11:1080": map[string]any{
				"id":                2,
				"health":            "",
				"source":            "url",
				"last_launch_error": "  held by trim cap 33  ",
				"last_launch_at":    "2026-12-06T21:55:00Z",
			},
			"192.0.2.12:1080": map[string]any{
				"id":                3,
				"health":            "",
				"source":            "url",
				"last_launch_error": "Shed by trim cap 33",
				"last_launch_at":    "2026-12-06T21:56:00Z",
			},
		},
	})
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy_url.json"), map[string]any{
		"cache": map[string]any{
			"192.0.2.10:1080": map[string]any{"probe_ok": true},
			"192.0.2.11:1080": map[string]any{"probe_ok": true},
			"192.0.2.12:1080": map[string]any{"probe_ok": true},
		},
	})

	textOut, err := runDoctorCapture(t)
	doctorWantExit(t, err, 2)
	for _, want := range []string{
		"Running proxies:  1 (1 up, 0 not up)",
		"Running proxies not up: none",
		"Cached URL proxies not running (2):",
		"192.0.2.11:1080  [held]  Held by trim cap 33.",
		"192.0.2.12:1080  [held]  Shed by trim cap 33.",
		"1 running, 2 cached but not running: 1 held by trim cap 33, 1 shed by trim cap 33.",
		"Recorded cap holds explain all 2 missing proxies.",
	} {
		if !strings.Contains(textOut, want) {
			t.Errorf("missing %q in output:\n%s", want, textOut)
		}
	}
	for _, unwanted := range []string{"[failed]", "no reason recorded"} {
		if strings.Contains(textOut, unwanted) {
			t.Errorf("unexpected %q in output:\n%s", unwanted, textOut)
		}
	}
	if !strings.Contains(textOut, "2 proxies are held or shed by a cap recorded in proxy.state") {
		t.Errorf("expected a held/shed warning in output:\n%s", textOut)
	}

	jsonOut, err := runDoctorCapture(t, "--json")
	doctorWantExit(t, err, 2)
	var decoded ProxyDoctorReport
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, jsonOut)
	}
	if decoded.RunningCount != 1 || decoded.UpCount != 1 || decoded.NotUpCount != 0 {
		t.Errorf("placeholders must not count as running: %+v", decoded)
	}
	if decoded.CacheCount != 3 || decoded.CachedNotRunning != 2 {
		t.Errorf("unexpected cache counts: %+v", decoded)
	}
	if len(decoded.RunningNotUp) != 0 {
		t.Errorf("placeholders must not appear in running_not_up: %+v", decoded.RunningNotUp)
	}
	if !decoded.CapExplainsAll {
		t.Errorf("recorded holds should explain every missing proxy: %+v", decoded)
	}
	if decoded.CapExplanation != "Recorded cap holds explain all 2 missing proxies." {
		t.Errorf("unexpected cap explanation: %q", decoded.CapExplanation)
	}
	if len(decoded.CachedMissing) != 2 {
		t.Fatalf("unexpected cached_not_running: %+v", decoded.CachedMissing)
	}
	heldReasons := map[string]string{}
	for _, item := range decoded.CachedMissing {
		heldReasons[item.Address] = item.State + "|" + item.Reason
	}
	for addr, want := range map[string]string{
		"192.0.2.11:1080": "held|Held by trim cap 33.",
		"192.0.2.12:1080": "held|Shed by trim cap 33.",
	} {
		if got := heldReasons[addr]; got != want {
			t.Errorf("placeholder %s: got %q, want %q", addr, got, want)
		}
	}
}

func TestProxyDoctor_NonHeldEmptyHealthStaysRunning(t *testing.T) {
	_, stateDir := setupDoctorFixtureHome(t)

	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version":    2,
		"started_at": "2026-12-06T20:00:00Z",
		"proxies": map[string]any{
			"192.0.2.30:1080": map[string]any{
				"id":                1,
				"health":            "",
				"source":            "url",
				"last_launch_error": "launch error: dial tcp 192.0.2.30:1080: connection refused",
			},
		},
	})
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy_url.json"), map[string]any{
		"cache": map[string]any{
			"192.0.2.30:1080": map[string]any{"probe_ok": true},
		},
	})

	out, err := runDoctorCapture(t)
	doctorWantExit(t, err, 2)
	for _, want := range []string{
		"Running proxies:  1 (0 up, 1 not up)",
		"192.0.2.30:1080  [failed]  launch error: dial tcp 192.0.2.30:1080: connection refused.",
		"1 running, 0 cached but not running.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
}

func TestProxyDoctor_HeldPlaceholdersDoNotFillCap(t *testing.T) {
	_, stateDir := setupDoctorFixtureHome(t)

	// One running proxy, two recorded holds and two cached proxies that were
	// never launched. A trim cap of 3 leaves two free slots, so the unlaunched
	// pair must not be reported as held by the cap.
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version":    2,
		"started_at": "2026-12-06T20:00:00Z",
		"proxies": map[string]any{
			"192.0.2.50:1080": map[string]any{"id": 1, "health": "up", "source": "url"},
			"192.0.2.51:1080": map[string]any{
				"id": 2, "health": "", "source": "url",
				"last_launch_error": "held by trim cap 3",
			},
			"192.0.2.52:1080": map[string]any{
				"id": 3, "health": "", "source": "url",
				"last_launch_error": "shed by trim cap 3",
			},
		},
	})
	cache := map[string]any{
		"192.0.2.50:1080": map[string]any{"probe_ok": true},
		"192.0.2.51:1080": map[string]any{"probe_ok": true},
		"192.0.2.52:1080": map[string]any{"probe_ok": true},
		"192.0.2.53:1080": map[string]any{"probe_ok": true},
		"192.0.2.54:1080": map[string]any{"probe_ok": true},
	}
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy_url.json"), map[string]any{"cache": cache})
	if err := os.WriteFile(filepath.Join(stateDir, "proxy_trim"), []byte("3\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := runDoctorCapture(t)
	doctorWantExit(t, err, 2)
	for _, want := range []string{
		"Running proxies:  1 (1 up, 0 not up)",
		"Binding cap:      3 (operator trim)",
		"192.0.2.53:1080  [not yet launched]  no reason recorded",
		"192.0.2.54:1080  [not yet launched]  no reason recorded",
		"1 running, 4 cached but not running: 1 held by trim cap 3, 1 shed by trim cap 3, 2 no reason recorded.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "explains all") {
		t.Errorf("placeholders must not consume cap slots for unlaunched proxies:\n%s", out)
	}
}

func TestProxyDoctor_CorruptCapFilesWarn(t *testing.T) {
	_, stateDir := setupDoctorFixtureHome(t)

	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version":    2,
		"started_at": "2026-12-06T20:00:00Z",
		"proxies": map[string]any{
			"192.0.2.40:1080": map[string]any{
				"id":     1,
				"health": "up",
				"source": "url",
			},
		},
	})
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy_url.json"), map[string]any{
		"cache": map[string]any{
			"192.0.2.40:1080": map[string]any{"probe_ok": true},
		},
	})
	if err := os.WriteFile(filepath.Join(stateDir, "oom_cap.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	textOut, err := runDoctorCapture(t)
	doctorWantExit(t, err, 2)
	if got := strings.Count(textOut, "warning: "); got != 1 {
		t.Errorf("expected 1 warning line, got %d:\n%s", got, textOut)
	}
	for _, want := range []string{
		"Running proxies:  1 (1 up, 0 not up)",
		"1 running, 0 cached but not running.",
		"warning: ",
		"oom_cap.json",
	} {
		if !strings.Contains(textOut, want) {
			t.Errorf("missing %q in output:\n%s", want, textOut)
		}
	}

	jsonOut, err := runDoctorCapture(t, "--json")
	doctorWantExit(t, err, 2)
	var decoded ProxyDoctorReport
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, jsonOut)
	}
	if len(decoded.Warnings) != 1 || !strings.Contains(decoded.Warnings[0], "oom_cap.json") {
		t.Errorf("expected one oom_cap.json warning in json, got %+v", decoded.Warnings)
	}
	if decoded.RunningCount != 1 {
		t.Errorf("report must still be built with a corrupt cap file: %+v", decoded)
	}

	// A corrupt thrash cap is reported too, alongside the oom cap.
	if err := os.WriteFile(filepath.Join(stateDir, "thrash_cap.json"), []byte("{oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	textOut, err = runDoctorCapture(t)
	doctorWantExit(t, err, 2)
	if got := strings.Count(textOut, "warning: "); got != 2 {
		t.Errorf("expected 2 warning lines, got %d:\n%s", got, textOut)
	}
	for _, want := range []string{"oom_cap.json", "thrash_cap.json"} {
		if !strings.Contains(textOut, "warning: ") || !strings.Contains(textOut, want) {
			t.Errorf("missing warning for %q in output:\n%s", want, textOut)
		}
	}
}

func TestProxyDoctor_StateDirOverrideAndReadOnlyAndFlagErrors(t *testing.T) {
	homeDir, _ := setupDoctorFixtureHome(t)
	customDir := filepath.Join(homeDir, "custom-state")
	if err := os.MkdirAll(customDir, 0o700); err != nil {
		t.Fatal(err)
	}
	origState := []byte(`{"version":2,"started_at":"2026-12-06T18:00:00Z","proxies":{"192.0.2.9:1080":{"id":9,"health":"up"}}}`)
	statePath := filepath.Join(customDir, "proxy.state")
	if err := os.WriteFile(statePath, origState, 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	err := runProxyDoctor(&buf, &buf, Target{StateDir: customDir}, []string{"--json"})
	if err != nil {
		t.Fatalf("runProxyDoctor(--state-dir) failed: %v", err)
	}
	if !strings.Contains(buf.String(), `"running_count": 1`) {
		t.Errorf("expected running_count 1 from customDir, got:\n%s", buf.String())
	}

	// State files must remain untouched and no extra files created.
	gotState, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(gotState, origState) {
		t.Fatalf("proxy.state changed or unreadable: err=%v", err)
	}
	entries, err := os.ReadDir(customDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("unexpected files created in state dir: entries=%d err=%v", len(entries), err)
	}

	// Reject batch flags, unknown flags, and unexpected positional args.
	for _, badArgs := range [][]string{
		{"--all"},
		{"--bogus"},
		{"extra-arg"},
	} {
		if err := Run(append([]string{"proxy", "doctor"}, badArgs...)); err == nil {
			t.Errorf("proxy doctor %v expected error, got nil", badArgs)
		}
	}
}

// stubDoctorProvider pins discovery to one provider for stateDir and stubs the
// process-environment seam the doctor reads. A stopped provider has no PID, so
// the environment is unreadable exactly as it is for a real stopped unit.
func stubDoctorProvider(t *testing.T, stateDir string, running bool, env map[string]string) {
	t.Helper()
	pid := 0
	if running {
		pid = 4242
	}
	p := Provider{User: "fixture", StateDir: stateDir, PID: pid, Running: running}
	stubDiscovery(t, []Provider{p}, nil)
	origReadEnv := readEnviron
	readEnviron = func(got int) map[string]string {
		if running && got == pid {
			return env
		}
		return nil
	}
	t.Cleanup(func() { readEnviron = origReadEnv })
	// The stub PID may belong to a real process on the test host.
	origArgs := readProcessArgs
	readProcessArgs = func(int) []string { return []string{"provider", "provide"} }
	t.Cleanup(func() { readProcessArgs = origArgs })
}

// seedDoctorPool writes a pool of cached URL proxies, of which `running` are
// launched and healthy, with an AIMD target_pool_size when target > 0.
func seedDoctorPool(t *testing.T, stateDir string, running, cached, target int) {
	t.Helper()
	proxies := make(map[string]any, running)
	cache := make(map[string]any, cached)
	for i := 1; i <= cached; i++ {
		addr := fmt.Sprintf("198.51.100.%d:1080", i)
		cache[addr] = map[string]any{"probe_ok": true}
		if i <= running {
			proxies[addr] = map[string]any{"id": i, "health": "up", "source": "url"}
		}
	}
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version":    2,
		"started_at": "2026-12-06T20:00:00Z",
		"proxies":    proxies,
	})
	urlState := map[string]any{"cache": cache}
	if target > 0 {
		urlState["target_pool_size"] = target
	}
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy_url.json"), urlState)
}

func TestProxyDoctor_SelfHealGatesTargetPoolSize(t *testing.T) {
	t.Run("off-by-default-not-enforced-and-holds-nothing", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedDoctorPool(t, stateDir, 15, 30, 15)

		out, err := runDoctorCapture(t)
		if err != nil {
			t.Fatalf("proxy doctor failed: %v", err)
		}
		for _, want := range []string{
			"Self-heal:        off (provider default)",
			"TargetPoolSize:   15 (not enforced, self-heal off)",
			"Binding cap:      no cap set",
			"15 running, 15 cached but not running: 15 no reason recorded.",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in output:\n%s", want, out)
			}
		}
		for _, unwanted := range []string{"held by target pool size", "explains all", "Binding cap:      15"} {
			if strings.Contains(out, unwanted) {
				t.Errorf("target pool size must not bind with self-heal off (%q):\n%s", unwanted, out)
			}
		}

		jsonOut, err := runDoctorCapture(t, "--json")
		if err != nil {
			t.Fatalf("proxy doctor --json failed: %v", err)
		}
		var decoded ProxyDoctorReport
		if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
			t.Fatalf("invalid json output: %v\n%s", err, jsonOut)
		}
		if decoded.Caps.SelfHeal || decoded.Caps.BindingCap != 0 || decoded.Caps.BindingSource != "none" {
			t.Errorf("self-heal off must leave the target pool size unbound: %+v", decoded.Caps)
		}
	})

	t.Run("on-from-marker-counts-as-a-binding-cap", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedDoctorPool(t, stateDir, 15, 30, 15)
		if err := os.WriteFile(filepath.Join(stateDir, "proxy_self_heal"), []byte("on\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		out, err := runDoctorCapture(t)
		doctorWantExit(t, err, 2)
		for _, want := range []string{
			"Self-heal:        on",
			"Binding cap:      15 (target pool size)",
			"15 running, 15 cached but not running: 15 held by target pool size 15.",
			"The target pool size of 15 explains all 15 missing proxies.",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in output:\n%s", want, out)
			}
		}
	})

	t.Run("on-from-provider-control-state-counts", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedDoctorPool(t, stateDir, 15, 30, 15)
		writeDoctorJSON(t, filepath.Join(stateDir, "provider_state.json"), map[string]any{
			"version": 2,
			"values":  map[string]string{"proxy_self_heal": "on"},
		})

		out, err := runDoctorCapture(t)
		doctorWantExit(t, err, 2)
		if !strings.Contains(out, "Self-heal:        on") || !strings.Contains(out, "Binding cap:      15 (target pool size)") {
			t.Errorf("provider control state must enable self-heal:\n%s", out)
		}
	})
}

func TestProxyDoctor_OOMModeFromProviderProcessEnv(t *testing.T) {
	t.Run("shell-environment-is-ignored", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		stubDoctorProvider(t, stateDir, true, map[string]string{})
		seedDoctorPool(t, stateDir, 1, 1, 0)
		t.Setenv("URNETWORK_OOM_CAP", "on")
		writeDoctorJSON(t, filepath.Join(stateDir, "oom_cap.json"), map[string]any{"cap": 40})

		out, err := runDoctorCapture(t)
		if err != nil {
			t.Fatalf("proxy doctor failed: %v", err)
		}
		for _, want := range []string{
			"OOM cap:          40 (mode: shadow, provider default, not enforced)",
			"Binding cap:      no cap set",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in output:\n%s", want, out)
			}
		}
		if strings.Contains(out, "mode: on") {
			t.Errorf("the doctor's shell URNETWORK_OOM_CAP must be ignored:\n%s", out)
		}
	})

	t.Run("provider-environment-is-used", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		stubDoctorProvider(t, stateDir, true, map[string]string{"URNETWORK_OOM_CAP": "on"})
		t.Setenv("URNETWORK_OOM_CAP", "off")
		seedDoctorPool(t, stateDir, 40, 60, 0)
		writeDoctorJSON(t, filepath.Join(stateDir, "oom_cap.json"), map[string]any{"cap": 40})

		out, err := runDoctorCapture(t)
		doctorWantExit(t, err, 2)
		for _, want := range []string{
			"OOM cap:          40 (mode: on)",
			"Binding cap:      40 (OOM cap)",
			"40 running, 20 cached but not running: 20 held by OOM cap 40.",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in output:\n%s", want, out)
			}
		}
	})
}

func TestProxyDoctor_StaleOOMCapWarns(t *testing.T) {
	_, stateDir := setupDoctorFixtureHome(t)
	seedDoctorPool(t, stateDir, 1, 1, 0)
	fixed := proxyDoctorNow()
	setDoctorOOMMode(t, stateDir, "on")

	writeDoctorJSON(t, filepath.Join(stateDir, "oom_cap.json"), map[string]any{
		"cap":        40,
		"since_unix": fixed.Add(-8 * 24 * time.Hour).Unix(),
	})

	out, err := runDoctorCapture(t)
	doctorWantExit(t, err, 2)
	const wantWarning = "warning: OOM cap 40 has been standing for 8 days and relaxes only when the provider starts. Restart the provider, or run 'urnet-tools set oom-cap off' to clear it now."
	if !strings.Contains(out, wantWarning) {
		t.Errorf("missing %q in output:\n%s", wantWarning, out)
	}

	jsonOut, err := runDoctorCapture(t, "--json")
	doctorWantExit(t, err, 2)
	var decoded ProxyDoctorReport
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, jsonOut)
	}
	if len(decoded.Warnings) != 1 || decoded.Warnings[0] != strings.TrimPrefix(wantWarning, "warning: ") {
		t.Errorf("expected exactly the stale OOM cap warning, got %+v", decoded.Warnings)
	}

	// A cap younger than the threshold must not warn.
	writeDoctorJSON(t, filepath.Join(stateDir, "oom_cap.json"), map[string]any{
		"cap":        40,
		"since_unix": fixed.Add(-24 * time.Hour).Unix(),
	})
	out, err = runDoctorCapture(t)
	doctorWantExit(t, err, 2)
	if strings.Contains(out, "has been standing") || !strings.Contains(out, "OOM cap 40 is active") {
		t.Errorf("a 1-day-old OOM cap is active but not old:\n%s", out)
	}
}

func TestProxyDoctor_ProviderNotRunningMarksStartStale(t *testing.T) {
	_, stateDir := setupDoctorFixtureHome(t)
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version":    2,
		"started_at": "2026-12-06T20:00:00Z",
		"proxies":    map[string]any{},
	})

	stubDoctorProvider(t, stateDir, false, nil)
	out, err := runDoctorCapture(t)
	// A stopped provider is a local problem, so it exits 2 with a warning.
	doctorWantExit(t, err, 2)
	const wantStale = "Provider started: 2026-12-06T20:00:00Z (stale: provider not running)"
	if !strings.Contains(out, wantStale) {
		t.Errorf("missing %q in output:\n%s", wantStale, out)
	}

	jsonOut, err := runDoctorCapture(t, "--json")
	doctorWantExit(t, err, 2)
	var decoded ProxyDoctorReport
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, jsonOut)
	}
	if !decoded.ProviderStartStale || decoded.ProviderRunning == nil || *decoded.ProviderRunning {
		t.Errorf("stopped provider must be reported stale and not running: %+v", decoded)
	}

	// A running provider keeps the same start time as current.
	stubDoctorProvider(t, stateDir, true, nil)
	out, err = runDoctorCapture(t)
	doctorWantExit(t, err, 2) // no proxies are loaded, a local problem
	if !strings.Contains(out, "Provider started: 2026-12-06T20:00:00Z\n") || strings.Contains(out, "(stale") {
		t.Errorf("running provider start time must not be marked stale:\n%s", out)
	}
	jsonOut, err = runDoctorCapture(t, "--json")
	doctorWantExit(t, err, 2)
	decoded = ProxyDoctorReport{}
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, jsonOut)
	}
	if decoded.ProviderStartStale || decoded.ProviderRunning == nil || !*decoded.ProviderRunning {
		t.Errorf("running provider must be reported running and current: %+v", decoded)
	}
}

func TestProxyDoctor_TimeZoneLine(t *testing.T) {
	_, stateDir := setupDoctorFixtureHome(t)
	seedDoctorPool(t, stateDir, 1, 1, 0)

	out, err := runDoctorCapture(t)
	if err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}
	const wantZone = "Time zone:        Etc/UTC (log times are local to this zone)"
	if !strings.Contains(out, wantZone) {
		t.Errorf("missing %q in output:\n%s", wantZone, out)
	}

	proxyDoctorTimeZone = func() string { return "" }
	out, err = runDoctorCapture(t)
	if err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}
	if !strings.Contains(out, "Time zone:        zone unknown") {
		t.Errorf("missing unknown-zone line in output:\n%s", out)
	}
	if got := strings.Count(out, "Time zone:"); got != 1 {
		t.Errorf("expected exactly one time zone line, got %d:\n%s", got, out)
	}
}

func TestProxyDoctor_ExitCodesAndJSONWarnings(t *testing.T) {
	t.Run("healthy state exits 0 with no warnings", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedDoctorPool(t, stateDir, 1, 1, 0)

		textOut, err := runDoctorCapture(t)
		if got := doctorExitCode(err); got != 0 {
			t.Errorf("healthy proxy doctor must exit 0, got %d (err=%v)\n%s", got, err, textOut)
		}
		if len(doctorWarningLines(textOut)) != 0 {
			t.Errorf("healthy state must print no warnings:\n%s", textOut)
		}

		jsonOut, err := runDoctorCapture(t, "--json")
		if got := doctorExitCode(err); got != 0 {
			t.Errorf("healthy proxy doctor --json must exit 0, got %d (err=%v)", got, err)
		}
		var decoded ProxyDoctorReport
		if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
			t.Fatalf("invalid json output: %v\n%s", err, jsonOut)
		}
		if len(decoded.Warnings) != 0 {
			t.Errorf("healthy state must carry no json warnings, got %+v", decoded.Warnings)
		}
	})

	t.Run("warnings exit 2 in text and json with the same list", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedDoctorPool(t, stateDir, 2, 4, 0)
		if err := os.WriteFile(filepath.Join(stateDir, "proxy_trim"), []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		textOut, err := runDoctorCapture(t)
		if got := doctorExitCode(err); got != 2 {
			t.Fatalf("warning proxy doctor must exit 2, got %d (err=%v)\n%s", got, err, textOut)
		}
		if err != nil && err.Error() != "" {
			t.Errorf("the warning exit must not print an error message, got %q", err.Error())
		}

		jsonOut, err := runDoctorCapture(t, "--json")
		if got := doctorExitCode(err); got != 2 {
			t.Fatalf("warning proxy doctor --json must exit 2, got %d (err=%v)", got, err)
		}
		var decoded ProxyDoctorReport
		if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
			t.Fatalf("invalid json output: %v\n%s", err, jsonOut)
		}
		textWarnings := doctorWarningLines(textOut)
		if len(decoded.Warnings) == 0 || len(decoded.Warnings) != len(textWarnings) {
			t.Fatalf("json warnings %+v must match the text warning lines %+v", decoded.Warnings, textWarnings)
		}
		for i := range textWarnings {
			if decoded.Warnings[i] != textWarnings[i] {
				t.Errorf("warning %d: json %q != text %q", i, decoded.Warnings[i], textWarnings[i])
			}
		}
	})

	t.Run("unreadable state exits 1", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		if err := os.WriteFile(filepath.Join(stateDir, "proxy.state"), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := runDoctorCapture(t)
		if err == nil {
			t.Fatal("corrupt proxy.state must fail, got nil error")
		}
		if got := doctorExitCode(err); got != 1 {
			t.Errorf("unreadable state must exit 1, got %d (err=%v)", got, err)
		}
		if _, ok := err.(StatusBriefExit); ok {
			t.Errorf("unreadable state must not carry a scripted exit code: %v", err)
		}
	})
}

func TestProxyDoctor_WarningLinesSayWhatAndHowToFix(t *testing.T) {
	t.Run("running proxies below target pool size", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedDoctorPool(t, stateDir, 3, 3, 10)
		if err := os.WriteFile(filepath.Join(stateDir, "proxy_self_heal"), []byte("on\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		out, err := runDoctorCapture(t)
		if got := doctorExitCode(err); got != 2 {
			t.Fatalf("shortfall must exit 2, got %d (err=%v)\n%s", got, err, out)
		}
		wants := []string{
			"Only 3 of the 10 target URL proxies are running",
			"urnet-tools proxy add",
			"urnet-tools proxy add-source <url>",
		}
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in warning output:\n%s", want, out)
			}
		}
	})

	t.Run("memory cap active", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedDoctorPool(t, stateDir, 40, 40, 0)
		writeDoctorJSON(t, filepath.Join(stateDir, "provider_state.json"), map[string]any{
			"version": 2,
			"values":  map[string]string{"oom_cap": "on"},
		})
		writeDoctorJSON(t, filepath.Join(stateDir, "oom_cap.json"), map[string]any{"cap": 40})

		out, err := runDoctorCapture(t)
		if got := doctorExitCode(err); got != 2 {
			t.Fatalf("active OOM cap must exit 2, got %d (err=%v)\n%s", got, err, out)
		}
		for _, want := range []string{
			"OOM cap 40 is active",
			"urnet-tools set oom-cap off",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in warning output:\n%s", want, out)
			}
		}
	})

	t.Run("memory cap stale", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		fixed := proxyDoctorNow()
		setDoctorOOMMode(t, stateDir, "on")
		writeDoctorJSON(t, filepath.Join(stateDir, "oom_cap.json"), map[string]any{
			"cap":        40,
			"since_unix": fixed.Add(-8 * 24 * time.Hour).Unix(),
		})

		out, err := runDoctorCapture(t)
		if got := doctorExitCode(err); got != 2 {
			t.Fatalf("stale OOM cap must exit 2, got %d (err=%v)\n%s", got, err, out)
		}
		for _, want := range []string{
			"OOM cap 40 has been standing for 8 days",
			"Restart the provider",
			"urnet-tools set oom-cap off",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in warning output:\n%s", want, out)
			}
		}
	})

	t.Run("held by operator trim", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedDoctorPool(t, stateDir, 2, 4, 0)
		if err := os.WriteFile(filepath.Join(stateDir, "proxy_trim"), []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		out, err := runDoctorCapture(t)
		if got := doctorExitCode(err); got != 2 {
			t.Fatalf("held proxies must exit 2, got %d (err=%v)\n%s", got, err, out)
		}
		for _, want := range []string{
			"2 proxies are held back by the operator trim cap of 2",
			"urnet-tools proxy trim off",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in warning output:\n%s", want, out)
			}
		}
	})

	t.Run("recorded shed placeholder", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
			"version":    2,
			"started_at": "2026-12-06T20:00:00Z",
			"proxies": map[string]any{
				"203.0.113.50:1080": map[string]any{
					"id":                1,
					"health":            "",
					"source":            "url",
					"last_launch_error": "shed by trim cap 5",
				},
			},
		})
		writeDoctorJSON(t, filepath.Join(stateDir, "proxy_url.json"), map[string]any{
			"cache": map[string]any{
				"203.0.113.50:1080": map[string]any{"probe_ok": true},
			},
		})

		out, err := runDoctorCapture(t)
		if got := doctorExitCode(err); got != 2 {
			t.Fatalf("shed proxy must exit 2, got %d (err=%v)\n%s", got, err, out)
		}
		for _, want := range []string{
			"[held]",
			"Shed by trim cap 5.",
			"1 proxy is held or shed",
			"urnet-tools proxy trim off",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in warning output:\n%s", want, out)
			}
		}
	})

	t.Run("corrupt cap file", func(t *testing.T) {
		_, stateDir := setupDoctorFixtureHome(t)
		seedDoctorPool(t, stateDir, 1, 1, 0)
		if err := os.WriteFile(filepath.Join(stateDir, "oom_cap.json"), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}

		out, err := runDoctorCapture(t)
		if got := doctorExitCode(err); got != 2 {
			t.Fatalf("corrupt cap file must exit 2, got %d (err=%v)\n%s", got, err, out)
		}
		for _, want := range []string{
			"Cannot read oom_cap.json",
			"delete",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in warning output:\n%s", want, out)
			}
		}
	})
}

func TestProxyDoctor_DockerExitCodeIsPreserved(t *testing.T) {
	if got := dockerProxyDoctorErr(nil); got != nil {
		t.Errorf("nil error must stay nil, got %v", got)
	}
	if got := doctorExitCode(dockerProxyDoctorErr(fakeExitError{code: 2})); got != 2 {
		t.Errorf("docker exec exit 2 must map to doctor exit 2, got %d", got)
	}
	plain := fmt.Errorf("docker not reachable")
	if got := dockerProxyDoctorErr(plain); got != plain {
		t.Errorf("a non-exit error must pass through unchanged, got %v", got)
	}
}

type fakeExitError struct{ code int }

func (e fakeExitError) Error() string { return "exit status" }
func (e fakeExitError) ExitCode() int { return e.code }
