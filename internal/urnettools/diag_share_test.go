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
				// Record only the diag request: diag now also asks
				// for vitals afterwards, and that second request
				// must not overwrite the one under test.
				if req.Cmd == "diag" {
					*got = req
				}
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

// openTestDiagBundle opens a bundle directory a test made itself.
func openTestDiagBundle(t *testing.T, path string) *diagBundle {
	t.Helper()
	b, err := openTestDiagBundleErr(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

func openTestDiagBundleErr(path string) (*diagBundle, error) {
	parent, err := openDiagOwnDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	dir, err := parent.openDir(filepath.Base(path))
	if err != nil {
		parent.Close()
		return nil, err
	}
	return &diagBundle{parent: parent, dir: dir, name: filepath.Base(path)}, nil
}

func buildTestShareArchive(path string) (string, error) {
	b, err := openTestDiagBundleErr(path)
	if err != nil {
		return "", err
	}
	defer b.Close()
	return buildShareArchive(b)
}

// linkDiagRoot makes the bundle's diag directory the one of stateDir. Root
// does not follow such a link, so the test needs an ordinary user.
func linkDiagRoot(t *testing.T, stateDir, bundle string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root does not follow a symlinked diag directory")
	}
	if err := os.Symlink(filepath.Dir(bundle), filepath.Join(stateDir, "diag")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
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
	archive, err := buildTestShareArchive(bundle)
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

func TestDiagObservedServerAddresses(t *testing.T) {
	text := "activate address 127.0.0.1 -> 203.0.113.5\n" +
		"activate address bogon -> 203.0.113.5\n" +
		"activate address 203.0.113.5 -> 2001:DB8::9\n" +
		"IPv6 ACTIVE 2001:db8::9; tcp 443 bound\n" +
		"IPv4 ACTIVE 203.0.113.9\n"
	got := strings.Join(diagObservedServerAddresses(text), ",")
	want := "203.0.113.5,2001:db8::9,203.0.113.9"
	if got != want {
		t.Errorf("observed server addresses = %q, want %q", got, want)
	}
}

func TestDiagShareRedactsObservedPublicAddress(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "diag", "20261215T120000Z")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	logs := "prod: 🌉 [extender]activate address 203.0.113.5 -> 203.0.113.9\n" +
		"prod: 🌉❤️ [health][extender] serving | tcp 443 bound | IPv4 ACTIVE 203.0.113.9; tcp 443 bound\n" +
		"prod: proxy 198.51.100.23:3128 unreachable\n"
	if err := os.WriteFile(filepath.Join(bundle, "logs.txt"), []byte(logs), 0o600); err != nil {
		t.Fatal(err)
	}
	archive, err := buildTestShareArchive(bundle)
	if err != nil {
		t.Fatalf("buildShareArchive: %v", err)
	}
	entries := readShareArchive(t, archive)
	got := entries["logs.txt"]
	for _, gone := range []string{"203.0.113.5", "203.0.113.9"} {
		if strings.Contains(got, gone) {
			t.Errorf("share archive leaks the server's public address %q:\n%s", gone, got)
		}
	}
	if !strings.Contains(got, "server-ip-") {
		t.Errorf("share archive lacks a server address stand-in:\n%s", got)
	}
	if !strings.Contains(got, "198.51.100.23:3128") {
		t.Errorf("share archive lost the proxy address:\n%s", got)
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
	linkDiagRoot(t, dir, bundle)
	out, _, err := runDiagForTest(t, []string{"--share"}, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err != nil {
		t.Fatalf("diag --share: %v", err)
	}
	// The tool prints the resolved path, and the temp dir is a symlink on macOS.
	resolved, err := filepath.EvalSymlinks(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	wantArchive := filepath.Join(resolved, "diag", "20261215T120000Z-share.tar.gz")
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

func TestDiagScrubFormats(t *testing.T) {
	const uuid = "019e8f3a-1234-4abc-8def-0123456789ab"
	cases := []struct {
		name string
		in   string
		gone []string
		kept []string
	}{
		{"json secrets", `{"password":"synthetic-pass-9","client_id":"synthetic-id-9"}`, []string{"synthetic-pass-9", "synthetic-id-9"}, []string{`"password":"REDACTED"`, `"client_id":"REDACTED"`}},
		{"json spaced keeps benign", `{"token": "synthetic-token-9", "kind": "keepme9"}`, []string{"synthetic-token-9"}, []string{"keepme9"}},
		{"json numeric token", `{"token": 987654321}`, []string{"987654321"}, []string{`"token"`}},
		{"json single quotes", `{'password': 'synthetic-pass-9'}`, []string{"synthetic-pass-9"}, nil},
		{"host port user pass ip", `dial 198.51.100.7:1080:synthetic-user-9:synthetic-pass-9 refused`, []string{"synthetic-user-9", "synthetic-pass-9"}, []string{"198.51.100.7:1080"}},
		{"host port user pass hostname", `proxy.example.com:3128:bob999:hunter999 down`, []string{"bob999", "hunter999"}, []string{"proxy.example.com:3128"}},
		{"host port user pass ipv6", `[2001:db8::5]:1080:v6user9:v6pass9 down`, []string{"v6user9", "v6pass9"}, []string{"[2001:db8::5]:1080"}},
		{"username colon", `username: synthetic-user-9 logged in`, []string{"synthetic-user-9"}, []string{"username:"}},
		{"env style token", `PROVIDER_TOKEN=synthetic-token-9 starting`, []string{"synthetic-token-9"}, []string{"PROVIDER_TOKEN="}},
		{"network mismatch", `network_id mismatch (stored="synthetic-network-a9" current="synthetic-network-b9" have_current=true), minting fresh`, []string{"synthetic-network-a9", "synthetic-network-b9"}, []string{"network_id mismatch", "minting fresh"}},
		{"salvaged identity", `stored client JWT missing client_id claim, salvaged identity via renewal: ` + uuid, []string{uuid}, []string{"salvaged identity via renewal:", "claim"}},
		{"renewed identity", `stored client JWT expired, renewed identity ` + uuid, []string{uuid}, []string{"renewed identity"}},
		{"renewal of identity failed", `stored client JWT expired, renewal of identity ` + uuid + ` failed without a verdict`, []string{uuid}, []string{"failed without a verdict"}},
		{"invalid client_id", `invalid client_id "synthetic-client-9" (parse err), minting fresh`, []string{"synthetic-client-9"}, []string{"invalid client_id"}},
		{"stored client_id parse", `stored client_id "synthetic-client-9" failed to parse`, []string{"synthetic-client-9"}, []string{"failed to parse"}},
		{"identity for address kept", `failed to self-heal network_id for 203.0.113.9:1080: boom`, nil, []string{"203.0.113.9:1080", "for"}},
		{"clock not mangled", `retry at 12:30:45 soon`, nil, []string{"12:30:45"}},
		{"renewal deferred", `renewal of ` + uuid + ` deferred: upstream timeout`, []string{uuid}, []string{"renewal of", "deferred:"}},
		{"bare uuid any words", `peer ` + uuid + ` joined via 198.51.100.7:1080`, []string{uuid}, []string{"peer", "joined", "198.51.100.7:1080"}},
		{"instance id line", `instance_id: ` + uuid, []string{uuid}, []string{"instance_id:"}},
		{"undashed id", `instance 019e8f3a12344abc8def0123456789ab started`, []string{"019e8f3a12344abc8def0123456789ab"}, []string{"instance", "started"}},
		{"timestamp kept", `at 2026-12-15T18:09:00Z retry`, nil, []string{"2026-12-15T18:09:00Z"}},
		{"proxy uuid host with port", `dial socks5://` + uuid + `.example:1080 failed`, nil, []string{`socks5://` + uuid + `.example:1080`}},
		{"proxy uuid host userinfo", `dial socks5://alice9:pass9@` + uuid + `.example:1080 failed`, []string{"alice9", "pass9"}, []string{uuid + `.example:1080`}},
		{"proxy uuid host no port", `proxy ` + uuid + `.example down`, nil, []string{uuid + `.example`}},
		{"proxy uuid host last label", `proxy example.` + uuid + ` down`, nil, []string{`example.` + uuid}},
		{"proxy uuid host middle label", `proxy sub.` + uuid + `.example.com:3128 down`, nil, []string{`sub.` + uuid + `.example.com:3128`}},
		{"proxy undashed host", `dial socks5://019e8f3a12344abc8def0123456789ab.example:1080 failed`, nil, []string{`019e8f3a12344abc8def0123456789ab.example:1080`}},
		{"proxy undashed host no port", `proxy 019e8f3a12344abc8def0123456789ab.example down`, nil, []string{`019e8f3a12344abc8def0123456789ab.example`}},
		{"sentence period id", `client ` + uuid + `.`, []string{uuid}, []string{"client"}},
		{"sentence period id then words", `client ` + uuid + `. Next step failed`, []string{uuid}, []string{"Next step"}},
	}
	for _, tc := range cases {
		out := diagScrubText(tc.in)
		for _, g := range tc.gone {
			if strings.Contains(out, g) {
				t.Errorf("%s: scrubbed text still has %q:\n%s", tc.name, g, out)
			}
		}
		for _, k := range tc.kept {
			if !strings.Contains(out, k) {
				t.Errorf("%s: scrubbed text lost %q:\n%s", tc.name, k, out)
			}
		}
	}
}

func TestDiagSettingsFilesTextRedactsSecretKeys(t *testing.T) {
	dir := t.TempDir()
	body := `{"values":{"api_token":"s3cr3t-value-9","proxy_url":"socks5://u9:p9@198.51.100.7:1080","plain":"keepme9"}}`
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out := diagSettingsFilesText(Provider{StateDir: dir})
	for _, secret := range []string{"s3cr3t-value-9", "u9:p9@"} {
		if strings.Contains(out, secret) {
			t.Errorf("settings text leaks %q:\n%s", secret, out)
		}
	}
	for _, keep := range []string{"keepme9", "198.51.100.7:1080"} {
		if !strings.Contains(out, keep) {
			t.Errorf("settings text lost %q:\n%s", keep, out)
		}
	}
}

func TestDiagShareAllowlistOnly(t *testing.T) {
	root := t.TempDir()
	bundle := filepath.Join(root, "diag", "20261215T120000Z")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bundle, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"summary.txt", "logs.txt", "settings.txt", "metrics.txt", "gossip-events.json", "tool-notes.txt", "host.txt"} {
		write(name, "body of "+name+"\n")
	}
	write("goroutine.txt", "goroutine stack with secret-goroutine-9\n")
	write("heap.pb.gz", "heap secret-heap-9")
	write("cpu.pb.gz", "cpu secret-cpu-9")
	write("heap-copy.pb.gz", "heapcopy secret-heapcopy-9")
	write("synthetic-token.txt", "secret-filename-9\n")
	write("random.bin", "secret-random-9\n")
	write("SHARE-NOTES.txt", "seeded notes secret-seeded-9\n")

	archive, err := buildTestShareArchive(bundle)
	if err != nil {
		t.Fatalf("buildShareArchive: %v", err)
	}
	entries := readShareArchive(t, archive)
	want := map[string]bool{
		"SHARE-NOTES.txt": true, "summary.txt": true, "logs.txt": true,
		"settings.txt": true, "metrics.txt": true, "gossip-events.json": true,
		"tool-notes.txt": true, "host.txt": true,
	}
	for name := range entries {
		if !want[name] {
			t.Errorf("share archive contains non-allowlisted file %q", name)
		}
	}
	for name := range want {
		if _, ok := entries[name]; !ok {
			t.Errorf("share archive lacks allowlisted file %q", name)
		}
	}
	var combined strings.Builder
	for n, body := range entries {
		combined.WriteString(n + "\n" + body + "\n")
	}
	all := combined.String()
	for _, leaked := range []string{"secret-goroutine-9", "secret-heap-9", "secret-cpu-9", "secret-heapcopy-9", "secret-filename-9", "synthetic-token.txt", "secret-random-9", "random.bin", "secret-seeded-9", "heap-copy.pb.gz"} {
		if strings.Contains(all, leaked) {
			t.Errorf("share archive leaks %q", leaked)
		}
	}
	if !strings.Contains(entries["SHARE-NOTES.txt"], "redacted copy") {
		t.Errorf("SHARE-NOTES.txt is not the builder's own notes:\n%s", entries["SHARE-NOTES.txt"])
	}
}

func TestDiagShareRefusesSymlink(t *testing.T) {
	root := t.TempDir()
	bundle := filepath.Join(root, "diag", "20261215T120000Z")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outside, []byte("outside secret-symlink-9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(bundle, "summary.txt")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	archive, err := buildTestShareArchive(bundle)
	if err == nil {
		t.Fatalf("buildShareArchive followed a symlink and wrote %s", archive)
	}
	if _, serr := os.Stat(filepath.Join(root, "diag", "20261215T120000Z-share.tar.gz")); serr == nil {
		t.Error("share archive was created despite the refused symlink")
	}
}

func TestDiagShareTruncatesOversizeAtCap(t *testing.T) {
	root := t.TempDir()
	bundle := filepath.Join(root, "diag", "20261215T120000Z")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", diagShareMaxFile+4096)
	if err := os.WriteFile(filepath.Join(bundle, "logs.txt"), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	archive, err := buildTestShareArchive(bundle)
	if err != nil {
		t.Fatalf("buildShareArchive: %v", err)
	}
	entries := readShareArchive(t, archive)
	if got := len(entries["logs.txt"]); got != diagShareMaxFile {
		t.Errorf("oversize logs.txt kept %d bytes in archive, want cap %d", got, diagShareMaxFile)
	}
}

func TestCollectToolSideLogsIgnoresPlantedTmpSymlink(t *testing.T) {
	stubDiagLogs(t, "tool collected line\n", "test source")
	root := t.TempDir()
	bundle := filepath.Join(root, "bundle")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte("victim-9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(bundle, "logs.txt.tmp")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	open := openTestDiagBundle(t, bundle)
	collectToolSideLogs(Provider{}, open.dir)
	got, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "victim-9\n" {
		t.Errorf("planted logs.txt.tmp symlink target was overwritten: %q", got)
	}
	logs, err := os.ReadFile(filepath.Join(bundle, "logs.txt"))
	if err != nil {
		t.Fatalf("logs.txt not written: %v", err)
	}
	if !strings.Contains(string(logs), "tool collected line") {
		t.Errorf("logs.txt lacks the collected line:\n%s", logs)
	}
	entries, _ := os.ReadDir(bundle)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") && e.Name() != "logs.txt.tmp" {
			t.Errorf("leftover temp file %q in bundle", e.Name())
		}
	}
}

func TestDiagSettingsFilesTextSkipsOversize(t *testing.T) {
	dir := t.TempDir()
	huge := strings.Repeat("x", (1<<20)+16)
	body := `{"values":{"plain":"` + huge + `","api_token":"s3cr3t-value-9"}}`
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out := diagSettingsFilesText(Provider{StateDir: dir})
	if strings.Contains(out, "s3cr3t-value-9") || strings.Contains(out, huge[:64]) {
		t.Error("oversize settings file was parsed instead of skipped")
	}
	if !strings.Contains(out, "(no saved settings file was readable)") {
		t.Errorf("oversize settings should read as unreadable:\n%.300s", out)
	}
	// A file just under the cap still parses.
	small := `{"values":{"plain":"keepme9"}}`
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"), []byte(small), 0o600); err != nil {
		t.Fatal(err)
	}
	out = diagSettingsFilesText(Provider{StateDir: dir})
	if !strings.Contains(out, "keepme9") {
		t.Errorf("under-cap settings file not parsed:\n%s", out)
	}
}

func TestDiagShareReplaceBoundaries(t *testing.T) {
	repl := map[string]string{"node": "this-host", "192.168.1.1": "server-ip-1"}
	in := "proxy othernode.example:1080; this node here; node.example; ip 192.168.1.15 and 192.168.1.1:9000 end"
	out := diagRedactShareText(in, repl)
	for _, keep := range []string{"othernode.example:1080", "192.168.1.15"} {
		if !strings.Contains(out, keep) {
			t.Errorf("bounded replacement altered %q:\n%s", keep, out)
		}
	}
	for _, want := range []string{"this this-host here", "this-host.example", "server-ip-1:9000"} {
		if !strings.Contains(out, want) {
			t.Errorf("bounded replacement missed %q:\n%s", want, out)
		}
	}
}

func TestDiagShareRedactsEveryIdShape(t *testing.T) {
	const (
		idA = "11111111-1111-4111-8111-111111111111"
		idB = "2222aaaa-2222-4222-8222-222222222222"
		idC = "33333333-3333-4333-8333-333333333333"
		// The undashed, upper-case spelling of idB: the same id bytes
		// connect.ParseId accepts, so it must land on idB's stand-in.
		idBUndashedUpper = "2222AAAA222242228222222222222222"
	)
	root := t.TempDir()
	bundle := filepath.Join(root, "diag", "20261215T120000Z")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"logs.txt":           "renewal of " + idA + " deferred: upstream timeout at 12:30:45\ninstance_id: " + idB + "\nproxy 203.0.113.77:8080 at 2026-12-15T18:09:00Z\n",
		"summary.txt":        "same client " + idA + " again\nidentity " + idB + "\n",
		"metrics.txt":        "gauge{peer=\"" + idBUndashedUpper + "\"} 1\nbare " + idC + " here\n",
		"gossip-events.json": `[{"client_id":"` + idA + `","network_id":"` + idC + `"}]`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(bundle, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	archive, err := buildTestShareArchive(bundle)
	if err != nil {
		t.Fatalf("buildShareArchive: %v", err)
	}
	entries := readShareArchive(t, archive)
	// Stand-ins are numbered in sorted canonical-id order: A, B, C.
	want := map[string][]string{
		"logs.txt":           {"renewal of redacted-id-1 deferred:", "instance_id: redacted-id-2", "203.0.113.77:8080", "2026-12-15T18:09:00Z", "12:30:45"},
		"summary.txt":        {"same client redacted-id-1 again", "identity redacted-id-2"},
		"metrics.txt":        {"redacted-id-2", "bare redacted-id-3 here"},
		"gossip-events.json": {`"client_id":"redacted-id-1"`, `"network_id":"redacted-id-3"`},
	}
	for name, subs := range want {
		body, ok := entries[name]
		if !ok {
			t.Errorf("share archive lacks %s", name)
			continue
		}
		for _, sub := range subs {
			if !strings.Contains(body, sub) {
				t.Errorf("%s lacks %q:\n%s", name, sub, body)
			}
		}
	}
	for name, body := range entries {
		for _, raw := range []string{idA, idB, idC, idBUndashedUpper, "2222aaaa222242228222222222222222"} {
			if strings.Contains(body, raw) {
				t.Errorf("%s still contains id %q:\n%s", name, raw, body)
			}
		}
	}
}

func TestDiagShareKeepsIdShapedProxyHosts(t *testing.T) {
	const (
		hostUUID   = "019e8f3a-1234-4abc-8def-0123456789ab"
		hostUndash = "019e8f3a12344abc8def0123456789ab"
		clientUUID = "2222aaaa-2222-4222-8222-222222222222"
	)
	root := t.TempDir()
	bundle := filepath.Join(root, "diag", "20261215T120000Z")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	body := "dial socks5://u999:p999@" + hostUUID + ".example:1080 failed\n" +
		"proxy " + hostUUID + ".example:1080 down; proxy " + hostUUID + ".example unreachable\n" +
		"bare " + hostUUID + " retry; proxy " + hostUndash + ".example:3128 down\n" +
		"client " + clientUUID + ". Next step failed\n"
	if err := os.WriteFile(filepath.Join(bundle, "logs.txt"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	archive, err := buildTestShareArchive(bundle)
	if err != nil {
		t.Fatalf("buildShareArchive: %v", err)
	}
	entries := readShareArchive(t, archive)
	logs := entries["logs.txt"]
	for _, keep := range []string{
		"socks5://" + hostUUID + ".example:1080",
		"bare " + hostUUID + " retry",
		hostUndash + ".example:3128",
		"client redacted-id-1. Next step failed",
	} {
		if !strings.Contains(logs, keep) {
			t.Errorf("share logs.txt lacks %q:\n%s", keep, logs)
		}
	}
	for _, gone := range []string{clientUUID, "u999", "p999"} {
		if strings.Contains(logs, gone) {
			t.Errorf("share logs.txt still has %q:\n%s", gone, logs)
		}
	}
}

func TestDiagProxyHostsIPv6Forms(t *testing.T) {
	hosts := diagProxyHosts("dial socks5://u9:p9@[2001:db8::1]:1080 failed; proxy [2001:db8::2]:3128 down")
	for _, form := range []string{"[2001:db8::1]", "2001:db8::1"} {
		if !hosts[form] {
			t.Errorf("proxy hosts missing form %q (have %v)", form, hosts)
		}
	}
}

func TestDiagServerReplacementsProtectsProxyIPv6(t *testing.T) {
	hosts := map[string]bool{"[2001:db8::1]": true}
	repl := diagServerReplacementsFor(hosts, "myhost", "", []string{"2001:db8::1", "192.0.2.9"})
	if _, ok := repl["2001:db8::1"]; ok {
		t.Errorf("proxy IPv6 got a server replacement: %v", repl)
	}
	if _, ok := repl["[2001:db8::1]"]; ok {
		t.Errorf("proxy IPv6 got a bracketed server replacement: %v", repl)
	}
	if repl["192.0.2.9"] != "server-ip-1" {
		t.Errorf("non-proxy server ip replacement = %q, want server-ip-1 (%v)", repl["192.0.2.9"], repl)
	}
	if repl["myhost"] != "this-host" {
		t.Errorf("hostname replacement = %q, want this-host", repl["myhost"])
	}
	// The unbracketed map form protects too.
	hosts2 := map[string]bool{"2001:db8::1": true}
	repl2 := diagServerReplacementsFor(hosts2, "", "", []string{"2001:db8::1"})
	if _, ok := repl2["2001:db8::1"]; ok {
		t.Errorf("unbracketed proxy IPv6 got a replacement: %v", repl2)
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
