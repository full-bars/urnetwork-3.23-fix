package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"golang.org/x/net/http/httpguts"
)

const (
	altMaxUploadBytes = 64 * 1024
	altMaxHeaderBytes = 16 * 1024
	// How long a request waits for the transport's one request slot before it
	// moves on to the next route. The slot keeps the memory bound; one stalled
	// request holding it must not queue every other request to its deadline.
	altSlotWaitTimeout = 500 * time.Millisecond
)

var errAltRequestMemory = errors.New("alt HTTP request exceeds its retained upload budget")
var errAltRequestSlotBusy = errors.New("alt HTTP request slot is busy")

// A request alt refused before writing anything says nothing about the route:
// the transport rejects its shape or its one slot is in use elsewhere.
func altRequestNoVerdict(err error) bool {
	if err == errAltRequestMemory || err == errAltRequestSlotBusy {
		return true
	}
	var unsupported *AltQuicUnsupportedRequestError
	return errors.As(err, &unsupported)
}

// altRequestSlotBusy reports an error made of nothing but the transport's
// slot-busy refusal. That refusal happens before any connection is acquired
// or any request byte is written, so it did not spend a single-post attempt.
func altRequestSlotBusy(err error) bool {
	if !errors.Is(err, errAltRequestSlotBusy) {
		return false
	}
	causes := flattenHttpRequestCauses(err)
	if len(causes) == 0 {
		return false
	}
	for _, cause := range causes {
		if cause.err != errAltRequestSlotBusy {
			return false
		}
	}
	return true
}

// AltQuicUnsupportedRequestError lets a strategy select another carrier before
// opening an alt socket or consuming the request body. Alt serves bounded API
// exchanges, not CONNECT tunnels. The public HTTP/3 RequestStream API cannot
// write request trailers, so those requests also take another carrier.
type AltQuicUnsupportedRequestError struct{ Feature string }

func (self *AltQuicUnsupportedRequestError) Error() string {
	return "alt HTTP/3 carrier does not support " + self.Feature
}

type altQuicConnection struct {
	authority string
	conn      *quic.Conn
	client    *http3.ClientConn
	active    bool
}

// The fixed authority pool holds one connection per authority, and one request
// is active at a time, through Body.Close. A request with no body uses an
// explicit RequestStream: registering it before SendRequestHeader makes its
// headers and FIN cancellable by the send-root guard, and the request stays
// active until they are acknowledged.
//
// A request with a body goes through http3.ClientConn.RoundTrip instead
// (roundTripBody). connect declares the body's length on the header of a
// RequestStream whose Body is http.NoBody, which only URnetwork's quic-go
// allows; github.com/quic-go/quic-go, which this tree builds with, sends
// content-length 0 there and the server refuses the body. Its retained upload
// is bounded by altMaxUploadBytes, not by the send-root guard.
//
// http.Client owns redirects; ClientStrategy owns retries, with no implicit
// replay of API mutations here. Request trailers, CONNECT, and explicit 0-RTT
// pseudo-methods are refused.
//
// A request that starts its write reports it once to the request's httptrace
// WroteRequest, as net/http's transports do: nil once its send side ends
// normally, else the error that failed its headers, body or FIN. The send
// side ends normally with the headers, body and FIN handed to QUIC, or when a
// normal stop ends the upload first: the peer's H3_NO_ERROR, by which the
// server says it has what it needs of the request (a bodiless request's FIN
// can lose that race to an answer already sent), or this response's close.
// The serial evaluator uses that report: with the extender directory in use,
// a failed request that was written is terminal and is not replayed on another
// route (httpSerial), as is a request under WithSinglePostAttempt. Otherwise a
// written POST that fails is replayed on the next route, as it is on tcp. A
// RoundTrip that fails has reported before it returns; one
// that returns a response before its upload ends reports when it ends, as
// HTTP/1 can. RequestStream's own hooks (WroteHeaders and
// GotFirstResponseByte) still run; GetConn, GotConn and the dial and TLS
// hooks are not reported.
type altQuicBoundedTransport struct {
	transport   *http3.Transport
	slot        chan struct{}
	mutex       sync.Mutex
	connections [16]*altQuicConnection
	closed      bool
	dialCancel  context.CancelFunc
}

func newAltQuicBoundedTransport(transport *http3.Transport) *altQuicBoundedTransport {
	return &altQuicBoundedTransport{transport: transport, slot: make(chan struct{}, 1)}
}

func altRequestAuthority(request *http.Request) string {
	port := request.URL.Port()
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(strings.ToLower(request.URL.Hostname()), port)
}

func (self *altQuicBoundedTransport) connection(authority string) *quic.Conn {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	for _, entry := range self.connections {
		if entry != nil && entry.authority == authority {
			return entry.conn
		}
	}
	return nil
}

func (self *altQuicBoundedTransport) acquireConnection(ctx context.Context, request *http.Request) (*altQuicConnection, error) {
	authority := altRequestAuthority(request)
	self.mutex.Lock()
	if self.closed {
		self.mutex.Unlock()
		return nil, http3.ErrTransportClosed
	}
	free := -1
	for i, entry := range self.connections {
		if entry == nil || entry.conn.Context().Err() != nil {
			self.connections[i] = nil
			free = i
		} else if entry.authority == authority {
			entry.active = true
			self.mutex.Unlock()
			return entry, nil
		}
	}
	self.mutex.Unlock()
	if free < 0 {
		return nil, errAltRequestMemory
	}
	tlsConfig := self.transport.TLSClientConfig
	if tlsConfig == nil {
		tlsConfig = &tls.Config{}
	}
	tlsConfig = tlsConfig.Clone()
	if tlsConfig.ServerName == "" {
		tlsConfig.ServerName = request.URL.Hostname()
	}
	tlsConfig.NextProtos = []string{http3.NextProtoH3}
	config := self.transport.QUICConfig
	if config == nil {
		config = &quic.Config{}
	}
	dialCtx, stopDial := context.WithCancel(ctx)
	self.mutex.Lock()
	if self.closed {
		self.mutex.Unlock()
		stopDial()
		return nil, http3.ErrTransportClosed
	}
	self.dialCancel = stopDial
	self.mutex.Unlock()
	conn, err := self.transport.Dial(dialCtx, authority, tlsConfig, config.Clone())
	self.mutex.Lock()
	self.dialCancel = nil
	closed := self.closed
	self.mutex.Unlock()
	stopDial()
	if err != nil {
		if closed {
			return nil, http3.ErrTransportClosed
		}
		return nil, err
	}
	if quicSendFlightForConn(conn) == nil {
		conn.CloseWithError(0, "alt connection missing send owner")
		return nil, errQuicSendFlight
	}
	entry := &altQuicConnection{authority: authority, conn: conn, client: self.transport.NewClientConn(conn), active: true}
	self.mutex.Lock()
	if self.closed {
		self.mutex.Unlock()
		conn.CloseWithError(0, "alt transport closed")
		return nil, http3.ErrTransportClosed
	}
	self.connections[free] = entry
	self.mutex.Unlock()
	// A remote idle timeout or GOAWAY must not leave a closed QUIC object
	// strongly rooted in an otherwise unused pool after its carrier lease ends.
	context.AfterFunc(conn.Context(), func() { self.releaseConnection(entry) })
	return entry, nil
}

func (self *altQuicBoundedTransport) releaseConnection(entry *altQuicConnection) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	entry.active = false
	if entry.conn.Context().Err() != nil {
		for i, current := range self.connections {
			if current == entry {
				self.connections[i] = nil
			}
		}
	}
}

func altRequestFitsHeaders(request *http.Request) bool {
	used := len(request.Method) + len(request.Host) + len(request.URL.String()) + 256
	for _, headers := range []http.Header{request.Header, request.Trailer} {
		for key, values := range headers {
			// Even a zero-value entry owns a key and map metadata.
			used += len(key) + 32
			for _, value := range values {
				used += len(key) + len(value) + 32
				if used > altMaxHeaderBytes {
					return false
				}
			}
		}
	}
	return used <= altMaxHeaderBytes
}

func (self *altQuicBoundedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	var validation error
	switch {
	case request.URL == nil || request.ContentLength > altMaxUploadBytes:
		validation = errAltRequestMemory
	case len(request.Trailer) > 0 || request.Header.Get("Trailer") != "":
		validation = &AltQuicUnsupportedRequestError{Feature: "request trailers"}
	case request.Method == http.MethodConnect:
		validation = &AltQuicUnsupportedRequestError{Feature: "CONNECT tunnels"}
	case request.Method == http3.MethodGet0RTT || request.Method == http3.MethodHead0RTT:
		validation = &AltQuicUnsupportedRequestError{Feature: "0-RTT requests"}
	case request.URL.Scheme != "https":
		validation = &AltQuicUnsupportedRequestError{Feature: "non-HTTPS requests"}
	case request.RequestURI != "" || request.Method != "" && !httpguts.ValidHeaderFieldName(request.Method):
		validation = fmt.Errorf("invalid alt HTTP request method or RequestURI")
	case !altRequestFitsHeaders(request):
		validation = errAltRequestMemory
	}
	if validation != nil {
		if request.Body != nil {
			request.Body.Close()
		}
		return nil, validation
	}
	slotWait := altSlotWaitTimeout
	if deadline, ok := request.Context().Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if request.Body != nil {
				request.Body.Close()
			}
			return nil, altDeadlinePassedError(request.Context())
		}
		// Move on with time left for another route, not at the deadline.
		slotWait = min(slotWait, remaining/2)
	}
	slotTimer := time.NewTimer(slotWait)
	select {
	case self.slot <- struct{}{}:
		slotTimer.Stop()
	case <-request.Context().Done():
		slotTimer.Stop()
		if request.Body != nil {
			request.Body.Close()
		}
		return nil, request.Context().Err()
	case <-slotTimer.C:
		if request.Body != nil {
			request.Body.Close()
		}
		return nil, errAltRequestSlotBusy
	}
	ctx, cancel := context.WithCancel(request.Context())
	body := &altQuicUploadBody{ReadCloser: request.Body}
	entry, err := self.acquireConnection(ctx, request)
	if err != nil {
		body.Close()
		cancel()
		<-self.slot
		return nil, err
	}
	if request.Body != nil && request.Body != http.NoBody {
		return self.roundTripBody(ctx, cancel, entry, request, body)
	}
	stream, err := entry.client.OpenRequestStream(ctx)
	if err != nil {
		body.Close()
		entry.conn.CloseWithError(0, "alt stream open failed")
		self.releaseConnection(entry)
		cancel()
		<-self.slot
		return nil, err
	}
	flight := quicSendFlightForConn(entry.conn)
	writer := flight.newWriter(stream) // must precede even the request HEADERS
	var sendFinished atomic.Bool
	stopRequest := context.AfterFunc(ctx, func() {
		stream.CancelRead(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
		if !sendFinished.Load() {
			stream.CancelWrite(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
		}
	})
	// The stream deadlines are the request deadline's own instant. The context
	// ends on a timer goroutine of its own, so either can end a stalled
	// exchange first.
	deadline, hasDeadline := ctx.Deadline()
	if hasDeadline {
		stream.SetReadDeadline(deadline)
		writer.SetWriteDeadline(deadline)
	}
	headerRequest := request.Clone(ctx)
	if headerRequest.Method == "" {
		headerRequest.Method = http.MethodGet
	}
	headerRequest.Body = nil
	// the write's one report to the request's trace (see the type doc)
	trace := httptrace.ContextClientTrace(ctx)
	wroteRequest := func(err error) {
		if trace != nil && trace.WroteRequest != nil {
			trace.WroteRequest(httptrace.WroteRequestInfo{Err: err})
		}
	}
	if err := stream.SendRequestHeader(headerRequest); err != nil {
		stopRequest()
		body.Close()
		entry.conn.CloseWithError(0, "alt request header failed")
		self.releaseConnection(entry)
		flight.retireWriter(writer)
		cancel()
		<-self.slot
		wroteRequest(err)
		return nil, err
	}
	// a request with no body publishes its FIN before an immediate server
	// response can close the body
	body.Close()
	sendErr := stream.Close()
	// quic-go's Close returns an untyped error after STOP_SENDING. Only the
	// actual stream cause can identify that normal send stop.
	if sendErr != nil && altUploadStoppedNormally(ctx, stream.Context()) {
		stream.CancelWrite(quic.StreamErrorCode(http3.ErrCodeNoError))
		sendErr = nil
	}
	if sendErr != nil {
		stream.CancelWrite(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
		stream.CancelRead(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
	} else {
		sendFinished.Store(true)
	}
	wroteRequest(sendErr)
	var response *http.Response
	for informational := 0; ; informational++ {
		response, err = stream.ReadResponse()
		if err != nil || response.StatusCode < 100 || response.StatusCode >= 200 || response.StatusCode == 101 {
			break
		}
		if informational == 5 {
			err = fmt.Errorf("alt HTTP/3 sent too many informational responses")
			break
		}
	}
	if err != nil {
		stopRequest()
		stream.CancelWrite(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
		stream.CancelRead(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
		entry.conn.CloseWithError(0, "alt request failed")
		self.releaseConnection(entry)
		if ctx.Err() != nil {
			err = ctx.Err()
		} else if sendErr != nil {
			err = sendErr
		}
		flight.retireWriter(writer)
		cancel()
		<-self.slot
		return nil, err
	}
	state := entry.conn.ConnectionState().TLS
	response.TLS, response.Request = &state, request
	responseBody := &altQuicResponseBody{ReadCloser: response.Body, ctx: ctx}
	responseBody.finish = func() {
		// http.Client cancels its timeout context immediately after Body.Close
		// returns. Capture ordinary response closure, and stop the send side,
		// synchronously; that later cancellation must not masquerade as an
		// upload failure while the asynchronous terminal-ACK join is running.
		stopRequest()
		self.dropStalledConnection(ctx, deadline, hasDeadline, entry)
		if !sendFinished.Load() {
			stream.CancelWrite(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
		}
		go func() {
			defer cancel()
			defer func() { <-self.slot }()
			drainCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer stop()
			if sendErr != nil || flight.waitFinished(drainCtx, stream.StreamID()) != nil {
				entry.conn.CloseWithError(0, "alt request send drain")
			}
			flight.retireWriter(writer)
			self.releaseConnection(entry)
		}()
	}
	response.Body = responseBody
	responseBody.watch(ctx, entry.conn)
	return response, nil
}

// Sends a request that has a body through the connection's own RoundTrip, which
// declares its length, reports the write to the request's trace once, and
// leaves the response standing when the server stops the upload early.
func (self *altQuicBoundedTransport) roundTripBody(
	ctx context.Context,
	cancel context.CancelFunc,
	entry *altQuicConnection,
	request *http.Request,
	body *altQuicUploadBody,
) (*http.Response, error) {
	sendRequest := request.Clone(ctx)
	limit := int64(altMaxUploadBytes)
	if 0 < request.ContentLength {
		limit = request.ContentLength
	}
	upload := &altQuicLimitBody{altQuicUploadBody: body, request: request, remaining: limit}
	sendRequest.Body = upload
	sendRequest, uploadSent := self.joinableUpload(ctx, sendRequest, entry, upload)
	deadline, hasDeadline := ctx.Deadline()
	response, err := entry.client.RoundTrip(sendRequest)
	if err == nil && upload.failed() != nil {
		// the server answered a body this side cut short
		response.Body.Close()
		err = upload.failed()
	}
	if err != nil {
		// what failed before the connection closed is the upload's own
		uploadErr := upload.failed()
		entry.conn.CloseWithError(0, "alt request failed")
		// no upload may outlast the attempt
		uploadSent()
		if uploadErr == nil {
			uploadErr = upload.failed()
		}
		self.releaseConnection(entry)
		if ctx.Err() != nil {
			err = ctx.Err()
		} else if uploadErr != nil {
			err = uploadErr
		}
		cancel()
		<-self.slot
		return nil, err
	}
	response.Request = request
	responseBody := &altQuicResponseBody{ReadCloser: response.Body, ctx: ctx}
	responseBody.finish = func() {
		self.dropStalledConnection(ctx, deadline, hasDeadline, entry)
		cancel()
		// ends an upload the server answered before reading, and waits
		// for it: the next request must not run beside it
		uploadSent()
		self.releaseConnection(entry)
		<-self.slot
	}
	response.Body = responseBody
	responseBody.watch(ctx, entry.conn)
	return response, nil
}

// RoundTrip sends a request body on a goroutine of its own and does not wait
// for it. Returns the request with that goroutine's report attached to its
// trace, and a wait for it that first closes the body, which ends a pending
// read. An upload that still does not end takes the connection with it. The
// caller's own trace hooks run first, so the caller has its report when the
// wait returns.
func (self *altQuicBoundedTransport) joinableUpload(
	ctx context.Context,
	request *http.Request,
	entry *altQuicConnection,
	upload *altQuicLimitBody,
) (*http.Request, func()) {
	// quic-go starts the goroutine exactly when it reports the headers
	// written, and the goroutine ends by reporting the request written
	var started atomic.Bool
	sent := make(chan struct{})
	var sentOnce sync.Once
	var trace httptrace.ClientTrace
	if callerTrace := httptrace.ContextClientTrace(ctx); callerTrace != nil {
		trace = *callerTrace
	}
	wroteHeaders := trace.WroteHeaders
	trace.WroteHeaders = func() {
		started.Store(true)
		if wroteHeaders != nil {
			wroteHeaders()
		}
	}
	wroteRequest := trace.WroteRequest
	trace.WroteRequest = func(info httptrace.WroteRequestInfo) {
		defer sentOnce.Do(func() { close(sent) })
		if wroteRequest != nil {
			wroteRequest(info)
		}
	}
	traced := request.WithContext(httptrace.WithClientTrace(untracedContext(ctx), &trace))
	wait := func() {
		upload.stop()
		if !started.Load() {
			return
		}
		select {
		case <-sent:
			return
		case <-time.After(altUploadDrainTimeout):
		}
		entry.conn.CloseWithError(0, "alt upload did not end")
		<-sent
	}
	return traced, wait
}

// Closes the connection of a response that reached its deadline: what stalled
// it, a path whose MTU shrank most of all, would stall the next one on the same
// connection, which the small packets that still cross keep up. The stream's
// read deadline can end a stalled read, and the caller close the body, before
// the context's timer has run, so the clock decides too.
func (self *altQuicBoundedTransport) dropStalledConnection(
	ctx context.Context,
	deadline time.Time,
	hasDeadline bool,
	entry *altQuicConnection,
) bool {
	reached := errors.Is(ctx.Err(), context.DeadlineExceeded) ||
		hasDeadline && !time.Now().Before(deadline)
	if reached {
		entry.conn.CloseWithError(0, "alt response deadline")
	}
	return reached
}

// Only normal peer upload completion can stop sending without failing the
// response.
func altUploadStoppedNormally(ctx, streamCtx context.Context) bool {
	var streamErr *quic.StreamError
	return ctx.Err() == nil && errors.As(context.Cause(streamCtx), &streamErr) &&
		streamErr.Remote && streamErr.ErrorCode == quic.StreamErrorCode(http3.ErrCodeNoError)
}

func (self *altQuicBoundedTransport) closeConnections(idleOnly bool) {
	var conns [16]*quic.Conn
	var stopDial context.CancelFunc
	self.mutex.Lock()
	if !idleOnly {
		self.closed = true
		stopDial = self.dialCancel
	}
	for i, entry := range self.connections {
		if entry != nil && (!idleOnly || !entry.active) {
			conns[i] = entry.conn
			self.connections[i] = nil
		}
	}
	self.mutex.Unlock()
	if stopDial != nil {
		stopDial()
	}
	for _, conn := range conns {
		if conn != nil {
			conn.CloseWithError(0, "alt pool closed")
		}
	}
}

func (self *altQuicBoundedTransport) CloseIdleConnections() { self.closeConnections(true) }
func (self *altQuicBoundedTransport) Close() error {
	self.closeConnections(false)
	return nil
}

type altQuicUploadBody struct {
	io.ReadCloser
	once sync.Once
	err  error
}

func (self *altQuicUploadBody) Close() error {
	self.once.Do(func() {
		if self.ReadCloser != nil {
			self.err = self.ReadCloser.Close()
		}
	})
	return self.err
}

// how long a finished request waits for its upload before its connection is
// closed
const altUploadDrainTimeout = 2 * time.Second

var errAltUploadStopped = errors.New("alt upload stopped")

// Reads at most the admitted body. A body longer than its declared length, or
// than altMaxUploadBytes when it declares none, fails instead of being sent, as
// does one that adds trailers as it is read. The first such failure, or the
// reader's own, is the request's error.
type altQuicLimitBody struct {
	*altQuicUploadBody
	request   *http.Request
	remaining int64

	readLock sync.Mutex
	stopped  bool
	stopping atomic.Bool
	complete bool
	// set by a read, and loaded without waiting for the one in progress
	failure atomic.Pointer[error]
}

func (self *altQuicLimitBody) Read(b []byte) (int, error) {
	self.readLock.Lock()
	defer self.readLock.Unlock()
	// an end of file here would send the request as if the body were whole,
	// which one of unknown length cannot be told apart from
	if self.complete || self.ReadCloser == nil {
		return 0, io.EOF
	}
	if self.stopped {
		return 0, errAltUploadStopped
	}
	if int64(len(b)) > self.remaining+1 {
		b = b[:self.remaining+1]
	}
	n, err := self.ReadCloser.Read(b)
	if self.stopping.Load() && err != nil {
		// the close that stopped the upload ended this read
		return 0, errAltUploadStopped
	}
	if int64(n) > self.remaining {
		n = int(self.remaining)
		err = errAltRequestMemory
	}
	self.remaining -= int64(n)
	switch {
	case err == io.EOF && 0 < self.request.ContentLength && 0 < self.remaining:
		err = io.ErrUnexpectedEOF
	case err == io.EOF && 0 < len(self.request.Trailer):
		err = &AltQuicUnsupportedRequestError{Feature: "request trailers"}
	}
	if err == io.EOF {
		self.complete = true
	}
	if err != nil && err != io.EOF {
		self.failure.CompareAndSwap(nil, &err)
	}
	return n, err
}

// Closes the body, which ends a pending read, waits for that read, and refuses
// later ones. Returns the failure of the body, if the upload met one.
func (self *altQuicLimitBody) stop() error {
	// what failed before the close is the upload's own
	failure := self.failed()
	self.stopping.Store(true)
	self.Close()
	self.readLock.Lock()
	defer self.readLock.Unlock()
	self.stopped = true
	if failure == nil {
		failure = self.failed()
	}
	return failure
}

func (self *altQuicLimitBody) failed() error {
	if failure := self.failure.Load(); failure != nil {
		return *failure
	}
	return nil
}

type altQuicResponseBody struct {
	io.ReadCloser
	ctx                   context.Context
	once                  sync.Once
	mutex                 sync.Mutex
	finish                func()
	stopRequest, stopConn func() bool
	err                   error
	closed                bool
}

// Closes the body when its request ends or its connection dies.
func (self *altQuicResponseBody) watch(ctx context.Context, conn *quic.Conn) {
	stopRequest := context.AfterFunc(ctx, func() { self.Close() })
	stopConn := context.AfterFunc(conn.Context(), func() { self.Close() })
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed {
		stopRequest()
		stopConn()
	} else {
		self.stopRequest, self.stopConn = stopRequest, stopConn
	}
}

func (self *altQuicResponseBody) Read(b []byte) (int, error) {
	self.mutex.Lock()
	reader := self.ReadCloser
	self.mutex.Unlock()
	if reader == nil {
		return 0, net.ErrClosed
	}
	n, err := reader.Read(b)
	if err != nil && self.ctx.Err() != nil {
		err = self.ctx.Err()
	}
	return n, err
}

func (self *altQuicResponseBody) Close() error {
	self.once.Do(func() {
		self.mutex.Lock()
		self.closed = true
		if self.stopRequest != nil {
			self.stopRequest()
		}
		if self.stopConn != nil {
			self.stopConn()
		}
		reader, finish := self.ReadCloser, self.finish
		self.ReadCloser, self.finish = nil, nil
		self.stopRequest, self.stopConn = nil, nil
		self.mutex.Unlock()
		self.err = reader.Close()
		finish()
	})
	return self.err
}

// altDeadlinePassedError names why a request past its deadline is refused. Err
// stays nil until Done closes, and a round trip must not return a nil error
// without a response.
func altDeadlinePassedError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return context.DeadlineExceeded
}
