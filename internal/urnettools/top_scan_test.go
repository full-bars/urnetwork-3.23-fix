package urnettools

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/urnetwork/connect/internal/tui"
)

func startScanTestSocket(t *testing.T, handler func(net.Conn, controlRequest)) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix-socket integration tests require a Unix host")
	}
	if runtime.GOOS == "windows" {
		t.Skip("Unix-socket integration tests require a Unix host")
	}
	dir := shortSocketDir(t)
	ln, err := net.Listen("unix", filepath.Join(dir, "provider.sock"))
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req controlRequest
				if err := json.Unmarshal(line, &req); err != nil {
					return
				}
				handler(c, req)
			}(conn)
		}
	}()
	return dir
}

// The reply to a scan started from the menu belongs to that menu session. A
// menu opened after it must not show the old reply beside another row.
func TestProxyScanReplyStaysOutOfANewerMenu(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 3)
	m.providers = []Provider{{User: "u", Network: "tornado", StateDir: t.TempDir(), Running: true}}

	m.openMenu()
	m.menuSel = int(topMenuScan)
	m.triggerProxyScan()
	gen, _, menu, ok := m.wantProxyScan()
	if !ok {
		t.Fatal("triggerProxyScan left no pending request")
	}

	// the reply arrives while the menu it was asked from is still open
	m.applyProxyScan(gen, controlResponse{OK: true, Value: "started"}, nil, menu)
	if m.menuNote != "proxy scan started" {
		t.Fatalf("menuNote=%q, want %q", m.menuNote, "proxy scan started")
	}

	// the operator closed the menu, reopened it on the same Scan row (new
	// session) and a late reply from the older session arrived
	m.menu = false
	m.openMenu()
	m.menuSel = int(topMenuScan)
	beforeEvents := len(m.events)
	m.applyProxyScan(gen, controlResponse{OK: true, Value: "started"}, nil, menu)
	if m.menuNote != "" {
		t.Fatalf("a reply from an older menu session wrote menuNote=%q", m.menuNote)
	}
	// the reply is still reported as a new event, just not as this menu's note
	if len(m.events) != beforeEvents+1 || !strings.Contains(m.events[len(m.events)-1].Text, "proxy scan started") {
		t.Fatalf("events=%+v (before=%d), want one new reply event recorded", m.events, beforeEvents)
	}

	// the same session on another row keeps the note off that row too
	m.menuSel = int(topMenuTheme)
	m.menuNote = ""
	sameSessionMenu := topMenuReply{session: m.menuSession, sel: int(topMenuScan)}
	m.applyProxyScan(gen, controlResponse{OK: true, Value: "started"}, nil, sameSessionMenu)
	if m.menuNote != "" {
		t.Fatalf("a reply from another row wrote menuNote=%q", m.menuNote)
	}
}

func TestTopScanKeySendsCommand(t *testing.T) {
	gotCh := make(chan controlRequest, 1)
	dir := startScanTestSocket(t, func(c net.Conn, req controlRequest) {
		gotCh <- req
		_ = json.NewEncoder(c).Encode(controlResponse{OK: true, Value: "started"})
	})
	m := topHeatGridModel(t, tui.DefaultTheme(), 3)
	m.providers = []Provider{{User: "u", Network: "tornado", StateDir: dir, Running: true}}
	src, _ := fakeSource(t)
	rig := startLoop(t, m, src, 100, 30)
	rig.waitFor(t, "FLOWING", func(s string) bool { return strings.Contains(s, "FLOWING") })

	rig.sim.InjectKey(tcell.KeyRune, 'S', 0)
	select {
	case req := <-gotCh:
		if req.Cmd != "proxy_scan" {
			t.Fatalf("command=%q, want proxy_scan", req.Cmd)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for proxy_scan request")
	}

	rig.sim.InjectKey(tcell.KeyRune, 'q', 0)
	if err := rig.wait(t); err != nil {
		t.Fatal(err)
	}
}

func TestTopScanSlowProviderDoesNotBlockQuit(t *testing.T) {
	accepted := make(chan struct{})
	var acceptOnce sync.Once
	var requests atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)

	dir := startScanTestSocket(t, func(c net.Conn, req controlRequest) {
		if req.Cmd == "proxy_scan" {
			requests.Add(1)
			acceptOnce.Do(func() { close(accepted) })
			<-release
			_ = json.NewEncoder(c).Encode(controlResponse{OK: true, Value: "started"})
		}
	})
	m := topHeatGridModel(t, tui.DefaultTheme(), 3)
	m.providers = []Provider{{User: "u", Network: "tornado", StateDir: dir, Running: true}}
	src, _ := fakeSource(t)
	rig := startLoop(t, m, src, 100, 30)
	rig.waitFor(t, "FLOWING", func(s string) bool { return strings.Contains(s, "FLOWING") })

	rig.sim.InjectKey(tcell.KeyRune, 'S', 0)
	select {
	case <-accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for slow scan request")
	}

	rig.sim.InjectKey(tcell.KeyRune, 'q', 0)
	if err := rig.wait(t); err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("proxy_scan requests=%d, want 1", got)
	}
}

func TestTopScanFailureReportedWithoutRetry(t *testing.T) {
	t.Run("transport error on key", func(t *testing.T) {
		var attempts atomic.Int32
		prev := sendTopScanRequest
		t.Cleanup(func() { sendTopScanRequest = prev })
		sendTopScanRequest = func(sockPath string) (controlResponse, error) {
			attempts.Add(1)
			return prev(sockPath)
		}

		m := topHeatGridModel(t, tui.DefaultTheme(), 3)
		m.providers = []Provider{{User: "u", Network: "tornado", StateDir: t.TempDir(), Running: true}}
		src, _ := fakeSource(t)
		rig := startLoop(t, m, src, 120, 40)
		rig.waitFor(t, "FLOWING", func(s string) bool { return strings.Contains(s, "FLOWING") })

		rig.sim.InjectKey(tcell.KeyRune, 'S', 0)
		rig.waitFor(t, "scan error event", func(s string) bool { return strings.Contains(s, "proxy scan:") })
		rig.sim.InjectKey(tcell.KeyRune, 'q', 0)
		if err := rig.wait(t); err != nil {
			t.Fatal(err)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts=%d, want 1 (no auto-retry)", got)
		}
		if len(m.events) == 0 || !strings.Contains(m.events[len(m.events)-1].Text, "proxy scan:") {
			t.Fatalf("events=%+v, want proxy scan failure", m.events)
		}
	})

	t.Run("rejected response in menu", func(t *testing.T) {
		var attempts atomic.Int32
		dir := startScanTestSocket(t, func(c net.Conn, req controlRequest) {
			attempts.Add(1)
			_ = json.NewEncoder(c).Encode(controlResponse{OK: false, Error: "running"})
		})
		m := topHeatGridModel(t, tui.DefaultTheme(), 3)
		m.providers = []Provider{{User: "u", Network: "tornado", StateDir: dir, Running: true}}
		src, _ := fakeSource(t)
		rig := startLoop(t, m, src, 120, 40)
		rig.waitFor(t, "FLOWING", func(s string) bool { return strings.Contains(s, "FLOWING") })

		rig.sim.InjectKey(tcell.KeyRune, 'm', 0)
		rig.waitFor(t, "menu", func(s string) bool { return strings.Contains(s, "Capability scan") })
		for range topMenuScan {
			rig.sim.InjectKey(tcell.KeyDown, 0, 0)
		}
		rig.sim.InjectKey(tcell.KeyEnter, 0, 0)
		rig.waitFor(t, "menu note", func(s string) bool { return strings.Contains(s, "proxy scan: running") })

		rig.sim.InjectKey(tcell.KeyRune, 'q', 0)
		if err := rig.wait(t); err != nil {
			t.Fatal(err)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts=%d, want 1 (no auto-retry)", got)
		}
		if m.menuNote != "proxy scan: running" {
			t.Fatalf("menuNote=%q, want %q", m.menuNote, "proxy scan: running")
		}
	})
}

// A running scan leaves the operator's heatmap style on screen and in the
// saved settings. The Sonar view is no longer forced during a scan.
func TestTopScanKeepsTheChosenHeatmap(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 50)
	m.proxyHeatmapStyle = heatmapGlow
	before := m.settings().ProxyHeatmapStyle

	idle := tui.New(80, 20)
	m.drawProxyHeatmap(idle)

	m.snap.Proxies.Scan = &SnapshotProxyScan{Running: true, Checked: 1, Total: 2}
	scanning, sonar := tui.New(80, 20), tui.New(80, 20)
	m.drawProxyHeatmap(scanning)
	m.drawProxySonar(sonar)
	if scanning.String() != idle.String() {
		t.Fatal("a running scan changed the heatmap that was on screen")
	}
	if scanning.String() == sonar.String() {
		t.Fatal("a running scan still forced the Sonar renderer")
	}
	if m.proxyHeatmapStyle != heatmapGlow || m.settings().ProxyHeatmapStyle != before {
		t.Fatal("a running scan changed the saved heatmap style")
	}

	// The operator can still choose Sonar, and a scan keeps it.
	m.proxyHeatmapStyle = heatmapSonar
	chosen := tui.New(80, 20)
	m.drawProxyHeatmap(chosen)
	if chosen.String() != sonar.String() {
		t.Fatal("the chosen Sonar style was not drawn during a scan")
	}
}

// A provider with no proxy cells draws no heatmap, so the compact line is the
// only place its panel can report the scan and the native result.
func TestDirectOnlyPanelShowsScanAndDirect(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 0)
	m.snap.Proxies.Scan = &SnapshotProxyScan{Running: true, Checked: 3, Total: 9}
	m.snap.Proxies.Direct = &SnapshotDirectCapability{UDP: "ok", IPv6: "yes"}
	buf := tui.New(90, 3)
	m.drawProxiesCompact(buf)
	got := buf.String()
	for _, want := range []string{"no proxies: direct only", "scan 3/9", "direct udp ok ipv6 yes"} {
		if !strings.Contains(got, want) {
			t.Fatalf("panel has no %q:\n%s", want, got)
		}
	}

	// A finished scan reports its reason instead of a count.
	m.snap.Proxies.Scan = &SnapshotProxyScan{Checked: 9, Total: 9, Reason: "complete"}
	buf = tui.New(90, 3)
	m.drawProxiesCompact(buf)
	if got := buf.String(); !strings.Contains(got, "scan complete") {
		t.Fatalf("panel has no finished scan:\n%s", got)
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

// Every reason the provider can end a scan with is listed where an operator
// reads the log line, including the two that write no completion line.
func TestMonitoringListsEveryScanReason(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "Monitoring.md"))
	if err != nil {
		t.Fatalf("read Monitoring.md: %v", err)
	}
	text := string(data)
	start := strings.Index(text, "## Proxy capability scan")
	if start < 0 {
		t.Fatal("Monitoring.md has no proxy capability scan section")
	}
	section := text[start:]
	if end := strings.Index(section[1:], "\n## "); end >= 0 {
		section = section[:end+1]
	}
	for _, reason := range []string{"complete", "deadline", "deferred", "partial", "cancelled", "panic", "error", "disabled"} {
		if !strings.Contains(section, reason) {
			t.Fatalf("the scan section does not name the %q reason:\n%s", reason, section)
		}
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

func TestMonitoringDistinguishesStatusAndTopScanOutput(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "Monitoring.md"))
	if err != nil {
		t.Fatalf("read Monitoring.md: %v", err)
	}
	text := string(data)
	if strings.Contains(text, "Status and top show the same fields.") {
		t.Fatalf("Monitoring.md still claims status and top show the same fields")
	}
}
