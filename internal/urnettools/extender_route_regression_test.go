package urnettools

import (
	"bytes"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestExtenderRouteExistingCapabilityAndSkip(t *testing.T) {
	old := setupDiscoverFn
	setupDiscoverFn = func() []Provider { return []Provider{{Binary: "/provider", User: "provider"}} }
	defer func() { setupDiscoverFn = old }()
	for _, route := range []string{"capability", "skip"} {
		t.Run(route, func(t *testing.T) {
			var out bytes.Buffer
			mutations := 0
			execFake := func(name string, args ...string) ([]byte, error) {
				switch name {
				case "getcap":
					return []byte("/provider cap_net_bind_service=ep"), nil
				case "sysctl", "setcap":
					mutations++
				}
				return nil, nil
			}
			cfg := &SystemPlatformConfigurer{PlatformName: "linux", ExecCmd: execFake, ReadFile: func(string) ([]byte, error) { return []byte("1234"), nil }}
			err := RunExtenderSetup(ExtenderSetupOptions{Platform: "linux", Route: route, Yes: true, NonInteractive: true, IsRoot: func() bool { return true }, Stdout: &out, PlatformCfg: cfg, PortChecker: &PortChecker{Platform: "linux", ExecCmd: execFake}, FirewallMgr: &FirewallManager{Platform: "linux", LookPath: func(string) (string, error) { return "", os.ErrNotExist }, ExecCmd: execFake}})
			if err != nil || mutations != 0 {
				t.Fatalf("route=%s err=%v mutations=%d output=%s", route, err, mutations, out.String())
			}
			if route == "capability" && !strings.Contains(out.String(), "already configured") {
				t.Fatalf("capability should be idempotent: %s", out.String())
			}
			if route == "skip" && !strings.Contains(out.String(), "skipped") {
				t.Fatalf("skip not reported: %s", out.String())
			}
		})
	}
}

func TestExtenderCapabilityRemovalIsPartOfTheOneStep(t *testing.T) {
	old := setupDiscoverFn
	setupDiscoverFn = func() []Provider { return []Provider{{Binary: "/provider", User: "provider", Running: true}} }
	defer func() { setupDiscoverFn = old }()
	for _, tc := range []struct {
		name, caps   string
		yes, consent bool
		wantRemoved  bool
		wantOutput   string
	}{
		{"yes removes without asking", "/provider cap_net_bind_service=ep", true, false, true, "remove the old special permission on /provider"},
		{"accepted", "/provider cap_net_bind_service=ep", false, true, true, "Nothing was restarted"},
		{"declined", "/provider cap_net_bind_service=ep", false, false, false, "remove the old special permission"},
		{"other capability preserved", "/provider cap_net_bind_service,cap_net_admin=ep", true, false, false, "other file capabilities too"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			removed, asked := 0, 0
			execFake := func(name string, args ...string) ([]byte, error) {
				switch name {
				case "getcap":
					return []byte(tc.caps), nil
				case "setcap":
					if !reflect.DeepEqual(args, []string{"-r", "/provider"}) {
						t.Fatalf("unexpected removal %v", args)
					}
					removed++
				}
				return nil, nil
			}
			// the port setting is already in place: only the leftover differs
			cfg := &SystemPlatformConfigurer{PlatformName: "linux", ExecCmd: execFake, ReadFile: func(path string) ([]byte, error) {
				if path == "/proc/sys/net/ipv4/ip_unprivileged_port_start" {
					return []byte("443"), nil
				}
				if path == extenderSysctlDropin {
					return []byte(extenderSysctlContent), nil
				}
				return nil, os.ErrNotExist
			}}
			err := RunExtenderSetup(ExtenderSetupOptions{
				Platform: "linux", Yes: tc.yes, IsRoot: func() bool { return true }, Stdout: &out, Stderr: &out,
				ConfirmFunc: func() (bool, error) { asked++; return tc.consent, nil },
				PlatformCfg: cfg, PortChecker: &PortChecker{Platform: "linux", ExecCmd: execFake},
				FirewallMgr: &FirewallManager{Platform: "linux", LookPath: func(string) (string, error) { return "", os.ErrNotExist }, ExecCmd: execFake},
			})
			if (removed == 1) != tc.wantRemoved {
				t.Fatalf("removed=%d err=%v output=%s", removed, err, out.String())
			}
			if tc.yes && asked != 0 || asked > 1 {
				t.Fatalf("asked %d times", asked)
			}
			if !strings.Contains(out.String(), tc.wantOutput) {
				t.Fatalf("missing %q: %s", tc.wantOutput, out.String())
			}
		})
	}
}

func TestExtenderCapabilityRemovalInspectionFailure(t *testing.T) {
	plan := linuxSetupPlan{}
	planCapabilityRemoval(linuxSetupRun{
		cfg:     &SystemPlatformConfigurer{ExecCmd: func(string, ...string) ([]byte, error) { return nil, errors.New("unavailable") }},
		targets: []Provider{{Binary: "/provider"}},
	}, &plan)
	if len(plan.removeCaps) != 0 || len(plan.notes) != 1 || !strings.Contains(plan.notes[0], "Could not read") {
		t.Fatalf("plan=%+v", plan)
	}
}

func TestExtenderRouteSysctlWithExistingCapability(t *testing.T) {
	old := setupDiscoverFn
	setupDiscoverFn = func() []Provider { return []Provider{{Binary: "/provider", User: "provider"}} }
	defer func() { setupDiscoverFn = old }()
	live := "1024"
	wrote := false
	execFake := func(name string, args ...string) ([]byte, error) {
		switch name {
		case "getcap":
			return []byte("/provider cap_net_bind_service=ep"), nil
		case "sysctl":
			live = "443"
		}
		return nil, nil
	}
	cfg := &SystemPlatformConfigurer{PlatformName: "linux", ExecCmd: execFake, ReadFile: func(path string) ([]byte, error) {
		if path == "/proc/sys/net/ipv4/ip_unprivileged_port_start" {
			return []byte(live), nil
		}
		return nil, os.ErrNotExist
	}, WriteFile: func(string, []byte, os.FileMode) error { wrote = true; return nil }}
	var out bytes.Buffer
	err := RunExtenderSetup(ExtenderSetupOptions{Platform: "linux", Route: "sysctl", Yes: true, NonInteractive: true, IsRoot: func() bool { return true }, Stdout: &out, PlatformCfg: cfg, PortChecker: &PortChecker{Platform: "linux", ExecCmd: execFake}, FirewallMgr: &FirewallManager{Platform: "linux", LookPath: func(string) (string, error) { return "", os.ErrNotExist }, ExecCmd: execFake}})
	if err != nil {
		t.Fatal(err)
	}
	if !wrote || !strings.Contains(out.String(), "remove the old special permission on /provider") {
		t.Fatalf("expected sysctl write and capability removal; wrote=%v output=%s", wrote, out.String())
	}
}
