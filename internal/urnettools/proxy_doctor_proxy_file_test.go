package urnettools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDoctorParseProxyAddressForms(t *testing.T) {
	for _, c := range []struct {
		in, address, user, password string
	}{
		{"1.2.3.4:1080", "1.2.3.4:1080", "", ""},
		{"1.2.3.4:1080:alice:s3cret", "1.2.3.4:1080", "alice", "s3cret"},
		{"host.example.com:8000:u:p", "host.example.com:8000", "u", "p"},
		{"1.2.3.4:1080::", "1.2.3.4:1080", "", ""},
		{"1.2.3.4:1080:onlyuser", "1.2.3.4:1080:onlyuser", "", ""},
		{"", "", "", ""},
		{"[2001:db8::1]:1080", "[2001:db8::1]:1080", "", ""},
		{"[2001:db8::1]:1080:bob:pw", "[2001:db8::1]:1080", "bob", "pw"},
		{"[::1]:9050", "[::1]:9050", "", ""},
		{"[::1]:9050::", "[::1]:9050", "", ""},
		{"[2001:db8::1]:1080:u:p:extra", "[2001:db8::1]:1080:u:p:extra", "", ""},
		{"[2001:db8::1]:1080:onlyuser", "[2001:db8::1]:1080:onlyuser", "", ""},
		{"[2001:db8::1]", "[2001:db8::1]", "", ""},
		{"[2001:db8::1]:port", "[2001:db8::1]:port", "", ""},
		{"[unterminated:1080", "[unterminated:1080", "", ""},
		{"demo:s3cr3t@203.0.113.10:1080", "203.0.113.10:1080", "demo", "s3cr3t"},
		{"socks5://" + "demo:" + "s3cr3t" + "@203.0.113.10:1080", "203.0.113.10:1080", "demo", "s3cr3t"},
		{"http://" + "demo:" + "s3cr3t" + "@gw.example.net:8080", "gw.example.net:8080", "demo", "s3cr3t"},
		{"socks5://" + "demo:" + "p@ss" + "@203.0.113.10:1080", "203.0.113.10:1080", "demo", "p@ss"},
		{"demo:s3cr3t@[2001:db8::1]:1080", "[2001:db8::1]:1080", "demo", "s3cr3t"},
		{"demo@203.0.113.10:1080", "203.0.113.10:1080", "demo", ""},
		{"demo:s3cr3t@203.0.113.10:http", "", "", ""},
		{"socks5://" + "demo:" + "s3cr3t" + "@203.0.113.10:1080/token", "", "", ""},
	} {
		address, user, password := doctorParseProxyAddress(c.in)
		if address != c.address || user != c.user || password != c.password {
			t.Errorf("doctorParseProxyAddress(%q) = %q %q %q, want %q %q %q",
				c.in, address, user, password, c.address, c.user, c.password)
		}
	}
}

func writeDoctorTestProxyConfig(t *testing.T, stateDir string, cfg map[string]any) {
	t.Helper()
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy"), cfg)
}

func TestReadDoctorProxyConfigFormsAndSharedAddress(t *testing.T) {
	stateDir := t.TempDir()
	writeDoctorTestProxyConfig(t, stateDir, map[string]any{
		"auths": map[string]any{
			"k1":    map[string]any{"user": "alice", "password": "pw-alice"},
			"k2":    map[string]any{"user": "carol", "password": "pw-carol-auth"},
			"knull": nil,
			"k6":    map[string]any{"user": "greg", "password": "pw-greg"},
			"kj":    map[string]any{"user": "judy", "password": "pw-judy"},
		},
		"servers": map[string]any{
			"192.0.2.1:1080":                                             "k1",
			"192.0.2.1:1080:bob:pw-bob":                                  "",
			"192.0.2.1:1080:carol:pw-carol":                              "k2",
			"192.0.2.2:1080:dave:pw-dave":                                "kmissing",
			"192.0.2.3:1080:eve:pw-eve":                                  "knull",
			"[2001:db8::1]:1080:frank:pw-frank":                          "k6",
			"host.example.com:8080:henry:pw-henry":                       "",
			"ivy:pw-ivy@socks.example.com:1080":                          "",
			"socks5://" + "judy:" + "pw-judy-uri" + "@198.51.100.7:1080": "kj",
			"badcred:pw@host.example.com:http":                           "",
		},
	})
	creds := readDoctorProxyConfig(filepath.Join(stateDir, "proxy"))
	if creds == nil {
		t.Fatal("readDoctorProxyConfig returned nil")
	}
	cases := []struct {
		addr, user, wantUser, wantPassword string
		wantOK                             bool
	}{
		// Same address, three logins: each user gets its own password.
		{"192.0.2.1:1080", "alice", "alice", "pw-alice", true},
		{"192.0.2.1:1080", "bob", "bob", "pw-bob", true},
		{"192.0.2.1:1080", "carol", "carol", "pw-carol-auth", true},
		// A user that has no entry on that address is never given another one.
		{"192.0.2.1:1080", "mallory", "", "", false},
		// Without a user, a shared address is ambiguous and yields nothing.
		{"192.0.2.1:1080", "", "", "", false},
		// Missing auth key and a null auth entry fall back to the address.
		{"192.0.2.2:1080", "dave", "dave", "pw-dave", true},
		{"192.0.2.3:1080", "eve", "eve", "pw-eve", true},
		// A single login on an address is unambiguous even without a user hint.
		{"192.0.2.2:1080", "", "dave", "pw-dave", true},
		// The auths entry overrides the embedded credentials.
		{"[2001:db8::1]:1080", "greg", "greg", "pw-greg", true},
		{"[2001:db8::1]:1080", "frank", "", "", false},
		// Hostnames and userinfo forms.
		{"host.example.com:8080", "henry", "henry", "pw-henry", true},
		{"socks.example.com:1080", "ivy", "ivy", "pw-ivy", true},
		{"198.51.100.7:1080", "judy", "judy", "pw-judy", true},
		// A rejected entry owns nothing.
		{"host.example.com:http", "badcred", "", "", false},
	}
	for _, c := range cases {
		u, p, ok := creds.lookup(c.addr, c.user)
		if ok != c.wantOK || u != c.wantUser || p != c.wantPassword {
			t.Errorf("file lookup(%q, %q) = %q %q %v, want %q %q %v",
				c.addr, c.user, u, p, ok, c.wantUser, c.wantPassword, c.wantOK)
		}
	}

	if readDoctorProxyConfig(filepath.Join(stateDir, "missing")) != nil {
		t.Error("missing file should yield nil")
	}
	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "proxy"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if readDoctorProxyConfig(filepath.Join(badDir, "proxy")) != nil {
		t.Error("damaged file should yield nil")
	}
	if readDoctorProxyConfig(filepath.Join(badDir, "empty")) != nil {
		t.Error("empty path should yield nil")
	}
}

func TestReadDoctorProxySourceFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "proxies.txt")
	content := strings.Join([]string{
		"# comment",
		"",
		"192.0.2.7:1080:alice:pw-alice",
		"host.example.com:8080:bob:pw-bob",
		"[2001:db8::1]:1080:carol:pw-carol",
		"192.0.2.7:1080:dave:pw-dave",
		"192.0.2.8:1080:onlytwo",
		"192.0.2.8:1080:u:",
		"192.0.2.8:http:u:p",
		"[notipv6]:1080:u:p",
		"host/path:1080:u:p",
	}, "\n")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	creds := readDoctorProxySourceFile(path)
	if creds == nil {
		t.Fatal("readDoctorProxySourceFile returned nil")
	}
	for _, c := range []struct {
		addr, user, wantUser, wantPassword string
		wantOK                             bool
	}{
		{"192.0.2.7:1080", "alice", "alice", "pw-alice", true},
		{"192.0.2.7:1080", "dave", "dave", "pw-dave", true},
		{"192.0.2.7:1080", "", "", "", false},
		{"host.example.com:8080", "bob", "bob", "pw-bob", true},
		{"[2001:db8::1]:1080", "carol", "carol", "pw-carol", true},
		{"192.0.2.8:1080", "onlytwo", "", "", false},
	} {
		u, p, ok := creds.lookup(c.addr, c.user)
		if ok != c.wantOK || u != c.wantUser || p != c.wantPassword {
			t.Errorf("source lookup(%q, %q) = %q %q %v, want %q %q %v",
				c.addr, c.user, u, p, ok, c.wantUser, c.wantPassword, c.wantOK)
		}
	}
	if readDoctorProxySourceFile(filepath.Join(dir, "absent")) != nil {
		t.Error("absent source file should yield nil")
	}
}

func TestDoctorHeldTargetsSavedFileAndSharedAddress(t *testing.T) {
	stateDir := t.TempDir()
	const shared = "192.0.2.50:1080"
	writeDoctorTestProxyConfig(t, stateDir, map[string]any{
		"servers": map[string]any{
			shared + ":alice:pw-alice": "ka",
			shared + ":bob:pw-bob":     "kb",
		},
		"auths": map[string]any{
			"ka": map[string]any{"user": "alice", "password": "pw-alice"},
			"kb": map[string]any{"user": "bob", "password": "pw-bob"},
		},
	})
	fileCreds := readDoctorProxyConfig(filepath.Join(stateDir, "proxy"))
	state := &doctorProxyState{Proxies: map[string]doctorProxyEntry{
		shared + "\x1falice": {ID: 1},
		shared + "\x1fbob":   {ID: 2},
	}}
	creds := doctorHeldCreds{state: state, file: fileCreds}

	// A cap-held target whose source did not name a user cannot know which of
	// the two logins on the shared address is its user, so it uses neither.
	var capTargets []doctorHeldTarget
	addDoctorHeldTarget(&capTargets, doctorHeldTarget{Addr: shared, Source: "internal", Why: "Held by trim cap 3."}, creds)
	if len(capTargets) != 1 {
		t.Fatalf("cap targets = %+v", capTargets)
	}
	if capTargets[0].User != "" || capTargets[0].Password != "" {
		t.Errorf("ambiguous shared address got a login: %+v", capTargets[0])
	}

	// A cap-held placeholder whose proxy.state key names the user gets that
	// user's login from the saved file.
	var namedTargets []doctorHeldTarget
	addDoctorHeldTarget(&namedTargets, doctorHeldTarget{Addr: shared + "\x1fbob", Source: "internal", Why: "Held by trim cap 3."}, creds)
	if len(namedTargets) != 1 || namedTargets[0].Addr != shared ||
		namedTargets[0].User != "bob" || namedTargets[0].Password != "pw-bob" {
		t.Fatalf("named cap target = %+v, want bob's saved-file login", namedTargets)
	}

	// Client-limit-held proxies identify the state entry by ProxyID, so the
	// same shared address yields both logins, each to its own target.
	report := &ProxyDoctorReport{state: state, fileCreds: fileCreds}
	appendDoctorClientHeldTargets(report, []ProxyDoctorHeld{
		{rawProxy: shared, Proxy: shared, ProxyID: 1, Cause: "network_checks"},
		{rawProxy: shared, Proxy: shared, ProxyID: 2, Cause: "network_checks"},
	})
	if len(report.heldTargets) != 2 {
		t.Fatalf("client-held targets = %+v, want two users on the shared address", report.heldTargets)
	}
	got := map[string]string{}
	for _, tg := range report.heldTargets {
		got[tg.User] = tg.Password
	}
	if got["alice"] != "pw-alice" || got["bob"] != "pw-bob" {
		t.Errorf("client-held logins = %v, want alice/pw-alice and bob/pw-bob", got)
	}

	// Without a ProxyID the single user in proxy.state resolves the login.
	single := &doctorProxyState{Proxies: map[string]doctorProxyEntry{shared + "\x1fbob": {ID: 5}}}
	singleReport := &ProxyDoctorReport{state: single, fileCreds: fileCreds}
	appendDoctorClientHeldTargets(singleReport, []ProxyDoctorHeld{
		{rawProxy: shared, Proxy: shared, Cause: "network_checks"},
	})
	if len(singleReport.heldTargets) != 1 ||
		singleReport.heldTargets[0].User != "bob" || singleReport.heldTargets[0].Password != "pw-bob" {
		t.Fatalf("state-resolved client target = %+v", singleReport.heldTargets)
	}

	// The URL cache still wins for a URL-sourced proxy, and a saved-file
	// login is not applied when the cache names a different user.
	urlState := &doctorProxyURLState{Cache: map[string]doctorProxyURLEntry{
		shared: {User: "alice", Password: "pw-url-alice"},
	}}
	urlReport := &ProxyDoctorReport{state: state, urlState: urlState, fileCreds: fileCreds}
	appendDoctorClientHeldTargets(urlReport, []ProxyDoctorHeld{
		{rawProxy: shared, Proxy: shared, ProxyID: 2, Cause: "network_checks"},
	})
	if len(urlReport.heldTargets) != 1 ||
		urlReport.heldTargets[0].User != "bob" || urlReport.heldTargets[0].Password != "pw-bob" {
		t.Fatalf("URL cache leaked alice's login onto bob's target: %+v", urlReport.heldTargets)
	}
}

func TestDoctorHeldProbeUsesSavedFileCredentialsAndRedactsThem(t *testing.T) {
	_, stateDir := setupDoctorFixtureHome(t)
	fs := startFakeSocksProxy(t, &fakeSocksProxy{requireAuth: true, user: "u-saved", pass: "pw-saved-secret"})
	addr := fs.addr()

	writeDoctorTestProxyConfig(t, stateDir, map[string]any{
		"auths": map[string]any{
			"k1": map[string]any{"user": "u-saved", "password": "pw-saved-secret"},
			"k2": map[string]any{"user": "u-other", "password": "pw-other-secret"},
		},
		"servers": map[string]any{
			addr: "k1",
			"192.0.2.99:1080:u-other:pw-other-secret": "k2",
		},
	})
	writeDoctorJSON(t, filepath.Join(stateDir, "proxy.state"), map[string]any{
		"version":    2,
		"started_at": "2026-12-06T20:00:00Z",
		"proxies": map[string]any{
			addr + "\x1fu-saved": map[string]any{
				"id": 1, "health": "up", "source": "internal",
			},
		},
	})
	writeDoctorJSON(t, filepath.Join(stateDir, "held_why.json"), map[string]any{
		"updated": "2026-12-06T22:54:00Z",
		"clients": []map[string]any{
			{"proxy": addr, "proxy_id": 1, "cause": "network_checks", "check_status": "failed", "checked_at": "2026-12-06T22:50:00Z"},
		},
	})

	var gotTargets []doctorHeldTarget
	stub := doctorHeldTestRunner
	realRunner := runDoctorHeldProxyTests
	doctorHeldTestRunner = func(ctx context.Context, targets []doctorHeldTarget, opts doctorHeldTestOptions) *ProxyDoctorHeldTests {
		gotTargets = append([]doctorHeldTarget(nil), targets...)
		return realRunner(ctx, targets, opts)
	}
	t.Cleanup(func() { doctorHeldTestRunner = stub })

	textOut, err := runDoctorCapture(t)
	doctorWantExit(t, err, 0)
	if len(gotTargets) != 1 {
		t.Fatalf("runner targets = %+v, want the saved-file proxy held by the client limit", gotTargets)
	}
	if gotTargets[0].User != "u-saved" || gotTargets[0].Password != "pw-saved-secret" {
		t.Fatalf("saved-file credentials not resolved: %+v", gotTargets[0])
	}
	for _, want := range []string{"handshake+auth ok", "dns ok", "web 3/3"} {
		if !strings.Contains(textOut, want) {
			t.Errorf("text missing %q; the saved-file login did not reach the handshake:\n%s", want, textOut)
		}
	}

	jsonOut, err := runDoctorCapture(t, "--json")
	doctorWantExit(t, err, 0)
	var parsed ProxyDoctorReport
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("doctor JSON did not parse: %v", err)
	}
	if parsed.HeldTests == nil || len(parsed.HeldTests.Results) != 1 {
		t.Fatalf("held_tests = %+v, want one result", parsed.HeldTests)
	}
	if parsed.HeldTests.Results[0].FailedAt != "" {
		t.Errorf("held test failed with the saved-file login: %+v", parsed.HeldTests.Results[0])
	}
	for _, out := range []string{textOut, jsonOut} {
		for _, secret := range []string{"u-saved", "pw-saved-secret", "u-other", "pw-other-secret"} {
			if strings.Contains(out, secret) {
				t.Errorf("doctor output leaked %q", secret)
			}
		}
	}
}

func TestDoctorHeldProbeIPv6ProxyAddress(t *testing.T) {
	fs := &fakeSocksProxy{requireAuth: true, user: "u6", pass: "pw-v6-secret"}
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback is not available: %v", err)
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
	addr := fs.addr()
	if !strings.HasPrefix(addr, "[::1]:") {
		t.Fatalf("listener address = %q", addr)
	}

	stateDir := t.TempDir()
	writeDoctorTestProxyConfig(t, stateDir, map[string]any{
		"servers": map[string]any{
			addr + ":u6:pw-v6-secret": "",
		},
	})
	creds := doctorHeldCreds{file: readDoctorProxyConfig(filepath.Join(stateDir, "proxy"))}
	var targets []doctorHeldTarget
	addDoctorHeldTarget(&targets, doctorHeldTarget{Addr: addr, Source: "internal", Why: "Held by trim cap 2."}, creds)
	if len(targets) != 1 || targets[0].Addr != addr || targets[0].User != "u6" || targets[0].Password != "pw-v6-secret" {
		t.Fatalf("IPv6 target = %+v", targets)
	}
	res := probeDoctorHeldProxy(context.Background(), targets[0], testDoctorProbeConfig())
	if res.FailedAt != "" {
		t.Fatalf("IPv6 proxy probe FailedAt = %q: steps=%+v fetches=%+v", res.FailedAt, res.Steps, res.Fetches)
	}
	if len(res.Steps) != 3 || !res.Steps[1].OK {
		t.Errorf("IPv6 proxy steps = %+v", res.Steps)
	}
}

func TestDoctorSocks5ConnectReplyAddressTypes(t *testing.T) {
	frames := []struct {
		name  string
		reply []byte
	}{
		{"ipv4 bind", append([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1}, 0x1f, 0x90)},
		{"ipv6 bind", append([]byte{0x05, 0x00, 0x00, 0x04,
			0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}, 0x1f, 0x90)},
		{"domain bind", append([]byte{0x05, 0x00, 0x00, 0x03, 3, 'a', 'b', 'c'}, 0x1f, 0x90)},
	}
	for _, f := range frames {
		t.Run(f.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			go func() {
				defer server.Close()
				hdr := make([]byte, 4)
				if _, err := io.ReadFull(server, hdr); err != nil {
					return
				}
				var rest int
				switch hdr[3] {
				case 0x01:
					rest = 6
				case 0x04:
					rest = 18
				case 0x03:
					lb := make([]byte, 1)
					if _, err := io.ReadFull(server, lb); err != nil {
						return
					}
					rest = int(lb[0]) + 2
				}
				if _, err := io.ReadFull(server, make([]byte, rest)); err != nil {
					return
				}
				server.Write(f.reply)
			}()
			client.SetDeadline(time.Now().Add(2 * time.Second))
			if err := doctorSocks5ConnectDomain(client, "dns-check.test", 80); err != nil {
				t.Fatalf("CONNECT with %s reply returned %v", f.name, err)
			}
		})
	}

	// A non-zero reply is still reported with its named reason.
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		defer server.Close()
		buf := make([]byte, 4+1+len("example.test")+2)
		if _, err := io.ReadFull(server, buf); err != nil {
			return
		}
		server.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
	}()
	client.SetDeadline(time.Now().Add(2 * time.Second))
	if err := doctorSocks5ConnectDomain(client, "example.test", 80); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("reply 0x05 err = %v, want connection refused", err)
	}
}

func TestDoctorHeldTargetsHostnameSavedFile(t *testing.T) {
	stateDir := t.TempDir()
	const addr = "proxy.example.com:1080"
	writeDoctorTestProxyConfig(t, stateDir, map[string]any{
		"servers": map[string]any{addr + ":u-host:pw-host": ""},
	})
	creds := doctorHeldCreds{file: readDoctorProxyConfig(filepath.Join(stateDir, "proxy"))}
	var targets []doctorHeldTarget
	addDoctorHeldTarget(&targets, doctorHeldTarget{Addr: addr, Source: "internal", Why: "Held by trim cap 2."}, creds)
	if len(targets) != 1 || targets[0].User != "u-host" || targets[0].Password != "pw-host" {
		t.Fatalf("hostname target = %+v", targets)
	}
	if masked := doctorMaskedAddress(targets[0].Addr); masked != addr {
		t.Errorf("masked hostname = %q, want %q", masked, addr)
	}
	if got := fmt.Sprintf("%s", targets[0].Addr); strings.Contains(got, "pw-host") {
		t.Errorf("address carries password: %q", got)
	}
}
