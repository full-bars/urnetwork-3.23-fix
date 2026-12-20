package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestReadSHMLog_NotExist(t *testing.T) {
	out, err := readSHMLog("/tmp/does-not-exist-urnetwork.log", 0)
	if err == nil {
		t.Fatal("expected error for missing log file")
	}
	if out != "" {
		t.Fatalf("expected empty output, got %q", out)
	}
}

func TestReadSHMLog_AllLines(t *testing.T) {
	f, err := os.CreateTemp("", "urnetwork-test-*.log")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	f.WriteString("line1\nline2\nline3\n")
	f.Close()

	out, err := readSHMLog(f.Name(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if out != "line1\nline2\nline3\n" {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestNextProxyID_MonotonicallyIncreasing(t *testing.T) {
	atomic.StoreInt64(&proxyIDCounter, 0)

	id0 := nextProxyID()
	id1 := nextProxyID()
	id2 := nextProxyID()

	if id0 != 0 || id1 != 1 || id2 != 2 {
		t.Fatalf("expected 0,1,2 got %d,%d,%d", id0, id1, id2)
	}
}

func TestInitProxyIDCounter_StartsAboveExisting(t *testing.T) {
	atomic.StoreInt64(&proxyIDCounter, 0)
	initProxyIDCounter(10)
	id := nextProxyID()
	if id != 11 {
		t.Fatalf("expected first ID after init to be 11, got %d", id)
	}
}

func TestInitProxyIDCounter_NoopIfAlreadyHigher(t *testing.T) {
	atomic.StoreInt64(&proxyIDCounter, 100)
	initProxyIDCounter(5)
	id := nextProxyID()
	if id != 100 {
		t.Fatalf("expected counter unchanged at 100, got %d", id)
	}
}

func TestWriteReadProxyState_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "proxy.state")

	s := &ProxyState{
		Source:    "/app/proxy.txt",
		StartedAt: time.Now().Truncate(time.Second),
		NextID:    5,
		Proxies: map[string]ProxyEntry{
			"1.2.3.4:1080": {ID: 0, Health: "up"},
			"5.6.7.8:1080": {ID: 1, Health: "dead"},
		},
	}

	if err := writeProxyStateTo(path, s); err != nil {
		t.Fatal(err)
	}

	got, err := readProxyStateFrom(path)
	if err != nil {
		t.Fatal(err)
	}

	if got.Source != s.Source {
		t.Errorf("source: got %q want %q", got.Source, s.Source)
	}
	if got.NextID != s.NextID {
		t.Errorf("nextID: got %d want %d", got.NextID, s.NextID)
	}
	if len(got.Proxies) != 2 {
		t.Errorf("proxies: got %d want 2", len(got.Proxies))
	}
}

func TestReadProxyState_NotExist(t *testing.T) {
	s, err := readProxyStateFrom("/tmp/does-not-exist-proxy.state")
	if err != nil {
		t.Fatal(err)
	}
	if s.Proxies == nil {
		t.Fatal("expected non-nil Proxies map")
	}
}

func TestResolveProxyID_ExistingAddressKeepsID(t *testing.T) {
	s := &ProxyState{
		Proxies: map[string]ProxyEntry{
			"1.2.3.4:1080": {ID: 42},
		},
	}
	atomic.StoreInt64(&proxyIDCounter, 100)
	id := resolveProxyID(s, "1.2.3.4:1080")
	if id != 42 {
		t.Fatalf("expected existing ID 42, got %d", id)
	}
}

func TestResolveProxyID_NewAddressGetsNextID(t *testing.T) {
	s := &ProxyState{Proxies: map[string]ProxyEntry{}}
	atomic.StoreInt64(&proxyIDCounter, 7)
	id := resolveProxyID(s, "9.9.9.9:1080")
	if id != 7 {
		t.Fatalf("expected ID 7, got %d", id)
	}
	if _, ok := s.Proxies["9.9.9.9:1080"]; !ok {
		t.Fatal("expected address to be stored in state")
	}
}

func TestReadSHMLog_LastN(t *testing.T) {
	f, err := os.CreateTemp("", "urnetwork-test-*.log")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	f.WriteString("line1\nline2\nline3\nline4\nline5\n")
	f.Close()

	out, err := readSHMLog(f.Name(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if out != "line4\nline5\n" {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestProxyReloadTrigger_WriteAndRead(t *testing.T) {
	writeReloadTriggerDebounce = 0
	lastReloadTriggerTime.ts = time.Time{}
	t.Cleanup(func() { writeReloadTriggerDebounce = 30 * time.Second })

	dir := t.TempDir()
	path := filepath.Join(dir, "proxy.reload")

	if err := writeReloadTrigger(path); err != nil {
		t.Fatal(err)
	}
	seq1, err := readReloadSeq(path)
	if err != nil {
		t.Fatal(err)
	}
	if seq1 != 1 {
		t.Fatalf("expected seq 1, got %d", seq1)
	}

	if err := writeReloadTrigger(path); err != nil {
		t.Fatal(err)
	}
	seq2, err := readReloadSeq(path)
	if err != nil {
		t.Fatal(err)
	}
	if seq2 != 2 {
		t.Fatalf("expected seq 2, got %d", seq2)
	}
}

func TestReadReloadSeq_NotExist(t *testing.T) {
	seq, err := readReloadSeq("/tmp/does-not-exist-proxy.reload")
	if err != nil {
		t.Fatal(err)
	}
	if seq != 0 {
		t.Fatalf("expected seq 0 for missing file, got %d", seq)
	}
}

func TestAcquireProxyLock_SecondFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "proxy.lock")

	rel, err := acquireProxyLockAt(path)
	if err != nil {
		t.Fatal(err)
	}
	// Second acquisition must fail while the first is held
	if _, err := acquireProxyLockAt(path); err == nil {
		t.Fatal("expected second lock acquisition to fail")
	}
	rel()
	// After release, acquisition should succeed again
	rel2, err := acquireProxyLockAt(path)
	if err != nil {
		t.Fatalf("expected lock acquisition to succeed after release, got %v", err)
	}
	rel2()
}

func TestWriteProxyConfig_AutoReloadTrigger(t *testing.T) {
	writeReloadTriggerDebounce = 0
	lastReloadTriggerTime.ts = time.Time{}
	t.Cleanup(func() { writeReloadTriggerDebounce = 30 * time.Second })

	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)

	config := &ProxyConfig{
		Servers: map[string]string{
			"1.1.1.1:1080": "key1",
		},
	}

	writeProxyConfig(config)

	reloadPath := filepath.Join(dir, ".urnetwork", "proxy.reload")
	seq, err := readReloadSeq(reloadPath)
	if err != nil {
		t.Fatalf("failed to read reload sequence: %v", err)
	}
	if seq != 1 {
		t.Fatalf("expected trigger sequence to be 1 after first write, got %d", seq)
	}

	writeProxyConfig(config)
	seq, err = readReloadSeq(reloadPath)
	if err != nil {
		t.Fatalf("failed to read reload sequence: %v", err)
	}
	if seq != 2 {
		t.Fatalf("expected trigger sequence to be 2 after second write, got %d", seq)
	}
}

// TestProxyAuthRetryDelay_429ScalesWithAttempt is a regression test for a
// live deployment observation: 429 (rate-limited) auth failures were using
// the same flat 0.5-10.5s jitter as ordinary timeouts, so a batch of proxies
// hitting 429s together kept retrying at the same rate that triggered the
// 429s in the first place. 429 delays must grow with the attempt count
// instead.
func TestProxyAuthRetryDelay_429ScalesWithAttempt(t *testing.T) {
	err := errors.New("429 Too Many Requests: <html error page, 162 bytes>")

	d1 := proxyAuthRetryDelay(err, 1)
	if d1 < 5*time.Second || d1 > 10*time.Second {
		t.Fatalf("attempt 1: expected delay in [5s,10s], got %v", d1)
	}

	d3 := proxyAuthRetryDelay(err, 3)
	if d3 < 15*time.Second || d3 > 20*time.Second {
		t.Fatalf("attempt 3: expected delay in [15s,20s], got %v", d3)
	}

	dCap := proxyAuthRetryDelay(err, 100)
	if dCap != 60*time.Second {
		t.Fatalf("expected delay to cap at 60s for a high attempt count, got %v", dCap)
	}
}

// TestProxyAuthRetryDelay_NonRateLimitScalesGentlyWithAttempt is a regression
// test for a live deployment observation: ordinary errors (timeouts,
// connection refused, etc.) used the exact same flat 0.5-10.5s jitter
// regardless of attempt count, so a proven proxy's 9th retry got no more
// breathing room than its 1st. Delay must still grow with attempt, just
// gentler and with a lower cap than the explicit-429 schedule.
func TestProxyAuthRetryDelay_NonRateLimitScalesGentlyWithAttempt(t *testing.T) {
	err := errors.New("Timeout.")

	d1 := proxyAuthRetryDelay(err, 1)
	if d1 < 500*time.Millisecond || d1 > 3500*time.Millisecond {
		t.Fatalf("attempt 1: expected delay in [0.5s,3.5s], got %v", d1)
	}

	d3 := proxyAuthRetryDelay(err, 3)
	if d3 < 2500*time.Millisecond || d3 > 5500*time.Millisecond {
		t.Fatalf("attempt 3: expected delay in [2.5s,5.5s], got %v", d3)
	}

	dCap := proxyAuthRetryDelay(err, 100)
	if dCap != 15*time.Second {
		t.Fatalf("expected delay to cap at 15s for a high attempt count, got %v", dCap)
	}
}

func TestTagProxySourceIfUnset_SetsOnFirstCall(t *testing.T) {
	s := &ProxyState{Proxies: map[string]ProxyEntry{}}
	tagProxySourceIfUnset(s, "1.2.3.4:1080", "url")
	if got := s.Proxies["1.2.3.4:1080"].Source; got != "url" {
		t.Fatalf("expected source %q, got %q", "url", got)
	}
}

func TestTagProxySourceIfUnset_DoesNotOverwriteExisting(t *testing.T) {
	s := &ProxyState{Proxies: map[string]ProxyEntry{
		"1.2.3.4:1080": {ID: 1, Source: "file"},
	}}
	tagProxySourceIfUnset(s, "1.2.3.4:1080", "url")
	if got := s.Proxies["1.2.3.4:1080"].Source; got != "file" {
		t.Fatalf("expected source to remain %q, got %q", "file", got)
	}
}

// TestClassifyAuthFailureCause is a regression test for a bug found during
// live fleet deployment testing: "proxy unreachable" (synthesized by the
// local TCP reachability probe before any auth attempt is made, meaning the
// API was never contacted) was bundled into the same cause string as real
// network errors reaching the API. On a public proxy list that's mostly
// dead entries, this made nearly all give-ups look like API outages in the
// logs, when almost none of them were.
func TestClassifyAuthFailureCause(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		direct bool
		want   string
	}{
		{
			name: "proxy unreachable gets its own cause, not lumped with API errors",
			err:  errors.New("proxy unreachable: 1.2.3.4:1080"),
			want: "proxy itself is unreachable (dead/offline SOCKS endpoint — not an API issue)",
		},
		{
			name:   "context deadline exceeded on DIRECT path is a real network error",
			err:    context.DeadlineExceeded,
			direct: true,
			want:   "network error reaching API (check connectivity to api.bringyour.com)",
		},
		{
			name:   "context canceled on DIRECT path is a real network error",
			err:    context.Canceled,
			direct: true,
			want:   "network error reaching API (check connectivity to api.bringyour.com)",
		},
		{
			name:   "Timeout substring on DIRECT path is a real network error",
			err:    errors.New("request Timeout after 30s"),
			direct: true,
			want:   "network error reaching API (check connectivity to api.bringyour.com)",
		},
		{
			name:   "connection refused on DIRECT path is a real network error",
			err:    errors.New("dial tcp: connection refused"),
			direct: true,
			want:   "network error reaching API (check connectivity to api.bringyour.com)",
		},
		{
			name: "untagged timeout through proxy never blames api.bringyour.com",
			err:  context.DeadlineExceeded,
			want: "proxy path timed out or failed before reaching the API (check proxy reachability and SOCKS5 support)",
		},
		{
			name: "untagged connection refused through proxy never blames api.bringyour.com",
			err:  errors.New("dial tcp: connection refused"),
			want: "proxy path timed out or failed before reaching the API (check proxy reachability and SOCKS5 support)",
		},
		{
			name: "stage TCP connect failed",
			err:  connect.WrapProxyDialStage(1, connect.ProxyDialStageTCPConnect, nil, errors.New("dial tcp: connection refused")),
			want: "proxy TCP connect failed (proxy port unreachable or refused)",
		},
		{
			name: "stage greeting silent",
			err:  connect.WrapProxyDialStage(1, connect.ProxyDialStageGreetingSilent, nil, context.DeadlineExceeded),
			want: "proxy accepted the connection but did not answer the SOCKS5 handshake (is it an HTTP proxy? URnetwork needs SOCKS5)",
		},
		{
			name: "stage greeting HTTP reply",
			err:  connect.WrapProxyDialStage(1, connect.ProxyDialStageGreetingHTTP, []byte("HTTP/1.1 400"), errors.New("unexpected protocol version 72")),
			want: "proxy answered the SOCKS5 handshake with an HTTP reply (this is an HTTP proxy, URnetwork needs SOCKS5)",
		},
		{
			name: "stage greeting non-SOCKS reply",
			err:  connect.WrapProxyDialStage(1, connect.ProxyDialStageGreetingNonSocks, []byte("SSH-2.0"), errors.New("unexpected protocol version 83")),
			want: "proxy answered the SOCKS5 handshake with a non-SOCKS reply (is it an HTTP proxy? URnetwork needs SOCKS5)",
		},
		{
			name: "stage SOCKS5 auth rejected",
			err:  connect.WrapProxyDialStage(1, connect.ProxyDialStageAuth, nil, errors.New("username/password authentication failed")),
			want: "proxy rejected SOCKS5 authentication (check proxy username and password)",
		},
		{
			name: "stage SOCKS5 connect failed",
			err:  connect.WrapProxyDialStage(1, connect.ProxyDialStageConnect, nil, errors.New("host unreachable")),
			want: "proxy tunnel to the API failed (proxy could not reach the destination)",
		},
		{
			name: "timeout after tunnel established may blame api.bringyour.com",
			err:  connect.WrapProxyDialStage(1, connect.ProxyDialStageEstablished, nil, context.DeadlineExceeded),
			want: "network error reaching API (check connectivity to api.bringyour.com)",
		},
		{
			name: "a TLS handshake timeout is the proxy path, not the API",
			err:  errors.New("tls handshake timeout after 1m0s"),
			want: "proxy tunnel stalled (TLS handshake timeout through the proxy, not the API)",
		},
		{
			name:   "a TLS handshake timeout on the DIRECT path is an API reachability error, not a proxy tunnel",
			err:    errors.New("tls handshake timeout after 1m0s"),
			direct: true,
			want:   "network error reaching API (check connectivity to api.bringyour.com)",
		},
		{
			name: "a connection reset is the proxy path, not the API",
			err:  errors.New("read tcp 10.0.0.1:1234->1.2.3.4:1080: connection reset by peer"),
			want: "proxy tunnel reset the connection (the proxy path, not the API)",
		},
		{
			name:   "a connection reset on the DIRECT path is an API reachability error",
			err:    errors.New("read tcp 10.0.0.1:1234->1.2.3.4:443: connection reset by peer"),
			direct: true,
			want:   "network error reaching API (check connectivity to api.bringyour.com)",
		},
		{
			name: "anything else is treated as a rejected token",
			err:  errors.New("401 unauthorized"),
			want: "API rejected token (check JWT validity)",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := classifyAuthFailureCause(c.err, !c.direct); got != c.want {
				t.Fatalf("classifyAuthFailureCause(%q, viaProxy=%v) = %q, want %q", c.err, !c.direct, got, c.want)
			}
		})
	}
}

// TestStartupSortOrder verifies that file-sourced and internal proxies sort
// before URL-sourced proxies, so backoffPacer gives them a head start.
func TestStartupSortOrder(t *testing.T) {
	settings := []*connect.ProxySettings{
		{Address: "url-a:1080"},
		{Address: "file-a:1080"},
		{Address: "url-b:1080"},
		{Address: "internal-a:1080"},
		{Address: "url-c:1080"},
		{Address: "file-b:1080"},
	}
	sourceOf := map[string]string{
		"url-a:1080":      "url",
		"file-a:1080":     "file",
		"url-b:1080":      "url",
		"internal-a:1080": "internal",
		"url-c:1080":      "url",
		"file-b:1080":     "file",
	}

	sort.SliceStable(settings, func(i, j int) bool {
		si := sourceOf[settings[i].Address]
		sj := sourceOf[settings[j].Address]
		if si == "url" && sj != "url" {
			return false
		}
		if si != "url" && sj == "url" {
			return true
		}
		return false
	})

	got := make([]string, len(settings))
	for i, s := range settings {
		got[i] = sourceOf[s.Address]
	}

	want := []string{"file", "internal", "file", "url", "url", "url"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("position %d: got source %q for %s, want %q", i, got[i], settings[i].Address, want[i])
		}
	}
}

// TestBackoffPacer_ZeroStagger verifies that a zero stagger returns
// immediately (no delay), and that context cancellation aborts the wait.
func TestBackoffPacer_ZeroStagger(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Zero stagger must return true immediately
	start := time.Now()
	ok := backoffPacer(100, 0, time.Now(), ctx)
	if !ok {
		t.Fatal("zero stagger must return true")
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("zero stagger took %v, expected near-instant return", elapsed)
	}

	// Canceled context with non-zero stagger must return false.
	// Use n=50 with 10ms stagger so the wait is ~500ms — long enough
	// for cancellation to take effect, short enough to keep the test fast.
	cancelCtx, cancelFn := context.WithCancel(context.Background())
	cancelFn()
	time.Sleep(5 * time.Millisecond) // let cancellation propagate
	ok = backoffPacer(50, 10, time.Now(), cancelCtx)
	if ok {
		t.Fatal("canceled context with non-zero stagger must return false")
	}
}

func TestAtomicWriteFile_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.file")

	data := []byte("hello world")
	if err := atomicWriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(data) {
		t.Fatalf("expected %q, got %q", string(data), string(got))
	}

	// Verify no temp file left behind
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("expected no .tmp files, found %s", e.Name())
		}
	}
}

func TestAtomicWriteFile_Overwrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.file")

	if err := atomicWriteFile(path, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteFile(path, []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "second" {
		t.Fatalf("expected 'second', got %q", string(got))
	}
}

func TestApplyStagedSession_NoMarkerNoop(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)

	urDir := filepath.Join(dir, ".urnetwork")
	os.MkdirAll(urDir, 0700)

	// Create a real file that should NOT be touched
	marker := filepath.Join(urDir, "should-survive")
	os.WriteFile(marker, []byte("keep me"), 0600)

	applyStagedSession()

	// Verify marker still exists untouched
	if _, err := os.Stat(marker); os.IsNotExist(err) {
		t.Fatal("file was touched despite no staged session")
	}
}

func TestApplyStagedSession_AppliesFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)

	urDir := filepath.Join(dir, ".urnetwork")
	stagingDir := filepath.Join(urDir, ".session-staging")
	pending := filepath.Join(urDir, ".session-pending")

	os.MkdirAll(stagingDir, 0700)

	// Write fake identity files into staging
	os.WriteFile(filepath.Join(stagingDir, "jwt"), []byte("new-jwt"), 0600)
	os.WriteFile(filepath.Join(stagingDir, ".client_jwts.json"), []byte(`{"x":"y"}`), 0600)
	os.WriteFile(filepath.Join(stagingDir, ".provider.key"), []byte("new-key"), 0600)

	// Write marker
	os.WriteFile(pending, []byte("1"), 0600)

	applyStagedSession()

	// Verify files were moved
	for _, f := range []string{"jwt", ".client_jwts.json", ".provider.key"} {
		got, err := os.ReadFile(filepath.Join(urDir, f))
		if err != nil {
			t.Fatalf("expected %s to exist: %v", f, err)
		}
		if len(got) == 0 {
			t.Fatalf("expected %s to be non-empty", f)
		}
	}

	// Verify staging dir and marker are cleaned up
	if _, err := os.Stat(stagingDir); !os.IsNotExist(err) {
		t.Fatal("staging dir was not cleaned up")
	}
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatal("pending marker was not cleaned up")
	}
}

func TestJwtNetworkId_Valid(t *testing.T) {
	// A minimal JWT with a network_id claim (unsigned — ParseUnverified is fine)
	// {"network_id":"test-network-123"}=eyJ... (pre-encoded)
	const testJwt = "eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0.eyJuZXR3b3JrX2lkIjoidGVzdC1uZXR3b3JrLTEyMyJ9."

	networkId, ok := jwtNetworkId(testJwt)
	if !ok {
		t.Fatal("expected successful extraction")
	}
	if networkId != "test-network-123" {
		t.Fatalf("expected network_id 'test-network-123', got %q", networkId)
	}
}

func TestJwtNetworkId_Invalid(t *testing.T) {
	// Garbage that won't parse as a JWT
	if _, ok := jwtNetworkId("not-a-jwt"); ok {
		t.Fatal("expected failure for garbage input")
	}

	// Empty string
	if _, ok := jwtNetworkId(""); ok {
		t.Fatal("expected failure for empty input")
	}
}

// TestIsLongRunningSubcommand is a regression test for a bug where
// URNETWORK_RAMLOGS=1 redirected stdout/stderr into the ramlog for every
// invocation of the binary, not just the long-running `provide` process —
// leaving one-shot CLI subcommands like `proxy remove-dead --preview` (run
// via `docker exec <container> ...`) producing no visible output at all to
// the caller. Only `provide`/`auth-provide` should trigger the redirect.
func TestIsLongRunningSubcommand(t *testing.T) {
	origArgs := os.Args
	defer func() { os.Args = origArgs }()

	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"provider", "provide"}, true},
		{[]string{"provider", "auth-provide"}, true},
		{[]string{"provider", "start"}, true},
		{[]string{"provider", "start", "--help"}, false},
		{[]string{"provider", "provide", "--port=8080"}, true},
		{[]string{"provider", "proxy", "remove-dead", "--preview"}, false},
		{[]string{"provider", "proxy", "summary"}, false},
		{[]string{"provider", "auth"}, false},
		{[]string{"provider"}, false},
		{[]string{}, false},
		// -h/--help/--version terminate via docopt before provide/auth-provide
		// ever actually runs long — must not trigger the redirect, or the
		// terminating output itself goes silent.
		{[]string{"provider", "provide", "--help"}, false},
		{[]string{"provider", "provide", "-h"}, false},
		{[]string{"provider", "provide", "--version"}, false},
		{[]string{"provider", "auth-provide", "--help"}, false},
		{[]string{"provider", "provide", "--port=8080", "--help"}, false},
	}
	for _, c := range cases {
		os.Args = c.args
		if got := isLongRunningSubcommand(); got != c.want {
			t.Errorf("isLongRunningSubcommand() with args %v = %v, want %v", c.args, got, c.want)
		}
	}
}

// enableProviderEncryption must turn the provider's serving client into
// EncryptionModeOpportunistic so it responds to post-quantum (Required)
// consumers' handshakes while still serving plaintext consumers. It must
// work whether or not EncryptionSettings was already populated (the provider
// loads cert/key PEMs into it earlier in provideWithProxy), and it must never
// pick Required (which would drop every non-PQE consumer).
func TestEnableProviderEncryption(t *testing.T) {
	t.Run("populates nil EncryptionSettings", func(t *testing.T) {
		settings := connect.DefaultClientSettings()
		settings.EncryptionSettings = nil
		enableProviderEncryption(settings)
		if settings.EncryptionSettings == nil {
			t.Fatal("expected EncryptionSettings to be populated")
		}
		if settings.EncryptionSettings.Mode != connect.EncryptionModeOpportunistic {
			t.Fatalf("expected Mode=EncryptionModeOpportunistic, got %v", settings.EncryptionSettings.Mode)
		}
	})

	t.Run("overrides existing Off mode to Opportunistic", func(t *testing.T) {
		settings := connect.DefaultClientSettings()
		// DefaultClientSettings ships EncryptionModeOff; simulate the provider
		// having loaded cert material into it (as provideWithProxy does).
		settings.EncryptionSettings.ProvideTlsCertificatePem = []byte("cert")
		settings.EncryptionSettings.ProvideTlsPrivateKeyPem = []byte("key")
		enableProviderEncryption(settings)
		if settings.EncryptionSettings.Mode != connect.EncryptionModeOpportunistic {
			t.Fatalf("expected Mode=EncryptionModeOpportunistic, got %v", settings.EncryptionSettings.Mode)
		}
	})

	t.Run("preserves cert/key material", func(t *testing.T) {
		settings := connect.DefaultClientSettings()
		settings.EncryptionSettings.ProvideTlsCertificatePem = []byte("cert-pem")
		settings.EncryptionSettings.ProvideTlsPrivateKeyPem = []byte("key-pem")
		enableProviderEncryption(settings)
		if string(settings.EncryptionSettings.ProvideTlsCertificatePem) != "cert-pem" {
			t.Fatalf("cert pem clobbered: %q", settings.EncryptionSettings.ProvideTlsCertificatePem)
		}
		if string(settings.EncryptionSettings.ProvideTlsPrivateKeyPem) != "key-pem" {
			t.Fatalf("key pem clobbered: %q", settings.EncryptionSettings.ProvideTlsPrivateKeyPem)
		}
	})

	t.Run("never picks Required", func(t *testing.T) {
		settings := connect.DefaultClientSettings()
		enableProviderEncryption(settings)
		if settings.EncryptionSettings.Mode == connect.EncryptionModeRequired {
			t.Fatal("provider must not run Required (would drop plaintext consumers)")
		}
	})
}

// TestEnableProviderEncryptionSessionManager proves the provider's serving
// settings (after enableProviderEncryption) produce a session manager that
// actually builds a server TLS config and runs in Opportunistic mode, so it
// can answer a post-quantum consumer's handshake. This protects the call site
// in provideWithProxy as well as the helper: if the enable call were dropped,
// ServerTlsConfig() would be nil again.
func TestEnableProviderEncryptionSessionManager(t *testing.T) {
	settings := connect.DefaultClientSettings()
	settings.EncryptionSettings.Mode = connect.EncryptionModeOff
	enableProviderEncryption(settings)

	client := connect.NewClient(
		context.Background(),
		connect.NewId(),
		connect.NewNoContractClientOob(),
		settings,
	)
	defer client.Close()

	mgr := client.EncryptionSessionManager()
	if mgr == nil {
		t.Fatal("expected an EncryptionSessionManager")
	}
	if mgr.Settings() == nil || mgr.Settings().Mode != connect.EncryptionModeOpportunistic {
		t.Fatalf("expected Mode=Opportunistic on manager settings, got %v", mgr.Settings())
	}
	if mgr.ServerTlsConfig() == nil {
		t.Fatal("expected ServerTlsConfig to be built (Mode != Off); provider cannot answer PQ handshakes without it")
	}
	if mgr.RequireEncryption() {
		t.Fatal("provider must not run in Required mode (would drop plaintext consumers)")
	}
}

// enableProviderEncryption must be a hard override to Opportunistic, not a
// conditional upgrade. If some earlier code path (or a future change to
// provideWithProxy) ever set Mode=Required before this call, the provider
// would refuse every consumer that cannot complete a PQE handshake. This
// guards against that regression by starting from Required and asserting the
// call still forces Opportunistic.
func TestEnableProviderEncryptionDowngradesRequiredMode(t *testing.T) {
	settings := connect.DefaultClientSettings()
	settings.EncryptionSettings.Mode = connect.EncryptionModeRequired

	enableProviderEncryption(settings)

	if settings.EncryptionSettings.Mode != connect.EncryptionModeOpportunistic {
		t.Fatalf("expected enableProviderEncryption to downgrade Required to Opportunistic, got %v", settings.EncryptionSettings.Mode)
	}
}

// enableProviderEncryption is called once per proxy/provide loop iteration
// in provideWithProxy, and could in principle run more than once against the
// same *ClientSettings if that loop is ever restructured. Calling it
// repeatedly must be idempotent: Mode stays Opportunistic and previously
// loaded cert/key material is never clobbered.
func TestEnableProviderEncryptionIdempotent(t *testing.T) {
	settings := connect.DefaultClientSettings()
	settings.EncryptionSettings.ProvideTlsCertificatePem = []byte("cert-pem")
	settings.EncryptionSettings.ProvideTlsPrivateKeyPem = []byte("key-pem")

	for i := 0; i < 3; i++ {
		enableProviderEncryption(settings)
	}

	if settings.EncryptionSettings.Mode != connect.EncryptionModeOpportunistic {
		t.Fatalf("expected Mode=EncryptionModeOpportunistic after repeated calls, got %v", settings.EncryptionSettings.Mode)
	}
	if string(settings.EncryptionSettings.ProvideTlsCertificatePem) != "cert-pem" {
		t.Fatalf("cert pem clobbered after repeated calls: %q", settings.EncryptionSettings.ProvideTlsCertificatePem)
	}
	if string(settings.EncryptionSettings.ProvideTlsPrivateKeyPem) != "key-pem" {
		t.Fatalf("key pem clobbered after repeated calls: %q", settings.EncryptionSettings.ProvideTlsPrivateKeyPem)
	}
}

// enableProviderEncryption must only touch Mode. It should not reset unrelated
// EncryptionSettings fields (e.g. timeouts, companion control flag) back to
// zero values or otherwise disturb them, since those are configured
// independently of the encryption mode toggle.
func TestEnableProviderEncryptionPreservesUnrelatedFields(t *testing.T) {
	settings := connect.DefaultClientSettings()
	wantTlsTimeout := settings.EncryptionSettings.TlsTimeout
	wantPollInterval := settings.EncryptionSettings.RequiredCipherPollInterval
	wantUseCompanion := settings.EncryptionSettings.EncryptionControlUseCompanion
	wantIdleTimeout := settings.EncryptionSettings.IdleTimeout

	enableProviderEncryption(settings)

	if settings.EncryptionSettings.TlsTimeout != wantTlsTimeout {
		t.Fatalf("TlsTimeout changed: got %v, want %v", settings.EncryptionSettings.TlsTimeout, wantTlsTimeout)
	}
	if settings.EncryptionSettings.RequiredCipherPollInterval != wantPollInterval {
		t.Fatalf("RequiredCipherPollInterval changed: got %v, want %v", settings.EncryptionSettings.RequiredCipherPollInterval, wantPollInterval)
	}
	if settings.EncryptionSettings.EncryptionControlUseCompanion != wantUseCompanion {
		t.Fatalf("EncryptionControlUseCompanion changed: got %v, want %v", settings.EncryptionSettings.EncryptionControlUseCompanion, wantUseCompanion)
	}
	if settings.EncryptionSettings.IdleTimeout != wantIdleTimeout {
		t.Fatalf("IdleTimeout changed: got %v, want %v", settings.EncryptionSettings.IdleTimeout, wantIdleTimeout)
	}
}

// TestURLWarmupHold pins the bound on the URL-sourced warmup hold: the hold
// applies only while the process is inside urlWarmupLaunchGrace, so a node
// whose file pool never reaches paceMonitor's warmup bar still refills from
// the URL pool. A zero provideStartTime can never hold (time.Since
// saturates), which is why production always sets it before the reloader and
// the URL fetcher start.
func TestURLWarmupHold(t *testing.T) {
	cases := []struct {
		name     string
		done     bool
		start    time.Time
		wantHold bool
	}{
		{"warmup done holds nothing", true, time.Now(), false},
		{"inside grace holds", false, time.Now(), true},
		{"exactly at grace holds", false, time.Now().Add(-urlWarmupLaunchGrace + time.Second), true},
		{"past grace releases", false, time.Now().Add(-urlWarmupLaunchGrace - time.Second), false},
		{"zero start never holds", false, time.Time{}, false},
		{"done with old start holds nothing", true, time.Now().Add(-time.Hour), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			proxyWarmupDone.Store(c.done)
			provideStartTime = c.start
			t.Cleanup(func() {
				proxyWarmupDone.Store(false)
				provideStartTime = time.Time{}
			})
			if got := urlWarmupHold(); got != c.wantHold {
				t.Fatalf("urlWarmupHold() = %v, want %v (done=%v, start=%v)", got, c.wantHold, c.done, c.start)
			}
		})
	}
}

// TestScheduleURLWarmupGraceReload pins the reload at the end of the URL warmup
// hold. The hold ends by time, reload() skips held URL proxies without
// scheduling a retry, and an unchanged cached URL list writes no trigger, so
// the expiry itself has to signal a reload or the held proxies wait for the
// hourly reconciler.
func TestScheduleURLWarmupGraceReload(t *testing.T) {
	withTempHome(t)
	path, err := proxyReloadPath()
	if err != nil {
		t.Fatal(err)
	}
	lastReloadTriggerTime.Lock()
	origTs, origPending := lastReloadTriggerTime.ts, lastReloadTriggerTime.pending
	lastReloadTriggerTime.ts = time.Time{}
	lastReloadTriggerTime.pending = false
	lastReloadTriggerTime.Unlock()
	t.Cleanup(func() {
		proxyWarmupDone.Store(false)
		provideStartTime = time.Time{}
		lastReloadTriggerTime.Lock()
		lastReloadTriggerTime.ts = origTs
		lastReloadTriggerTime.pending = origPending
		lastReloadTriggerTime.Unlock()
	})

	t.Run("signals at expiry while warmup is still pending", func(t *testing.T) {
		_ = os.Remove(path)
		proxyWarmupDone.Store(false)
		provideStartTime = time.Now().Add(-urlWarmupLaunchGrace + 150*time.Millisecond)
		timer := scheduleURLWarmupGraceReload()
		t.Cleanup(func() { timer.Stop() })
		if seq, _ := readReloadSeq(path); seq != 0 {
			t.Fatalf("reload was signaled before the grace expired (seq=%d)", seq)
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			if seq, _ := readReloadSeq(path); seq >= 1 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("no reload was signaled when the URL warmup grace expired")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	t.Run("stays quiet when warmup already completed", func(t *testing.T) {
		_ = os.Remove(path)
		lastReloadTriggerTime.Lock()
		lastReloadTriggerTime.ts = time.Time{}
		lastReloadTriggerTime.pending = false
		lastReloadTriggerTime.Unlock()
		proxyWarmupDone.Store(true)
		provideStartTime = time.Now().Add(-urlWarmupLaunchGrace - time.Second)
		timer := scheduleURLWarmupGraceReload()
		t.Cleanup(func() { timer.Stop() })
		time.Sleep(300 * time.Millisecond)
		if seq, _ := readReloadSeq(path); seq != 0 {
			t.Fatalf("a completed warmup must not get a second reload from the grace timer (seq=%d)", seq)
		}
	})
}
