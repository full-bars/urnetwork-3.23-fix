package connect

// A local one-request owner for the operator forward probe until
// net_http_pool.go lands its ownOneRequestHttpClient (plan-check finding 12).
// The probe builds an HTTP/2-capable client for one request and must not
// leave its sockets open: HTTP/2 forgets a canceled or finished stream on its
// own goroutine, possibly after the call returned, and an idle sweep skips a
// connection that still lists a stream. Retiring the owner closes every
// socket the transport dialed, cancels a dial still in flight and refuses a
// later one. Delete this file and call the pool's helper when the pool lands.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
)

// The refusal of a dial on a retired one-request client.
var errExtenderProbeClientRetired = errors.New("extender probe http client is retired")

// The owner of every socket one probe client's transport dials.
type extenderProbeHttpClientOwner struct {
	ctx        context.Context
	cancel     context.CancelFunc
	httpClient *http.Client

	stateLock sync.Mutex
	retired   bool
	conns     map[net.Conn]bool
}

// Installs the one-request owner on a client whose native transport has not
// dialed yet, and returns the end of that request. The client owns a
// http.Transport; its DialContext and DialTLSContext are the dialers the
// transport runs, and both are wrapped.
func ownOneRequestHttpClient(client *http.Client) func() {
	ctx, cancel := context.WithCancel(context.Background())
	owner := &extenderProbeHttpClientOwner{
		ctx:        ctx,
		cancel:     cancel,
		httpClient: client,
		conns:      map[net.Conn]bool{},
	}
	if transport, ok := client.Transport.(*http.Transport); ok {
		transport.DialContext = owner.dialContext(transport.DialContext)
		transport.DialTLSContext = owner.dialContext(transport.DialTLSContext)
	}
	return owner.retire
}

// One wrapped dial: a retired owner refuses it, a retiring owner cancels it
// in flight, and a connection that arrives after retirement is closed at once.
func (self *extenderProbeHttpClientOwner) dialContext(dialContext DialContextFunction) DialContextFunction {
	if dialContext == nil {
		return nil
	}
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		self.stateLock.Lock()
		retired := self.retired
		self.stateLock.Unlock()
		if retired {
			return nil, errExtenderProbeClientRetired
		}
		linkedCtx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(self.ctx, cancel)
		defer stop()
		defer cancel()
		conn, err := dialContext(linkedCtx, network, address)
		if err != nil {
			return nil, err
		}
		self.stateLock.Lock()
		retired = self.retired
		if !retired {
			self.conns[conn] = true
		}
		self.stateLock.Unlock()
		if retired {
			conn.Close()
			return nil, errExtenderProbeClientRetired
		}
		return conn, nil
	}
}

// Ends the request: cancels a dial still in flight, sweeps idle connections,
// closes every dialed socket and refuses a later dial.
func (self *extenderProbeHttpClientOwner) retire() {
	self.stateLock.Lock()
	if self.retired {
		self.stateLock.Unlock()
		return
	}
	self.retired = true
	conns := make([]net.Conn, 0, len(self.conns))
	for conn := range self.conns {
		conns = append(conns, conn)
	}
	self.conns = nil
	self.stateLock.Unlock()

	self.cancel()
	if self.httpClient != nil {
		self.httpClient.CloseIdleConnections()
	}
	for _, conn := range conns {
		conn.Close()
	}
}
