package extender

import (
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
)

// The extender request handler (EXTENDER.md A3, A4, A7, A8, A11).
//
// One handler serves every carrier: the http/1.1 and h2 servers on the tcp
// carrier and the h3 server on the udp carriers. An accepted request is
// answered with 200 and the ExtenderResponse, after which the stream is taken
// over -- hijacked on tcp, taken with HTTPStreamer on h3 -- and carries the
// inner bytes. Every refusal is 403 with no body and closes the connection.
// On an NLayer extender the taken-over stream of a forward goes to another
// extender rather than to the destination (extender_nlayer.go).
//
// An extender request that arrives over h2 is refused, because an h2 stream
// cannot be hijacked. A request that is not an extender request is not refused
// at all: it goes to the reverse proxy, which answers it with the real site
// when its server name is on the whitelist (A5).

type extenderHandler struct {
	server *ExtenderServer
}

func (self *extenderHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	server := self.server

	// each http server's own record of a panic names the client or repeats the
	// value, and none of them records this one, which ends the request the same way
	defer func() {
		if r := recover(); r != nil {
			server.reportHandlerPanic(r)
			panic(http.ErrAbortHandler)
		}
	}()
	self.boundRequest(w, req)

	if !isExtenderRequest(req) {
		// everything that is not the extender protocol looks like an ordinary
		// host to whoever asked (A5)
		server.usage.recordService(extenderUsageProxy)
		extenderContextClientBytes(req.Context()).setService(extenderByteProxy)
		server.proxy.serve(w, req)
		return
	}
	if req.ProtoMajor == 2 {
		self.refuse(w, req, "request", extenderFixedError("an extender request cannot use h2"))
		return
	}

	header, err := readExtenderHeader(req)
	if err != nil {
		self.refuse(w, req, "header decode", err)
		return
	}
	server.usage.recordService(extenderUsageServiceIndex(header.Service))
	byteService := server.byteService(header.Service)
	extenderContextClientBytes(req.Context()).setService(byteService)
	server.countStreamBytes(req, byteService, int(req.ContentLength), 0)
	if !server.IsAllowedSecret(header) {
		self.refuse(w, req, "header authorization", extenderFixedError("secret signature is not allowed"))
		return
	}
	// every action is admitted under the limits of A12, whichever service it
	// asks for; a header signed with one of this extender's secrets is spared
	// the per-subnet one
	if limit, retryAfter := server.admitAction(req.RemoteAddr, 0 < len(server.allowedSecrets)); limit != extenderAdmitted {
		self.limit(w, req, extenderAdmissionStage(limit), extenderFixedError("the source is over its admission limit"), retryAfter)
		return
	}

	var serviceConnHandler func(conn net.Conn)
	var probe *extenderProbe
	nlayerProbe := false
	switch header.Service {
	case connect.ExtenderServiceForward:
		// the depth bound comes first, on every extender: a chain that loops
		// ends here whatever else the header says (A11)
		if err := server.checkNLayerDepth(header); err != nil {
			self.refuse(w, req, "hop count", err)
			return
		}
		if !server.IsAllowedHost(header.DestinationHost) {
			self.refuse(w, req, "destination authorization", extenderFixedError("the destination host is not allowed"))
			return
		}
		// an NLayer extender whose every hop is limited says so now, while it
		// still can: once the response is out, a forward can only close (A12)
		if retryAfter, limited := server.nlayerHopsLimited(); limited {
			self.limit(w, req, "nlayer limited", extenderFixedError("every NLayer hop is limited"), retryAfter)
			return
		}
	case connect.ExtenderServiceGossip, connect.ExtenderServiceFeed:
		serviceConnHandler = server.admitServiceStream(header.Service)
		if serviceConnHandler != nil {
			defer server.endServiceStream()
		}
	case connect.ExtenderServiceProbe:
		// the depth bound comes first, as for a forward: a probe relayed
		// around a loop of NLayer extenders ends here (A11, GEOMAP §2.9)
		if err := server.checkNLayerDepth(header); err != nil {
			self.refuse(w, req, "hop count", err)
			return
		}
		if 0 < len(server.nlayerHops) {
			// an NLayer extender never answers a probe itself: it relays it
			// to the end of its chain (GEOMAP §2.9)
			nlayerProbe = true
			break
		}
		// always served: a probe is answered by the response itself, and a
		// nonce is added only for an attesting pinger this extender has an
		// identity to judge its claim with (upstream connect DESIGNNOTES4.md, GEOMAP §2.2)
		if probe, err = server.beginProbe(header, req.RemoteAddr); err != nil {
			self.refuse(w, req, "probe", err)
			return
		}
	default:
		self.refuse(w, req, "service", extenderFixedError("the service is not known"))
		return
	}
	if header.Service != connect.ExtenderServiceForward &&
		header.Service != connect.ExtenderServiceProbe &&
		serviceConnHandler == nil {
		self.refuse(w, req, "service", extenderFixedError("the service is not available"))
		return
	}
	if server.settings.HeaderHandler != nil {
		server.settings.HeaderHandler(header)
	}
	if nlayerProbe {
		self.serveNLayerProbe(w, req, header)
		return
	}

	// the response is this extender's own on an NLayer extender too, so the
	// identity a client sees of a chain is its first layer's key (A11). A
	// probe answered here is the end of whatever chain it crossed, and says
	// how deep that was (GEOMAP §2.9).
	response := &protocol.ExtenderResponse{
		PublicKey:          server.PublicKey(),
		ChallengeSignature: server.SignChallenge(header.Challenge),
		Carriers:           server.Carriers(),
		ProbeNonce:         probe.nonceBytes(),
	}
	if probe != nil {
		response.HopCount = header.HopCount
	}
	clientConn, ok := self.writeResponseAndTakeOver(w, req, response, byteService)
	if !ok {
		return
	}
	defer clientConn.Close()
	if probe == nil {
		// authorized, admitted and answered, and the stream is ours: this is the
		// point at which a request counts as served (a probe is the platform's
		// own verification and is never a client)
		carrier := extenderRequestCarrier(req)
		server.usage.recordServed(extenderUsageServiceIndex(header.Service))
		server.usage.recordCarrierServed(carrier)
		server.noteCarrierServed(carrier)
	}

	handleCtx, handleCancel := context.WithCancel(req.Context())
	defer handleCancel()
	// the request context of the http servers does not follow the extender's,
	// so Close ends what this request dials and relays -- a forward or an
	// NLayer hop dial still in flight included -- as it ends the connection
	defer context.AfterFunc(server.ctx, handleCancel)()

	if probe != nil {
		// the response was flushed by the take over; the interval the gate
		// judges against starts now, and the verdict is written before the
		// stream closes (upstream connect DESIGNNOTES4.md §3, GEOMAP §2.3)
		server.serveProbe(handleCtx, clientConn, probe)
		return
	}

	if serviceConnHandler != nil {
		// the service owns the stream until it returns (A8)
		serviceConnHandler(clientConn)
		return
	}

	if 0 < len(server.nlayerHops) {
		// an NLayer extender relays the inner stream to another extender,
		// datagram framing and all: the hop is what turns the frames into
		// udp (A11)
		server.serveNLayer(handleCtx, handleCancel, clientConn, req.RemoteAddr, header)
		return
	}

	if header.Datagram {
		// The carrier stays one reliable byte stream; the datagrams framed on
		// it become real udp packets here. This is how quic reaches a
		// destination through an extender: the inner tls is opaque to us, so
		// there is nothing to reframe and the boundaries have to be carried
		// explicitly (extender_datagram.go).
		server.relayDatagram(handleCtx, handleCancel, clientConn, header)
		return
	}

	forwardConn, err := server.dialForward(handleCtx, req.RemoteAddr, header)
	if err != nil {
		return
	}
	defer forwardConn.Close()

	server.relay(handleCtx, handleCancel, clientConn, forwardConn)
}

// Bounds what the client of one request can hold (A9): the body of an h3 request,
// which its server does not bound as the tcp server's read timeout does, and the
// first write on a carrier whose write deadline ends only a write. An h2 write
// deadline ends its stream even when nothing is being written, so there each
// write sets its own.
func (self *extenderHandler) boundRequest(w http.ResponseWriter, req *http.Request) {
	timeout := self.server.settings.HeaderTimeout
	if req.ProtoMajor == 3 && 0 < timeout {
		http.NewResponseController(w).SetReadDeadline(time.Now().Add(timeout))
	}
	if req.ProtoMajor != 2 {
		setClientWriteDeadline(w, timeout)
	}
}

// Gives the next write to a client its own budget, replacing the one before. A
// budget that is not positive leaves the write unbounded.
func setClientWriteDeadline(w http.ResponseWriter, timeout time.Duration) {
	deadline := time.Time{}
	if 0 < timeout {
		deadline = time.Now().Add(timeout)
	}
	http.NewResponseController(w).SetWriteDeadline(deadline)
}

// Refuses with 403 and no body, closing the connection (A4).
func (self *extenderHandler) refuse(w http.ResponseWriter, req *http.Request, stage string, err error) {
	refuseRequest(self.server, w, req, http.StatusForbidden, stage, err)
}

// Answers 429 with no body and a Retry-After in whole seconds, closing the
// connection (A12). It is the ordinary answer of any rate-limited site, which
// is why a limit has it and every other refusal is 403.
func (self *extenderHandler) limit(
	w http.ResponseWriter,
	req *http.Request,
	stage string,
	err error,
	retryAfter time.Duration,
) {
	if seconds := int64((retryAfter + time.Second - 1) / time.Second); 0 < seconds {
		w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	}
	refuseRequest(self.server, w, req, http.StatusTooManyRequests, stage, err)
}

// Answers an accepted request with 200 and its response frame (A3) and takes
// the stream over. On HTTP/3 (quic-go v0.66.0+), HTTPStream must be called
// before any response body is written and after flushing the response header.
func (self *extenderHandler) writeResponseAndTakeOver(
	w http.ResponseWriter,
	req *http.Request,
	response *protocol.ExtenderResponse,
	byteService int,
) (net.Conn, bool) {
	responseFrameBytes, err := connect.ExtenderResponseFrame(response)
	if err != nil {
		self.refuse(w, req, "response", err)
		return nil, false
	}
	w.Header().Set("Content-Type", connect.ExtenderContentType)
	setClientWriteDeadline(w, self.server.settings.HeaderTimeout)
	if streamer, ok := w.(http3.HTTPStreamer); ok {
		w.WriteHeader(http.StatusOK)
		if err := http.NewResponseController(w).Flush(); err != nil {
			self.server.reportError("response", err)
			return nil, false
		}
		stream := streamer.HTTPStream()
		n, err := stream.Write(responseFrameBytes)
		self.server.countStreamBytes(req, byteService, 0, n)
		if err == nil {
			// the budget of the request ends here, as a hijack ends it on tcp
			err = stream.SetDeadline(time.Time{})
		}
		if err != nil {
			stream.CancelRead(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
			stream.CancelWrite(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
			self.server.reportError("response", err)
			return nil, false
		}
		return self.server.countStreamConn(req, byteService, newStreamConn(
			stream,
			streamAddr{network: "udp", address: ""},
			streamAddr{network: "udp", address: req.RemoteAddr},
		)), true
	}
	if req.ProtoMajor == 1 {
		// http/1.1 would otherwise chunk a flushed body, and the bytes after
		// the response are raw.
		w.Header().Set("Content-Length", strconv.Itoa(len(responseFrameBytes)))
	}
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(responseFrameBytes); err != nil {
		self.server.reportError("response", err)
		return nil, false
	}
	clientConn, err := takeOverConn(w, req)
	if err != nil {
		self.server.reportError("take over", err)
		return nil, false
	}
	return clientConn, true
}

// The A3 shape: POST / with the extender content type.
func isExtenderRequest(req *http.Request) bool {
	if req.Method != http.MethodPost {
		return false
	}
	if req.URL == nil || req.URL.Path != "/" {
		return false
	}
	contentType := req.Header.Get("Content-Type")
	if i := strings.IndexByte(contentType, ';'); 0 <= i {
		contentType = contentType[0:i]
	}
	return strings.EqualFold(strings.TrimSpace(contentType), connect.ExtenderContentType)
}

// Reads the serialized header, which every carrier delimits with the request
// content length.
func readExtenderHeader(req *http.Request) (*protocol.ExtenderHeader, error) {
	if req.ContentLength < 0 {
		return nil, extenderFixedError("extender header has no content length")
	}
	if connect.ExtenderMaxHeaderByteCount < req.ContentLength {
		return nil, extenderFixedError("the extender header is over its byte limit")
	}
	headerBytes := make([]byte, req.ContentLength)
	if _, err := io.ReadFull(req.Body, headerBytes); err != nil {
		return nil, err
	}
	header := &protocol.ExtenderHeader{}
	if err := proto.Unmarshal(headerBytes, header); err != nil {
		return nil, extenderFixedError("the extender header does not parse")
	}
	return header, nil
}

// Takes the stream over after the response: the h3 stream on the udp carriers,
// the hijacked connection on tcp. What the buffered reader of a hijack already
// holds is kept, because it can be the first inner bytes; the rest is read from
// the connection itself. The buffered reader reads through net/http's own
// connection reader, which cancels the request context on any read error, a
// read deadline included, and the loop check of an NLayer extender reads under
// one before it dials on that context (A11).
func takeOverConn(w http.ResponseWriter, req *http.Request) (net.Conn, error) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return nil, extenderFixedError("the extender response writer cannot be taken over")
	}
	if flusher, ok := w.(http.Flusher); ok {
		// the hijack releases the connection without flushing the buffered
		// response body
		flusher.Flush()
	}
	conn, bufrw, err := hijacker.Hijack()
	if err != nil {
		return nil, err
	}
	// the buffered bytes are copied out without touching the connection
	bufferedBytes := make([]byte, bufrw.Reader.Buffered())
	if _, err := io.ReadFull(bufrw.Reader, bufferedBytes); err != nil {
		conn.Close()
		return nil, err
	}
	return newConnWithInitialBytes(conn, bufferedBytes, ""), nil
}

// streamAddr names the endpoint of a taken-over h3 stream, which has no socket
// address of its own.
type streamAddr struct {
	network string
	address string
}

func (self streamAddr) Network() string {
	return self.network
}

func (self streamAddr) String() string {
	return self.address
}
