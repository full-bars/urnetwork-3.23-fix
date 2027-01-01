package connect

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	H1FramerProtocol        = "urnetwork-framer/1"
	H1FramerXlProtocol      = "urnetwork-framerxl/1"
	h1UpgradeMaxHeaderBytes = 32 * 1024
)

// Bounds a client's h1+ upgrade (DialFramedUpgrade): the tcp and tls of its
// socket, then its wait for the platform's answer. A platform that has not
// answered when the wait ends is taken to be one without h1+, and the dial
// falls back to WebSocket on a new socket (DialH1Messages). The dial's own
// deadline bounds both. A platform transport's dials carry its own
// (PlatformTransportSettings.H1Upgrade) in their context; a dial whose context
// carries none uses the defaults.
type H1UpgradeSettings struct {
	// Bounds the upgrade, its tcp and tls and its wait for the answer, as does
	// the dialer's handshake timeout; the wait also takes at most half that
	// handshake timeout and half the time left to the dial's deadline. That
	// makes the upgrade a capability probe: a platform that ignores it still
	// leaves the fallback the rest of the dial. Five seconds, the strategy's
	// handshake timeout, which with the strategy's defaults is a 2.5 s wait.
	// Non-positive takes no probe: the dial's own deadline alone bounds the
	// upgrade, and a slow answer never makes it fall back. A test that needs an
	// h1+ connection on a loaded machine sets that, since there the probe can
	// give up on an answer its platform is slow to send, and leave the
	// platform a socket the client no longer reads.
	Timeout time.Duration
}

// The capability probe the upgrade has always had. A new instance on every call.
func DefaultH1UpgradeSettings() *H1UpgradeSettings {
	return &H1UpgradeSettings{
		Timeout: 5 * time.Second,
	}
}

// Carries a dial's h1+ upgrade settings (withH1UpgradeSettings).
type h1UpgradeSettingsContextKey struct{}

// The h1+ upgrade settings of the dials made with the returned context. Nil
// leaves ctx as it is, so its dials keep the settings ctx already carries, or
// the defaults.
func withH1UpgradeSettings(ctx context.Context, settings *H1UpgradeSettings) context.Context {
	if settings == nil {
		return ctx
	}
	return context.WithValue(ctx, h1UpgradeSettingsContextKey{}, settings)
}

// The h1+ upgrade settings ctx carries, or the defaults.
func h1UpgradeSettingsFromContext(ctx context.Context) *H1UpgradeSettings {
	if settings, _ := ctx.Value(h1UpgradeSettingsContextKey{}).(*H1UpgradeSettings); settings != nil {
		return settings
	}
	return DefaultH1UpgradeSettings()
}

var h1PlusDisabled atomic.Bool

// SetH1PlusDisabled is the process-wide emergency switch. It forces ordinary
// WebSocket whatever the client and server settings, which enable H1+ by
// default.
func SetH1PlusDisabled(disabled bool) { h1PlusDisabled.Store(disabled) }

func H1PlusAvailable() bool { return runtime.GOOS != "js" && !h1PlusDisabled.Load() }

// HTTPUpgradeError contains only bounded protocol classifications, never a URL,
// credential, response body, or peer-supplied status text.
type HTTPUpgradeError struct {
	StatusCode int
	Reason     string
	Terminal   bool
	// For a refusal with 429 Too Many Requests, the wait its Retry-After
	// asked for, at most PlatformRetryAfterMaxTimeout; zero without one, and
	// for every other status. A transport's next dial waits at least this
	// long (transport_retry_after.go).
	RetryAfter time.Duration
}

// The refusal of an upgrade answered with status. A 429's Retry-After, read
// from its header, rides along (HTTPUpgradeError.RetryAfter), and a 429 that
// has one is terminal, as an authorization refusal is: the server answered
// and asked the client to wait, so neither a fresh negotiation nor another
// route of the same logical dial is tried before the wait is out. A 429
// without one is as before.
func newHTTPUpgradeRejection(statusCode int, header http.Header, terminal bool) *HTTPUpgradeError {
	rejection := &HTTPUpgradeError{StatusCode: statusCode, Reason: "rejected", Terminal: terminal}
	if statusCode == http.StatusTooManyRequests {
		rejection.RetryAfter = platformRetryAfter(header, time.Now())
		rejection.Terminal = rejection.Terminal || 0 < rejection.RetryAfter
	}
	return rejection
}

func (e *HTTPUpgradeError) Error() string {
	return fmt.Sprintf("HTTP upgrade: %s (status %d)", e.Reason, e.StatusCode)
}

// A fresh negotiation requires complete original upgrade evidence. Only a
// response-io refusal may retain transport causes; cancellation never downgrades.
func HTTPUpgradeAllowsFallback(err error) bool {
	return len(httpUpgradeFallbackCauses(err)) != 0
}

func headerContainsToken(h http.Header, name, token string) bool {
	for _, line := range h.Values(name) {
		for _, part := range strings.Split(line, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// IsFramedUpgrade recognizes an offered custom protocol, including malformed
// multiple selections, so callers reject those before reaching WebSocket auth.
func IsFramedUpgrade(r *http.Request, protocol string) bool {
	return headerContainsToken(r.Header, "Upgrade", protocol)
}

func exactUpgrade(h http.Header, protocol string) bool {
	values := h.Values("Upgrade")
	return len(values) == 1 && strings.TrimSpace(values[0]) == protocol
}

func supportedFramedProtocol(protocol string) bool {
	return protocol == H1FramerProtocol || protocol == H1FramerXlProtocol
}

func ValidateFramedUpgradeRequest(r *http.Request, protocol string) error {
	if !supportedFramedProtocol(protocol) || r.Method != http.MethodGet || r.ProtoMajor != 1 || r.ProtoMinor != 1 ||
		!exactUpgrade(r.Header, protocol) || !headerContainsToken(r.Header, "Connection", "upgrade") {
		return &HTTPUpgradeError{Reason: "invalid-request", StatusCode: http.StatusBadRequest}
	}
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 || len(r.Header.Values("Transfer-Encoding")) != 0 ||
		len(r.Header.Values("Content-Length")) > 1 || r.Header.Get("Expect") != "" || len(r.Trailer) != 0 {
		return &HTTPUpgradeError{Reason: "request-body", StatusCode: http.StatusBadRequest}
	}
	if headerSize(r.Header)+len(r.RequestURI)+len(r.Host) > h1UpgradeMaxHeaderBytes {
		return &HTTPUpgradeError{Reason: "headers-too-large", StatusCode: http.StatusRequestHeaderFieldsTooLarge}
	}
	return nil
}

func headerSize(header http.Header) int {
	n := 0
	for name, values := range header {
		for _, value := range values {
			n += len(name) + len(value) + 4
		}
	}
	return n
}

// AcceptFramedUpgrade MUST be called only after the endpoint's authentication,
// revocation, membership and admission checks. It preserves bytes prefetched by
// net/http and clears its deadlines after a bounded 101 write.
func AcceptFramedUpgrade(w http.ResponseWriter, r *http.Request, protocol string, timeout time.Duration) (net.Conn, error) {
	if err := ValidateFramedUpgradeRequest(r, protocol); err != nil {
		return nil, err
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("HTTP upgrade: hijacking unavailable")
	}
	conn, buffered, err := hijacker.Hijack()
	if err != nil {
		return nil, err
	}
	if maxTimeout := DefaultH1UpgradeSettings().Timeout; timeout <= 0 || maxTimeout < timeout {
		timeout = maxTimeout
	}
	if err = conn.SetWriteDeadline(time.Now().Add(timeout)); err == nil {
		_, err = fmt.Fprintf(buffered, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", protocol)
	}
	if err == nil {
		err = buffered.Flush()
	}
	if err == nil {
		err = conn.SetDeadline(time.Time{})
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &httpUpgradeConn{Conn: conn, reader: buffered.Reader}, nil
}

// httpUpgradeConn releases the handshake buffer as soon as its prefetched bytes
// have been consumed. It has exactly one reader; writes can run independently.
type httpUpgradeConn struct {
	net.Conn
	reader *bufio.Reader
	// the platform's proof the 101 carried, if any (PlatformAuthProofHeader)
	platformAuthProof string
}

func (c *httpUpgradeConn) Read(p []byte) (int, error) {
	if c.reader != nil {
		if c.reader.Buffered() != 0 {
			return c.reader.Read(p)
		}
		c.reader = nil
	}
	return c.Conn.Read(p)
}

type upgradeHeaderReader struct {
	reader    io.Reader
	remaining int
	readErr   error
}

func (r *upgradeHeaderReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, &HTTPUpgradeError{Reason: "headers-too-large"}
	}
	if 0 < r.remaining && r.remaining < len(p) {
		p = p[:r.remaining]
	}
	n, err := r.reader.Read(p)
	if err != nil && r.readErr == nil {
		r.readErr = err
	}
	if 0 < r.remaining {
		r.remaining -= n
	}
	return n, err
}

// DialFramedUpgrade uses the same native H1 socket/TLS dial boundary as Gorilla.
// It never follows redirects, sends application bytes, or converts a failed
// upgrade socket into another carrier. Rejected connections are always closed.
func DialFramedUpgrade(ctx context.Context, address string, header http.Header, dialer *websocket.Dialer, protocol string) (_ net.Conn, resultErr error) {
	if !H1PlusAvailable() || !supportedFramedProtocol(protocol) {
		return nil, &HTTPUpgradeError{Reason: "unavailable"}
	}
	if dialer == nil {
		return nil, &HTTPUpgradeError{Reason: "missing-dialer", Terminal: true}
	}
	// Do not bypass a configured HTTP proxy. Until custom CONNECT negotiation
	// is supported, the ordinary Gorilla path remains responsible for it.
	if dialer.Proxy != nil {
		return nil, &HTTPUpgradeError{Reason: "http-proxy"}
	}
	u, err := url.Parse(address)
	if err != nil || u.User != nil || u.Fragment != "" || u.Host == "" {
		return nil, &HTTPUpgradeError{Reason: "invalid-url", Terminal: true}
	}
	secure := u.Scheme == "wss" || u.Scheme == "https"
	if !secure && u.Scheme != "ws" && u.Scheme != "http" {
		return nil, &HTTPUpgradeError{Reason: "invalid-scheme", Terminal: true}
	}
	if secure {
		u.Scheme = "https"
	} else {
		u.Scheme = "http"
	}
	if headerSize(header)+len(u.RequestURI())+len(u.Host)+128 > h1UpgradeMaxHeaderBytes {
		return nil, &HTTPUpgradeError{Reason: "headers-too-large", Terminal: true}
	}
	// The capability probe (H1UpgradeSettings.Timeout) bounds the attempt and
	// its wait for the answer. Without it the dial's own deadline alone does.
	upgrade := h1UpgradeSettingsFromContext(ctx)
	probe := 0 < upgrade.Timeout
	var attemptCtx context.Context
	var cancel context.CancelFunc
	// the probe's bound of the wait for the answer, after tcp and tls
	var responseTimeout time.Duration
	if probe {
		timeout := upgrade.Timeout
		if 0 < dialer.HandshakeTimeout {
			timeout = min(timeout, dialer.HandshakeTimeout)
		}
		// TCP/TLS and the upgrade together need the native handshake budget. In
		// particular, halving it before TCP/TLS prevents three healthy 1s RTTs
		// from fitting in the default 5s handshake timeout. Keep the shorter
		// capability-probe budget for the HTTP exchange AFTER TCP/TLS instead,
		// so a low-RTT peer that ignores custom upgrades still falls back quickly.
		responseTimeout = timeout
		if 0 < dialer.HandshakeTimeout {
			responseTimeout = min(responseTimeout, dialer.HandshakeTimeout/2)
		}
		if deadline, ok := ctx.Deadline(); ok {
			responseTimeout = min(responseTimeout, time.Until(deadline)/2)
		}
		attemptCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		attemptCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	hostPort := u.Host
	if u.Port() == "" {
		port := "80"
		if secure {
			port = "443"
		}
		hostPort = net.JoinHostPort(u.Hostname(), port)
	}
	plainDial := dialer.NetDialContext
	if plainDial == nil {
		plainDial = PlatformDialContext((&net.Dialer{}).DialContext)
	}
	var conn net.Conn
	if secure && dialer.NetDialTLSContext != nil {
		conn, err = dialer.NetDialTLSContext(attemptCtx, "tcp", hostPort)
	} else {
		conn, err = plainDial(attemptCtx, "tcp", hostPort)
		if err == nil && secure {
			config := &tls.Config{MinVersion: tls.VersionTLS12}
			if dialer.TLSClientConfig != nil {
				config = dialer.TLSClientConfig.Clone()
			}
			if config.ServerName == "" {
				config.ServerName = u.Hostname()
			}
			config.NextProtos = []string{"http/1.1"}
			tlsConn := tls.Client(conn, config)
			err = tlsConn.HandshakeContext(attemptCtx)
			conn = tlsConn
		}
	}
	if err != nil {
		if conn != nil {
			err = errors.Join(err, conn.Close())
		}
		if stopErr := attemptCtx.Err(); stopErr != nil {
			err = errors.Join(err, stopErr, context.Cause(attemptCtx))
		}
		return nil, err
	}
	var responseCtx context.Context
	var responseCancel context.CancelFunc
	if probe {
		responseCtx, responseCancel = context.WithTimeout(attemptCtx, responseTimeout)
	} else {
		responseCtx, responseCancel = context.WithCancel(attemptCtx)
	}
	defer responseCancel()
	// Cancellation and failed negotiation share one owned close. Its original
	// failure joins the result after the cancellation callback has completed.
	var closeOnce sync.Once
	var closeErr error
	closeConnection := func() error {
		closeOnce.Do(func() { closeErr = conn.Close() })
		return closeErr
	}
	success := false
	defer func() {
		if !success {
			resultErr = errors.Join(resultErr, closeConnection(), ctx.Err(), context.Cause(ctx), responseCtx.Err(), context.Cause(responseCtx))
		}
	}()
	canceled := make(chan struct{})
	stop := context.AfterFunc(responseCtx, func() {
		// The installed socket deadline interrupts an expired probe. Closing
		// first can replace that timeout with an unrelated closed-pipe error.
		// Manual cancellation still needs an immediate physical interruption.
		if responseCtx.Err() != context.DeadlineExceeded {
			closeConnection()
		}
		close(canceled)
	})
	disarmed := false
	defer func() {
		if !disarmed && !stop() {
			<-canceled
		}
	}()
	if deadline, ok := responseCtx.Deadline(); ok {
		if err = conn.SetDeadline(deadline); err != nil {
			return nil, err
		}
	}
	request := &http.Request{Method: http.MethodGet, URL: u, Host: u.Host, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: header.Clone()}
	if request.Header == nil {
		request.Header = http.Header{}
	}
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", protocol)
	request.Header.Del("Content-Length")
	request.Header.Del("Transfer-Encoding")
	if err = request.Write(conn); err != nil {
		return nil, err
	}
	limited := &upgradeHeaderReader{reader: conn, remaining: h1UpgradeMaxHeaderBytes}
	buffered := bufio.NewReaderSize(limited, 4096)
	response, err := http.ReadResponse(buffered, request)
	if err != nil {
		if callerErr := ctx.Err(); callerErr != nil {
			return nil, errors.Join(err, limited.readErr, callerErr, context.Cause(ctx))
		}
		if limited.readErr != nil {
			// Preserve the actual socket outcome before interpreting the parser
			// error. Only a complete transport interruption permits a fresh
			// negotiation; cancellation and hard siblings remain authoritative.
			causes := flattenHttpRequestCauses(limited.readErr)
			transportOnly := len(causes) != 0
			for _, cause := range causes {
				if cause.kind < 2 {
					transportOnly = false
					break
				}
			}
			if transportOnly {
				return nil, errors.Join(&HTTPUpgradeError{Reason: "response-io"}, err, limited.readErr)
			}
			return nil, errors.Join(err, limited.readErr)
		}
		// With no failed physical read, this is the HTTP parser's own bounded
		// protocol rejection, not evidence of a transport or custody failure.
		return nil, &HTTPUpgradeError{Reason: "invalid-response"}
	}
	// No response body is drained: it can be unbounded or an upgraded socket.
	if response.StatusCode != http.StatusSwitchingProtocols {
		terminal := response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden || response.StatusCode/100 == 3
		return nil, newHTTPUpgradeRejection(response.StatusCode, response.Header, terminal)
	}
	if response.ProtoMajor != 1 || response.ProtoMinor != 1 || !exactUpgrade(response.Header, protocol) ||
		!headerContainsToken(response.Header, "Connection", "upgrade") || response.ContentLength > 0 || len(response.TransferEncoding) != 0 ||
		len(response.Header.Values("Content-Length")) != 0 || len(response.Header.Values("Transfer-Encoding")) != 0 {
		return nil, &HTTPUpgradeError{StatusCode: 101, Reason: "invalid-selection"}
	}
	if !stop() {
		<-canceled
		disarmed = true
		return nil, responseCtx.Err()
	}
	disarmed = true
	if err = conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	limited.remaining = -1
	success = true
	return &httpUpgradeConn{
		Conn:              conn,
		reader:            buffered,
		platformAuthProof: response.Header.Get(PlatformAuthProofHeader),
	}, nil
}

// DialH1Messages tries the authenticated custom carrier once and falls back to
// a newly dialed, normally validated masked WebSocket only on capability
// failure. HandshakeTimeout is also the common total bound for this standalone
// entry point (including RPC callers with only a cancelable parent context).
// Application bytes are never replayed, and auth/TLS failures never downgrade.
func DialH1Messages(ctx context.Context, address string, header http.Header, dialer *websocket.Dialer, protocol string, maximum int, enabled bool, stats *H1PlusStats) (H1MessageConn, error) {
	if dialer == nil {
		return nil, errors.New("missing H1 dialer")
	}
	if dialer.HandshakeTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, dialer.HandshakeTimeout)
		defer cancel()
	}
	return dialH1MessagesWithinDeadline(ctx, address, header, dialer, protocol, maximum, enabled, stats, "", nil)
}

// The strategy already owns the total request/preferred-route deadline. Do
// not shrink it to one handshake's budget: a supported provider takes one
// handshake, but an old provider needs a full new WS handshake after rejection.
// Each native handshake remains bounded and neither can outlive ctx.
//
// scope names the route the dial takes (see framedUpgradeCacheKey). A caller with
// one route per dialer passes that dialer's identity so a rejection seen through
// one route never decides for another.
// platformAuth, when set, checks the proof the 101 carries against the upgraded
// connection (platform_auth_transport.go); its header asked for it.
func dialH1MessagesWithinDeadline(ctx context.Context, address string, header http.Header, dialer *websocket.Dialer, protocol string, maximum int, enabled bool, stats *H1PlusStats, scope string, platformAuth *platformAuthH1Check) (H1MessageConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var upgradeErr error
	if enabled && framedUpgradePermittedFor(scope, address, protocol) {
		start := time.Now()
		conn, err := DialFramedUpgrade(ctx, address, header, dialer, protocol)
		RecordH1PlusSelection(stats, time.Since(start), err)
		if err == nil {
			if upgraded, ok := conn.(*httpUpgradeConn); ok {
				// the session is long lived and must not keep the proof
				proof := upgraded.platformAuthProof
				upgraded.platformAuthProof = ""
				platformAuth.observe(conn, proof)
			}
			framed, frameErr := NewFramedMessageConn(conn, protocol, maximum, stats)
			if frameErr != nil {
				return nil, errors.Join(frameErr, conn.Close())
			}
			return framed, nil
		}
		if !HTTPUpgradeAllowsFallback(err) {
			return nil, err
		}
		recordFramedUpgradeFailureFor(scope, address, protocol, err)
		upgradeErr = err
	}
	if stats != nil {
		stats.webSocketAttempts.Add(1)
	}
	ws, response, err := dialH1WebSocket(ctx, address, header, dialer)
	if err != nil {
		if stats != nil {
			class := classifyH1PlusFailure(err)
			if response != nil && errors.Is(err, websocket.ErrBadHandshake) {
				switch response.StatusCode {
				case http.StatusUnauthorized, http.StatusForbidden:
					class = h1PlusFailureAuth
				default:
					class = h1PlusFailureUpgradeRejected
				}
			}
			stats.webSocketFailures.Add(1)
			stats.webSocketLastFailure.Store(upgradeErrorCode(class, err))
		}
		if response != nil {
			if response.StatusCode == http.StatusTooManyRequests {
				err = errors.Join(err, newHTTPUpgradeRejection(response.StatusCode, response.Header, false))
			}
			// keep the platform's answer, as WsDialContext does: "bad handshake"
			// alone cannot tell a refused token from an overloaded backend
			err = &wsStatusError{status: response.StatusCode, err: err}
			if response.Body != nil {
				err = errors.Join(err, response.Body.Close())
			}
		}
		if upgradeErr != nil {
			return nil, errors.Join(upgradeErr, err)
		}
		return nil, err
	}
	ws.SetReadLimit(int64(maximum))
	if stats != nil {
		stats.webSocketSelected.Add(1)
	}
	if platformAuth != nil && response != nil {
		platformAuth.observe(ws.UnderlyingConn(), response.Header.Get(PlatformAuthProofHeader))
	}
	return ws, nil
}

// Gorilla applies context deadlines to handshake I/O, but an earlier manual
// cancellation does not interrupt its HTTP response read. Guard the actual
// socket until ownership transfers to the caller, including proxy negotiation
// and TLS when Gorilla performs them. Only copy the dialer: strategy dialers
// are cached and may be used concurrently by other attempts.
func dialH1WebSocket(ctx context.Context, address string, header http.Header, dialer *websocket.Dialer) (*websocket.Conn, *http.Response, error) {
	attempt := *dialer
	var stop func() bool
	var canceled <-chan struct{}
	var socket *httpUpgradeCloseConn
	guard := func(dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
		return func(dialCtx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial(dialCtx, network, address)
			if err != nil {
				if conn != nil {
					err = errors.Join(err, conn.Close())
				}
				return nil, err
			}
			owned := &httpUpgradeCloseConn{Conn: conn}
			guarded := net.Conn(owned)
			if batch, ok := conn.(*WebSocketWriteBatchConn); ok {
				// The freshly dialed connection transfers exclusively here.
				// Preserve the outer batching capability before either Gorilla
				// or the cancellation callback can use the delegated socket.
				owned.Conn = batch.conn
				batch.conn = owned
				guarded = batch
			}
			socket = owned
			done := make(chan struct{})
			canceled = done
			// Use the outer ctx, not Gorilla's private handshake context,
			// which it cancels before returning even on a successful 101.
			stop = context.AfterFunc(ctx, func() { owned.Close(); close(done) })
			return guarded, nil
		}
	}
	plainDial := dialer.NetDialContext
	if plainDial == nil {
		plainDial = PlatformDialContext((&net.Dialer{}).DialContext)
		if dialer.NetDial != nil {
			plainDial = func(_ context.Context, network, address string) (net.Conn, error) {
				return dialer.NetDial(network, address)
			}
		}
	}
	attempt.NetDialContext = guard(plainDial)
	if dialer.NetDialTLSContext != nil {
		attempt.NetDialTLSContext = guard(dialer.NetDialTLSContext)
	}
	conn, response, err := attempt.DialContext(ctx, address, header)
	if stop != nil && !stop() {
		<-canceled
		if conn != nil {
			err = errors.Join(err, conn.Close())
		} else {
			err = errors.Join(err, socket.Close())
		}
		return nil, response, errors.Join(err, ctx.Err(), context.Cause(ctx))
	}
	if err != nil {
		if socket != nil {
			err = errors.Join(err, socket.Close())
		}
		if stopErr := ctx.Err(); stopErr != nil {
			err = errors.Join(err, stopErr, context.Cause(ctx))
		}
	}
	return conn, response, err
}

// Only unsupported protocol evidence is cached. Authentication, certificate,
// cancellation and network failures never poison capability or exit reputation.
var framedUpgradeCache = struct {
	sync.Mutex
	until map[string]time.Time
}{until: map[string]time.Time{}}

// framedUpgradeCacheKey is the cache key of one platform address and protocol on
// one route. The scope names the route: a rejection of the framed upgrade is
// evidence about the path it was seen on (a proxy or middlebox in front of the
// platform rejects it where a direct path does not), so with one process-wide key
// a single proxy's rejection turned H1+ off for every other proxy and the direct
// path for the next five minutes. An empty scope is the one shared route, which is
// what a caller with a single path (the direct case) wants.
func framedUpgradeCacheKey(scope, address, protocol string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	key := strings.ToLower(u.Scheme+"://"+u.Host) + " " + protocol
	if scope != "" {
		key = scope + " " + key
	}
	if len(key) > 512 {
		return ""
	}
	return key
}

func FramedUpgradePermitted(address, protocol string) bool {
	return framedUpgradePermittedFor("", address, protocol)
}

func framedUpgradePermittedFor(scope, address, protocol string) bool {
	if !H1PlusAvailable() {
		return false
	}
	key := framedUpgradeCacheKey(scope, address, protocol)
	if key == "" {
		return true
	}
	framedUpgradeCache.Lock()
	defer framedUpgradeCache.Unlock()
	until := framedUpgradeCache.until[key]
	if until.Before(time.Now()) {
		delete(framedUpgradeCache.until, key)
		return true
	}
	return false
}

func RecordFramedUpgradeFailure(address, protocol string, err error) {
	recordFramedUpgradeFailureFor("", address, protocol, err)
}

func recordFramedUpgradeFailureFor(scope, address, protocol string, err error) {
	upgradeTs := httpUpgradeFallbackCauses(err)
	if len(upgradeTs) == 0 {
		return
	}
	for _, upgrade := range upgradeTs {
		switch upgrade.Reason {
		case "invalid-selection", "invalid-response":
		case "rejected":
			switch upgrade.StatusCode {
			case 200, 400, 404, 405, 426, 501:
			default:
				return
			}
		default:
			return
		}
	}
	key := framedUpgradeCacheKey(scope, address, protocol)
	if key == "" {
		return
	}
	framedUpgradeCache.Lock()
	defer framedUpgradeCache.Unlock()
	if len(framedUpgradeCache.until) >= 256 {
		clear(framedUpgradeCache.until)
	}
	framedUpgradeCache.until[key] = time.Now().Add(5 * time.Minute)
}
