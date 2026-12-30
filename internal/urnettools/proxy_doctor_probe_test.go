package urnettools

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSocksProxy is a minimal SOCKS5 server for the held-proxy probe tests.
// It never reaches the internet: it answers CONNECT itself and writes canned
// HTTP responses for the site hosts.
type fakeSocksProxy struct {
	ln          net.Listener
	requireAuth bool
	user, pass  string
	rejectAuth  bool
	// onConnect decides the CONNECT reply for a host. A 0 reply succeeds; a
	// non-zero value is the SOCKS5 reply code. httpStatus, when non-empty,
	// writes a canned HTTP response of that status after a 0 reply.
	onConnect func(host string) (reply byte, httpStatus string)

	mu       sync.Mutex
	connects []string
	authOK   int
	authFail int
}

func startFakeSocksProxy(t *testing.T, fs *fakeSocksProxy) *fakeSocksProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	fs.ln = ln
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go fs.handle(conn)
		}
	}()
	return fs
}

func (fs *fakeSocksProxy) addr() string { return fs.ln.Addr().String() }

func (fs *fakeSocksProxy) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(conn, hdr); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}
	if fs.requireAuth {
		if _, err := conn.Write([]byte{0x05, 0x02}); err != nil {
			return
		}
		ab := make([]byte, 2)
		if _, err := io.ReadFull(conn, ab); err != nil {
			return
		}
		user := make([]byte, int(ab[1]))
		if _, err := io.ReadFull(conn, user); err != nil {
			return
		}
		pl := make([]byte, 1)
		if _, err := io.ReadFull(conn, pl); err != nil {
			return
		}
		pass := make([]byte, int(pl[0]))
		if _, err := io.ReadFull(conn, pass); err != nil {
			return
		}
		fs.mu.Lock()
		if fs.rejectAuth || string(user) != fs.user || string(pass) != fs.pass {
			fs.authFail++
			fs.mu.Unlock()
			conn.Write([]byte{0x01, 0x01})
			return
		}
		fs.authOK++
		fs.mu.Unlock()
		if _, err := conn.Write([]byte{0x01, 0x00}); err != nil {
			return
		}
	} else {
		if _, err := conn.Write([]byte{0x05, 0x00}); err != nil {
			return
		}
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(conn, req); err != nil {
		return
	}
	var host string
	switch req[3] {
	case 0x01:
		ip := make([]byte, 4)
		if _, err := io.ReadFull(conn, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	case 0x03:
		lb := make([]byte, 1)
		if _, err := io.ReadFull(conn, lb); err != nil {
			return
		}
		name := make([]byte, int(lb[0]))
		if _, err := io.ReadFull(conn, name); err != nil {
			return
		}
		host = string(name)
	case 0x04:
		ip := make([]byte, 16)
		if _, err := io.ReadFull(conn, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	default:
		return
	}
	port := make([]byte, 2)
	if _, err := io.ReadFull(conn, port); err != nil {
		return
	}
	fs.mu.Lock()
	fs.connects = append(fs.connects, fmt.Sprintf("%s:%d", host, binary.BigEndian.Uint16(port)))
	fs.mu.Unlock()

	reply := byte(0)
	httpStatus := ""
	if fs.onConnect != nil {
		reply, httpStatus = fs.onConnect(host)
	}
	if reply != 0 {
		conn.Write([]byte{0x05, reply, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	if _, err := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0}); err != nil {
		return
	}
	if httpStatus == "" {
		httpStatus = "200 OK"
	}
	body := "ok"
	resp := fmt.Sprintf("HTTP/1.1 %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", httpStatus, len(body), body)
	// Read whatever the client sent so its write does not fail, then answer.
	br := bufio.NewReader(conn)
	if line, err := br.ReadString('\n'); err == nil && line != "" {
		for {
			l, err := br.ReadString('\n')
			if err != nil || l == "\r\n" || l == "\n" {
				break
			}
		}
	}
	conn.Write([]byte(resp))
}

func testDoctorProbeConfig() doctorProbeConfig {
	return doctorProbeConfig{
		TCPTimeout:       time.Second,
		HandshakeTimeout: time.Second,
		DNSConnect:       time.Second,
		FetchTimeout:     time.Second,
		TotalTimeout:     5 * time.Second,
		Concurrency:      4,
		Sites: []doctorProbeSite{
			{Host: "site-one.test", Path: "/", Port: 80},
			{Host: "site-two.test", Path: "/gen", Port: 80},
			{Host: "site-three.test", Path: "/small", Port: 80},
		},
		DNSSite: doctorProbeSite{Host: "dns-check.test", Path: "/", Port: 80},
	}
}

func TestDoctorHeldSampleSize(t *testing.T) {
	cases := []struct{ total, want int }{
		{0, 0}, {1, 1}, {20, 20}, {21, 20}, {50, 20}, {199, 20},
		{200, 20}, {201, 20}, {400, 40}, {500, 50}, {501, 50}, {1000, 50},
	}
	for _, tc := range cases {
		if got := doctorHeldSampleSize(tc.total); got != tc.want {
			t.Errorf("doctorHeldSampleSize(%d) = %d, want %d", tc.total, got, tc.want)
		}
	}
}

func makeHeldTargets(n int, sources map[string]int) []doctorHeldTarget {
	var out []doctorHeldTarget
	i := 0
	for _, src := range []string{"url", "file", "internal"} {
		for j := 0; j < sources[src]; j++ {
			i++
			out = append(out, doctorHeldTarget{
				Addr:   fmt.Sprintf("192.0.2.%d:1080", i),
				Source: src,
				Why:    "held by trim cap 10",
			})
		}
	}
	if len(out) < n {
		for i := len(out) + 1; i <= n; i++ {
			out = append(out, doctorHeldTarget{Addr: fmt.Sprintf("192.0.2.%d:1080", i), Source: "url"})
		}
	}
	return out
}

func TestSelectDoctorHeldTargetsSpreadsAcrossSources(t *testing.T) {
	targets := makeHeldTargets(100, map[string]int{"url": 70, "file": 20, "internal": 10})
	picked := selectDoctorHeldTargets(targets, false, rand.New(rand.NewSource(42)))
	if len(picked) != 20 {
		t.Fatalf("picked %d, want 20", len(picked))
	}
	bySource := map[string]int{}
	seen := map[string]bool{}
	for _, p := range picked {
		bySource[p.Source]++
		if seen[p.Addr] {
			t.Fatalf("duplicate pick %s", p.Addr)
		}
		seen[p.Addr] = true
	}
	// 1 each first, then 16 more in proportion, then the largest remainder.
	want := map[string]int{"url": 13, "file": 4, "internal": 3}
	for src, n := range want {
		if bySource[src] != n {
			t.Errorf("source %s picked %d, want %d (all=%v)", src, bySource[src], n, bySource)
		}
	}
	// Same seed gives the same pick; sorted output.
	again := selectDoctorHeldTargets(targets, false, rand.New(rand.NewSource(42)))
	for i := range picked {
		if picked[i].Addr != again[i].Addr {
			t.Fatalf("selection not deterministic: %v vs %v", picked, again)
		}
	}
	for i := 1; i < len(picked); i++ {
		if picked[i-1].Addr > picked[i].Addr {
			t.Fatalf("picked not sorted")
		}
	}
}

func TestSelectDoctorHeldTargetsSmallAndTestAll(t *testing.T) {
	// 20 or fewer: every held proxy.
	small := makeHeldTargets(12, map[string]int{"url": 12})
	if got := selectDoctorHeldTargets(small, false, rand.New(rand.NewSource(1))); len(got) != 12 {
		t.Errorf("12 held picked %d, want 12", len(got))
	}
	// More than 20, 10% with a floor of 20: 21 held picks 20.
	mid := makeHeldTargets(21, map[string]int{"url": 21})
	if got := selectDoctorHeldTargets(mid, false, rand.New(rand.NewSource(1))); len(got) != 20 {
		t.Errorf("21 held picked %d, want 20", len(got))
	}
	// --test-all overrides the sample.
	big := makeHeldTargets(100, map[string]int{"url": 70, "file": 20, "internal": 10})
	if got := selectDoctorHeldTargets(big, true, rand.New(rand.NewSource(1))); len(got) != 100 {
		t.Errorf("test-all picked %d, want 100", len(got))
	}
}

func TestProbeDoctorHeldProxyAllStepsWork(t *testing.T) {
	fs := startFakeSocksProxy(t, &fakeSocksProxy{})
	cfg := testDoctorProbeConfig()
	target := doctorHeldTarget{Addr: fs.addr(), Source: "url", Why: "held by trim cap 3"}
	res := probeDoctorHeldProxy(context.Background(), target, cfg)
	if res.FailedAt != "" {
		t.Fatalf("FailedAt = %q, want empty (steps=%+v fetches=%+v)", res.FailedAt, res.Steps, res.Fetches)
	}
	if len(res.Steps) != 3 {
		t.Fatalf("steps = %d, want 3: %+v", len(res.Steps), res.Steps)
	}
	for _, s := range res.Steps {
		if !s.OK {
			t.Errorf("step %s failed: %s", s.Name, s.Detail)
		}
	}
	if len(res.Fetches) != 3 {
		t.Fatalf("fetches = %d, want 3", len(res.Fetches))
	}
	for _, f := range res.Fetches {
		if !f.OK || f.Status != 200 {
			t.Errorf("fetch %+v, want ok 200", f)
		}
	}
	if res.Bytes <= 0 {
		t.Errorf("bytes = %d, want counted bytes", res.Bytes)
	}
	if strings.Contains(res.Address, "dns-check") {
		t.Errorf("unexpected address %q", res.Address)
	}
}

func TestProbeDoctorHeldProxyAuthSteps(t *testing.T) {
	// Proxy demands auth; the stored credentials work.
	fs := startFakeSocksProxy(t, &fakeSocksProxy{requireAuth: true, user: "u-1", pass: "p-1"})
	cfg := testDoctorProbeConfig()
	ok := probeDoctorHeldProxy(context.Background(), doctorHeldTarget{Addr: fs.addr(), User: "u-1", Password: "p-1"}, cfg)
	if ok.FailedAt != "" || !ok.Steps[1].OK {
		t.Fatalf("auth with credentials failed: %+v", ok)
	}

	// Proxy demands auth; no credentials are stored. Report the step and stop.
	miss := probeDoctorHeldProxy(context.Background(), doctorHeldTarget{Addr: fs.addr()}, cfg)
	if miss.FailedAt != doctorHeldTestStepHandshake {
		t.Fatalf("FailedAt = %q, want %q", miss.FailedAt, doctorHeldTestStepHandshake)
	}
	if len(miss.Steps) != 2 || miss.Steps[1].OK {
		t.Fatalf("steps = %+v, want tcp ok and handshake failed", miss.Steps)
	}
	if !strings.Contains(miss.Steps[1].Detail, "requires a username and password") {
		t.Errorf("detail = %q", miss.Steps[1].Detail)
	}
	if strings.Contains(miss.Steps[1].Detail, "p-1") {
		t.Errorf("detail leaked a password")
	}
	if len(miss.Fetches) != 0 {
		t.Errorf("fetch attempted after handshake failed")
	}

	// Proxy rejects the stored credentials.
	fs2 := startFakeSocksProxy(t, &fakeSocksProxy{requireAuth: true, user: "u-1", pass: "p-1", rejectAuth: true})
	bad := probeDoctorHeldProxy(context.Background(), doctorHeldTarget{Addr: fs2.addr(), User: "u-1", Password: "wrong-pw"}, cfg)
	if bad.FailedAt != doctorHeldTestStepHandshake {
		t.Fatalf("FailedAt = %q, want handshake", bad.FailedAt)
	}
	if !strings.Contains(bad.Steps[1].Detail, "rejected") {
		t.Errorf("detail = %q", bad.Steps[1].Detail)
	}
}

func TestProbeDoctorHeldProxyReportsFailedStep(t *testing.T) {
	cfg := testDoctorProbeConfig()

	// TCP connect fails: point at a port that was just closed.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	ln.Close()
	tcp := probeDoctorHeldProxy(context.Background(), doctorHeldTarget{Addr: closedAddr}, cfg)
	if tcp.FailedAt != doctorHeldTestStepTCP {
		t.Fatalf("FailedAt = %q, want %q", tcp.FailedAt, doctorHeldTestStepTCP)
	}
	if len(tcp.Steps) != 1 || tcp.Steps[0].OK {
		t.Fatalf("steps = %+v", tcp.Steps)
	}

	// DNS through the proxy fails for the DNS host only; the other sites work.
	fs := startFakeSocksProxy(t, &fakeSocksProxy{onConnect: func(host string) (byte, string) {
		if host == "dns-check.test" {
			return 0x04, ""
		}
		return 0, "200 OK"
	}})
	dns := probeDoctorHeldProxy(context.Background(), doctorHeldTarget{Addr: fs.addr()}, cfg)
	if dns.FailedAt != doctorHeldTestStepDNS {
		t.Fatalf("FailedAt = %q, want %q", dns.FailedAt, doctorHeldTestStepDNS)
	}
	if dns.Steps[2].OK || !strings.Contains(dns.Steps[2].Detail, "0x04") {
		t.Errorf("dns step = %+v", dns.Steps[2])
	}
	if len(dns.Fetches) != 3 || !dns.Fetches[0].OK {
		t.Errorf("fetches should still run after a DNS failure: %+v", dns.Fetches)
	}

	// DNS works; every web fetch answers 503.
	fs2 := startFakeSocksProxy(t, &fakeSocksProxy{onConnect: func(host string) (byte, string) {
		return 0, "503 Service Unavailable"
	}})
	web := probeDoctorHeldProxy(context.Background(), doctorHeldTarget{Addr: fs2.addr()}, cfg)
	if web.FailedAt != doctorHeldTestStepWeb {
		t.Fatalf("FailedAt = %q, want %q", web.FailedAt, doctorHeldTestStepWeb)
	}
	for _, f := range web.Fetches {
		if f.OK || f.Status != 503 || !strings.Contains(f.Detail, "HTTP 503") {
			t.Errorf("fetch = %+v, want failed HTTP 503", f)
		}
	}

	// Two sites work, one fails: no failed step, fetch list shows what failed.
	fs3 := startFakeSocksProxy(t, &fakeSocksProxy{onConnect: func(host string) (byte, string) {
		if host == "site-two.test" {
			return 0x05, ""
		}
		return 0, "204 No Content"
	}})
	part := probeDoctorHeldProxy(context.Background(), doctorHeldTarget{Addr: fs3.addr()}, cfg)
	if part.FailedAt != "" {
		t.Fatalf("partial success FailedAt = %q, want empty", part.FailedAt)
	}
	okCount := 0
	for _, f := range part.Fetches {
		if f.OK {
			okCount++
		}
	}
	if okCount != 2 {
		t.Errorf("ok fetches = %d, want 2: %+v", okCount, part.Fetches)
	}
}

func TestRunDoctorHeldProxyTestsSamplesAndSorts(t *testing.T) {
	fs := startFakeSocksProxy(t, &fakeSocksProxy{})
	cfg := testDoctorProbeConfig()
	var targets []doctorHeldTarget
	for i := 1; i <= 25; i++ {
		targets = append(targets, doctorHeldTarget{Addr: fs.addr(), Source: "url"})
	}
	out := runDoctorHeldProxyTests(context.Background(), targets, doctorHeldTestOptions{RNG: rand.New(rand.NewSource(7)), Cfg: cfg})
	if out.Total != 25 || out.Tested != 20 || !out.Sampled {
		t.Fatalf("total=%d tested=%d sampled=%v, want 25/20/true", out.Total, out.Tested, out.Sampled)
	}
	if len(out.Results) != 20 {
		t.Fatalf("results = %d, want 20", len(out.Results))
	}
	if out.BytesPerProxy <= 0 || out.BytesTotal <= 0 {
		t.Errorf("bytes not reported: total=%d per=%d", out.BytesTotal, out.BytesPerProxy)
	}

	all := runDoctorHeldProxyTests(context.Background(), targets, doctorHeldTestOptions{TestAll: true, RNG: rand.New(rand.NewSource(7)), Cfg: cfg})
	if all.Total != 25 || all.Tested != 25 || all.Sampled {
		t.Fatalf("test-all total=%d tested=%d sampled=%v, want 25/25/false", all.Total, all.Tested, all.Sampled)
	}
}

func TestDoctorHeldTargetsCollectAddsCredentialsAndDedupes(t *testing.T) {
	state := &doctorProxyState{Proxies: map[string]doctorProxyEntry{
		"192.0.2.10:1080\x1fproxyuser": {ID: 7, Health: "", Source: "url", LastLaunchError: "held by trim cap 3"},
	}}
	urlState := &doctorProxyURLState{Cache: map[string]doctorProxyURLEntry{
		"192.0.2.10:1080": {User: "proxyuser", Password: "proxypass-secret"},
		"192.0.2.11:1080": {User: "u11", Password: "p11-secret"},
	}}
	var targets []doctorHeldTarget
	creds := doctorHeldCreds{urlState: urlState, state: state}
	addDoctorHeldTarget(&targets, doctorHeldTarget{Addr: "192.0.2.10:1080", Source: "url", Why: "Held by trim cap 3."}, creds)
	addDoctorHeldTarget(&targets, doctorHeldTarget{Addr: "192.0.2.10:1080", Source: "url", Why: "held by client limit"}, creds)
	addDoctorHeldTarget(&targets, doctorHeldTarget{Addr: "192.0.2.11:1080", Source: "url", Why: "held by client limit"}, creds)
	addDoctorHeldTarget(&targets, doctorHeldTarget{Addr: "direct", Source: "url"}, creds)
	if len(targets) != 2 {
		t.Fatalf("targets = %+v, want 2 deduped without direct", targets)
	}
	if targets[0].User != "proxyuser" || targets[0].Password != "proxypass-secret" {
		t.Errorf("credentials not filled from proxy_url.json: %+v", targets[0])
	}
	if targets[0].Why != "Held by trim cap 3" {
		t.Errorf("why = %q", targets[0].Why)
	}
	if targets[1].User != "u11" || targets[1].Password != "p11-secret" {
		t.Errorf("credentials not filled for 192.0.2.11: %+v", targets[1])
	}

	// A proxy held by the client limit uses the raw address, not the masked one.
	report := &ProxyDoctorReport{state: state, urlState: urlState}
	appendDoctorClientHeldTargets(report, []ProxyDoctorHeld{
		{rawProxy: "192.0.2.22:1080", Proxy: "masked.example:1", ProxyID: 9, Cause: "network_checks"},
		{rawProxy: "direct", Proxy: "direct"},
	})
	if len(report.heldTargets) != 1 || report.heldTargets[0].Addr != "192.0.2.22:1080" {
		t.Fatalf("client-held targets = %+v", report.heldTargets)
	}
	if report.heldTargets[0].Why != "held by client limit" {
		t.Errorf("why = %q", report.heldTargets[0].Why)
	}
}

func TestFormatDoctorHeldTestLineNamesFailedStep(t *testing.T) {
	line := formatDoctorHeldTestLine(ProxyDoctorHeldProxyTest{
		Address: "192.0.2.9:1080",
		Source:  "url",
		Why:     "held by trim cap 2",
		Steps: []ProxyDoctorHeldTestStep{
			{Name: "tcp", OK: true, MS: 5},
			{Name: "handshake_auth", OK: true, MS: 4},
			{Name: "dns", OK: false, MS: 10, Detail: "SOCKS5 reply 0x04"},
		},
		Fetches: []ProxyDoctorHeldTestFetch{
			{Host: "example.com", OK: true, Status: 200, MS: 40},
			{Host: "cp.cloudflare.com", OK: false, MS: 12, Detail: "timed out"},
		},
	})
	for _, want := range []string{
		"192.0.2.9:1080", "held by trim cap 2", "source url",
		"tcp ok 5ms", "handshake+auth ok 4ms", "dns FAILED: SOCKS5 reply 0x04",
		"web 1/2", "example.com ok 40ms", "cp.cloudflare.com failed: timed out",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("line missing %q: %s", want, line)
		}
	}
}

func TestProxyDoctorRunsHeldProxiesTestsAndRedacts(t *testing.T) {
	_, stateDir := setupDoctorFixtureHome(t)
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version":    2,
		"started_at": "2026-12-06T20:00:00Z",
		"proxies": map[string]any{
			"192.0.2.10:1080\x1fproxyuser": map[string]any{
				"id": 1, "health": "up", "source": "url",
			},
			"192.0.2.20:1080\x1fproxyuser": map[string]any{
				"id": 2, "health": "", "source": "url",
				"last_launch_error": "held by trim cap 3",
			},
		},
	})
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy_url.json"), map[string]any{
		"cache": map[string]any{
			"192.0.2.10:1080": map[string]any{"user": "proxyuser", "password": "proxypass-secret"},
			"192.0.2.20:1080": map[string]any{"user": "proxyuser", "password": "proxypass-secret"},
		},
	})
	writeDoctorJSON(t, filepath.Join(stateDir, "held_why.json"), map[string]any{
		"updated": "2026-12-06T22:54:00Z",
		"clients": []map[string]any{
			{"proxy": "192.0.2.10:1080", "proxy_id": 1, "cause": "network_checks", "check_status": "failed", "checked_at": "2026-12-06T22:50:00Z"},
			{"proxy": "direct", "cause": "network_checks"},
		},
	})
	if err := os.WriteFile(filepath.Join(stateDir, "proxy_trim"), []byte("3\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotTargets []doctorHeldTarget
	var gotOpts doctorHeldTestOptions
	orig := doctorHeldTestRunner
	doctorHeldTestRunner = func(ctx context.Context, targets []doctorHeldTarget, opts doctorHeldTestOptions) *ProxyDoctorHeldTests {
		gotTargets = append([]doctorHeldTarget(nil), targets...)
		gotOpts = opts
		return &ProxyDoctorHeldTests{
			Total:         len(targets),
			Tested:        len(targets),
			BytesTotal:    6144,
			BytesPerProxy: 3072,
			Results: []ProxyDoctorHeldProxyTest{
				{
					Address: "192.0.2.20:1080",
					Source:  "url",
					Why:     "Held by trim cap 3",
					Steps: []ProxyDoctorHeldTestStep{
						{Name: "tcp", OK: true, MS: 3},
						{Name: "handshake_auth", OK: true, MS: 4},
						{Name: "dns", OK: true, MS: 6},
					},
					Fetches: []ProxyDoctorHeldTestFetch{
						{Host: "example.com", OK: true, Status: 200, MS: 50},
						{Host: "cp.cloudflare.com", OK: true, Status: 204, MS: 30},
						{Host: "www.msftconnecttest.com", OK: true, Status: 200, MS: 20},
					},
				},
			},
		}
	}
	t.Cleanup(func() { doctorHeldTestRunner = orig })

	textOut, err := runDoctorCapture(t)
	doctorWantExit(t, err, 2)
	if len(gotTargets) != 2 {
		t.Fatalf("runner targets = %+v, want the held placeholder and the client-held proxy", gotTargets)
	}
	addrs := map[string]string{}
	for _, tg := range gotTargets {
		addrs[tg.Addr] = tg.Why
	}
	if addrs["192.0.2.20:1080"] != "Held by trim cap 3" {
		t.Errorf("cap-held target why = %q", addrs["192.0.2.20:1080"])
	}
	if addrs["192.0.2.10:1080"] != "held by client limit" {
		t.Errorf("client-held target why = %q", addrs["192.0.2.10:1080"])
	}
	for _, tg := range gotTargets {
		if tg.Password != "proxypass-secret" {
			t.Errorf("target %s missing cached credentials: %+v", tg.Addr, tg)
		}
	}
	for _, want := range []string{
		"Held proxy tests: tested 2 of 2 held proxies.",
		"192.0.2.20:1080", "tcp ok 3ms", "handshake+auth ok 4ms", "dns ok 6ms", "web 3/3",
		"Test data: about 3.0 KB per tested proxy",
	} {
		if !strings.Contains(textOut, want) {
			t.Errorf("text missing %q in output:\n%s", want, textOut)
		}
	}
	for _, secret := range []string{"proxyuser", "proxypass-secret"} {
		if strings.Contains(textOut, secret) {
			t.Errorf("text output leaked %q:\n%s", secret, textOut)
		}
	}

	jsonOut, err := runDoctorCapture(t, "--json")
	doctorWantExit(t, err, 2)
	for _, secret := range []string{"proxyuser", "proxypass-secret"} {
		if strings.Contains(jsonOut, secret) {
			t.Errorf("JSON output leaked %q", secret)
		}
	}
	var decoded ProxyDoctorReport
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, jsonOut)
	}
	if decoded.HeldTests == nil || decoded.HeldTests.Total != 2 || decoded.HeldTests.Tested != 2 {
		t.Fatalf("held_tests = %+v", decoded.HeldTests)
	}
	if decoded.HeldTests.BytesPerProxy != 3072 {
		t.Errorf("bytes_per_proxy = %d", decoded.HeldTests.BytesPerProxy)
	}

	// --test-all is passed through to the runner.
	gotOpts = doctorHeldTestOptions{}
	if _, err := runDoctorCapture(t, "--test-all"); err != nil {
		doctorWantExit(t, err, 2)
	}
	if !gotOpts.TestAll {
		t.Errorf("--test-all did not reach the runner: %+v", gotOpts)
	}

	// --dry-run runs no test and says so.
	called := false
	doctorHeldTestRunner = func(ctx context.Context, targets []doctorHeldTarget, opts doctorHeldTestOptions) *ProxyDoctorHeldTests {
		called = true
		return nil
	}
	dryOut, err := runDoctorCapture(t, "--dry-run")
	doctorWantExit(t, err, 2)
	if called {
		t.Errorf("--dry-run ran held-proxy tests")
	}
	if !strings.Contains(dryOut, "Held proxy tests: tested 0 of 2 held proxies (skipped: --dry-run).") {
		t.Errorf("dry-run output missing skip line:\n%s", dryOut)
	}
}

func TestProxyDoctorTestAllFlagIsDoctorOnly(t *testing.T) {
	_, _ = setupDoctorFixtureHome(t)
	err := Run([]string{"proxy", "add", "--test-all", "/nonexistent"})
	if err == nil || !strings.Contains(err.Error(), "--test-all") {
		t.Fatalf("proxy add --test-all err = %v, want unknown flag", err)
	}
	err = Run([]string{"proxy", "doctor", "--test-all=bogus"})
	if err == nil {
		t.Fatalf("proxy doctor --test-all=bogus should be rejected")
	}
}
