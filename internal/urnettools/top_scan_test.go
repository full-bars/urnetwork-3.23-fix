package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

func TestTopScanKeySendsCommand(t *testing.T) {
	prev := sendTopScanRequest
	t.Cleanup(func() { sendTopScanRequest = prev })
	var got controlRequest
	sendTopScanRequest = func(sockPath string) (controlResponse, error) {
		got = controlRequest{Cmd: "proxy_scan"}
		return controlResponse{OK: true, Value: "started"}, nil
	}
	m := topHeatGridModel(t, tui.DefaultTheme(), 3)
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 's'})
	if got.Cmd != "proxy_scan" {
		t.Fatalf("command=%q, want proxy_scan", got.Cmd)
	}
}

func TestTopScanForcesSonarWithoutSaving(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 50)
	m.proxyHeatmapStyle = heatmapGlow
	before := m.settings().ProxyHeatmapStyle
	m.snap.Proxies.Scan = &SnapshotProxyScan{Running: true, Checked: 1, Total: 2}

	got, sonar := tui.New(80, 20), tui.New(80, 20)
	m.drawProxyHeatmap(got)
	other := *m
	other.proxyHeatmapStyle = heatmapSonar
	other.drawProxyHeatmap(sonar)
	if got.String() != sonar.String() {
		t.Fatal("a running scan did not force the Sonar renderer")
	}
	if m.proxyHeatmapStyle != heatmapGlow || m.settings().ProxyHeatmapStyle != before {
		t.Fatal("the forced Sonar style changed the saved heatmap style")
	}

	m.snap.Proxies.Scan.Running = false
	glow := tui.New(80, 20)
	m.drawProxyHeatmap(glow)
	if glow.String() == sonar.String() {
		t.Fatal("Sonar stayed forced after the scan stopped")
	}
}

func TestStatusShowsScanAndDirect(t *testing.T) {
	s := topFlowing(t)
	s.Proxies.Scan = &SnapshotProxyScan{Running: true, Checked: 2, Total: 5, Reason: "running"}
	s.Proxies.Direct = &SnapshotDirectCapability{UDP: "ok", IPv6: "yes", UDPExit: "198.51.100.2"}
	out := renderLiveBlock(s, liveOpts{}, "")
	if !strings.Contains(out, "2/5") {
		t.Fatalf("status has no scan progress: %s", out)
	}
	if !strings.Contains(out, "udp ok") || !strings.Contains(out, "ipv6 yes") {
		t.Fatalf("status has no direct result: %s", out)
	}
}

func TestDocsDescribeProxyScan(t *testing.T) {
	checks := map[string]string{
		"docs/Configuration.md": "urnet-tools proxy scan",
		"docs/Monitoring.md":    "capability scan",
		"CHANGELOG.md":          "urnet-tools proxy scan",
		"FORK_CHANGES.md":       "capability scan",
	}
	for path, want := range checks {
		data, err := os.ReadFile(filepath.Join("..", "..", path))
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if !strings.Contains(string(data), want) {
			t.Fatalf("%s does not describe %q", path, want)
		}
	}
}
