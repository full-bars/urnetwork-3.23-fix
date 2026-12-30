package urnettools

import (
	"strings"
	"testing"
)

// The release help pages must match what the commands do now: diag is light
// by default with --profile and --share, proxy doctor has its own page with
// its flags and exit codes, and the root menu lists both accurately.

func TestDiagHelpDescribesLightDefaultAndFlags(t *testing.T) {
	out := captureStderr(t, func() {
		if err := Run([]string{"diag", "--help"}); err != nil {
			t.Fatalf("diag --help = %v, want nil", err)
		}
	})
	for _, want := range []string{"--profile", "--share", "light", "no CPU profile"} {
		if !strings.Contains(out, want) {
			t.Errorf("diag --help missing %q:\n%s", want, out)
		}
	}
	for _, stale := range []string{"takes no flags", "takes no flags or arguments", "Capture memory and CPU profiles"} {
		if strings.Contains(out, stale) {
			t.Errorf("diag --help still says %q:\n%s", stale, out)
		}
	}
}

func TestRootHelpMenuListsDoctorAndAccurateDiagLine(t *testing.T) {
	out := captureStderr(t, func() {
		if err := Run([]string{"--help"}); err != nil {
			t.Fatalf("root --help = %v, want nil", err)
		}
	})
	for _, want := range []string{"proxy doctor", "Capture a diagnostic bundle"} {
		if !strings.Contains(out, want) {
			t.Errorf("root help missing %q:\n%s", want, out)
		}
	}
	for _, stale := range []string{"Capture heap, goroutine, and CPU profiles", "Capture heap, goroutine and CPU profiles"} {
		if strings.Contains(out, stale) {
			t.Errorf("root help still says %q:\n%s", stale, out)
		}
	}
	if !helpMenuMentions("proxy doctor") {
		t.Error("rootHelpMenu has no proxy doctor entry")
	}
}

func TestProxyDoctorHelpPageHasFlagsAndExitCodes(t *testing.T) {
	for _, args := range [][]string{
		{"proxy", "doctor", "--help"},
		{"proxy", "doctor", "-h"},
		{"proxy", "--unit", "urnetwork-native.service", "doctor", "--help"},
	} {
		out := captureStderr(t, func() {
			if err := Run(args); err != nil {
				t.Fatalf("Run(%v) = %v, want nil", args, err)
			}
		})
		if line := firstUsageLine(out); !strings.Contains(line, "proxy doctor") {
			t.Errorf("Run(%v) Usage line = %q, want proxy doctor:\n%s", args, line, out)
		}
		for _, want := range []string{"--json", "-j", "--dry-run", "--test-all", "Exit codes", "--unit", "--state-dir"} {
			if !strings.Contains(out, want) {
				t.Errorf("Run(%v) help missing %q:\n%s", args, want, out)
			}
		}
		for _, want := range []string{"0  no warnings", "1  the state could not be read", "2  warnings"} {
			if !strings.Contains(out, want) {
				t.Errorf("Run(%v) help missing exit code line %q:\n%s", args, want, out)
			}
		}
		if strings.Contains(out, "Usage: urnet-tools proxy <subcommand>") {
			t.Errorf("Run(%v) printed the generic proxy help instead of the doctor page:\n%s", args, out)
		}
	}
}

func TestExtenderCompletionOffersActions(t *testing.T) {
	out := captureStderr(t, func() {
		if err := Run([]string{"__complete", "extender", ""}); err != nil {
			t.Fatalf("__complete extender = %v, want nil", err)
		}
	})
	for _, want := range []string{"status", "about", "setup", "on", "off"} {
		if !strings.Contains(out, want+"\n") && !strings.Contains(out, want+"	") {
			t.Errorf("__complete extender missing %q:\n%s", want, out)
		}
	}
}

func TestProxyAndSetCompletionOffersCandidates(t *testing.T) {
	proxyOut := captureStderr(t, func() {
		if err := Run([]string{"__complete", "proxy", ""}); err != nil {
			t.Fatalf("__complete proxy = %v, want nil", err)
		}
	})
	for _, want := range []string{"add", "doctor", "scan", "audit"} {
		if !strings.Contains(proxyOut, want+"\n") {
			t.Errorf("__complete proxy missing %q:\n%s", want, proxyOut)
		}
	}
	setOut := captureStderr(t, func() {
		if err := Run([]string{"__complete", "set", ""}); err != nil {
			t.Fatalf("__complete set = %v, want nil", err)
		}
	})
	for _, want := range []string{"log-level", "dns-backup", "send-window-growth", "send-window-peer-limit", "identity-self-heal", "extender-camouflage", "extender-seed-mirrors"} {
		if !strings.Contains(setOut, want+"\n") {
			t.Errorf("__complete set missing %q:\n%s", want, setOut)
		}
	}
	walletOut := captureStderr(t, func() {
		if err := Run([]string{"__complete", "fleet", "wallet", ""}); err != nil {
			t.Fatalf("__complete fleet wallet = %v, want nil", err)
		}
	})
	for _, want := range []string{"status", "set", "check", "clear"} {
		if !strings.Contains(walletOut, want+"	") {
			t.Errorf("__complete fleet wallet missing %q:\n%s", want, walletOut)
		}
	}
}

func TestSetHelpListsReleaseKeys(t *testing.T) {
	out := captureStderr(t, func() {
		if err := Run([]string{"set", "help"}); err != nil {
			t.Fatalf("set help = %v, want nil", err)
		}
	})
	for _, key := range []string{
		"log-level", "dns-backup", "send-window-growth", "send-window-peer-limit",
		"identity-self-heal", "extender-camouflage", "extender-seed-mirrors",
	} {
		if !strings.Contains(out, key) {
			t.Errorf("set help missing %s:\n%s", key, out)
		}
	}
}

func TestDockerHelpListsDoctorAndDiagLight(t *testing.T) {
	rootOut := captureStderr(t, func() {
		if err := RunDocker([]string{"--help"}); err != nil {
			t.Fatalf("urnet-docker --help = %v, want nil", err)
		}
	})
	if !strings.Contains(rootOut, "proxy doctor") {
		t.Errorf("urnet-docker root help missing proxy doctor:\n%s", rootOut)
	}
	if !strings.Contains(rootOut, "diag") || !strings.Contains(rootOut, "light") {
		t.Errorf("urnet-docker root help diag line is not the light capture:\n%s", rootOut)
	}
	doctorOut := captureStderr(t, func() {
		if err := RunDocker([]string{"proxy", "doctor", "--help"}); err != nil {
			t.Fatalf("urnet-docker proxy doctor --help = %v, want nil", err)
		}
	})
	for _, want := range []string{"--json", "--dry-run", "Exit code 0", "1 means", "2 means"} {
		if !strings.Contains(doctorOut, want) {
			t.Errorf("urnet-docker proxy doctor help missing %q:\n%s", want, doctorOut)
		}
	}
	diagOut := captureStderr(t, func() {
		if err := RunDocker([]string{"diag", "--help"}); err != nil {
			t.Fatalf("urnet-docker diag --help = %v, want nil", err)
		}
	})
	for _, want := range []string{"light by default", "--profile", "--share"} {
		if !strings.Contains(diagOut, want) {
			t.Errorf("urnet-docker diag help missing %q:\n%s", want, diagOut)
		}
	}
	topOut := captureStderr(t, func() {
		if err := RunDocker([]string{"top", "--help"}); err != nil {
			t.Fatalf("urnet-docker top --help = %v, want nil", err)
		}
	})
	for _, want := range []string{"--interval", "--style", "--theme"} {
		if !strings.Contains(topOut, want) {
			t.Errorf("urnet-docker top help missing %q:\n%s", want, topOut)
		}
	}
	snOut := captureStderr(t, func() {
		if err := RunDocker([]string{"sn-status", "--help"}); err != nil {
			t.Fatalf("urnet-docker sn-status --help = %v, want nil", err)
		}
	})
	if !strings.Contains(snOut, "--json") || !strings.Contains(snOut, "-j") {
		t.Errorf("urnet-docker sn-status help missing the JSON flag:\n%s", snOut)
	}
}

func TestExtenderHelpMentionsRouterPortMapping(t *testing.T) {
	cmd := newExtenderCmd()
	if !strings.Contains(cmd.Long, "router port mapping") {
		t.Errorf("extender help does not mention the router port mapping row:\n%s", cmd.Long)
	}
	if !strings.Contains(extenderAboutText, "--no-port-mapping") || !strings.Contains(extenderAboutText, "Port mapping") {
		t.Errorf("extender about does not explain router port mapping:\n%s", extenderAboutText)
	}
}
