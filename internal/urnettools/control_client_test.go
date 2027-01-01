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
	"testing"
)

type mockControlServer struct {
	listener net.Listener

	mu       sync.Mutex
	requests []controlRequest
	values   map[string]string
	closed   bool
}

// value returns the current value for key and whether it is set, taking the
// same lock handleConn uses to write — handleConn runs in its own goroutine
// per connection, so unlocked reads here would race under go test -race.
func (s *mockControlServer) value(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.values[key]
	return v, ok
}

func startMockControlServer(t *testing.T, sockPath string) *mockControlServer {
	t.Helper()
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen mock socket: %v", err)
	}
	s := &mockControlServer{
		listener: l,
		values:   make(map[string]string),
	}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.handleConn(conn)
		}
	}()
	return s
}

// setValue seeds a value under the lock the connection handlers take.
func (s *mockControlServer) setValue(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = value
}

func (s *mockControlServer) handleConn(conn net.Conn) {
	defer conn.Close()
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		line := scanner.Bytes()
		var req controlRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = json.NewEncoder(conn).Encode(controlResponse{OK: false, Error: "bad json"})
			return
		}
		s.mu.Lock()
		s.requests = append(s.requests, req)
		switch req.Cmd {
		case "set":
			s.values[req.Key] = req.Value
		case "clear":
			delete(s.values, req.Key)
		}
		val, found := s.values[req.Key]
		s.mu.Unlock()

		switch req.Cmd {
		case "set":
			_ = json.NewEncoder(conn).Encode(controlResponse{OK: true})
		case "clear":
			_ = json.NewEncoder(conn).Encode(controlResponse{OK: true})
		case "get":
			_ = json.NewEncoder(conn).Encode(controlResponse{OK: true, Value: val, Found: found})
		default:
			_ = json.NewEncoder(conn).Encode(controlResponse{OK: false, Error: "unknown cmd"})
		}
	}
}

func (s *mockControlServer) Close() {
	if !s.closed {
		s.closed = true
		_ = s.listener.Close()
	}
}

func TestControlClient_SocketReachableRoundTrip(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "provider.sock")
	server := startMockControlServer(t, sockPath)
	defer server.Close()

	p := Provider{StateDir: dir}

	legacyFile := filepath.Join(dir, "node_name")
	if err := os.WriteFile(legacyFile, []byte("old-legacy"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := applySetOverride(p, "node-name", "edge-prod-01", false); err != nil {
		t.Fatalf("applySetOverride set: %v", err)
	}

	if _, err := os.Stat(legacyFile); !os.IsNotExist(err) {
		t.Fatalf("legacy file %s should have been removed on socket set", legacyFile)
	}

	queueFile := filepath.Join(dir, "pending_overrides.json")
	if _, err := os.Stat(queueFile); !os.IsNotExist(err) {
		t.Fatalf("pending_overrides.json should not exist when socket is reachable")
	}

	if v, _ := server.value("node_name"); v != "edge-prod-01" {
		t.Fatalf("server value for node_name = %q, want edge-prod-01", v)
	}

	val, src, found, err := queryControlOverride(p, "node_name")
	if err != nil {
		t.Fatalf("queryControlOverride: %v", err)
	}
	if !found || val != "edge-prod-01" || src != "socket" {
		t.Fatalf("queryControlOverride got (%q, %q, %v), want (edge-prod-01, socket, true)", val, src, found)
	}

	if err := applySetOverride(p, "node-name", "off", false); err != nil {
		t.Fatalf("applySetOverride clear: %v", err)
	}
	if _, ok := server.value("node_name"); ok {
		t.Fatalf("node_name should be cleared from server, but still present")
	}

	_, _, foundAfterClear, _ := queryControlOverride(p, "node_name")
	if foundAfterClear {
		t.Fatalf("node_name should not be found after clear")
	}
}

// TestControlSocketReachable pins the liveness probe used by `status`: a
// reachable socket reports true, a missing/nonexistent one false, and an empty
// StateDir (no resolvable home) never panics — false.
func TestControlSocketReachable(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "provider.sock")
	server := startMockControlServer(t, sockPath)
	defer server.Close()

	if !controlSocketReachable(Provider{StateDir: dir}) {
		t.Error("controlSocketReachable should be true when the socket is live")
	}
	server.Close()
	if controlSocketReachable(Provider{StateDir: dir}) {
		t.Error("controlSocketReachable should be false after the socket is gone")
	}
	if controlSocketReachable(Provider{StateDir: filepath.Join(t.TempDir(), "nope")}) {
		t.Error("controlSocketReachable should be false for a nonexistent socket")
	}
	if controlSocketReachable(Provider{StateDir: ""}) {
		t.Error("controlSocketReachable must be false for an empty StateDir")
	}
}

func TestControlClient_SocketUnavailableQueueFallback(t *testing.T) {
	dir := t.TempDir()
	p := Provider{StateDir: dir}

	queueFile := filepath.Join(dir, "pending_overrides.json")

	if err := applySetOverride(p, "proxy-url-refresh", "30s", false); err != nil {
		t.Fatalf("applySetOverride 1: %v", err)
	}

	b, err := os.ReadFile(queueFile)
	if err != nil {
		t.Fatalf("read queue file: %v", err)
	}
	var ops []pendingOp
	if err := json.Unmarshal(b, &ops); err != nil {
		t.Fatalf("unmarshal queue file: %v", err)
	}
	if len(ops) != 1 || ops[0].Op != "set" || ops[0].Key != "proxy_url_refresh" || ops[0].Value != "30s" {
		t.Fatalf("unexpected ops[0]: %+v", ops)
	}

	if err := applySetOverride(p, "gomemlimit", "512MiB", false); err != nil {
		t.Fatalf("applySetOverride 2: %v", err)
	}

	b, err = os.ReadFile(queueFile)
	if err != nil {
		t.Fatalf("read queue file: %v", err)
	}
	if err := json.Unmarshal(b, &ops); err != nil {
		t.Fatalf("unmarshal queue file: %v", err)
	}
	if len(ops) != 2 {
		t.Fatalf("expected 2 ops in queue, got %d", len(ops))
	}
	if ops[1].Op != "set" || ops[1].Key != "gomemlimit" || ops[1].Value != "512MiB" {
		t.Fatalf("unexpected ops[1]: %+v", ops[1])
	}

	if err := applySetOverride(p, "proxy-url-refresh", "off", false); err != nil {
		t.Fatalf("applySetOverride clear: %v", err)
	}

	b, err = os.ReadFile(queueFile)
	if err != nil {
		t.Fatalf("read queue file: %v", err)
	}
	if err := json.Unmarshal(b, &ops); err != nil {
		t.Fatalf("unmarshal queue file: %v", err)
	}
	if len(ops) != 3 {
		t.Fatalf("expected 3 ops in queue, got %d", len(ops))
	}
	if ops[2].Op != "clear" || ops[2].Key != "proxy_url_refresh" {
		t.Fatalf("unexpected ops[2]: %+v", ops[2])
	}

	val, src, found, err := queryControlOverride(p, "gomemlimit")
	if err != nil || !found || val != "512MiB" || src != "pending" {
		t.Fatalf("queryControlOverride(gomemlimit) got (%q, %q, %v, %v), want (512MiB, pending, true, nil)", val, src, found, err)
	}

	_, _, reportFound, _ := queryControlOverride(p, "proxy_url_refresh")
	if reportFound {
		t.Fatalf("proxy_url_refresh should not be found after clear op was queued")
	}
}

// TestControlClient_MalformedQueueSurfacesErrorNotOverwritten covers the fix
// that stopped queuePendingOverride from silently discarding a malformed
// existing queue: instead of rewriting it with just the new op (losing every
// previously queued override) and reporting success, it must surface the parse
// error and leave the file untouched.
func TestControlClient_MalformedQueueSurfacesErrorNotOverwritten(t *testing.T) {
	dir := t.TempDir()
	p := Provider{StateDir: dir}
	queueFile := filepath.Join(dir, "pending_overrides.json")

	if err := os.WriteFile(queueFile, []byte("not valid json"), 0o644); err != nil {
		t.Fatalf("write malformed queue: %v", err)
	}
	orig, _ := os.ReadFile(queueFile)

	if err := applySetOverride(p, "proxy-url-refresh", "30s", false); err == nil {
		t.Fatalf("expected error surfacing the malformed queue, got nil")
	}

	// File must be left exactly as it was — the new op was NOT appended over it.
	after, err := os.ReadFile(queueFile)
	if err != nil {
		t.Fatalf("queue file should still exist: %v", err)
	}
	if string(after) != string(orig) {
		t.Fatalf("malformed queue was rewritten:\nbefore=%q\nafter =%q", orig, after)
	}
}

func TestControlClient_AllKeysCanonicalizationAndValidation(t *testing.T) {
	dir := t.TempDir()
	p := Provider{StateDir: dir}

	testCases := []struct {
		cliKey       string
		canonicalKey string
		value        string
	}{
		{"node-name", "node_name", "node-1"},
		{"proxy-url-refresh", "proxy_url_refresh", "15s"},
		{"fast-auth", "fast_auth", "on"},
		{"self-heal", "proxy_self_heal", "on"},
		{"proxy-url-max", "proxy_url_max", "1000"},
		{"metrics-proxy-series", "metrics_proxy_series", "200"},
		{"metrics-proxy-series", "metrics_proxy_series", "all"},
		{"metrics-cache-seconds", "metrics_cache_seconds", "15"},
		{"metrics-cache-seconds", "metrics_cache_seconds", "0"},
		{"mem-shed", "mem_shed", "shadow"},
		{"mem-shed", "mem_shed", "on"},
		{"proxy-url-refresh", "proxy_url_refresh", "2h"},
		{"cleanup-scope", "proxy_dead_cleanup_scope", "all"},
		{"cleanup-interval", "proxy_dead_cleanup_interval", "30m"},
		{"hot-restart", "hot_restart", "on"},
		{"gomemlimit", "gomemlimit", "1GiB"},
		{"gogc", "gogc", "200"},
		{"profile", "profile", "turbo-v4"},
		{"ramlogs", "ramlogs", "on"},
		{"baseline", "baseline", "on"},
		// Keys added since this table was written; the coverage check below is
		// what noticed they were missing.
		{"proxy-audit", "proxy_audit", "on"},
		{"udp-probe", "udp_probe", "off"},
		{"proxy-udp-ipv6", "proxy_udp_ipv6", "off"},
		{"identity-self-heal", "identity_self_heal", "off"},
		{"proxy-dualstack", "proxy_dualstack", "off"},
		{"extender-discovery", "extender_discovery", "feed-only"},
		{"extender-tcp443", "extender_tcp443", "on"},
		{"extender-udp443", "extender_udp443", "on"},
		{"extender-udp4053", "extender_udp4053", "on"},
		{"extender-udp53", "extender_udp53", "on"},
		{"extender-camouflage", "extender_camouflage", "off"},
		{"extender-seed-mirrors", "extender_seed_mirrors", "https://a.example/v1/seed.bin@192.0.2.1"},
		{"pprof", "pprof", "127.0.0.1:6060"},
		{"smart-dialer", "smart_dialer", "on"},
		{"h3", "h3", "on"},
		{"tls-hello", "tls_hello", "on"},
		{"platform-auth", "platform_auth", "on"},
		{"dns-servers", "dns_servers", "192.0.2.53"},
		{"dns-backup", "dns_backup", "off"},
		{"connection-region", "connection_region", "ir"},
		{"connection-recovery", "connection_recovery", "on"},
		{"p2p-source-binding", "p2p_source_binding", "count"},
		{"p2p-forged-source-drop", "p2p_forged_source_drop", "on"},
		{"send-window-growth", "send_window_growth", "on"},
		{"send-window-peer-limit", "send_window_peer_limit", "off"},
		{"h3-datagram", "h3_datagram", "on"},
		{"h3-datagram-send", "h3_datagram_send", "on"},
		{"ip-version", "ip_version", "ipv6"},
		{"proxy-target-family", "proxy_target_family", "proxy"},
		{"proxy-ipv6-probe", "proxy_ipv6_probe", "on"},
		{"h1-plus", "h1_plus", "on"},
		{"log-level", "log_level", "quiet"},
		{"oom-cap", "oom_cap", "shadow"},
		{"metrics", "metrics", "on"},
		{"extender", "extender", "on"},
		{"metrics-listen", "metrics_listen", "auto"},
	}

	// Every CANONICAL key must appear in the table, so a new key cannot be added
	// to the map and never exercised. Aliases are not required: the table lists
	// one spelling per key, and the aliases resolve through the same map. The
	// table had drifted well behind the map, so this is the check that stops it
	// drifting again.
	for canonicalKey := range canonicalKeyValuesForTest() {
		found := false
		for _, tc := range testCases {
			if tc.canonicalKey == canonicalKey {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("canonical key %q is in the map but not in this table; add a case", canonicalKey)
		}
	}

	for _, tc := range testCases {
		canon, ok := canonicalControlKey(tc.cliKey)
		if !ok {
			t.Errorf("canonicalControlKey(%s) returned false", tc.cliKey)
		}
		if canon != tc.canonicalKey {
			t.Errorf("canonicalControlKey(%s) = %s, want %s", tc.cliKey, canon, tc.canonicalKey)
		}

		if err := validateControlValue(canon, tc.value); err != nil {
			t.Errorf("validateControlValue(%s, %s): unexpected error: %v", canon, tc.value, err)
		}

		if err := applySetOverride(p, tc.cliKey, tc.value, false); err != nil {
			t.Errorf("applySetOverride(%s, %s): unexpected error: %v", tc.cliKey, tc.value, err)
		}
	}

	data, err := os.ReadFile(filepath.Join(dir, "pending_overrides.json"))
	if err != nil {
		t.Fatalf("read queue: %v", err)
	}
	var ops []pendingOp
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatalf("unmarshal queue: %v", err)
	}
	if len(ops) != len(testCases) {
		t.Fatalf("expected %d ops in queue, got %d", len(testCases), len(ops))
	}
}

func TestControlClient_InvalidValuesRejected(t *testing.T) {
	dir := t.TempDir()
	p := Provider{StateDir: dir}

	badCases := []struct {
		key   string
		value string
	}{
		{"proxy-url-refresh", "2s"},
		{"proxy-url-refresh", "invalid"},
		{"proxy-url-max", "-5"},
		{"proxy-url-max", "abc"},
		{"metrics-proxy-series", "-1"},
		{"metrics-proxy-series", "lots"},
		{"metrics-cache-seconds", "-1"},
		{"metrics-cache-seconds", "9999"},
		{"mem-shed", "maybe"},
		{"cleanup-scope", "invalid"},
		{"cleanup-interval", "10s"},
		{"hot-restart", "maybe"},
		{"ramlogs", "sometimes"},
		{"profile", "super-fast"},
		{"gomemlimit", "not-a-size"},
		{"gogc", "hundred"},
		{"gogc", "-50"}, // negative GC target must be rejected
	}

	for _, bc := range badCases {
		if err := applySetOverride(p, bc.key, bc.value, false); err == nil {
			t.Errorf("expected error for (%s, %s), got nil", bc.key, bc.value)
		}
	}

	if _, err := os.Stat(filepath.Join(dir, "pending_overrides.json")); !os.IsNotExist(err) {
		t.Fatalf("pending_overrides.json should not have been created for invalid values")
	}
}

// TestProviderVersionFromSocket_EmptyStateDir verifies that when the
// provider has no StateDir (e.g. not yet discovered), the function returns
// ok=false instead of panicking or trying to connect to a garbage path.
func TestProviderVersionFromSocket_EmptyStateDir(t *testing.T) {
	v, ok := providerVersionFromSocket(Provider{})
	if ok {
		t.Errorf("expected ok=false for empty StateDir, got version=%q ok=true", v)
	}
}

// startVersionMockServer starts a mock unix socket server that handles the
// "version" command with the given response. The server echoes back whatever
// controlResponse is provided for every "version" request. It also handles
// the default "unknown cmd" path for non-version commands.
func startVersionMockServer(t *testing.T, sockPath string, resp controlResponse) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain sockets not supported on Windows CI")
	}
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen mock socket: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				scanner := bufio.NewScanner(c)
				for scanner.Scan() {
					var req controlRequest
					if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
						_ = json.NewEncoder(c).Encode(controlResponse{OK: false, Error: "bad json"})
						return
					}
					if req.Cmd == "version" {
						_ = json.NewEncoder(c).Encode(resp)
					} else {
						_ = json.NewEncoder(c).Encode(controlResponse{OK: false, Error: "unknown cmd"})
					}
				}
			}(conn)
		}
	}()
}

// TestProviderVersionFromSocket_NonOKResponse verifies that when the provider
// socket exists but returns ok=false (e.g. a provider older than the version
// command), the function returns ok=false so the caller falls back.
func TestProviderVersionFromSocket_NonOKResponse(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "provider.sock")
	startVersionMockServer(t, sockPath, controlResponse{OK: false, Error: "unknown cmd"})

	p := Provider{StateDir: dir}
	v, ok := providerVersionFromSocket(p)
	if ok {
		t.Errorf("expected ok=false for non-OK response, got version=%q ok=true", v)
	}
}

// TestProviderVersionFromSocket_EmptyBuildVersion verifies that when the
// socket responds OK but build_version is empty (a newer protocol version
// that omits the field for some reason), the function returns ok=false.
func TestProviderVersionFromSocket_EmptyBuildVersion(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "provider.sock")
	startVersionMockServer(t, sockPath, controlResponse{OK: true, BuildVersion: ""})

	p := Provider{StateDir: dir}
	v, ok := providerVersionFromSocket(p)
	if ok {
		t.Errorf("expected ok=false for empty build_version, got version=%q ok=true", v)
	}
}

// TestProviderVersionFromSocket_ValidResponse verifies the happy path: the
// socket returns OK with a non-empty build_version, and the function
// extracts it correctly.
func TestProviderVersionFromSocket_ValidResponse(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "provider.sock")
	startVersionMockServer(t, sockPath, controlResponse{OK: true, BuildVersion: "3.23.1"})

	p := Provider{StateDir: dir}
	v, ok := providerVersionFromSocket(p)
	if !ok {
		t.Fatal("expected ok=true for valid response")
	}
	if v != "3.23.1" {
		t.Errorf("version = %q, want %q", v, "3.23.1")
	}
}

// canonicalKeyValuesForTest returns the distinct canonical key names in the
// map, so a coverage check can assert each one has a case in the table without
// caring which alias a case happens to use.
func canonicalKeyValuesForTest() map[string]bool {
	out := make(map[string]bool, len(controlKeyCanonical))
	for _, canonical := range controlKeyCanonical {
		out[canonical] = true
	}
	return out
}

func TestValidateH3Values(t *testing.T) {
	for _, ok := range []string{"off", "direct", "on", "auto", "all", "ALL", "AUTO", "1", "16", "64"} {
		if err := validateControlValue("h3", ok); err != nil {
			t.Fatalf("h3=%q must be accepted: %v", ok, err)
		}
	}
	for _, bad := range []string{"maybe", "-1", "+4", "04", "1.5", "true", "16 proxies"} {
		if err := validateControlValue("h3", bad); err == nil {
			t.Fatalf("h3=%q must be rejected", bad)
		}
	}
}

// chrome and go are the plain names of the two hellos, and on and off are the
// older spellings (on is chrome, off is go). The tool sends on or off whichever
// name was typed, so a provider from before the names still accepts it.
func TestTlsHelloNamesValidateAndMapToOnAndOff(t *testing.T) {
	for _, good := range []string{"go", "chrome", "on", "off", "Chrome", "GO"} {
		if err := validateControlValue("tls_hello", good); err != nil {
			t.Errorf("validateControlValue(tls_hello, %q) = %v, want accepted", good, err)
		}
	}
	for _, bad := range []string{"", "firefox", "1", "true"} {
		if err := validateControlValue("tls_hello", bad); err == nil {
			t.Errorf("validateControlValue(tls_hello, %q) accepted a value that is not go, chrome, on or off", bad)
		}
	}
	for value, want := range map[string]string{"chrome": "on", "Chrome": "on", "on": "on", "go": "off", "GO": "off", "off": "off"} {
		got, ok := canonicalTlsHelloValue(value)
		if !ok || got != want {
			t.Errorf("canonicalTlsHelloValue(%q) = %q, %v, want %q", value, got, ok, want)
		}
	}
	if err := validateControlValue("tls_hello", "firefox"); err == nil || !strings.Contains(err.Error(), "go or chrome") {
		t.Errorf("the error does not name the choices: %v", err)
	}
}

func TestTlsHelloHelpNamesBothHellos(t *testing.T) {
	for _, line := range strings.Split(strings.Join(setKeyHelps, "\n"), "\n") {
		if !strings.Contains(line, "tls-hello") {
			continue
		}
		for _, want := range []string{"go|chrome", "Go's own hello", "Chrome browser hello", "on is chrome", "off is go"} {
			if !strings.Contains(line, want) {
				t.Errorf("the tls-hello help line does not say %q: %s", want, line)
			}
		}
		return
	}
	t.Fatal("no tls-hello help line")
}
