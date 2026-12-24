package urnettools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestShareReplacesOtherSpellingsOfAServerAddress(t *testing.T) {
	repl := map[string]string{"2001:db8::1": "server-ip-1"}
	diagAddAddressSpellings(repl, "a 2001:DB8::1 b [2001:0db8:0000:0000:0000:0000:0000:0001]:443 at 10:11:12", nil)
	for _, spelling := range []string{"2001:DB8::1", "2001:0db8:0000:0000:0000:0000:0000:0001"} {
		if repl[spelling] != "server-ip-1" {
			t.Errorf("%s has no stand-in", spelling)
		}
	}
	if len(repl) != 3 {
		t.Errorf("unexpected entries: %v", repl)
	}
}

func TestAnswerAgeNamesOldAnswersBesideAFreshOne(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	p := &ProxyDoctorPlatform{OldestAnswerAt: now.Add(-5 * time.Hour).Format(time.RFC3339), NewestAnswerAt: now.Format(time.RFC3339)}
	if got := doctorAnswerAge(p, now.Format(time.RFC3339)); !strings.Contains(got, "old") {
		t.Errorf("no age named: %q", got)
	}
}

func TestOOMCapShadowDoesNotOverrideOn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"), []byte(`{"oom_cap":"shadow"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if mode, source := resolveDoctorOOMCapMode(dir, map[string]string{"URNETWORK_OOM_CAP": "on"}); mode != "on" {
		t.Errorf("mode %s from %s, want on", mode, source)
	}
}

func TestUppercaseReleaseCandidatesOrderByNumber(t *testing.T) {
	if !isDowngrade("v3.23.0-fix.36.0-RC10", "v3.23.0-fix.36.0-RC9") {
		t.Error("RC9 after RC10 is not seen as a downgrade")
	}
}

func TestRootUninstallRemovesOnlyMarkedSystemUnits(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("--system is a systemd install")
	}
	units, requests := t.TempDir(), filepath.Join(t.TempDir(), "requests")
	if err := os.Mkdir(requests, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, text string) {
		if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	marked := systemUnitMarker + ".\n"
	write(filepath.Join(units, "urnetwork.service"), marked+"User=op\n")
	write(filepath.Join(units, "urnetwork-restart.path"), marked+"PathChanged="+filepath.Join(requests, "restart")+"\n")
	write(filepath.Join(units, "urnetwork-restart.service"), marked)
	write(filepath.Join(units, "urnetwork-mine.path"), "[Path]\n")
	write(filepath.Join(requests, "restart"), "")
	prevDir, prevEUID, prevExec := systemUnitDir, systemServiceEUID, systemUninstallRun
	systemUnitDir, systemServiceEUID = units, func() int { return 0 }
	systemUninstallRun = func(time.Duration, string, ...string) ([]byte, error) { return nil, nil }
	t.Cleanup(func() {
		systemUnitDir, systemServiceEUID, systemUninstallRun = prevDir, prevEUID, prevExec
		systemServiceRemoved = false
	})
	removeRootSystemService(Provider{Unit: systemServiceUnit, User: "op"})
	left, _ := filepath.Glob(filepath.Join(units, "*"))
	if len(left) != 1 || filepath.Base(left[0]) != "urnetwork-mine.path" {
		t.Errorf("left over: %v", left)
	}
	if _, err := os.Stat(requests); !os.IsNotExist(err) {
		t.Errorf("request directory left: %v", err)
	}
}
