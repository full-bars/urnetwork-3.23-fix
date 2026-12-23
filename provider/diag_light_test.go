package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A light capture must not force a GC and must not take the CPU
// profile: those two were most of the measured cost.
func TestDiagLightCaptureSkipsGCAndCPU(t *testing.T) {
	env, clock := newDiagTestEnv(t)
	env.deep = false
	gcCalls := 0
	env.runGC = func() { gcCalls++ }
	cpuStarted := false
	env.startCPU = func(w io.Writer) error { cpuStarted = true; _, err := w.Write([]byte("cpu")); return err }
	res, err := runDiag(context.Background(), env)
	if err != nil {
		t.Fatalf("runDiag light: %v", err)
	}
	if gcCalls != 0 {
		t.Errorf("light capture forced %d GCs, want 0", gcCalls)
	}
	if cpuStarted {
		t.Error("light capture started the CPU profiler")
	}
	if res.Deep {
		t.Error("light result reports Deep=true")
	}
	if _, err := os.Stat(filepath.Join(res.Dir, "cpu.pb.gz")); !os.IsNotExist(err) {
		t.Errorf("light capture wrote cpu.pb.gz: %v", err)
	}
	if _, err := os.Stat(filepath.Join(res.Dir, "heap.pb.gz")); err != nil {
		t.Errorf("light capture should still write the heap profile: %v", err)
	}
	summary, _ := os.ReadFile(filepath.Join(res.Dir, "summary.txt"))
	text := string(summary)
	for _, want := range []string{"Capture mode: light", "no forced GC", "VERDICT", "mostly healthy", "Proxies by state: 38 up", "timeout: 9"} {
		if !strings.Contains(text, want) {
			t.Errorf("light summary lacks %q:\n%s", want, text)
		}
	}
	// The verdict stands above the headline numbers.
	if strings.Index(text, "VERDICT") > strings.Index(text, "HEADLINE NUMBERS") {
		t.Error("verdict is not at the top of summary.txt")
	}
	_ = clock
}

func TestDiagDeepCaptureForcesGCAndCPU(t *testing.T) {
	env, _ := newDiagTestEnv(t)
	gcCalls := 0
	env.runGC = func() { gcCalls++ }
	res, err := runDiag(context.Background(), env)
	if err != nil {
		t.Fatalf("runDiag deep: %v", err)
	}
	if gcCalls != 1 {
		t.Errorf("deep capture forced %d GCs, want 1", gcCalls)
	}
	if !res.Deep {
		t.Error("deep result reports Deep=false")
	}
	if _, err := os.Stat(filepath.Join(res.Dir, "cpu.pb.gz")); err != nil {
		t.Errorf("deep capture should write cpu.pb.gz: %v", err)
	}
}

func TestDiagExtraTextFiles(t *testing.T) {
	env, _ := newDiagTestEnv(t)
	env.settingsText = func() string { return "proxy_url_max = 12  # source: socket\n" }
	env.metricsText = func() string { return "urnetwork_up 1\n" }
	env.logText = func() (string, string, error) {
		return "line with socks5://proxyuser:proxypass@proxy.example.com:1080 and token=abc123secret\n", "/dev/shm/urnetwork.log", nil
	}
	res, err := runDiag(context.Background(), env)
	if err != nil {
		t.Fatalf("runDiag: %v", err)
	}
	for _, name := range []string{"settings.txt", "metrics.txt", "logs.txt"} {
		if _, err := os.Stat(filepath.Join(res.Dir, name)); err != nil {
			t.Errorf("%s missing: %v", name, err)
		}
	}
	logs, _ := os.ReadFile(filepath.Join(res.Dir, "logs.txt"))
	text := string(logs)
	if strings.Contains(text, "proxypass") || strings.Contains(text, "proxyuser") || strings.Contains(text, "abc123secret") {
		t.Errorf("logs.txt carries credentials:\n%s", text)
	}
	if !strings.Contains(text, "proxy.example.com:1080") {
		t.Errorf("logs.txt lost the proxy address:\n%s", text)
	}
}

func TestDiagScrubKeepsProxyAddress(t *testing.T) {
	in := "dial socks5://alice:s3cr3tpass@198.51.100.7:1080 failed; bare bob:hunter2@proxy.example.com:3128 too; webhook https://discord.com/api/webhooks/123/SECRETTOKEN here; jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.signaturepart; password = letmein123; user charlie99 (user dave88)"
	out := diagScrubText(in)
	for _, secret := range []string{"s3cr3tpass", "alice", "hunter2", "bob:", "SECRETTOKEN", "eyJhbGci", "letmein123", "charlie99", "dave88"} {
		if strings.Contains(out, secret) {
			t.Errorf("scrubbed text still has %q:\n%s", secret, out)
		}
	}
	for _, keep := range []string{"198.51.100.7:1080", "proxy.example.com:3128"} {
		if !strings.Contains(out, keep) {
			t.Errorf("scrubbed text lost proxy address %q:\n%s", keep, out)
		}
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

func TestDiagIsSecretKey(t *testing.T) {
	// No registered control key is secret-sounding today, so the
	// settings branch is defense in depth; pin the predicate itself.
	for _, k := range []string{"api_token", "PROVIDER_TOKEN", "proxy_password", "client-id", "network_id", "mySecretKey", "access-key"} {
		if !diagIsSecretKey(k) {
			t.Errorf("diagIsSecretKey(%q) = false, want true", k)
		}
	}
	for _, k := range []string{"proxy_url", "gogc", "node_name", "proxy_ipv6_probe", "plain"} {
		if diagIsSecretKey(k) {
			t.Errorf("diagIsSecretKey(%q) = true, want false", k)
		}
	}
}

func TestDiagMetricsWriterCapsBody(t *testing.T) {
	w := &diagCappedWriter{header: make(http.Header), capLeft: 64}
	big := make([]byte, 8192)
	for i := range big {
		big[i] = 'x'
	}
	n, err := w.Write(big)
	if err != nil {
		t.Fatalf("capped writer Write: %v", err)
	}
	if n != len(big) {
		t.Errorf("Write reported %d bytes, want the full %d offered", n, len(big))
	}
	if w.buf.Len() != 64 {
		t.Errorf("writer retained %d bytes, want the 64 byte cap", w.buf.Len())
	}
	if !w.overflow {
		t.Error("writer did not flag overflow past the cap")
	}
	w.WriteHeader(http.StatusOK)
	w.Flush()
}

func TestDiagMetricsTextBounded(t *testing.T) {
	out := diagMetricsText()
	if len(out) > diagMetricsCap+128 {
		t.Errorf("metrics snapshot is %d bytes, want at most the %d byte cap plus the truncation note", len(out), diagMetricsCap)
	}
}

func TestDiagTopErrorsSorted(t *testing.T) {
	got := diagTopErrors(map[string]uint64{"b": 2, "a": 5, "c": 5, "d": 1}, 2)
	if len(got) != 2 || got[0].Category != "a" || got[1].Category != "c" {
		t.Fatalf("top errors = %+v, want a then c", got)
	}
}

func TestDiagLightDeadlineIsShort(t *testing.T) {
	env := productionDiagEnv(t.TempDir(), false)
	if env.deadline != diagLightDeadline {
		t.Errorf("light deadline = %v, want %v", env.deadline, diagLightDeadline)
	}
	env = productionDiagEnv(t.TempDir(), true)
	if env.deadline != diagTotalDeadline {
		t.Errorf("deep deadline = %v, want %v", env.deadline, diagTotalDeadline)
	}
	_ = time.Now
}

func TestDiagRealLightCapture(t *testing.T) {
	env := productionDiagEnv(t.TempDir(), false)
	res, err := runDiag(context.Background(), env)
	if err != nil {
		t.Fatalf("real light capture: %v", err)
	}
	if res.Deep {
		t.Error("light result reports Deep=true")
	}
	if _, err := os.Stat(filepath.Join(res.Dir, "cpu.pb.gz")); !os.IsNotExist(err) {
		t.Errorf("real light capture wrote cpu.pb.gz: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(res.Dir, "heap.pb.gz"))
	if err != nil || len(b) < 2 || b[0] != 0x1f || b[1] != 0x8b {
		t.Fatalf("light heap profile is not gzip data: %v (len %d)", err, len(b))
	}
	summary, _ := os.ReadFile(filepath.Join(res.Dir, "summary.txt"))
	if !strings.Contains(string(summary), "Capture mode: light") {
		t.Errorf("real light summary lacks the light mode line:\n%s", summary)
	}
	for _, name := range []string{"settings.txt", "metrics.txt"} {
		if _, err := os.Stat(filepath.Join(res.Dir, name)); err != nil {
			t.Errorf("real light capture lacks %s: %v", name, err)
		}
	}
}
