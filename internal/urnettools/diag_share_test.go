package urnettools

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeDiagCapturingProvider records the diag request it receives.
func fakeDiagCapturingProvider(t *testing.T, reply controlResponse, got *controlRequest) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix socket")
	}
	dir, err := socketTempDir("/tmp", os.TempDir(), "dg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "provider.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				line, _ := bufio.NewReader(c).ReadBytes('\n')
				var req controlRequest
				json.Unmarshal(line, &req)
				*got = req
				json.NewEncoder(c).Encode(reply)
			}()
		}
	}()
	return dir
}

func TestDiagCmdProfileFlagReachesProvider(t *testing.T) {
	stubDiagLogs(t, "", "test stub")
	var got controlRequest
	dir := fakeDiagCapturingProvider(t, okDiagReply(), &got)
	_, progress, err := runDiagForTest(t, []string{"--profile"}, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err != nil {
		t.Fatalf("diag --profile: %v", err)
	}
	if !got.Profile {
		t.Error("provider request did not carry Profile=true")
	}
	if !strings.Contains(progress, "30 second CPU profile") {
		t.Errorf("deep progress line lacks the CPU window: %q", progress)
	}

	got = controlRequest{}
	dir = fakeDiagCapturingProvider(t, okDiagReply(), &got)
	_, progress, err = runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err != nil {
		t.Fatalf("diag: %v", err)
	}
	if got.Profile {
		t.Error("default light request carried Profile=true")
	}
	if !strings.Contains(progress, "No forced garbage collection") {
		t.Errorf("light progress line should promise no forced GC: %q", progress)
	}
}

func seedShareBundle(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	bundle := filepath.Join(root, "diag", "20261215T120000Z")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	hostname, _ := os.Hostname()
	home, _ := os.UserHomeDir()
	serverIP := ""
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
				serverIP = n.IP.String()
				break
			}
		}
	}
	files := map[string]string{
		"summary.txt":        "host " + hostname + " server-ip " + serverIP + " home " + home + "/.urnetwork\nVerdict: healthy\n",
		"logs.txt":           "dial http://proxyuser999:proxypass999@proxy.example.com:1080 failed; bare bob999:hunter999@198.51.100.23:3128 down; token=tok_secret_999 password=hunter999pw client_id=cid_secret_999; webhook https://discord.com/api/webhooks/123456789/SECRETTOKEN999 end; jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.signaturepart999; Authorization: Bearer bearertok999; (user eve999)\nproxy 203.0.113.77:8080 unreachable\n",
		"settings.txt":       "proxy_url = socks5://u999:p999@proxy.example.com:1080/list.txt\n",
		"gossip-events.json": `[{"peer":"12D3KooWpeer","reason":"token=tok_secret_999"}]`,
		"heap.pb.gz":         "binary heap bytes with proxypass999 inside",
		"goroutine.txt":      "goroutine 1 [running]:\nmain.x()\n",
		"tool-notes.txt":     "collected by urnet-tools\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(bundle, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = serverIP })
	return bundle
}

func readShareArchive(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	out := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[hdr.Name] = string(data)
	}
	return out
}

func TestDiagShareArchiveRedactsAndKeepsProxies(t *testing.T) {
	bundle := seedShareBundle(t)
	archive, err := buildShareArchive(bundle)
	if err != nil {
		t.Fatalf("buildShareArchive: %v", err)
	}
	if filepath.Base(archive) != "20261215T120000Z-share.tar.gz" {
		t.Fatalf("archive = %q, want the timestamped sibling name", archive)
	}
	entries := readShareArchive(t, archive)
	if _, ok := entries["heap.pb.gz"]; ok {
		t.Error("share archive contains the heap profile")
	}
	if _, ok := entries["SHARE-NOTES.txt"]; !ok {
		t.Error("share archive lacks SHARE-NOTES.txt")
	}
	var combined strings.Builder
	for n, body := range entries {
		combined.WriteString(n + "\n" + body + "\n")
	}
	all := combined.String()
	secrets := []string{"proxyuser999", "proxypass999", "bob999", "hunter999", "tok_secret_999", "hunter999pw", "cid_secret_999", "SECRETTOKEN999", "eyJhbGciOiJIUzI1NiJ9", "bearertok999", "eve999", "u999", "p999@"}
	for _, s := range secrets {
		if strings.Contains(all, s) {
			t.Errorf("share archive leaks secret %q", s)
		}
	}
	for _, keep := range []string{"proxy.example.com:1080", "198.51.100.23:3128", "203.0.113.77:8080"} {
		if !strings.Contains(all, keep) {
			t.Errorf("share archive lost proxy address %q", keep)
		}
	}
	hostname, _ := os.Hostname()
	if hostname != "" && strings.Contains(all, hostname) {
		t.Errorf("share archive leaks the server host name %q", hostname)
	}
	if home, _ := os.UserHomeDir(); home != "" && strings.Contains(all, home) {
		t.Errorf("share archive leaks the home path %q", home)
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() {
				s := n.IP.String()
				// A server IP that is also a seeded proxy host would be
				// kept on purpose; the seeds use documentation ranges.
				if s == "198.51.100.23" || s == "203.0.113.77" || s == "proxy.example.com" {
					continue
				}
				if strings.Contains(all, s) {
					t.Errorf("share archive leaks server IP %q", s)
				}
			}
		}
	}
	if !strings.Contains(all, "this-host") {
		t.Error("share archive lacks the this-host stand-in")
	}
}

func TestDiagCmdShareEndToEnd(t *testing.T) {
	stubDiagLogs(t, "", "test stub")
	bundle := seedShareBundle(t)
	stateDir := filepath.Dir(filepath.Dir(bundle))
	// The fake provider lives in its own socket dir; point its reply at
	// the seeded bundle so --share archives the real files.
	reply := diagReply{Dir: bundle, Files: []string{"summary.txt", "logs.txt"}, RSSBytes: 1 << 20, HeapInuse: 1 << 20, HeapSys: 1 << 20, Goroutines: 3, UptimeSeconds: 60, Clients: 1}
	b, _ := json.Marshal(reply)
	dir := fakeDiagProvider(t, controlResponse{OK: true, Value: string(b)}, 0)
	out, _, err := runDiagForTest(t, []string{"--share"}, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err != nil {
		t.Fatalf("diag --share: %v", err)
	}
	wantArchive := filepath.Join(stateDir, "diag", "20261215T120000Z-share.tar.gz")
	if !strings.Contains(out, "Share archive: "+wantArchive) {
		t.Errorf("output lacks the share archive path:\n%s", out)
	}
	if _, err := os.Stat(wantArchive); err != nil {
		t.Fatalf("share archive missing: %v", err)
	}
	entries := readShareArchive(t, wantArchive)
	if strings.Contains(entries["logs.txt"], "proxypass999") {
		t.Error("end-to-end share archive leaks the proxy password")
	}
	if !strings.Contains(entries["logs.txt"], "proxy.example.com:1080") {
		t.Error("end-to-end share archive lost the proxy address")
	}
	_ = time.Now
}

func TestDiagScrubToolSide(t *testing.T) {
	out := diagScrubText("socks5://alice1:s3cr3tpass@198.51.100.7:1080 token=tok999 webhook https://hooks.slack.com/services/T000/B000/SECRET999 password = letmein999")
	for _, secret := range []string{"alice1", "s3cr3tpass", "tok999", "SECRET999", "letmein999"} {
		if strings.Contains(out, secret) {
			t.Errorf("tool scrub leaks %q: %s", secret, out)
		}
	}
	if !strings.Contains(out, "198.51.100.7:1080") {
		t.Errorf("tool scrub lost the proxy address: %s", out)
	}
}

func TestDiagCmdOlderProviderDeepLabel(t *testing.T) {
	// An older provider has no Deep flag in its reply but always took a
	// CPU profile. The tool must call that capture deep, not light.
	stubDiagLogs(t, "", "test stub")
	reply := diagReply{Dir: "/home/u/.urnetwork/diag/20261103T202500Z", Files: []string{"summary.txt", "heap.pb.gz", "goroutine.txt", "cpu.pb.gz"}, RSSBytes: 1 << 20, HeapInuse: 1 << 20, HeapSys: 1 << 20, Goroutines: 3, UptimeSeconds: 60, Clients: 1}
	b, _ := json.Marshal(reply)
	dir := fakeDiagProvider(t, controlResponse{OK: true, Value: string(b)}, 0)
	out, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err != nil {
		t.Fatalf("diag against an older-style reply: %v", err)
	}
	if !strings.Contains(out, "(deep capture, after GC)") {
		t.Errorf("output should label a cpu-bearing reply as deep:\n%s", out)
	}
}

func TestDiagTailLinesBounded(t *testing.T) {
	huge := strings.Repeat("x", 1<<20)
	in := "first\n" + huge + "\nlast line\n"
	got, err := diagTailLines(strings.NewReader(in), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > 3*diagToolMaxLine {
		t.Fatalf("tail kept %d bytes, want bounded near %d", len(got), diagToolMaxLine)
	}
	if !strings.Contains(got, "last line") || !strings.Contains(got, "[truncated]") {
		t.Errorf("tail lost the last line or the truncation mark:\n%.200s", got)
	}
	if strings.Contains(got, "first\n") {
		t.Error("tail kept more lines than asked")
	}
}
