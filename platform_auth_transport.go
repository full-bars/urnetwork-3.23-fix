package connect

// platform_auth_transport.go — where a PQ-on client asks the platform's
// servers to prove themselves, on each kind of connection (PLATFORM-AUTH.md
// §5), and where it checks the answer.
//
// Log mode: the proof rides an answer the client waits for anyway, so no
// extra request and no extra round trip:
//   - api over h1 and h2: each api request asks (PlatformAuthRequestHeader);
//     the server proves on the first answer of each connection that asked.
//     The answer's connection comes from net/http's GotConn.
//   - connect over WebSocket and H1+: the upgrade asks; the 101 proves.
//   - connect over QUIC, h3 and DNS-carried: a stream the client opens asks;
//     a stream the server opens proves, read beside the auth.
// The inner tls of an extender or VLESS stream ends at the platform's front,
// so the same dials check it.
//
// Refusing: the client sends no credential before the check passes. A new tcp
// connection first asks GET PlatformAuthPath, over http/1.1, and is checked
// before net/http, gorilla or the H1+ upgrade write a byte on it; an api
// connection checked this way is held to http/1.1, since an h2 connection
// cannot carry a request before net/http's own. A QUIC connection waits for
// the proof stream before it writes its auth.
//
// A report of outcomes rides each connect dial's request (the upgrade, the
// pre-request or the QUIC request), taken per attempt, so a report is sent
// once even when the strategy races its dialers.

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"reflect"
	"slices"
	"sync"
	"time"
	"weak"

	"github.com/gorilla/websocket"
	quic "github.com/quic-go/quic-go"

	"github.com/urnetwork/connect/protocol"
)

// The most of an answer a check reads: the proof's header and a small body.
const platformAuthMaxAnswerBytes = 64 * 1024

// The code a check's QUIC stream is canceled with when the check gives up on
// it. The connection goes on.
const platformAuthQuicAbandonedStreamCode quic.StreamErrorCode = 0

// The key an http connection is followed by: a weak pointer to the
// connection, so following it keeps nothing of it reachable (its tls state and
// buffers, about 23 KB) once net/http closes and drops it. The key of a
// connection that is gone matches no later connection. A connection whose type
// is not a pointer cannot be weakly referenced, and is its own key.
func platformAuthHttpConnectionKey(conn net.Conn) any {
	return platformAuthWeakKey(conn)
}

// As platformAuthHttpConnectionKey, for any connection.
func platformAuthWeakKey(conn any) any {
	value := reflect.ValueOf(conn)
	if value.Kind() == reflect.Pointer && !value.IsNil() {
		return weak.Make((*byte)(value.UnsafePointer()))
	}
	return conn
}

// One http connection's pending check, followed by its answers.
type platformAuthHttpConnection struct {
	// when its first answer without a proof came
	firstSeen time.Time
	// judged, kept here only under a key that is not weak
	// (judgeHttpConnectionWithLock)
	done bool
}

// One api attempt's check: the host and service its current hop asked of, and
// the connection that hop's request went on. Safe for concurrent use.
type platformAuthHttpAttempt struct {
	policy *PlatformAuthPolicy

	stateLock sync.Mutex
	// empty when the current hop goes to a host that is not asked
	serverName string
	service    string
	conn       net.Conn
}

// Arms an api attempt: the request asks for a proof, and the connection it is
// sent on is recorded. The request and its header are copies, so the caller's
// are never written. Nil when the policy does not check the request's host.
func (self *PlatformAuthPolicy) armHttpRequest(request *http.Request) (*http.Request, *platformAuthHttpAttempt) {
	if request == nil || request.URL == nil || request.URL.Scheme != "https" {
		return request, nil
	}
	serverName := request.URL.Hostname()
	service, ok := self.service(serverName)
	if !ok || service != protocol.PlatformServiceApi {
		return request, nil
	}
	attempt := &platformAuthHttpAttempt{
		policy:     self,
		serverName: serverName,
		service:    service,
	}
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			// a retried request gets another connection; its answer comes on
			// the last
			attempt.stateLock.Lock()
			defer attempt.stateLock.Unlock()
			attempt.conn = info.Conn
		},
	}
	armed := request.WithContext(httptrace.WithClientTrace(request.Context(), trace))
	armed.Header = request.Header.Clone()
	if armed.Header == nil {
		armed.Header = http.Header{}
	}
	armed.Header.Set(PlatformAuthRequestHeader, self.requestHeaderValue())
	return armed, attempt
}

// Checks an attempt's answer. In log mode nothing is refused: the request
// already went.
func (self *platformAuthHttpAttempt) observe(response *http.Response, err error) {
	if self == nil || err != nil || response == nil {
		return
	}
	serverName, service, conn := func() (string, string, net.Conn) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.serverName, self.service, self.conn
	}()
	if serverName == "" || conn == nil {
		return
	}
	self.policy.observeHttpResponse(serverName, service, conn, response.ProtoMajor, response.Header.Get(PlatformAuthProofHeader))
}

// Sends an armed request on client and checks what answers it. A nil attempt
// (a request that was not armed) is a plain Do.
func (self *platformAuthHttpAttempt) do(client *http.Client, request *http.Request) (*http.Response, error) {
	if self != nil {
		client = self.observeRedirects(client)
	}
	response, err := client.Do(request)
	self.observe(response, err)
	return response, err
}

// A copy of client that checks the answer of each redirect it follows, which
// Do never returns, and asks the next destination for a proof only when the
// policy checks it. net/http has copied the first hop's header to next by the
// time CheckRedirect runs, so the ask is set or removed here.
func (self *platformAuthHttpAttempt) observeRedirects(client *http.Client) *http.Client {
	checkRedirect := client.CheckRedirect
	if checkRedirect == nil {
		checkRedirect = apiCheckRedirect
	}
	owned := *client
	owned.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		err := checkRedirect(next, via)
		if err == http.ErrUseLastResponse {
			// not followed: Do returns this answer
			return err
		}
		self.observe(next.Response, nil)
		// a refusing client sends nothing from a checked host on to one that
		// is not checked
		if err == nil && self.policy.Refuses(via[len(via)-1].URL.Hostname()) &&
			(next.URL.Scheme != "https" || !self.policy.Refuses(next.URL.Hostname())) {
			return platformAuthUncheckedHost(next.URL.Hostname())
		}
		if err == nil {
			self.redirect(next)
		}
		return err
	}
	return &owned
}

// The refusal of a redirect to a host the policy does not check.
func platformAuthUncheckedHost(serverName string) error {
	return fmt.Errorf("%w: redirect to unchecked host %s", ErrPlatformAuthRefused, serverName)
}

// The refusal of a connection without tls.
func platformAuthUnencryptedHost(serverName string) error {
	return fmt.Errorf("%w: unencrypted connection to %s", ErrPlatformAuthRefused, serverName)
}

// Moves the attempt to the destination of the next hop.
func (self *platformAuthHttpAttempt) redirect(next *http.Request) {
	serverName := next.URL.Hostname()
	service, ok := self.policy.service(serverName)
	ask := ok && service == protocol.PlatformServiceApi && next.URL.Scheme == "https"
	if ask {
		next.Header.Set(PlatformAuthRequestHeader, self.policy.requestHeaderValue())
	} else {
		next.Header.Del(PlatformAuthRequestHeader)
		serverName = ""
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.serverName = serverName
	self.service = service
	self.conn = nil
}

// Judges one answer of an asking request on conn. The server proves on the
// first answer of each connection that asked, so: a proof is checked once
// per connection; an http/1 connection, which answers one request at a time,
// has none if its first answer has none; an h2 connection may get its proof on
// another stream's answer, so it waits HttpConnectionGrace before it counts as
// unavailable.
func (self *PlatformAuthPolicy) observeHttpResponse(serverName string, service string, conn net.Conn, protoMajor int, proofValue string) {
	now := self.now()
	key := platformAuthHttpConnectionKey(conn)
	check, unavailable := func() (bool, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.httpConnectionJudgedWithLock(key) {
			return false, false
		}
		if proofValue != "" {
			self.judgeHttpConnectionWithLock(key)
			return true, false
		}
		if 2 <= protoMajor {
			state := self.httpConnections[key]
			if state == nil {
				self.followHttpConnectionWithLock(key, &platformAuthHttpConnection{firstSeen: now})
				return false, false
			}
			if 0 < self.settings.HttpConnectionGrace && now.Sub(state.firstSeen) < self.settings.HttpConnectionGrace {
				return false, false
			}
		}
		self.judgeHttpConnectionWithLock(key)
		return false, true
	}()
	if check {
		// an answer is not refused once it came: refusing checks before the
		// request (wrapHttpDialTls)
		self.checkProofHeader(serverName, service, conn, proofValue)
	}
	if unavailable {
		self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
}

// Whether the connection of key was already judged.
func (self *PlatformAuthPolicy) httpConnectionJudgedWithLock(key any) bool {
	if weakKey, ok := key.(weak.Pointer[byte]); ok {
		_, judged := self.httpJudged[weakKey]
		return judged
	}
	state := self.httpConnections[key]
	return state != nil && state.done
}

// Records the connection of key as judged. The server proves only on a
// connection's first answer, so the verdict must last as long as the
// connection does, however many newer ones come: it is kept outside the
// capped follow, by weak key, and dropped only after the connection is gone.
// A key that is not weak would keep its connection reachable, so it stays in
// the capped follow.
func (self *PlatformAuthPolicy) judgeHttpConnectionWithLock(key any) {
	weakKey, ok := key.(weak.Pointer[byte])
	if !ok {
		if state := self.httpConnections[key]; state != nil {
			state.done = true
		} else {
			self.followHttpConnectionWithLock(key, &platformAuthHttpConnection{done: true})
		}
		return
	}
	if _, followed := self.httpConnections[key]; followed {
		delete(self.httpConnections, key)
		if i := slices.Index(self.httpConnectionOrder, key); 0 <= i {
			// clears the vacated slot of the backing array
			self.httpConnectionOrder = slices.Delete(self.httpConnectionOrder, i, i+1)
		}
	}
	self.httpJudged[weakKey] = struct{}{}
	// swept each time the count doubles, so it stays near the live
	// connections at an amortized constant cost
	if self.httpJudgedSweepCount <= len(self.httpJudged) {
		for judgedKey := range self.httpJudged {
			if judgedKey.Value() == nil {
				delete(self.httpJudged, judgedKey)
			}
		}
		self.httpJudgedSweepCount = max(2*len(self.httpJudged), self.settings.HttpConnectionCapacity)
	}
}

// Follows the connection of key (platformAuthHttpConnectionKey), dropping the
// oldest past HttpConnectionCapacity uncounted. A dropped key's slot is
// cleared before the order moves past it, so the order's backing array keeps
// no dropped key.
func (self *PlatformAuthPolicy) followHttpConnectionWithLock(key any, state *platformAuthHttpConnection) {
	self.httpConnections[key] = state
	self.httpConnectionOrder = append(self.httpConnectionOrder, key)
	for 0 < len(self.httpConnectionOrder) && max(self.settings.HttpConnectionCapacity, 1) < len(self.httpConnectionOrder) {
		delete(self.httpConnections, self.httpConnectionOrder[0])
		self.httpConnectionOrder[0] = nil
		self.httpConnectionOrder = self.httpConnectionOrder[1:]
	}
}

// Counts unavailable each followed h2 connection whose grace ended with no
// proof.
func (self *PlatformAuthPolicy) sweepHttpConnections() {
	if self == nil {
		return
	}
	now := self.now()
	unavailableCount := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		count := 0
		for key, state := range self.httpConnections {
			if !state.done && !state.firstSeen.IsZero() && self.settings.HttpConnectionGrace <= now.Sub(state.firstSeen) {
				self.judgeHttpConnectionWithLock(key)
				count += 1
			}
		}
		return count
	}()
	// switched off since these connections were followed
	if !self.PostQuantum() {
		return
	}
	for range unavailableCount {
		self.note("", PlatformAuthOutcomeUnavailable)
	}
}

// Marks conn checked at its dial, so its answers are not judged again.
func (self *PlatformAuthPolicy) markHttpConnectionChecked(conn net.Conn) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.judgeHttpConnectionWithLock(platformAuthHttpConnectionKey(conn))
}

// The api's tls dial. A refusing client's new connection to a checked host is
// dialed with http/1.1 alone (h1DialTls) and proves itself before net/http
// sends a byte on it. Any other dial is httpDialTls's.
func (self *PlatformAuthPolicy) wrapHttpDialTls(httpDialTls DialTlsContextFunction, h1DialTls DialTlsContextFunction) DialTlsContextFunction {
	if self == nil || httpDialTls == nil || h1DialTls == nil {
		return httpDialTls
	}
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		serverName, _, err := net.SplitHostPort(address)
		if err != nil {
			return httpDialTls(ctx, network, address)
		}
		service, ok := self.service(serverName)
		if !ok || !self.refuses() {
			return httpDialTls(ctx, network, address)
		}
		conn, err := h1DialTls(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if err := self.preRequest(ctx, serverName, service, conn); err != nil {
			conn.Close()
			return nil, err
		}
		self.markHttpConnectionChecked(conn)
		return conn, nil
	}
}

// A connect dial's tls connection for a refusing client: checked by a
// pre-request before the upgrade that carries the credential. Any other
// connection is returned as is.
func (self *PlatformAuthPolicy) checkH1Dial(ctx context.Context, address string, conn net.Conn) (net.Conn, error) {
	if self == nil {
		return conn, nil
	}
	serverName, _, err := net.SplitHostPort(address)
	if err != nil {
		return conn, nil
	}
	service, ok := self.service(serverName)
	if !ok || !self.refuses() {
		return conn, nil
	}
	if err := self.preRequest(ctx, serverName, service, conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// GuardHttpTransport makes a plain http client of the platform check its new
// connections before it sends a byte, while the policy refuses the host of
// endpointUrl. Otherwise transport is left as it is. The guarded transport
// speaks http/1.1 and uses no env proxy, as the strategy dialers do: net/http
// makes its own tls through a proxy, which nothing here could check. The
// transport is for that one endpoint: while refusing, it dials no host that is
// not checked, which only a redirect would ask for.
func (self *PlatformAuthPolicy) GuardHttpTransport(endpointUrl string, transport *http.Transport) {
	parsedUrl, err := url.Parse(endpointUrl)
	if err != nil || transport == nil || !self.Refuses(parsedUrl.Hostname()) {
		return
	}
	dialContext := transport.DialContext
	if dialContext == nil {
		dialContext = (&net.Dialer{}).DialContext
	}
	tlsConfig := transport.TLSClientConfig
	transport.Proxy = nil
	transport.ForceAttemptHTTP2 = false
	// net/http dials here for a plain http url, which only a redirect would ask
	// for, and would carry the credential unencrypted
	transport.DialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		if self.refuses() {
			serverName, _, _ := net.SplitHostPort(address)
			return nil, platformAuthUnencryptedHost(serverName)
		}
		return dialContext(ctx, network, address)
	}
	transport.DialTLSContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		serverName, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if self.refuses() && !self.Applies(serverName) {
			return nil, platformAuthUncheckedHost(serverName)
		}
		config := &tls.Config{}
		if tlsConfig != nil {
			config = tlsConfig.Clone()
		}
		config.ServerName = serverName
		config.NextProtos = []string{"http/1.1"}
		rawConn, err := dialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		conn := tls.Client(rawConn, config)
		if err := conn.HandshakeContext(ctx); err != nil {
			rawConn.Close()
			return nil, err
		}
		return self.checkH1Dial(ctx, address, conn)
	}
}

// Asks for a proof on a new tcp connection before anything else is sent on
// it: GET PlatformAuthPath over http/1.1, with the report, the whole answer
// read, and its proof checked against the connection. The connection is left
// at a request boundary for the next request. An i/o failure fails the dial
// and counts nothing; an answer without a proof counts unavailable.
func (self *PlatformAuthPolicy) preRequest(ctx context.Context, serverName string, service string, conn net.Conn) error {
	deadline := time.Now().Add(self.settings.PreRequestTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		conn.SetDeadline(time.Unix(1, 0))
	})
	defer stop()
	report := self.takeReport()
	request := &http.Request{
		Method:     http.MethodGet,
		URL:        &url.URL{Scheme: "https", Host: serverName, Path: PlatformAuthPath},
		Host:       serverName,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{},
	}
	request.Header.Set(PlatformAuthRequestHeader, self.requestHeaderValue())
	if reportValue := formatPlatformAuthReport(report); reportValue != "" {
		request.Header.Set(PlatformAuthReportHeader, reportValue)
	}
	if err := request.Write(conn); err != nil {
		self.returnReport(report)
		return err
	}
	reader := bufio.NewReader(io.LimitReader(conn, platformAuthMaxAnswerBytes))
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if err != nil {
		return err
	}
	if reader.Buffered() != 0 {
		// the server sent past its answer: nothing else may be on the
		// connection before the next request
		return errors.New("platform auth: bytes after the answer")
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
	return self.checkProofHeader(serverName, service, conn, response.Header.Get(PlatformAuthProofHeader))
}

// One connect H1 dial's check in log mode: the upgrade asks, the 101 proves.
type platformAuthH1Check struct {
	policy     *PlatformAuthPolicy
	serverName string
	service    string
}

// The check of a connect H1 dial to platformUrl, nil when the policy does not
// check the host or checks it before the upgrade (refusing).
func (self *PlatformAuthPolicy) h1Check(platformUrl string) *platformAuthH1Check {
	if self == nil {
		return nil
	}
	serverName, err := connectHost(platformUrl)
	if err != nil {
		return nil
	}
	service, ok := self.service(serverName)
	if !ok || self.refuses() {
		return nil
	}
	return &platformAuthH1Check{
		policy:     self,
		serverName: serverName,
		service:    service,
	}
}

// One attempt's upgrade header: header with the ask and the report added, a
// copy. The report is taken here, per attempt.
func (self *platformAuthH1Check) attemptHeader(header http.Header) (http.Header, map[string]uint32) {
	if self == nil {
		return header, nil
	}
	attemptHeader := header.Clone()
	if attemptHeader == nil {
		attemptHeader = http.Header{}
	}
	attemptHeader.Set(PlatformAuthRequestHeader, self.policy.requestHeaderValue())
	report := self.policy.takeReport()
	if reportValue := formatPlatformAuthReport(report); reportValue != "" {
		attemptHeader.Set(PlatformAuthReportHeader, reportValue)
	}
	return attemptHeader, report
}

// Puts back the report of an attempt whose upgrade was never answered.
func (self *platformAuthH1Check) attemptFailed(report map[string]uint32) {
	if self == nil || len(report) == 0 {
		return
	}
	self.policy.returnReport(report)
}

// Checks a 101's proof against the upgraded connection. Log mode: the
// outcome is counted, never refused.
func (self *platformAuthH1Check) observe(conn net.Conn, proofValue string) {
	if self == nil || conn == nil {
		return
	}
	self.policy.checkProofHeader(self.serverName, self.service, conn, proofValue)
}

// Whether a failed upgrade was answered (the platform read the request): a
// status in place of the 101.
func httpUpgradeAnswered(err error) bool {
	for _, cause := range flattenHttpRequestCauses(err) {
		if upgradeErr, ok := cause.err.(*HTTPUpgradeError); ok && upgradeErr != nil && upgradeErr.StatusCode != 0 {
			return true
		}
	}
	return errors.Is(err, websocket.ErrBadHandshake)
}

// A QUIC connection's check: the client opens a stream with its request and
// reads the server's proof from a stream the server opens. In log mode it
// runs beside the auth and returns nil at once; refusing, it runs before the
// auth and returns the refusal. Nil when the policy does not check the host.
// clientInfo labels the report the request carries (ClientInfo.Json).
func (self *PlatformAuthPolicy) checkQuic(ctx context.Context, serverName string, conn *quic.Conn, clientInfo string) error {
	if self == nil {
		return nil
	}
	service, ok := self.service(serverName)
	if !ok {
		return nil
	}
	if self.refuses() {
		return self.runQuicCheck(ctx, serverName, service, conn, clientInfo)
	}
	go func() {
		defer func() {
			// a check must never take the client down
			recover()
		}()
		checkCtx, cancel := context.WithTimeout(conn.Context(), self.settings.QuicProofTimeout)
		defer cancel()
		self.runQuicCheck(checkCtx, serverName, service, conn, clientInfo)
	}()
	return nil
}

// The QUIC check itself. A connection that ends, or a ctx that ends because
// the connection is gone, counts nothing: it says nothing about the server.
func (self *PlatformAuthPolicy) runQuicCheck(ctx context.Context, serverName string, service string, conn *quic.Conn, clientInfo string) error {
	select {
	case <-conn.HandshakeComplete():
	case <-conn.Context().Done():
		return context.Cause(conn.Context())
	case <-ctx.Done():
		return ctx.Err()
	}
	exporter, err := platformAuthQuicExporter(conn)
	if err != nil {
		return self.note(serverName, PlatformAuthOutcomeExporterUnavailable)
	}
	report := self.takeReport()
	if protocol.PlatformAuthRequestMaxClientInfoSize < len(clientInfo) {
		clientInfo = ""
	}
	encodedRequest, err := (&protocol.PlatformAuthRequest{
		HeldCertificateHashPrefixes: self.heldCertificateHashPrefixes(),
		Report:                      report,
		ClientInfo:                  []byte(clientInfo),
	}).Encode()
	if err != nil {
		self.returnReport(report)
		return err
	}
	requestStream, err := conn.OpenUniStream()
	if err != nil {
		self.returnReport(report)
		if conn.Context().Err() != nil {
			return err
		}
		return self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
	if deadline, ok := ctx.Deadline(); ok {
		requestStream.SetWriteDeadline(deadline)
	}
	if _, err := requestStream.Write(encodedRequest); err != nil {
		requestStream.CancelWrite(platformAuthQuicAbandonedStreamCode)
		self.returnReport(report)
		return err
	}
	requestStream.Close()

	answerCtx, cancel := context.WithTimeout(ctx, self.settings.QuicProofTimeout)
	defer cancel()
	answerStream, err := conn.AcceptUniStream(answerCtx)
	if err != nil {
		if conn.Context().Err() != nil || errors.Is(ctx.Err(), context.Canceled) {
			return err
		}
		// no answer in time from a live connection: an older server
		go platformAuthQuicCancelLateAnswer(conn)
		return self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
	if deadline, ok := answerCtx.Deadline(); ok {
		answerStream.SetReadDeadline(deadline)
	}
	const answerLimit = protocol.PlatformAuthProofMaxSize + 256
	answer, err := io.ReadAll(io.LimitReader(answerStream, answerLimit))
	if err != nil || answerLimit <= len(answer) {
		// stopped short of the stream's end, which would keep it and what it
		// buffered for as long as the connection. A no-op on a finished stream.
		answerStream.CancelRead(platformAuthQuicAbandonedStreamCode)
	}
	if err != nil {
		if conn.Context().Err() != nil {
			return err
		}
		return self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
	status, proof, err := protocol.ParsePlatformAuthResponse(answer)
	if err != nil {
		return self.note(serverName, protocol.PlatformAuthErrorReason(err))
	}
	if status != protocol.PlatformAuthResponseStatusProof {
		return self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
	outcome := self.verify(service, exporter, proof)
	if outcome == PlatformAuthOutcomeVerified {
		self.markVerified(platformAuthWeakKey(conn))
	}
	return self.note(serverName, outcome)
}

// Cancels an answer that starts after its check stopped waiting, which would
// otherwise sit unread on the connection. The server opens no other
// unidirectional stream. Returns with the connection.
func platformAuthQuicCancelLateAnswer(conn *quic.Conn) {
	defer func() {
		// a check must never take the client down
		recover()
	}()
	if stream, err := conn.AcceptUniStream(conn.Context()); err == nil {
		stream.CancelRead(platformAuthQuicAbandonedStreamCode)
	}
}
