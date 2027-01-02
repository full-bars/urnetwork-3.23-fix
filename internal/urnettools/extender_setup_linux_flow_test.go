package urnettools

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// flowHost is a fake Linux host for the setup flow. The port holders are
// empty until the bind probe runs, as when the provider's retry takes a port
// in the middle of setup.
type flowHost struct {
	live         string
	tcp          string // ss users:(...) of tcp 443
	tcpOnProbe   string // set as tcp when the probe runs
	udp443       string
	udp4053      string
	udp53        string
	exe          map[int]string
	probeOutput  string
	ufwStatus    string
	mutations    []string
	elevatedArgs []string
}

func (h *flowHost) exec(name string, args ...string) ([]byte, error) {
	switch name {
	case "ss":
		if args[0] == "-tlnp" {
			if h.tcp == "" {
				return nil, nil
			}
			return []byte("LISTEN 0 4096 *:443 *:* " + h.tcp + "\n"), nil
		}
		out := ""
		if h.udp443 != "" {
			out += "UNCONN 0 0 *:443 *:* " + h.udp443 + "\n"
		}
		if h.udp4053 != "" {
			out += "UNCONN 0 0 *:4053 *:* " + h.udp4053 + "\n"
		}
		if h.udp53 != "" {
			out += "UNCONN 0 0 127.0.0.53%lo:53 *:* " + h.udp53 + "\n"
		}
		return []byte(out), nil
	case "sudo":
		if h.tcpOnProbe != "" {
			h.tcp = h.tcpOnProbe
		}
		if h.probeOutput != "" {
			return []byte(h.probeOutput), errors.New("exit 1")
		}
		return []byte("extender-bind-probe: proven\n"), nil
	case "sysctl":
		h.mutations = append(h.mutations, name)
		h.live = "443"
		return nil, nil
	case "ufw":
		if args[0] == "status" {
			if h.ufwStatus == "" {
				return []byte("ERROR: You need to be root"), errors.New("exit 1")
			}
			return []byte(h.ufwStatus), nil
		}
		h.mutations = append(h.mutations, "ufw "+args[1])
	}
	return nil, nil
}

func (h *flowHost) options(out *bytes.Buffer) ExtenderSetupOptions {
	return ExtenderSetupOptions{
		Platform: "linux", Stdout: out, Stderr: out,
		IsRoot: func() bool { return true },
		PortChecker: &PortChecker{Platform: "linux", ExecCmd: h.exec, ExePath: func(pid int) (string, error) {
			if path, ok := h.exe[pid]; ok {
				return path, nil
			}
			return "", os.ErrNotExist
		}},
		PlatformCfg: &SystemPlatformConfigurer{
			PlatformName: "linux", ExecCmd: h.exec,
			ReadFile: func(path string) ([]byte, error) {
				if path == "/proc/sys/net/ipv4/ip_unprivileged_port_start" {
					return []byte(h.live), nil
				}
				return nil, os.ErrNotExist
			},
			WriteFile:  func(string, []byte, os.FileMode) error { h.mutations = append(h.mutations, "write"); return nil },
			LookupPath: func(string) (string, error) { return "/usr/bin/sudo", nil },
		},
		FirewallMgr: &FirewallManager{Platform: "linux", ExecCmd: h.exec, LookPath: func(name string) (string, error) {
			if name == "ufw" {
				return name, nil
			}
			return "", os.ErrNotExist
		}},
	}
}

func flowProvider(t *testing.T) {
	t.Helper()
	old := setupDiscoverFn
	setupDiscoverFn = func() []Provider {
		// the provider restarted since discovery, so the PID is stale
		return []Provider{{Unit: "urnetwork.service", User: "provider", Binary: "/opt/ur/urnetwork", Running: true, PID: 100}}
	}
	t.Cleanup(func() { setupDiscoverFn = old })
}

const flowUfwOpen = "Status: active\n443/tcp ALLOW Anywhere\n443/udp ALLOW Anywhere\n4053/udp ALLOW Anywhere\n"

const flowOurs = `users:(("urnetwork",pid=200,fd=9))`

// A port this install's provider takes during setup is success, on every
// carrier. Any other holder is named with what to do.
func TestExtenderSetupPortTakenDuringSetup(t *testing.T) {
	flowProvider(t)
	for _, tc := range []struct {
		name, holder, exe string
		wantErr           bool
		want              string
	}{
		{"own provider", flowOurs, "/opt/ur/urnetwork", false, "tcp 443   working, in use by your provider"},
		{"own provider after an update", flowOurs, "/opt/ur/urnetwork (deleted)", false, "tcp 443   working, in use by your provider"},
		{"another program", `users:(("caddy",pid=200,fd=9))`, "/usr/bin/caddy", true, "Next: stop caddy (PID 200) or move it off tcp 443"},
		{"another install", flowOurs, "/home/other/urnetwork", true, "NOT working, used by urnetwork (PID 200)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			h := &flowHost{
				live: "1024", ufwStatus: flowUfwOpen, exe: map[int]string{200: tc.exe},
				tcpOnProbe:  tc.holder,
				probeOutput: "extender-bind-probe: failed: listen tcp :443: bind: address already in use",
			}
			opts := h.options(&out)
			opts.Yes = true
			err := RunExtenderSetup(opts)
			if (err != nil) != tc.wantErr || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("err=%v output:\n%s", err, out.String())
			}
		})
	}
}

func TestExtenderSetupUDPHolders(t *testing.T) {
	flowProvider(t)
	var out bytes.Buffer
	h := &flowHost{
		live: "1024", ufwStatus: flowUfwOpen,
		udp443:  flowOurs,
		udp4053: `users:(("dnsmasq",pid=88,fd=4))`,
		exe:     map[int]string{200: "/opt/ur/urnetwork", 88: "/usr/sbin/dnsmasq"},
	}
	opts := h.options(&out)
	opts.Yes = true
	if err := RunExtenderSetup(opts); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"udp 443   working, in use by your provider", "udp 4053  NOT working, used by dnsmasq (PID 88)", "Next: stop dnsmasq (PID 88) or move it off udp 4053"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q:\n%s", want, out.String())
		}
	}
}

// A caller without root cannot read ufw, so it must not list guessed rules:
// it elevates and leaves the one summary to the elevated run.
func TestExtenderSetupUnprivilegedPrintsNoPlan(t *testing.T) {
	flowProvider(t)
	oldTTY := stdinIsInteractiveOverride
	stdinIsInteractiveOverride = func() bool { return true }
	t.Cleanup(func() { stdinIsInteractiveOverride = oldTTY })
	var out bytes.Buffer
	h := &flowHost{live: "1024"}
	opts := h.options(&out)
	opts.IsRoot = func() bool { return false }
	opts.LookPath = func(string) (string, error) { return "/usr/bin/sudo", nil }
	opts.ElevateFunc = func(args []string) error { h.elevatedArgs = args; return nil }
	opts.Argv = []string{"extender", "setup"}
	if err := RunExtenderSetup(opts); err != nil {
		t.Fatal(err)
	}
	if h.elevatedArgs == nil || len(h.mutations) != 0 {
		t.Fatalf("args=%v mutations=%v", h.elevatedArgs, h.mutations)
	}
	for _, text := range []string{"ufw", "Extender setup will", "[y/N]"} {
		if strings.Contains(out.String(), text) {
			t.Fatalf("parent printed %q:\n%s", text, out.String())
		}
	}
}

func TestExtenderSetupDefaultRouteDryRunChangesNothing(t *testing.T) {
	flowProvider(t)
	var out bytes.Buffer
	h := &flowHost{live: "1024", ufwStatus: "Status: active\n"}
	opts := h.options(&out)
	opts.DryRun = true
	if err := RunExtenderSetup(opts); err != nil {
		t.Fatal(err)
	}
	if len(h.mutations) != 0 {
		t.Fatalf("mutations=%v", h.mutations)
	}
	for _, want := range []string{"port_start=443", "To undo:", "open tcp 443, udp 443, udp 4053 in the ufw firewall", "Commands it would run:"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q:\n%s", want, out.String())
		}
	}
}

// A route that cannot be planned stops setup before it asks anything.
func TestExtenderSetupPlanningRefusalAsksNothing(t *testing.T) {
	flowProvider(t)
	var out bytes.Buffer
	h := &flowHost{live: "1024", ufwStatus: "Status: active\n"}
	opts := h.options(&out)
	opts.Route = "capability"
	opts.ConfirmFunc = func() (bool, error) { t.Fatal("asked before planning"); return false, nil }
	opts.PlatformCfg.(*SystemPlatformConfigurer).Lstat = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	err := RunExtenderSetup(opts)
	if err == nil || !strings.Contains(err.Error(), "planning platform requirement") || len(h.mutations) != 0 {
		t.Fatalf("err=%v mutations=%v output:\n%s", err, h.mutations, out.String())
	}
}

// A command printed for a later hand run must not carry an approval the caller
// never gave: run at a terminal it has to show the changes and ask.
func TestExtenderSetupPrintedSudoCommandAddsNoApproval(t *testing.T) {
	flowProvider(t)
	oldTTY := stdinIsInteractiveOverride
	stdinIsInteractiveOverride = func() bool { return false }
	t.Cleanup(func() { stdinIsInteractiveOverride = oldTTY })
	for _, tc := range []struct {
		name    string
		argv    []string
		wantYes bool
	}{
		{"no approval given", []string{"extender", "setup"}, false},
		{"caller passed --yes", []string{"extender", "setup", "--yes"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			h := &flowHost{live: "1024"}
			opts := h.options(&out)
			opts.IsRoot = func() bool { return false }
			opts.LookPath = func(string) (string, error) { return "/usr/bin/sudo", nil }
			opts.Argv = tc.argv
			opts.Yes = tc.wantYes
			err := RunExtenderSetup(opts)
			if err == nil || !strings.Contains(err.Error(), "sudo ") || strings.Contains(err.Error(), "--yes") != tc.wantYes || len(h.mutations) != 0 {
				t.Fatalf("err=%v mutations=%v", err, h.mutations)
			}
		})
	}
}

// A firewalld query that fails without root says nothing about the rules, so a
// host that looks configured still has to be checked with root.
func TestExtenderSetupUnreadableFirewalldElevates(t *testing.T) {
	flowProvider(t)
	oldTTY := stdinIsInteractiveOverride
	stdinIsInteractiveOverride = func() bool { return true }
	t.Cleanup(func() { stdinIsInteractiveOverride = oldTTY })
	for _, tc := range []struct {
		name, state, query string
		stateErr           bool
		wantElevate        bool
	}{
		{"port query refused", "running", "Authorization failed.", false, true},
		{"state query refused", "Authorization failed.", "", true, true},
		{"firewalld stopped", "not running", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			h := &flowHost{live: "443"}
			opts := h.options(&out)
			opts.IsRoot = func() bool { return false }
			opts.LookPath = func(string) (string, error) { return "/usr/bin/sudo", nil }
			opts.ElevateFunc = func(args []string) error { h.elevatedArgs = args; return nil }
			opts.Argv = []string{"extender", "setup"}
			cfg := opts.PlatformCfg.(*SystemPlatformConfigurer)
			read := cfg.ReadFile
			cfg.ReadFile = func(path string) ([]byte, error) {
				if path == extenderSysctlDropin {
					return []byte(extenderSysctlContent), nil
				}
				return read(path)
			}
			opts.FirewallMgr = &FirewallManager{Platform: "linux",
				LookPath: func(name string) (string, error) {
					if name == "firewall-cmd" {
						return name, nil
					}
					return "", os.ErrNotExist
				},
				ExecCmd: func(_ string, args ...string) ([]byte, error) {
					switch args[0] {
					case "--state":
						if tc.stateErr {
							return []byte(tc.state), errors.New("exit 1")
						}
						return []byte(tc.state), nil
					case "--get-default-zone":
						return []byte("public\n"), nil
					}
					return []byte(tc.query), errors.New("exit 1")
				},
			}
			if err := RunExtenderSetup(opts); err != nil {
				t.Fatalf("err=%v output:\n%s", err, out.String())
			}
			if (h.elevatedArgs != nil) != tc.wantElevate || len(h.mutations) != 0 {
				t.Fatalf("args=%v mutations=%v output:\n%s", h.elevatedArgs, h.mutations, out.String())
			}

			out.Reset()
			opts.DryRun = true
			h.elevatedArgs = nil
			if err := RunExtenderSetup(opts); err != nil {
				t.Fatalf("dry run: %v", err)
			}
			if h.elevatedArgs != nil || strings.Contains(out.String(), "cannot be read without root, so its rules are not checked") != tc.wantElevate {
				t.Fatalf("dry run args=%v output:\n%s", h.elevatedArgs, out.String())
			}
		})
	}
}

// A normal user's PATH on Debian has no sbin directory. Setup must still find
// ufw and getcap there, or it reports no firewall and keeps a leftover
// capability.
func TestExtenderSetupFindsToolsInSbin(t *testing.T) {
	flowProvider(t)
	oldTTY := stdinIsInteractiveOverride
	stdinIsInteractiveOverride = func() bool { return true }
	t.Cleanup(func() { stdinIsInteractiveOverride = oldTTY })
	sbin := t.TempDir()
	for name, script := range map[string]string{
		"getcap": "#!/bin/sh\necho \"$1 cap_net_bind_service=ep\"\n",
		"ufw":    "#!/bin/sh\necho 'ERROR: You need to be root to run this script'\nexit 1\n",
	} {
		if err := os.WriteFile(filepath.Join(sbin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldDirs := toolSbinDirs
	toolSbinDirs = []string{sbin}
	t.Cleanup(func() { toolSbinDirs = oldDirs })
	t.Setenv("PATH", t.TempDir())

	fw := DefaultFirewallManager("linux")
	if status := fw.Detect(); status.Kind != FirewallUFW {
		t.Fatalf("firewall kind = %s, want ufw", status.Kind)
	}

	var out bytes.Buffer
	h := &flowHost{live: "443"}
	opts := h.options(&out)
	cfg := NewSystemPlatformConfigurer("linux")
	cfg.ReadDir = nil
	cfg.ReadFile = func(path string) ([]byte, error) {
		switch path {
		case extenderSysctlDropin:
			return []byte(extenderSysctlContent), nil
		case "/proc/sys/net/ipv4/ip_unprivileged_port_start":
			return []byte("443"), nil
		}
		return nil, os.ErrNotExist
	}
	opts.PlatformCfg = cfg
	opts.FirewallMgr = fw
	opts.DryRun = true
	opts.IsRoot = func() bool { return false }
	if err := RunExtenderSetup(opts); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"remove the old special permission on /opt/ur/urnetwork", "in the ufw firewall"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q:\n%s", want, out.String())
		}
	}
}

// --udp53 asks for a fourth port, so the result has to say who holds it and
// that its firewall rule is left to the operator.
func TestExtenderSetupUDP53Result(t *testing.T) {
	flowProvider(t)
	const note = "Setup adds no firewall rule for udp 53"
	for _, tc := range []struct {
		name, holder string
		udp53        bool
		want         []string
	}{
		{"free", "", true, []string{"udp 53    free, your provider has not opened it yet", note}},
		{"local resolver", `users:(("systemd-resolve",pid=88,fd=4))`, true, []string{"udp 53    NOT working, used by systemd-resolve (PID 88)", "Next: move systemd-resolve (PID 88) off udp 53", note}},
		{"own provider", flowOurs, true, []string{"udp 53    working, in use by your provider", note}},
		{"not asked for", `users:(("systemd-resolve",pid=88,fd=4))`, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			h := &flowHost{live: "53", ufwStatus: flowUfwOpen, udp53: tc.holder, exe: map[int]string{200: "/opt/ur/urnetwork", 88: "/usr/lib/systemd/systemd-resolved"}}
			opts := h.options(&out)
			opts.UDP53 = tc.udp53
			cfg := opts.PlatformCfg.(*SystemPlatformConfigurer)
			read := cfg.ReadFile
			cfg.ReadFile = func(path string) ([]byte, error) {
				if path == extenderSysctlDropin {
					return []byte("net.ipv4.ip_unprivileged_port_start=53\n"), nil
				}
				return read(path)
			}
			if err := RunExtenderSetup(opts); err != nil {
				t.Fatalf("err=%v output:\n%s", err, out.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("missing %q:\n%s", want, out.String())
				}
			}
			if !tc.udp53 && strings.Contains(out.String(), "udp 53") {
				t.Fatalf("udp 53 shown without --udp53:\n%s", out.String())
			}
		})
	}
}
