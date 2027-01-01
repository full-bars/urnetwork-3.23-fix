package connect

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
)

const testPreferenceHost = "api.space.example"

var (
	testPreferredAddr      = netip.MustParseAddr("192.0.2.40")
	testPreferredAddrOther = netip.MustParseAddr("198.51.100.40")
	testPreferredAddrIpv6  = netip.MustParseAddr("2001:db8::40")
)

// How one preferred dial ended.
type testDialPreferenceEnd struct {
	host string
	addr netip.Addr
	err  error
}

// A preference of fixed addresses that records the hosts it was asked for and
// how each preferred dial ended.
type testDialPreference struct {
	stateLock  sync.Mutex
	addrs      []netip.Addr
	askedHosts []string
	ends       []testDialPreferenceEnd
}

func (self *testDialPreference) PreferredDialAddrs(host string) []netip.Addr {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.askedHosts = append(self.askedHosts, host)
	return slices.Clone(self.addrs)
}

func (self *testDialPreference) PreferredDialEnded(host string, addr netip.Addr, err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.ends = append(self.ends, testDialPreferenceEnd{host: host, addr: addr, err: err})
}

func (self *testDialPreference) asked() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.askedHosts)
}

func (self *testDialPreference) ended() []testDialPreferenceEnd {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.ends)
}

func testPreferenceAddress(addr netip.Addr) string {
	return net.JoinHostPort(addr.String(), "443")
}

func testPreferenceHostAddress() string {
	return net.JoinHostPort(testPreferenceHost, "443")
}

// A dial seam for the preference tests: each address connects, connects to
// the named server, fails with its error, or hangs until its dial ends.
type testDialPreferenceSeam struct {
	stateLock sync.Mutex
	// dial addresses that connect to an in-memory stream
	connects map[string]bool
	// dial address to the real server address that answers it
	servers map[string]string
	// dial address to the error its dial returns
	errs map[string]error
	// dial addresses that never answer
	hangs map[string]bool
	// every address dialed, in order
	addresses []string
}

func newTestDialPreferenceSeam() *testDialPreferenceSeam {
	return &testDialPreferenceSeam{
		connects: map[string]bool{},
		servers:  map[string]string{},
		errs:     map[string]error{},
		hangs:    map[string]bool{},
	}
}

func (self *testDialPreferenceSeam) dial(ctx context.Context, network string, address string) (net.Conn, error) {
	self.stateLock.Lock()
	self.addresses = append(self.addresses, address)
	connects := self.connects[address]
	server := self.servers[address]
	err := self.errs[address]
	hang := self.hangs[address]
	self.stateLock.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: err}
	}
	if server != "" {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server)
	}
	if !connects {
		return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("test: no route to this address")}
	}
	client, peer := net.Pipe()
	peer.Close()
	return client, nil
}

func (self *testDialPreferenceSeam) dialed() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.addresses)
}

// Settings whose stream dials go through `seam`, with the preference.
func testPreferenceSettings(preference DialPreference, seam *testDialPreferenceSeam) *ConnectSettings {
	settings := DefaultConnectSettings()
	settings.DialPreference = preference
	settings.DialContextSettings = &DialContextSettings{DialContext: seam.dial}
	return settings
}

func testPreferenceWait(predicate func() bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if predicate() {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return predicate()
}

// A preferred address that connects is the only one dialed, on the dial's own
// port, and is reported once with no error.
func TestDialPreferenceDialsThePreferredAddress(t *testing.T) {
	seam := newTestDialPreferenceSeam()
	seam.connects[testPreferenceAddress(testPreferredAddr)] = true
	seam.connects[testPreferenceHostAddress()] = true
	preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
	conn, err := testPreferenceSettings(preference, seam).DialContext(context.Background(), "tcp", testPreferenceHostAddress())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if got := seam.dialed(); !slices.Equal(got, []string{testPreferenceAddress(testPreferredAddr)}) {
		t.Fatalf("dials = %v, want the preferred address only", got)
	}
	if got := preference.asked(); !slices.Equal(got, []string{testPreferenceHost}) {
		t.Fatalf("asked for %v, want the host once", got)
	}
	if got := preference.ended(); len(got) != 1 || got[0] != (testDialPreferenceEnd{host: testPreferenceHost, addr: testPreferredAddr}) {
		t.Fatalf("preferred dials ended %+v, want one connected", got)
	}
}

// A preferred address that refuses, or that does not answer within the
// preference's bound, is reported and the same dial resolves the name.
func TestDialPreferenceResolvesTheNameWhenTheAddressFails(t *testing.T) {
	for _, c := range []struct {
		name  string
		apply func(seam *testDialPreferenceSeam)
		want  error
	}{
		{
			name: "refused",
			apply: func(seam *testDialPreferenceSeam) {
				seam.errs[testPreferenceAddress(testPreferredAddr)] = syscall.ECONNREFUSED
			},
			want: syscall.ECONNREFUSED,
		},
		{
			name: "no local port left",
			apply: func(seam *testDialPreferenceSeam) {
				seam.errs[testPreferenceAddress(testPreferredAddr)] = syscall.EADDRNOTAVAIL
			},
			want: syscall.EADDRNOTAVAIL,
		},
		{
			name: "unanswered",
			apply: func(seam *testDialPreferenceSeam) {
				seam.hangs[testPreferenceAddress(testPreferredAddr)] = true
			},
			want: context.DeadlineExceeded,
		},
	} {
		seam := newTestDialPreferenceSeam()
		c.apply(seam)
		seam.connects[testPreferenceHostAddress()] = true
		preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
		settings := testPreferenceSettings(preference, seam)
		settings.DialPreferenceTimeout = 50 * time.Millisecond
		conn, err := settings.DialContext(context.Background(), "tcp", testPreferenceHostAddress())
		if err != nil {
			t.Errorf("%s: the dial failed with its preference: %v", c.name, err)
			continue
		}
		conn.Close()
		if got, want := seam.dialed(), []string{testPreferenceAddress(testPreferredAddr), testPreferenceHostAddress()}; !slices.Equal(got, want) {
			t.Errorf("%s: dials = %v, want %v", c.name, got, want)
		}
		if got := preference.ended(); len(got) != 1 || got[0].addr != testPreferredAddr || !errors.Is(got[0].err, c.want) {
			t.Errorf("%s: preferred dials ended %+v, want one with %v", c.name, got, c.want)
		}
	}
}

// The preferred addresses are tried in order, within the dial network's
// family, and unusable ones are skipped.
func TestDialPreferenceTriesAddressesInOrder(t *testing.T) {
	seam := newTestDialPreferenceSeam()
	seam.errs[testPreferenceAddress(testPreferredAddr)] = syscall.ECONNREFUSED
	seam.connects[testPreferenceAddress(testPreferredAddrOther)] = true
	preference := &testDialPreference{addrs: []netip.Addr{
		testPreferredAddrIpv6,
		netip.IPv4Unspecified(),
		testPreferredAddr,
		testPreferredAddrOther,
	}}
	conn, err := testPreferenceSettings(preference, seam).DialContext(context.Background(), "tcp4", testPreferenceHostAddress())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if got, want := seam.dialed(), []string{testPreferenceAddress(testPreferredAddr), testPreferenceAddress(testPreferredAddrOther)}; !slices.Equal(got, want) {
		t.Fatalf("dials = %v, want %v", got, want)
	}
}

// A dial with nothing to resolve or nothing to learn from is not preferred: an
// ip literal, a datagram dial, a dial through a proxy, and any dial without a
// preference. (Upstream also covers a dial a move already redirected, which
// arrives with the move port.)
func TestDialPreferenceAppliesOnlyToNamesOfStreams(t *testing.T) {
	for _, c := range []struct {
		name    string
		network string
		address string
		apply   func(settings *ConnectSettings)
		// the address the dial goes to
		want string
	}{
		{name: "ip literal", network: "tcp", address: testPreferenceAddress(testPreferredAddrOther), want: testPreferenceAddress(testPreferredAddrOther)},
		{name: "datagram", network: "udp", address: testPreferenceHostAddress(), want: testPreferenceHostAddress()},
		{
			name:    "through a proxy",
			network: "tcp",
			address: testPreferenceHostAddress(),
			apply: func(settings *ConnectSettings) {
				settings.ProxySettings = &ProxySettings{Network: "tcp", Address: "proxy.example:1080"}
			},
			want: testPreferenceHostAddress(),
		},
		{
			name:    "no preference",
			network: "tcp",
			address: testPreferenceHostAddress(),
			apply: func(settings *ConnectSettings) {
				settings.DialPreference = nil
			},
			want: testPreferenceHostAddress(),
		},
	} {
		seam := newTestDialPreferenceSeam()
		seam.connects[c.want] = true
		preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
		settings := testPreferenceSettings(preference, seam)
		if c.apply != nil {
			c.apply(settings)
		}
		conn, err := settings.DialContext(context.Background(), c.network, c.address)
		if c.network == "udp" && err != nil {
			// a datagram dial of a name is the resolver's, which this seam is not
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		conn.Close()
		if got := seam.dialed(); !slices.Equal(got, []string{c.want}) {
			t.Errorf("%s: dials = %v, want %s only", c.name, got, c.want)
		}
		if got := preference.asked(); 0 < len(got) {
			t.Errorf("%s: the preference was asked for %v", c.name, got)
		}
	}
}

// A dial its caller ends during the preferred connect reports nothing and
// dials nothing more.
func TestDialPreferenceDoesNotBlameACanceledDial(t *testing.T) {
	seam := newTestDialPreferenceSeam()
	seam.hangs[testPreferenceAddress(testPreferredAddr)] = true
	preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
	settings := testPreferenceSettings(preference, seam)
	settings.DialPreferenceTimeout = 0
	ctx, cancel := context.WithCancel(context.Background())
	dialDone := make(chan error, 1)
	go func() {
		conn, err := settings.DialContext(ctx, "tcp", testPreferenceHostAddress())
		if conn != nil {
			conn.Close()
		}
		dialDone <- err
	}()
	if !testPreferenceWait(func() bool { return len(seam.dialed()) == 1 }, 10*time.Second) {
		t.Fatal("the preferred address was not dialed")
	}
	cancel()
	select {
	case err := <-dialDone:
		if err == nil {
			t.Fatal("a canceled dial connected")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the canceled dial did not end")
	}
	if got := preference.ended(); 0 < len(got) {
		t.Fatalf("a canceled dial was reported: %+v", got)
	}
}

func testDialPreferenceStrategySettings(roots *x509.CertPool, dial DialContextFunction) *ClientStrategySettings {
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.EnableNormal = true
	settings.EnableResilient = false
	settings.RequestTimeout = time.Second
	settings.ConnectTimeout = time.Second
	settings.TlsConfig = &tls.Config{RootCAs: roots}
	settings.DialContextSettings = &DialContextSettings{DialContext: dial}
	return settings
}

// Through a client strategy: the request reaches the preferred address with the
// certificate verified for the name and the name as the HTTP host, the
// preference is asked once per connection even where the name is the space's
// own domain, and a preferred address that presents another certificate carries
// nothing.
func TestDialPreferenceKeepsTheNameThroughAStrategy(t *testing.T) {
	newServer := func(certificateHost string) (string, *x509.CertPool, chan string) {
		certPem, keyPem, err := selfSign([]string{certificateHost}, "preference-test", time.Hour, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		certificate, err := tls.X509KeyPair(certPem, keyPem)
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(certPem) {
			t.Fatal("could not add the test certificate root")
		}
		hosts := make(chan string, 16)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			hosts <- request.Host
			w.Write([]byte("{}"))
		}))
		server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
		server.StartTLS()
		t.Cleanup(server.Close)
		return server.Listener.Addr().String(), roots, hosts
	}
	get := func(serverAddress string, roots *x509.CertPool, preference *testDialPreference) ([]byte, error) {
		seam := newTestDialPreferenceSeam()
		seam.servers[testPreferenceAddress(testPreferredAddr)] = serverAddress
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		settings := testDialPreferenceStrategySettings(roots, seam.dial)
		settings.InternalDohDomains = []string{"space.example"}
		settings.ConnectSettings.DialPreference = preference
		strategy := NewClientStrategy(ctx, settings)
		defer strategy.Close()
		return HttpGetWithStrategyRaw(ctx, strategy, "https://"+testPreferenceHost+"/hello", "")
	}

	address, roots, hosts := newServer(testPreferenceHost)
	preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
	if _, err := get(address, roots, preference); err != nil {
		t.Fatalf("the request did not reach the preferred address: %v", err)
	}
	select {
	case host := <-hosts:
		if host != testPreferenceHost {
			t.Fatalf("HTTP host = %q, want %q", host, testPreferenceHost)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no request")
	}
	if got := preference.asked(); !slices.Equal(got, []string{testPreferenceHost}) {
		t.Fatalf("asked for %v, want the host once", got)
	}

	otherAddress, otherRoots, otherHosts := newServer("other.space.example")
	if _, err := get(otherAddress, otherRoots, &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}); err == nil {
		t.Fatal("a request completed on another name's certificate")
	}
	if 0 < len(otherHosts) {
		t.Fatal("a preferred address without the name's certificate carried a request")
	}
}

// A name the strategy's own resolver leaves to the settings beneath it is asked
// for once, above the resolver: a preferred address that fails is dialed once,
// and then the name.
func TestDialPreferenceIsAskedOnceAboveTheResolver(t *testing.T) {
	seam := newTestDialPreferenceSeam()
	seam.errs[testPreferenceAddress(testPreferredAddr)] = syscall.ECONNREFUSED
	seam.connects[testPreferenceHostAddress()] = true
	preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.ConnectSettings = *testPreferenceSettings(preference, seam)
	settings.InternalDohDomains = []string{"other.example"}
	resolving, resolver := clientStrategySettingsWithInternalDoh(settings)
	if resolver == nil {
		t.Fatal("the settings installed no resolver")
	}
	defer resolver.Close()
	conn, err := resolving.ConnectSettings.DialContext(context.Background(), "tcp", testPreferenceHostAddress())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if got := preference.asked(); !slices.Equal(got, []string{testPreferenceHost}) {
		t.Fatalf("asked for %v, want the host once", got)
	}
	if got, want := seam.dialed(), []string{testPreferenceAddress(testPreferredAddr), testPreferenceHostAddress()}; !slices.Equal(got, want) {
		t.Fatalf("dials = %v, want %v, the preferred address and then the name, once each", got, want)
	}
}

// An empty host from ":443" has nothing to resolve and is not asked of the
// preference.
func TestDialPreferenceIgnoresEmptyHost(t *testing.T) {
	seam := newTestDialPreferenceSeam()
	seam.connects[":443"] = true
	preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
	settings := testPreferenceSettings(preference, seam)
	conn, err := settings.DialContext(context.Background(), "tcp", ":443")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if got := preference.asked(); 0 < len(got) {
		t.Fatalf("asked for %v, want no question of an empty host", got)
	}
	if got := seam.dialed(); !slices.Equal(got, []string{":443"}) {
		t.Fatalf("dials = %v, want the dial address only", got)
	}
}

// A dial refused locally by a family pin is not a failure of the preferred
// address and is not reported; a real refusal of the pinned family still is.
func TestDialPreferenceDoesNotReportAFamilyPinRefusal(t *testing.T) {
	seam := newTestDialPreferenceSeam()
	seam.errs[testPreferenceAddress(testPreferredAddr)] = syscall.ECONNREFUSED
	seam.connects[testPreferenceHostAddress()] = true
	preference := &testDialPreference{addrs: []netip.Addr{
		testPreferredAddr,
		testPreferredAddrIpv6,
	}}
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.ConnectSettings = *testPreferenceSettings(preference, seam)
	strategy := NewDirectClientStrategy(context.Background(), settings, 4)
	defer strategy.Close()
	conn, err := strategy.settings.ConnectSettings.DialContext(context.Background(), "tcp", testPreferenceHostAddress())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	got := preference.ended()
	if len(got) != 1 || got[0].host != testPreferenceHost || got[0].addr != testPreferredAddr || !errors.Is(got[0].err, syscall.ECONNREFUSED) {
		t.Fatalf("preferred dials ended %+v, want only the ipv4 refusal", got)
	}
	if dialed := seam.dialed(); !slices.Equal(dialed, []string{testPreferenceAddress(testPreferredAddr), testPreferenceHostAddress()}) {
		t.Fatalf("dials = %v, want the ipv4 preferred address then the name", dialed)
	}
}
