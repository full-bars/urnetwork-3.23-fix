package urnettools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// optimize runs against a stub sysctl and a temporary sysctl.d, so it never
// reads or changes the host's kernel settings.
func runOptimizeLinux(t *testing.T, live map[string]string, files map[string]string) (conf, calls string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	root := t.TempDir()
	etc, vendor, values := filepath.Join(root, "etc"), filepath.Join(root, "usr"), filepath.Join(root, "live")
	for _, d := range []string{etc, vendor, values, filepath.Join(root, "bin")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range live {
		if err := os.WriteFile(filepath.Join(values, k), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stub := `#!/bin/sh
if [ "$1" = -n ]; then
    if [ -f "$LIVE/$2" ]; then cat "$LIVE/$2"; else echo 1; fi
else
    echo "$2" >> "$LIVE/../calls"
fi
`
	if err := os.WriteFile(filepath.Join(root, "bin", "sysctl"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LIVE", values)
	t.Setenv("PATH", filepath.Join(root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))

	oldConf, oldAll, oldAdmin, oldEtc := linuxSysctlConfPath, linuxSysctlDirs, linuxSysctlAdminDirs, linuxSysctlEtcConf
	t.Cleanup(func() {
		linuxSysctlConfPath, linuxSysctlDirs, linuxSysctlAdminDirs, linuxSysctlEtcConf = oldConf, oldAll, oldAdmin, oldEtc
	})
	linuxSysctlConfPath = filepath.Join(etc, "99-urnetwork.conf")
	linuxSysctlDirs, linuxSysctlAdminDirs = []string{etc, vendor}, []string{etc}
	linuxSysctlEtcConf = filepath.Join(root, "sysctl.conf")

	if err := optimizeLinux(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(linuxSysctlConfPath)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := os.ReadFile(filepath.Join(root, "calls"))
	return string(b), "\n" + string(c)
}

func mustContain(t *testing.T, text string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains(text, "\n"+l+"\n") {
			t.Errorf("missing line %q in:\n%s", l, text)
		}
	}
}

func mustNotSet(t *testing.T, text string, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if strings.Contains(text, "\n"+k+" =") || strings.Contains(text, "\n"+k+"=") {
			t.Errorf("%s must not be set in:\n%s", k, text)
		}
	}
}

func TestOptimizeKeepsHigherValueFromEarlierSortingFile(t *testing.T) {
	// The live value is already lowered, as on a host an older optimize ran on.
	conf, calls := runOptimizeLinux(t,
		map[string]string{"net.netfilter.nf_conntrack_max": "262144"},
		map[string]string{"etc/99-network.conf": "# operator\nnet.netfilter.nf_conntrack_max=8388608\n"})
	mustNotSet(t, conf, "net.netfilter.nf_conntrack_max")
	mustContain(t, calls, "net.netfilter.nf_conntrack_max=8388608")
}

func TestOptimizeKeepsHigherLiveValue(t *testing.T) {
	const huge = "9223372036854775807"
	conf, calls := runOptimizeLinux(t,
		map[string]string{"fs.file-max": huge, "net.netfilter.nf_conntrack_max": "8388608"}, nil)
	mustContain(t, conf, "fs.file-max = "+huge, "net.netfilter.nf_conntrack_max = 8388608")
	mustContain(t, calls, "fs.file-max="+huge, "net.netfilter.nf_conntrack_max=8388608")
}

func TestOptimizeRaisesLowValuesAndIgnoresVendorTimeouts(t *testing.T) {
	conf, _ := runOptimizeLinux(t,
		map[string]string{"net.core.rmem_max": "212992", "net.ipv4.ip_local_port_range": "32768\t60999"},
		map[string]string{"usr/50-default.conf": "net.core.rmem_max=212992\nnet.ipv4.tcp_fin_timeout=60\n"})
	mustContain(t, conf, "net.core.rmem_max = 134217728", "net.ipv4.ip_local_port_range = 10240 65535", "net.ipv4.tcp_fin_timeout = 15")
}

func TestOptimizeLeavesAdminTimeoutsAndPortRange(t *testing.T) {
	conf, calls := runOptimizeLinux(t,
		map[string]string{"net.ipv4.ip_local_port_range": "20000\t30000"},
		map[string]string{
			"etc/10-mine.conf": "net.ipv4.ip_local_port_range = 20000 30000\n",
			"sysctl.conf":      "net.ipv4.tcp_fin_timeout=30\n",
		})
	mustNotSet(t, conf, "net.ipv4.ip_local_port_range", "net.ipv4.tcp_fin_timeout")
	if strings.Contains(calls, "ip_local_port_range") || strings.Contains(calls, "tcp_fin_timeout") {
		t.Errorf("admin settings were applied over:%s", calls)
	}
}

func TestOptimizeNeverNarrowsPortRange(t *testing.T) {
	conf, _ := runOptimizeLinux(t, map[string]string{"net.ipv4.ip_local_port_range": "1024\t65535"}, nil)
	mustContain(t, conf, "net.ipv4.ip_local_port_range = 1024 65535")
}

// The installer script writes keys this command does not. A rewrite keeps them.
func TestOptimizeKeepsKeysAlreadyInItsFile(t *testing.T) {
	conf, _ := runOptimizeLinux(t, nil,
		map[string]string{"etc/99-urnetwork.conf": "fs.inotify.max_user_watches = 524288\nnet.ipv4.tcp_congestion_control = bbr\n"})
	mustContain(t, conf, "fs.inotify.max_user_watches = 524288", "net.ipv4.tcp_congestion_control = bbr")
}

func TestDarwinValueNeverLowers(t *testing.T) {
	for _, c := range []struct{ key, current, target, want string }{
		{"kern.maxfiles", "500000", "200000", "500000"},
		{"kern.maxfiles", "12288", "200000", "200000"},
		{"net.inet.ip.portrange.first", "1", "1024", "1"},
		{"net.inet.ip.portrange.first", "49152", "1024", "1024"},
		{"net.inet.tcp.msl", "1000", "2000", "1000"},
		{"net.inet.tcp.msl", "15000", "2000", "2000"},
	} {
		if got := darwinValue(c.key, c.current, c.target); got != c.want {
			t.Errorf("darwinValue(%s, %s, %s) = %s, want %s", c.key, c.current, c.target, got, c.want)
		}
	}
}
