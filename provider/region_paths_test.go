package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urfoundation/sn/protocol"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/hotkeywallet"
)

func TestRegionCommandPolicy(t *testing.T) {
	for _, tc := range []struct{ file, data string }{
		{"provider_state.json", "{"},
		{"provider_state.json", `{"version":2,"values":{"connection_region":"bad"}}`},
		{"provider_state.json", `{"connection_region":null}`},
		{"pending_overrides.json", "{"},
		{"pending_overrides.json", "null"},
		{"pending_overrides.json", `[{"key":"connection_region","op":"set","value":"bad"}]`},
	} {
		t.Run(tc.file, func(t *testing.T) {
			setTestConnectionRegion(t, "")
			dir := filepath.Join(withTempHome(t), ".urnetwork")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := checkedConnectionState(); err == nil {
				t.Fatal("startup accepted unknown settings")
			}
			initTlsHelloForCommand()
			if connect.IngressCountryCode() == "" || globalConnectionRecovery.Enabled() {
				t.Fatal("unsafe command policy")
			}
		})
	}
}

func TestRegionHandoff(t *testing.T) {
	withTempHome(t)
	setTestConnectionRegion(t, "")
	t.Cleanup(func() { globalConnectionRecovery.SetEnabled(false) })
	old := newControlState()
	old.set(connectionRecoveryKey, "on")
	applyConnectionPolicy(old, true)
	if connect.IngressCountryCode() == "" || globalConnectionRecovery.Enabled() {
		t.Fatal("stale preflight grant")
	}
	parent := newControlState()
	parent.set(connectionRegionKey, "ru")
	parent.set(connectionRecoveryKey, "off")
	if err := parent.persist(); err != nil {
		t.Fatal(err)
	}
	parent.setHandoff(true)
	if handleControlRequest(parent, controlRequest{Cmd: "set", Key: connectionRecoveryKey, Value: "on"}).OK {
		t.Fatal("retiring parent acknowledged a mutation")
	}
	fresh, err := checkedConnectionState()
	if err != nil {
		t.Fatal(err)
	}
	applyConnectionPolicy(fresh, false)
	if connect.IngressCountryCode() != "ru" || globalConnectionRecovery.Enabled() {
		t.Fatal("did not adopt revocation")
	}
	connect.SetIngressSource(standaloneRegion)
	defer connect.SetIngressSource(nil)
	parent.set(connectionRegionKey, "cn")
	if err := parent.persist(); err != nil {
		t.Fatal(err)
	}
	if connect.IngressCountryCode() != "cn" {
		t.Fatal("standalone command retained old policy")
	}
}

func TestRegionProbeBatch(t *testing.T) {
	var batch probeAddress
	var calls atomic.Int32
	start, release := make(chan struct{}), make(chan struct{})
	lookup := func(ctx context.Context) net.IP {
		if calls.Add(1) == 1 {
			close(start)
		}
		select {
		case <-ctx.Done():
		case <-release:
		}
		return nil
	}
	var workers sync.WaitGroup
	for range 64 {
		workers.Go(func() {
			if batch.resolve(t.Context(), lookup) != nil {
				t.Error("unexpected address")
			}
		})
	}
	<-start
	ctx, cancel := context.WithCancel(t.Context())
	canceled := make(chan struct{})
	go func() { defer close(canceled); batch.resolve(ctx, lookup) }()
	cancel()
	<-canceled
	close(release)
	workers.Wait()
	batch.resolve(t.Context(), lookup)
	if calls.Load() != 1 {
		t.Fatal("repeated failed resolution")
	}
}

type regionTransport func(*http.Request) (*http.Response, error)

func (f regionTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRegionDefaultVerification(t *testing.T) {
	setTestConnectionRegion(t, "")
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()
	called := false
	http.DefaultTransport = regionTransport(func(r *http.Request) (*http.Response, error) {
		called = true
		if r.URL.Path != "/transfer/stats" || r.Header.Get("Authorization") != "Bearer token" {
			t.Error("unexpected verification request")
		}
		return &http.Response{StatusCode: 204, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	if err := verifyRefreshedJWT(t.Context(), nil, "https://api.verify.invalid", "token", "test"); err != nil || !called {
		t.Fatalf("default transport: %v", err)
	}
}

func TestRegionCustomHTTPClients(t *testing.T) {
	setTestConnectionRegion(t, "cn")
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()
	plain := errors.New("hostname escaped")
	http.DefaultTransport = &http.Transport{Proxy: http.ProxyFromEnvironment, DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, plain }}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for host, c := range map[string]*http.Client{
		"api.operator.invalid":  platformHTTPClient("https://api.operator.invalid"),
		"list.separate.invalid": operatorListClient("https://list.separate.invalid/list"),
		"ur.xyz":                operatorListClient(""),
	} {
		tr := c.Transport.(*http.Transport)
		if tr.Proxy == nil {
			t.Fatal("lost environment proxy")
		}
		if _, err := tr.DialContext(ctx, "tcp", host+":443"); err == nil || errors.Is(err, plain) {
			t.Errorf("%s: %v", host, err)
		}
	}
}

func TestRegionTrafficNotice(t *testing.T) {
	n := newTestOfflineNotice()
	n.facts.onlineProxies = 2
	n.signedIn()
	n.observe(false)
	n.now = n.now.Add(offlineNoticeAfter)
	n.observe(false)
	r := n.report()
	if r == nil || !strings.Contains(r.Problem, "Online proxy slots: 2") || len(r.Steps) != 1 || !strings.Contains(r.Steps[0].Do, "firewall") {
		t.Fatalf("%+v", r)
	}
}

// Reject before opening a socket. Each request must already have registered
// its own operator name, including on the first write from a stored chain.
func TestRegionWalletWrites(t *testing.T) {
	base := hotkeyWalletTestStateDir(t)
	setTestConnectionRegion(t, "ir")
	hot, cold := testOperatorHotkey(t, 4), testOperatorHotkey(t, 5)
	statement, err := hotkeywallet.NextStatement(nil, fakeTestDomain.HotkeySubnet(), hot.PublicKey(), cold.PublicKey(), 100, 1100, time.Unix(fakeTestIssuedAt, 0))
	if err != nil {
		t.Fatal(err)
	}
	message, err := statement.Message()
	if err != nil {
		t.Fatal(err)
	}
	original := protocol.HotkeyWalletMappingConsent{Message: message}
	original.ColdkeySignature, err = hotkeywallet.Sign(cold, message)
	if err != nil {
		t.Fatal(err)
	}
	original.HotkeySignature, err = hotkeywallet.Sign(hot, message)
	if err != nil {
		t.Fatal(err)
	}
	if err := hotkeyWalletStore(base).Append(original); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "jwt"), []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()
	seen := map[string]int{}
	http.DefaultTransport = &http.Transport{Proxy: func(r *http.Request) (*url.URL, error) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		host := r.URL.Hostname()
		seen[host]++
		if r.URL.Path != "/sn/wallet/hotkey-consent" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		connect.PlatformDialContext(func(context.Context, string, string) (net.Conn, error) {
			t.Errorf("unguarded host %s", host)
			return nil, io.EOF
		})(ctx, "tcp", host+":443")
		return nil, io.EOF
	}}
	targets := []hotkeyWalletTarget{hotkeyWalletSingleTarget("https://api.one.invalid", "test"), hotkeyWalletSingleTarget("https://api.two.invalid", "test")}
	if n := hotkeyWalletSubmit(t.Context(), targets, nil, hot, []protocol.HotkeyWalletMappingConsent{original}, false, io.Discard); n != 2 {
		t.Fatal(n)
	}
	if _, err := runHotkeyWalletUpkeepStep(t.Context(), "https://api.upkeep.invalid", hot, new(uint64)); err == nil {
		t.Fatal("expected refused upkeep")
	}
	if len(seen) != 3 {
		t.Fatalf("requests %v", seen)
	}
}
