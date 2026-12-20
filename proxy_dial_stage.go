package connect

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"golang.org/x/net/proxy"
)

// ProxyDialStage names the phase of a SOCKS5 proxy dial where a failure
// happened, or confirms that the tunnel reached the destination.
type ProxyDialStage int

const (
	ProxyDialStageUnknown ProxyDialStage = iota
	ProxyDialStageTCPConnect
	ProxyDialStageGreetingSilent
	ProxyDialStageGreetingHTTP
	ProxyDialStageGreetingNonSocks
	ProxyDialStageAuth
	ProxyDialStageConnect
	ProxyDialStageEstablished
)

// String returns a short machine-readable name for the stage.
func (s ProxyDialStage) String() string {
	switch s {
	case ProxyDialStageTCPConnect:
		return "tcp_connect"
	case ProxyDialStageGreetingSilent:
		return "greeting_silent"
	case ProxyDialStageGreetingHTTP:
		return "greeting_http"
	case ProxyDialStageGreetingNonSocks:
		return "greeting_non_socks"
	case ProxyDialStageAuth:
		return "socks5_auth"
	case ProxyDialStageConnect:
		return "socks5_connect"
	case ProxyDialStageEstablished:
		return "established"
	default:
		return "unknown"
	}
}

// IsHandshakeIssue reports whether the failure happened during the SOCKS5
// greeting exchange in a way that points to a non-SOCKS5 or HTTP proxy.
func (s ProxyDialStage) IsHandshakeIssue() bool {
	return s == ProxyDialStageGreetingSilent ||
		s == ProxyDialStageGreetingHTTP ||
		s == ProxyDialStageGreetingNonSocks
}

// IsHTTPProxyReply reports whether the proxy answered the SOCKS5 greeting
// with an HTTP response or another non-SOCKS5 protocol reply.
func (s ProxyDialStage) IsHTTPProxyReply() bool {
	return s == ProxyDialStageGreetingHTTP || s == ProxyDialStageGreetingNonSocks
}

const maxGreetingReplyCapture = 16

// ClassifySocks5GreetingReply inspects the first bytes a proxy returned in
// response to a SOCKS5 greeting. It returns the resulting dial stage:
//   - empty reply: ProxyDialStageGreetingSilent
//   - begins with "HTTP/" or "HTTP": ProxyDialStageGreetingHTTP
//   - first byte is not 0x05 or reply is truncated to 1 byte: ProxyDialStageGreetingNonSocks
//   - 0x05 0x00: ProxyDialStageConnect (greeting passed with no auth)
//   - 0x05 0x02 or any other method byte: ProxyDialStageAuth
func ClassifySocks5GreetingReply(reply []byte) ProxyDialStage {
	if len(reply) == 0 {
		return ProxyDialStageGreetingSilent
	}
	if bytes.HasPrefix(reply, []byte("HTTP/")) || (len(reply) >= 4 && bytes.Equal(reply[:4], []byte("HTTP"))) {
		return ProxyDialStageGreetingHTTP
	}
	if reply[0] != 0x05 || len(reply) < 2 {
		return ProxyDialStageGreetingNonSocks
	}
	if reply[1] == 0x00 {
		return ProxyDialStageConnect
	}
	return ProxyDialStageAuth
}

// ProxyDialOutcome records the latest observed dial stage for a proxy key.
type ProxyDialOutcome struct {
	Stage         ProxyDialStage
	GreetingReply []byte
	At            time.Time
}

var (
	proxyDialOutcomeMu sync.Mutex
	proxyDialOutcomes  = map[string]ProxyDialOutcome{}
)

func cloneReplyBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	if len(b) > maxGreetingReplyCapture {
		b = b[:maxGreetingReplyCapture]
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func recordProxyDialOutcome(key string, stage ProxyDialStage, reply []byte) {
	if key == "" || stage == ProxyDialStageUnknown {
		return
	}
	proxyDialOutcomeMu.Lock()
	proxyDialOutcomes[key] = ProxyDialOutcome{
		Stage:         stage,
		GreetingReply: cloneReplyBytes(reply),
		At:            time.Now(),
	}
	proxyDialOutcomeMu.Unlock()
}

// LastProxyDialOutcome returns the most recent dial stage recorded for key.
func LastProxyDialOutcome(key string) (ProxyDialOutcome, bool) {
	if key == "" {
		return ProxyDialOutcome{}, false
	}
	proxyDialOutcomeMu.Lock()
	out, ok := proxyDialOutcomes[key]
	proxyDialOutcomeMu.Unlock()
	if !ok {
		return ProxyDialOutcome{}, false
	}
	out.GreetingReply = cloneReplyBytes(out.GreetingReply)
	return out, true
}

// ClearProxyDialOutcome removes any recorded dial stage for key.
func ClearProxyDialOutcome(key string) {
	if key == "" {
		return
	}
	proxyDialOutcomeMu.Lock()
	delete(proxyDialOutcomes, key)
	proxyDialOutcomeMu.Unlock()
}

// ProxyDialStageOf extracts the SOCKS5 dial stage and any captured greeting
// reply bytes from an error chain.
func ProxyDialStageOf(err error) (ProxyDialStage, []byte, bool) {
	var proxyErr *proxyDialError
	if !errors.As(err, &proxyErr) || proxyErr.stage == ProxyDialStageUnknown {
		return ProxyDialStageUnknown, nil, false
	}
	return proxyErr.stage, cloneReplyBytes(proxyErr.greetingReply), true
}

// WrapProxyDialStage wraps err with a proxyDialError carrying the given stage
// and optional greeting reply bytes. Error() still returns err.Error() verbatim.
func WrapProxyDialStage(index int, stage ProxyDialStage, greetingReply []byte, err error) error {
	if err == nil {
		return nil
	}
	return &proxyDialError{
		index:         index,
		stage:         stage,
		greetingReply: cloneReplyBytes(greetingReply),
		err:           err,
	}
}

// socks5StageObserver tracks the live SOCKS5 handshake stage for one dial.
type socks5StageObserver struct {
	mu            sync.Mutex
	key           string
	stage         ProxyDialStage
	greetingReply []byte
	obsConn       *socks5StageConn
}

func newSocks5StageObserver(key string) *socks5StageObserver {
	return &socks5StageObserver{
		key:   key,
		stage: ProxyDialStageTCPConnect,
	}
}

func (o *socks5StageObserver) setStage(stage ProxyDialStage, reply []byte) {
	o.mu.Lock()
	o.stage = stage
	if len(reply) > 0 {
		o.greetingReply = cloneReplyBytes(reply)
	}
	key := o.key
	o.mu.Unlock()
	recordProxyDialOutcome(key, stage, reply)
}

func (o *socks5StageObserver) snapshot() (ProxyDialStage, []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stage, cloneReplyBytes(o.greetingReply)
}

// socks5StageDialer wraps a forward proxy.Dialer so each SOCKS5 handshake
// connection is observed without making any extra network connection.
type socks5StageDialer struct {
	forward  proxy.Dialer
	observer *socks5StageObserver
}

func (d *socks5StageDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

func (d *socks5StageDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	var conn net.Conn
	var err error
	if cd, ok := d.forward.(proxy.ContextDialer); ok {
		conn, err = cd.DialContext(ctx, network, addr)
	} else {
		conn, err = d.forward.Dial(network, addr)
	}
	if err != nil {
		d.observer.setStage(ProxyDialStageTCPConnect, nil)
		return nil, err
	}
	obsConn := &socks5StageConn{
		Conn:     conn,
		observer: d.observer,
	}
	d.observer.mu.Lock()
	d.observer.obsConn = obsConn
	d.observer.mu.Unlock()
	return obsConn, nil
}

// socks5StageConn observes the SOCKS5 greeting and auth reply bytes on an open
// connection. Once the handshake succeeds, NewDialContext unwraps it when its
// small peek buffer is empty so normal data traffic pays no wrapper cost.
type socks5StageConn struct {
	net.Conn
	observer *socks5StageObserver

	mu              sync.Mutex
	greetingWritten bool
	greetingDone    bool
	greetingReply   []byte
	needAuth        bool
	authWritten     bool
	authDone        bool
	authReply       []byte
	buffered        []byte
}

func (c *socks5StageConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	if !c.greetingWritten {
		c.greetingWritten = true
		c.mu.Unlock()
		c.observer.setStage(ProxyDialStageGreetingSilent, nil)
	} else if c.needAuth && !c.authWritten {
		c.authWritten = true
		c.mu.Unlock()
	} else {
		c.mu.Unlock()
	}
	return c.Conn.Write(p)
}

func (c *socks5StageConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if len(c.buffered) > 0 {
		n := copy(p, c.buffered)
		c.buffered = c.buffered[n:]
		c.mu.Unlock()
		return n, nil
	}
	greetingDone := c.greetingDone
	needAuth := c.needAuth
	authDone := c.authDone
	c.mu.Unlock()

	if !greetingDone {
		var tmp [maxGreetingReplyCapture]byte
		n, err := c.Conn.Read(tmp[:])
		c.mu.Lock()
		if n > 0 {
			rem := maxGreetingReplyCapture - len(c.greetingReply)
			if rem > 0 {
				take := n
				if take > rem {
					take = rem
				}
				c.greetingReply = append(c.greetingReply, tmp[:take]...)
			}
			if c.greetingReply[0] != 0x05 {
				c.greetingDone = true
				stage := ClassifySocks5GreetingReply(c.greetingReply)
				reply := cloneReplyBytes(c.greetingReply)
				c.mu.Unlock()
				c.observer.setStage(stage, reply)
			} else if len(c.greetingReply) >= 2 {
				c.greetingDone = true
				stage := ClassifySocks5GreetingReply(c.greetingReply[:2])
				if c.greetingReply[1] == 0x02 {
					c.needAuth = true
				}
				reply := cloneReplyBytes(c.greetingReply[:2])
				c.mu.Unlock()
				c.observer.setStage(stage, reply)
			} else {
				c.mu.Unlock()
			}
			copied := copy(p, tmp[:n])
			if copied < n {
				c.mu.Lock()
				c.buffered = append(c.buffered, tmp[copied:n]...)
				c.mu.Unlock()
			}
			return copied, err
		}
		if err != nil {
			if len(c.greetingReply) == 0 {
				c.mu.Unlock()
				c.observer.setStage(ProxyDialStageGreetingSilent, nil)
			} else {
				c.greetingDone = true
				reply := cloneReplyBytes(c.greetingReply)
				c.mu.Unlock()
				c.observer.setStage(ProxyDialStageGreetingNonSocks, reply)
			}
		} else {
			c.mu.Unlock()
		}
		return 0, err
	}

	if needAuth && !authDone {
		n, err := c.Conn.Read(p)
		if n > 0 {
			c.mu.Lock()
			for i := 0; i < n && len(c.authReply) < 2; i++ {
				c.authReply = append(c.authReply, p[i])
			}
			if len(c.authReply) >= 2 {
				c.authDone = true
				if c.authReply[0] == 0x01 && c.authReply[1] == 0x00 {
					c.mu.Unlock()
					c.observer.setStage(ProxyDialStageConnect, nil)
					return n, err
				}
			}
			c.mu.Unlock()
		}
		return n, err
	}

	return c.Conn.Read(p)
}

func (c *socks5StageConn) unwrap() net.Conn {
	c.mu.Lock()
	empty := len(c.buffered) == 0
	c.mu.Unlock()
	if empty {
		return c.Conn
	}
	return c
}
