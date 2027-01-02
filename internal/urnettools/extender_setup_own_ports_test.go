package urnettools

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// A running extender holds its own ports, so a second setup must not report
// them as taken. A holder that is another process is still reported.
func TestExtenderSetupOwnUDPPortsAreNotWarned(t *testing.T) {
	oldDiscover := setupDiscoverFn
	defer func() { setupDiscoverFn = oldDiscover }()
	setupDiscoverFn = func() []Provider {
		return []Provider{{Unit: "urnetwork.service", User: "provider", Binary: "/opt/bin/urnetwork", Running: true, PID: 100}}
	}
	for _, tc := range []struct {
		name, udp    string
		root         bool
		want, absent []string
	}{
		{
			name:   "own provider by pid",
			udp:    `users:(("urnetwork",pid=100,fd=7))`,
			root:   true,
			want:   []string{"udp 443   working, in use by your provider", "udp 4053  working, in use by your provider"},
			absent: []string{"NOT working"},
		},
		{
			name: "another program",
			udp:  `users:(("quic-server",pid=8910,fd=7))`,
			root: true,
			want: []string{"udp 443   NOT working, used by quic-server (PID 8910)", "stop quic-server (PID 8910) or move it off udp 4053"},
		},
		{
			name:   "holder hidden from this user",
			udp:    "",
			want:   []string{"udp 443   in use by a program this user cannot see"},
			absent: []string{"NOT working"},
		},
		{
			name: "root sees no name",
			udp:  "",
			root: true,
			want: []string{"udp 443   NOT working, used by another process"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker := &PortChecker{Platform: "linux", ExecCmd: func(_ string, args ...string) ([]byte, error) {
				if args[0] == "-ulnp" {
					return []byte("UNCONN 0 0 *:443 *:* " + tc.udp + "\nUNCONN 0 0 *:4053 *:* " + tc.udp + "\n"), nil
				}
				return nil, nil
			}}
			var stdout, stderr bytes.Buffer
			// The route is irrelevant here: only the port warnings are read.
			_ = RunExtenderSetup(ExtenderSetupOptions{
				Platform: "linux", PortChecker: checker, Yes: true, NonInteractive: true, Route: "skip",
				IsRoot:      func() bool { return tc.root },
				PlatformCfg: &mockPlatformConfigurer{platform: "linux", configured: true},
				FirewallMgr: &FirewallManager{Platform: "linux", LookPath: func(string) (string, error) { return "", errors.New("missing") }},
				ElevateFunc: func([]string) error { return nil },
				LookPath:    func(string) (string, error) { return "/usr/bin/sudo", nil },
				Stdout:      &stdout, Stderr: &stderr,
			})
			for _, s := range tc.want {
				if !strings.Contains(stdout.String(), s) {
					t.Errorf("output lacks %q:\n%s", s, stdout.String())
				}
			}
			for _, s := range tc.absent {
				if strings.Contains(stdout.String(), s) {
					t.Errorf("output has %q:\n%s", s, stdout.String())
				}
			}
		})
	}
}
