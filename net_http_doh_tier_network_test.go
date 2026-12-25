package connect

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A network that black-holes every DoH server but the ones it serves. A served
// server answers in memory, over tls on a pipe; a dial to any other address
// hangs until its context ends, which is what a censor that drops the default
// servers' packets does. Built and used inside one synctest bubble.
type dohLeadTestNetwork struct {
	servedAddresses map[string]bool
	serverTlsConfig *tls.Config
	clientTlsConfig *tls.Config
	handler         func(w http.ResponseWriter, r *http.Request)
	queryCount      atomic.Int32
	blackholedCount atomic.Int32
}

// Serves the DoH servers of dohUrls, https urls of ip literals on the default
// port, each answering with handler. The certificate names each server as the
// DoH client dials it (DohTlsServerName: its operator's name for a known
// operator's address, else the address), and is valid at the bubble's time,
// so the network is built inside the bubble.
func newDohLeadTestNetwork(t *testing.T, dohUrls []string, handler func(w http.ResponseWriter, r *http.Request)) *dohLeadTestNetwork {
	t.Helper()
	servedAddresses := map[string]bool{}
	hosts := []string{}
	for _, dohUrl := range dohUrls {
		_, addr, err := ParseControlDohUrl(dohUrl)
		if err != nil {
			t.Fatal(err)
		}
		servedAddresses[net.JoinHostPort(addr.String(), "443")] = true
		tlsServerName, _ := DohTlsServerName(addr.String())
		hosts = append(hosts, tlsServerName)
	}
	certPem, keyPem, err := selfSign(hosts, "lead server test", time.Hour, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(certPem, keyPem)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPem) {
		t.Fatal("could not trust the test servers' certificate")
	}
	return &dohLeadTestNetwork{
		servedAddresses: servedAddresses,
		serverTlsConfig: &tls.Config{
			Certificates: []tls.Certificate{certificate},
			NextProtos:   []string{"http/1.1"},
			// no session tickets: on a pipe the client must read the server's
			// first flight to its end before it writes, and tickets would
			// follow the server's finished message
			SessionTicketsDisabled: true,
		},
		clientTlsConfig: &tls.Config{RootCAs: roots},
		handler:         handler,
	}
}

// The network's dial: a pipe to a served server, else a black hole.
func (self *dohLeadTestNetwork) dialContext(ctx context.Context, network string, address string) (net.Conn, error) {
	if !self.servedAddresses[address] {
		self.blackholedCount.Add(1)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Second):
			// a dial can outlive its request, and must end inside the bubble
			return nil, net.ErrClosed
		}
	}
	conn, serverConn := net.Pipe()
	go self.serve(serverConn)
	return conn, nil
}

// Answers the DoH requests of one connection until the client closes it. A
// pipe's write waits for the peer to read, where a socket's would land in a
// buffer, so the connection is read while a response is written: a client
// that cancels a request in the middle of its response writes a tls close
// notification then, and with both ends writing neither would return.
func (self *dohLeadTestNetwork) serve(conn net.Conn) {
	defer conn.Close()
	tlsConn := tls.Server(conn, self.serverTlsConfig)
	if err := tlsConn.Handshake(); err != nil {
		return
	}
	requests := make(chan *http.Request)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(requests)
		reader := bufio.NewReader(tlsConn)
		for {
			request, err := http.ReadRequest(reader)
			if err != nil {
				return
			}
			select {
			case requests <- request:
			case <-done:
				return
			}
		}
	}()
	for request := range requests {
		self.queryCount.Add(1)
		recorder := httptest.NewRecorder()
		self.handler(recorder, request)
		response := recorder.Result()
		response.ContentLength = int64(recorder.Body.Len())
		if err := response.Write(tlsConn); err != nil {
			return
		}
	}
}

// A dohLeadTestNetwork that keeps the hosts dialed, in order, and can refuse a
// dial. Every other server it does not serve stays silent. Built and used
// inside one synctest bubble.
type dohTierTestNetwork struct {
	*dohLeadTestNetwork
	refused map[string]bool

	stateLock sync.Mutex
	dialed    []string
}

func newDohTierTestNetwork(t *testing.T, servedDohUrls []string, refusedDohUrls []string) *dohTierTestNetwork {
	t.Helper()
	network := &dohTierTestNetwork{refused: map[string]bool{}}
	network.dohLeadTestNetwork = newDohLeadTestNetwork(t, servedDohUrls, answerDohTierTest)
	for _, host := range dohTierTestHosts(t, refusedDohUrls) {
		network.refused[host] = true
	}
	return network
}

func answerDohTierTest(w http.ResponseWriter, r *http.Request) {
	raw, _ := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
	var query dnsmessage.Message
	if err := query.Unpack(raw); err != nil || len(query.Questions) != 1 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if query.Questions[0].Type == dnsmessage.TypeTXT {
		writeDohTxtWire(w, r, [][]string{{"answer"}}, 60)
		return
	}
	writeDohWire(w, r, []netip.Addr{netip.MustParseAddr("192.0.2.55"), netip.MustParseAddr("2001:db8::55")}, 60, false)
}

func (self *dohTierTestNetwork) dialContext(ctx context.Context, network string, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	host = net.ParseIP(host).String()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.dialed = append(self.dialed, host)
	}()
	if self.refused[host] {
		return nil, net.ErrClosed
	}
	return self.dohLeadTestNetwork.dialContext(ctx, network, address)
}

// The hosts dialed since the last call, in order.
func (self *dohTierTestNetwork) take() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	dialed := self.dialed
	self.dialed = nil
	return dialed
}

// settings on the network, with no plain dns, which would leave the bubble.
func (self *dohTierTestNetwork) use(settings *DohSettings) *DohSettings {
	settings.Log = NewNoopLogger()
	settings.DnsResolverSettings.TlsConfig = self.clientTlsConfig
	settings.DnsResolverSettings.EnableLocalDns = false
	settings.DialContextSettings = &DialContextSettings{DialContext: self.dialContext}
	return settings
}

func dohTierTestHosts(t *testing.T, dohUrls []string) []string {
	t.Helper()
	hosts := []string{}
	for _, dohUrl := range dohUrls {
		u, err := url.Parse(dohUrl)
		if err != nil {
			t.Fatal(err)
		}
		hosts = append(hosts, net.ParseIP(u.Hostname()).String())
	}
	return hosts
}

func sortedDohTierTestHosts(hosts []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(hosts)))
}

// The shipped primaries and backups of an ip version.
func shippedDohTiers(ipVersion int) (primaries []string, backups []string) {
	resolver := DefaultDnsResolverSettings()
	if ipVersion != 6 {
		primaries = append(primaries, dohServerUrls(resolver.RemoteDohServersIpv4)...)
		backups = append(backups, dohServerUrls(resolver.BackupDohServersIpv4)...)
	}
	if ipVersion != 4 {
		primaries = append(primaries, dohServerUrls(resolver.RemoteDohServersIpv6)...)
		backups = append(backups, dohServerUrls(resolver.BackupDohServersIpv6)...)
	}
	return
}
