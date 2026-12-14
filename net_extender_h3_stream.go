package connect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/qpack"
	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/quicvarint"
	"golang.org/x/net/http/httpguts"
)

const (
	extenderH3StreamTypeControl      = 0x0
	extenderH3StreamTypeQpackEncoder = 0x2
	extenderH3StreamTypeQpackDecoder = 0x3
	extenderH3FrameTypeData          = 0x0
	extenderH3FrameTypeHeaders       = 0x1
	extenderH3FrameTypeCancelPush    = 0x3
	extenderH3FrameTypeSettings      = 0x4
	extenderH3FrameTypePushPromise   = 0x5
	extenderH3FrameTypeGoaway        = 0x7
	extenderH3FrameTypeMaxPushID     = 0xd
	extenderH3SettingMaxFieldSect    = 0x6
	extenderH3DefaultUserAgent       = "quic-go HTTP/3"
	extenderH3Max1xxResponses        = 5
	extenderH3MaxControlFrameBytes   = 64 * 1024
	extenderH3MaxUnknownFrameBytes   = 16 * 1024 * 1024
)

// errExtenderH3Retryable marks an HTTP/3 control-plane refusal (such as
// GOAWAY excluding our stream or a closed server control stream before the
// response) that can be retried on a fresh connection.
var errExtenderH3Retryable = errors.New("http3: retryable extender dial failure")

// openExtenderH3ControlStream opens the client HTTP/3 control stream and sends
// a minimal SETTINGS frame. The stream stays open for the life of the QUIC
// connection, since closing the control stream is H3_CLOSED_CRITICAL_STREAM.
func openExtenderH3ControlStream(
	ctx context.Context,
	conn *quic.Conn,
	maxFieldSectionSize int,
	deadline time.Time,
) (*quic.SendStream, error) {
	str, err := conn.OpenUniStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	if !deadline.IsZero() {
		if err := str.SetWriteDeadline(deadline); err != nil {
			return nil, err
		}
	}
	var payload []byte
	if maxFieldSectionSize > 0 {
		payload = quicvarint.Append(payload, extenderH3SettingMaxFieldSect)
		payload = quicvarint.Append(payload, uint64(maxFieldSectionSize))
	}
	b := make([]byte, 0, 32)
	b = quicvarint.Append(b, extenderH3StreamTypeControl)
	b = quicvarint.Append(b, extenderH3FrameTypeSettings)
	b = quicvarint.Append(b, uint64(len(payload)))
	b = append(b, payload...)
	if _, err := str.Write(b); err != nil {
		return nil, err
	}
	if !deadline.IsZero() {
		_ = str.SetWriteDeadline(time.Time{})
	}
	return str, nil
}

type extenderH3ControlWatcher struct {
	conn        *quic.Conn
	cancelSetup context.CancelFunc
	deadline    time.Time

	mu              sync.Mutex
	sawControl      bool
	sawQpackEncoder bool
	sawQpackDecoder bool
	pendingUni      map[*quic.ReceiveStream]struct{}
	stream          *extenderH3Stream
	streamID        quic.StreamID
	streamIDSet     bool
	hasGoaway       bool
	minGoaway       uint64
	responseGot     bool
	abortErr        error
}

func startExtenderH3ControlWatcher(
	conn *quic.Conn,
	cancelSetup context.CancelFunc,
	deadline time.Time,
) *extenderH3ControlWatcher {
	w := &extenderH3ControlWatcher{
		conn:        conn,
		cancelSetup: cancelSetup,
		deadline:    deadline,
	}
	go w.acceptUniStreams()
	return w
}

func (w *extenderH3ControlWatcher) acceptUniStreams() {
	connCtx := w.conn.Context()
	for {
		uni, err := w.conn.AcceptUniStream(connCtx)
		if err != nil {
			return
		}
		go w.classifyUniStream(uni)
	}
}

func (w *extenderH3ControlWatcher) classifyUniStream(uni *quic.ReceiveStream) {
	w.mu.Lock()
	var armedDeadline bool
	if !w.responseGot && !w.deadline.IsZero() {
		if w.pendingUni == nil {
			w.pendingUni = make(map[*quic.ReceiveStream]struct{})
		}
		w.pendingUni[uni] = struct{}{}
		_ = uni.SetReadDeadline(w.deadline)
		armedDeadline = true
	}
	w.mu.Unlock()

	br := quicvarint.NewReader(uni)
	streamType, err := quicvarint.Read(br)

	if armedDeadline {
		w.mu.Lock()
		delete(w.pendingUni, uni)
		w.mu.Unlock()
		_ = uni.SetReadDeadline(time.Time{})
	}
	if err != nil {
		uni.CancelRead(quic.StreamErrorCode(http3.ErrCodeNoError))
		return
	}
	switch streamType {
	case extenderH3StreamTypeControl:
		w.mu.Lock()
		duplicate := w.sawControl
		w.sawControl = true
		w.mu.Unlock()
		if duplicate {
			w.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeStreamCreationError), "duplicate control stream")
			return
		}
		w.readControlStream(uni, br)
	case extenderH3StreamTypeQpackEncoder:
		w.mu.Lock()
		duplicate := w.sawQpackEncoder
		w.sawQpackEncoder = true
		w.mu.Unlock()
		if duplicate {
			w.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeStreamCreationError), "duplicate QPACK encoder stream")
			return
		}
		w.watchQpackStream(uni, "server QPACK encoder stream closed")
	case extenderH3StreamTypeQpackDecoder:
		w.mu.Lock()
		duplicate := w.sawQpackDecoder
		w.sawQpackDecoder = true
		w.mu.Unlock()
		if duplicate {
			w.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeStreamCreationError), "duplicate QPACK decoder stream")
			return
		}
		w.watchQpackStream(uni, "server QPACK decoder stream closed")
	default:
		uni.CancelRead(quic.StreamErrorCode(http3.ErrCodeStreamCreationError))
	}
}

func (w *extenderH3ControlWatcher) watchQpackStream(uni *quic.ReceiveStream, closeMsg string) {
	connCtx := w.conn.Context()
	var buf [64]byte
	for {
		_, err := uni.Read(buf[:])
		if err != nil {
			if isExtenderH3ControlStreamClose(err) && connCtx.Err() == nil {
				w.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeClosedCriticalStream), closeMsg)
			}
			return
		}
	}
}

func (w *extenderH3ControlWatcher) readControlStream(uni *quic.ReceiveStream, br quicvarint.Reader) {
	connCtx := w.conn.Context()
	first := true
	for {
		frameType, err := quicvarint.Read(br)
		if err != nil {
			if isExtenderH3ControlStreamClose(err) && connCtx.Err() == nil {
				w.handleControlClosed()
			}
			return
		}
		if first {
			first = false
			if frameType != extenderH3FrameTypeSettings {
				// RFC 9114 section 6.2.1: SETTINGS must come first.
				if connCtx.Err() == nil {
					w.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeMissingSettings), "first control frame is not SETTINGS")
				}
				return
			}
			frameLen, err := quicvarint.Read(br)
			if err != nil {
				if isExtenderH3ControlStreamClose(err) && connCtx.Err() == nil {
					w.handleControlClosed()
				}
				return
			}
			if frameLen > extenderH3MaxControlFrameBytes {
				if connCtx.Err() == nil {
					w.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeFrameError), "SETTINGS frame too large")
				}
				return
			}
			buf := make([]byte, frameLen)
			if _, err := io.ReadFull(uni, buf); err != nil {
				if isExtenderH3ControlStreamClose(err) && connCtx.Err() == nil {
					w.handleControlClosed()
				}
				return
			}
			if code, msg := parseExtenderH3SettingsPayload(buf); code != 0 {
				if connCtx.Err() == nil {
					w.conn.CloseWithError(quic.ApplicationErrorCode(code), msg)
				}
				return
			}
			continue
		}
		frameLen, err := quicvarint.Read(br)
		if err != nil {
			if isExtenderH3ControlStreamClose(err) && connCtx.Err() == nil {
				w.handleControlClosed()
			}
			return
		}
		switch frameType {
		case extenderH3FrameTypeGoaway:
			if frameLen == 0 || frameLen > 8 {
				if connCtx.Err() == nil {
					w.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeFrameError), "invalid GOAWAY frame length")
				}
				return
			}
			buf := make([]byte, frameLen)
			if _, err := io.ReadFull(uni, buf); err != nil {
				if isExtenderH3ControlStreamClose(err) && connCtx.Err() == nil {
					w.handleControlClosed()
				}
				return
			}
			r := bytes.NewReader(buf)
			cutoff, err := quicvarint.Read(quicvarint.NewReader(r))
			if err != nil || r.Len() != 0 {
				if connCtx.Err() == nil {
					w.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeFrameError), "malformed GOAWAY frame payload")
				}
				return
			}
			w.handleGoaway(cutoff)
		case extenderH3FrameTypeData, extenderH3FrameTypeHeaders, 0x2,
			extenderH3FrameTypeSettings, extenderH3FrameTypePushPromise,
			0x6, 0x8, 0x9, extenderH3FrameTypeMaxPushID:
			// RFC 9114 section 7.2: these frames are forbidden on the server control stream.
			if connCtx.Err() == nil {
				w.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeFrameUnexpected), "unexpected frame on control stream")
			}
			return
		default:
			if frameLen > extenderH3MaxControlFrameBytes {
				if connCtx.Err() == nil {
					w.handleControlClosed()
				}
				return
			}
			if _, err := io.CopyN(io.Discard, uni, int64(frameLen)); err != nil {
				if isExtenderH3ControlStreamClose(err) && connCtx.Err() == nil {
					w.handleControlClosed()
				}
				return
			}
		}
	}
}

func parseExtenderH3SettingsPayload(buf []byte) (http3.ErrCode, string) {
	r := bytes.NewReader(buf)
	vr := quicvarint.NewReader(r)
	var seen map[uint64]struct{}
	for r.Len() > 0 {
		id, err := quicvarint.Read(vr)
		if err != nil {
			return http3.ErrCodeFrameError, "malformed SETTINGS identifier"
		}
		if _, err := quicvarint.Read(vr); err != nil {
			return http3.ErrCodeFrameError, "malformed SETTINGS value"
		}
		// RFC 9114 section 7.2.4.1: HTTP/2 setting identifiers are reserved.
		switch id {
		case 0x0, 0x2, 0x3, 0x4, 0x5:
			return http3.ErrCodeSettingsError, "reserved HTTP/2 setting identifier"
		}
		if seen == nil {
			seen = make(map[uint64]struct{})
		}
		if _, dup := seen[id]; dup {
			return http3.ErrCodeSettingsError, "duplicate setting identifier"
		}
		seen[id] = struct{}{}
	}
	return 0, ""
}

func isExtenderH3ControlStreamClose(err error) bool {
	var streamErr *quic.StreamError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &streamErr)
}

func (w *extenderH3ControlWatcher) handleGoaway(cutoff uint64) {
	// RFC 9114 §5.2 / §7.2.6: server GOAWAY carries a client-initiated
	// bidirectional stream ID (bits 0..1 are 00) and must not increase.
	if cutoff&0x3 != 0 {
		w.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeIDError), "invalid GOAWAY stream ID")
		return
	}
	w.mu.Lock()
	if w.hasGoaway && cutoff > w.minGoaway {
		w.mu.Unlock()
		w.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeIDError), "GOAWAY stream ID increased")
		return
	}
	if !w.hasGoaway || cutoff < w.minGoaway {
		w.hasGoaway = true
		w.minGoaway = cutoff
	}
	if w.responseGot {
		w.mu.Unlock()
		return
	}
	if !w.streamIDSet {
		// RFC 9114 §5.2: do not initiate a new request after GOAWAY, even when
		// its stream ID would be below the cutoff.
		if w.abortErr == nil {
			w.abortErr = fmt.Errorf("http3: server sent GOAWAY with cutoff %d before request stream opened: %w", cutoff, errExtenderH3Retryable)
		}
		cancelSetup := w.cancelSetup
		w.mu.Unlock()
		if cancelSetup != nil {
			cancelSetup()
		}
		return
	}
	target := uint64(w.streamID)
	if cutoff > target {
		w.mu.Unlock()
		return
	}
	if w.abortErr == nil {
		w.abortErr = fmt.Errorf("http3: server sent GOAWAY with cutoff %d for stream %d: %w", cutoff, target, errExtenderH3Retryable)
	}
	stream := w.stream
	cancelSetup := w.cancelSetup
	w.mu.Unlock()

	if cancelSetup != nil {
		cancelSetup()
	}
	if stream != nil {
		stream.abort()
	}
}

func (w *extenderH3ControlWatcher) handleControlClosed() {
	w.mu.Lock()
	if w.responseGot {
		w.mu.Unlock()
		// RFC 9114 section 6.2.1: closing a control stream is a connection
		// error at any time. Without this the tunnel would wait on a peer
		// that no longer follows the protocol.
		w.conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeClosedCriticalStream), "server control stream closed")
		return
	}
	if w.abortErr == nil {
		w.abortErr = fmt.Errorf("http3: server control stream closed before response: %w", errExtenderH3Retryable)
	}
	stream := w.stream
	cancelSetup := w.cancelSetup
	w.mu.Unlock()

	if cancelSetup != nil {
		cancelSetup()
	}
	if stream != nil {
		stream.abort()
	}
}

func (w *extenderH3ControlWatcher) attachStream(stream *extenderH3Stream) error {
	w.mu.Lock()
	w.stream = stream
	w.streamID = stream.StreamID()
	w.streamIDSet = true
	if w.hasGoaway && !w.responseGot && w.abortErr == nil {
		w.abortErr = fmt.Errorf("http3: server sent GOAWAY with cutoff %d before request stream %d: %w", w.minGoaway, w.streamID, errExtenderH3Retryable)
	}
	abortErr := w.abortErr
	w.mu.Unlock()

	if abortErr != nil {
		stream.abort()
	}
	return abortErr
}

// markResponseReceived records that the response HEADERS arrived. It returns
// the abort error when the watcher already recorded one, so a stream that is
// being closed is never handed to the caller.
func (w *extenderH3ControlWatcher) markResponseReceived() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.abortErr != nil {
		return w.abortErr
	}
	w.responseGot = true
	for uni := range w.pendingUni {
		_ = uni.SetReadDeadline(time.Time{})
	}
	w.pendingUni = nil
	return nil
}

func (w *extenderH3ControlWatcher) err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.abortErr
}

type extenderH3RawStream interface {
	io.ReadWriteCloser
	StreamID() quic.StreamID
	Context() context.Context
	CancelRead(quic.StreamErrorCode)
	CancelWrite(quic.StreamErrorCode)
	SetDeadline(time.Time) error
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

type h3RecvState uint8

const (
	h3RecvFrameType h3RecvState = iota
	h3RecvFrameLen
	h3RecvSkipUnknown
	h3RecvHeadersPayload
	h3RecvDataPayload
	h3RecvTrailerPayload
)

type h3VarintReader struct {
	buf  [8]byte
	got  int
	need int
}

func (v *h3VarintReader) read(r io.Reader) (uint64, bool, error) {
	if v.need == 0 {
		n, err := r.Read(v.buf[:1])
		if n == 0 {
			return 0, false, err
		}
		v.got = 1
		v.need = 1 << (v.buf[0] >> 6)
		if v.got == v.need {
			val := uint64(v.buf[0] & 0x3f)
			v.got = 0
			v.need = 0
			return val, true, nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0, true, io.ErrUnexpectedEOF
			}
			return 0, true, err
		}
	}
	for v.got < v.need {
		n, err := r.Read(v.buf[v.got:v.need])
		v.got += n
		if v.got == v.need {
			val := uint64(v.buf[0] & 0x3f)
			for i := 1; i < v.need; i++ {
				val = (val << 8) | uint64(v.buf[i])
			}
			v.got = 0
			v.need = 0
			return val, true, nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0, true, io.ErrUnexpectedEOF
			}
			return 0, true, err
		}
	}
	return 0, true, nil
}

// extenderH3Stream frames one HTTP/3 request/response and subsequent DATA
// tunnel directly on a QUIC bidirectional stream. This preserves the exact
// wire format expected by deployed extender servers (POST / with an explicit
// content-length header followed by DATA frames) without depending on
// http3.RequestStream.SendRequestHeader, which forces content-length: 0 for
// http.NoBody starting in quic-go v0.65.0.
type extenderH3Stream struct {
	stream                 extenderH3RawStream
	maxResponseHeaderBytes int

	closed atomic.Bool

	// stateMu orders Close against Write. inWrite is true while a Write is
	// handing bytes to the QUIC stream, incompleteFrame records an unfinished
	// DATA frame left by an earlier Write, and shut records that the send side
	// has been closed or canceled already.
	stateMu         sync.Mutex
	inWrite         bool
	incompleteFrame bool
	shut            bool

	writeMu               sync.Mutex
	frameHeader           []byte
	bytesUnwrittenInFrame uint64

	recvMu                sync.Mutex
	recvState             h3RecvState
	recvVarint            h3VarintReader
	pendingFrameType      uint64
	skipRemaining         uint64
	headerBuf             []byte
	headerRead            int
	num1xx                int
	dataRemaining         uint64
	hasContentLength      bool
	declaredContentLength uint64
	dataReceived          uint64
	parsedTrailer         bool
	recvErr               error
}

func newExtenderH3Stream(stream extenderH3RawStream, maxResponseHeaderBytes int) *extenderH3Stream {
	return &extenderH3Stream{
		stream:                 stream,
		maxResponseHeaderBytes: maxResponseHeaderBytes,
	}
}

func (s *extenderH3Stream) SendRequestHeader(req *http.Request) error {
	host := req.Host
	if host == "" && req.URL != nil {
		host = req.URL.Host
	}
	host, err := httpguts.PunycodeHostPort(host)
	if err != nil {
		return err
	}
	if !httpguts.ValidHostHeader(host) {
		return errors.New("http3: invalid Host header")
	}
	path := "/"
	scheme := "https"
	if req.URL != nil {
		if reqURI := req.URL.RequestURI(); reqURI != "" {
			path = reqURI
		}
		if req.URL.Scheme != "" {
			scheme = req.URL.Scheme
		}
	}

	var headerBuf bytes.Buffer
	enc := qpack.NewEncoder(&headerBuf)
	writeField := func(name, value string) error {
		return enc.WriteField(qpack.HeaderField{Name: name, Value: value})
	}
	if err := writeField(":authority", host); err != nil {
		return err
	}
	if err := writeField(":method", req.Method); err != nil {
		return err
	}
	if err := writeField(":path", path); err != nil {
		return err
	}
	if err := writeField(":scheme", scheme); err != nil {
		return err
	}

	var didUA bool
	for k, vv := range req.Header {
		if strings.EqualFold(k, "host") || strings.EqualFold(k, "content-length") {
			continue
		}
		if strings.EqualFold(k, "user-agent") {
			didUA = true
			if len(vv) < 1 || vv[0] == "" {
				continue
			}
			vv = vv[:1]
		}
		name := strings.ToLower(k)
		for _, v := range vv {
			if err := writeField(name, v); err != nil {
				return err
			}
		}
	}
	if req.ContentLength >= 0 {
		if err := writeField("content-length", strconv.FormatInt(req.ContentLength, 10)); err != nil {
			return err
		}
	}
	if !didUA {
		if err := writeField("user-agent", extenderH3DefaultUserAgent); err != nil {
			return err
		}
	}
	if err := enc.Close(); err != nil {
		return err
	}

	frame := make([]byte, 0, 16+headerBuf.Len())
	frame = quicvarint.Append(frame, extenderH3FrameTypeHeaders)
	frame = quicvarint.Append(frame, uint64(headerBuf.Len()))
	frame = append(frame, headerBuf.Bytes()...)

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed.Load() {
		return net.ErrClosed
	}
	_, err = s.stream.Write(frame)
	return err
}

func (s *extenderH3Stream) ReadResponse() (*http.Response, error) {
	s.recvMu.Lock()
	defer s.recvMu.Unlock()
	if s.closed.Load() {
		return nil, net.ErrClosed
	}
	if s.recvErr != nil {
		return nil, s.recvErr
	}
	decoder := qpack.NewDecoder()
	for {
		if s.recvState != h3RecvHeadersPayload {
			frameType, frameLen, err := s.readFrameHeader()
			if err != nil {
				return nil, err
			}
			if frameType != extenderH3FrameTypeHeaders {
				s.recvErr = fmt.Errorf("http3: expected response HEADERS frame, got type %d", frameType)
				return nil, s.recvErr
			}
			if s.maxResponseHeaderBytes > 0 && frameLen > uint64(s.maxResponseHeaderBytes) {
				s.recvErr = fmt.Errorf("http3: response HEADERS frame too large: %d bytes (max: %d)", frameLen, s.maxResponseHeaderBytes)
				return nil, s.recvErr
			}
			s.headerBuf = make([]byte, frameLen)
			s.headerRead = 0
			s.recvState = h3RecvHeadersPayload
		}
		for s.headerRead < len(s.headerBuf) {
			n, err := s.stream.Read(s.headerBuf[s.headerRead:])
			s.headerRead += n
			if s.headerRead == len(s.headerBuf) {
				break
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					s.recvErr = io.ErrUnexpectedEOF
					return nil, s.recvErr
				}
				return nil, err
			}
		}
		buf := s.headerBuf
		s.headerBuf = nil
		s.headerRead = 0
		s.recvState = h3RecvFrameType

		status := 0
		seenRegularHeader := false
		var decodedSize uint64
		headers := make(http.Header)
		decodeNext := decoder.Decode(buf)
		for {
			hf, err := decodeNext()
			if err == io.EOF {
				break
			}
			if err != nil {
				s.recvErr = fmt.Errorf("http3: decoding response headers: %w", err)
				return nil, s.recvErr
			}
			// RFC 9114 §4.2.2: decoded field section size is sum(len(name)+len(value)+32).
			decodedSize += uint64(len(hf.Name)) + uint64(len(hf.Value)) + 32
			if s.maxResponseHeaderBytes > 0 && decodedSize > uint64(s.maxResponseHeaderBytes) {
				s.recvErr = fmt.Errorf("http3: decoded response headers exceed %d bytes", s.maxResponseHeaderBytes)
				return nil, s.recvErr
			}
			if strings.HasPrefix(hf.Name, ":") {
				if seenRegularHeader {
					s.recvErr = fmt.Errorf("http3: pseudo-header %q after regular header", hf.Name)
					return nil, s.recvErr
				}
				if hf.Name != ":status" {
					s.recvErr = fmt.Errorf("http3: unexpected response pseudo-header %q", hf.Name)
					return nil, s.recvErr
				}
				if status != 0 {
					s.recvErr = errors.New("http3: duplicate :status header in response")
					return nil, s.recvErr
				}
				if len(hf.Value) != 3 {
					s.recvErr = fmt.Errorf("http3: invalid :status %q", hf.Value)
					return nil, s.recvErr
				}
				code, err := strconv.Atoi(hf.Value)
				if err != nil || code < 100 || code > 999 || code == http.StatusSwitchingProtocols {
					s.recvErr = fmt.Errorf("http3: invalid :status %q", hf.Value)
					return nil, s.recvErr
				}
				status = code
				continue
			}
			seenRegularHeader = true
			if hf.Name != strings.ToLower(hf.Name) || !httpguts.ValidHeaderFieldName(hf.Name) || !httpguts.ValidHeaderFieldValue(hf.Value) {
				s.recvErr = fmt.Errorf("http3: invalid response header field %q", hf.Name)
				return nil, s.recvErr
			}
			headers.Add(hf.Name, hf.Value)
		}
		if status == 0 {
			s.recvErr = errors.New("http3: missing :status header in response")
			return nil, s.recvErr
		}
		contentLength, hasContentLength, err := parseExtenderH3ContentLength(headers.Values("Content-Length"))
		if err != nil {
			s.recvErr = err
			return nil, s.recvErr
		}
		if hasContentLength {
			headers.Set("Content-Length", strconv.FormatInt(contentLength, 10))
		}
		if 100 <= status && status <= 199 {
			s.num1xx++
			if s.num1xx > extenderH3Max1xxResponses {
				s.recvErr = errors.New("http3: too many 1xx informational responses")
				return nil, s.recvErr
			}
			continue
		}
		s.hasContentLength = hasContentLength
		if hasContentLength {
			s.declaredContentLength = uint64(contentLength)
		} else {
			s.declaredContentLength = 0
		}
		s.dataReceived = 0
		return &http.Response{
			StatusCode:    status,
			Header:        headers,
			ContentLength: contentLength,
			Proto:         "HTTP/3.0",
			ProtoMajor:    3,
			ProtoMinor:    0,
		}, nil
	}
}

func parseExtenderH3ContentLength(values []string) (int64, bool, error) {
	if len(values) == 0 {
		return -1, false, nil
	}
	var parsed int64
	for i, raw := range values {
		trimmed := strings.Trim(raw, " \t")
		if trimmed == "" {
			return 0, false, fmt.Errorf("http3: invalid Content-Length %q", raw)
		}
		for j := 0; j < len(trimmed); j++ {
			if trimmed[j] < '0' || trimmed[j] > '9' {
				return 0, false, fmt.Errorf("http3: invalid Content-Length %q", raw)
			}
		}
		v, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil || v < 0 {
			return 0, false, fmt.Errorf("http3: invalid Content-Length %q", raw)
		}
		if i == 0 {
			parsed = v
		} else if v != parsed {
			return 0, false, fmt.Errorf("http3: conflicting Content-Length values %d and %d", parsed, v)
		}
	}
	return parsed, true, nil
}

func (s *extenderH3Stream) skipRemainingBytes() error {
	var discard [512]byte
	for s.skipRemaining > 0 {
		toRead := len(discard)
		if s.skipRemaining < uint64(toRead) {
			toRead = int(s.skipRemaining)
		}
		n, err := s.stream.Read(discard[:toRead])
		s.skipRemaining -= uint64(n)
		if s.skipRemaining == 0 {
			return nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}
	return nil
}

func (s *extenderH3Stream) readFrameHeader() (uint64, uint64, error) {
	for {
		switch s.recvState {
		case h3RecvFrameType:
			frameType, started, err := s.recvVarint.read(s.stream)
			if err != nil {
				if errors.Is(err, io.EOF) && !started {
					return 0, 0, io.EOF
				}
				if errors.Is(err, io.ErrUnexpectedEOF) {
					s.recvErr = io.ErrUnexpectedEOF
				}
				return 0, 0, err
			}
			s.pendingFrameType = frameType
			s.recvState = h3RecvFrameLen

		case h3RecvFrameLen:
			frameLen, _, err := s.recvVarint.read(s.stream)
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					s.recvErr = io.ErrUnexpectedEOF
					return 0, 0, io.ErrUnexpectedEOF
				}
				return 0, 0, err
			}
			switch s.pendingFrameType {
			case extenderH3FrameTypeData, extenderH3FrameTypeHeaders:
				s.recvState = h3RecvFrameType
				return s.pendingFrameType, frameLen, nil
			case 0x2, extenderH3FrameTypeCancelPush, extenderH3FrameTypeSettings,
				extenderH3FrameTypePushPromise, 0x6, extenderH3FrameTypeGoaway,
				0x8, 0x9, extenderH3FrameTypeMaxPushID:
				s.recvErr = fmt.Errorf("http3: forbidden frame type %d on request stream", s.pendingFrameType)
				return 0, 0, s.recvErr
			default:
				if frameLen > extenderH3MaxUnknownFrameBytes {
					s.recvErr = fmt.Errorf("http3: unknown frame type %d too large to skip: %d bytes (max: %d)", s.pendingFrameType, frameLen, extenderH3MaxUnknownFrameBytes)
					return 0, 0, s.recvErr
				}
				s.skipRemaining = frameLen
				s.recvState = h3RecvSkipUnknown
			}

		case h3RecvSkipUnknown:
			if err := s.skipRemainingBytes(); err != nil {
				if errors.Is(err, io.ErrUnexpectedEOF) {
					s.recvErr = io.ErrUnexpectedEOF
				}
				return 0, 0, err
			}
			s.recvState = h3RecvFrameType

		default:
			s.recvErr = fmt.Errorf("http3: unexpected receive state %d", s.recvState)
			return 0, 0, s.recvErr
		}
	}
}

func (s *extenderH3Stream) Read(b []byte) (int, error) {
	s.recvMu.Lock()
	defer s.recvMu.Unlock()
	if s.closed.Load() {
		return 0, net.ErrClosed
	}
	if s.recvErr != nil {
		return 0, s.recvErr
	}
	if len(b) == 0 {
		return 0, nil
	}
	for s.recvState != h3RecvDataPayload || s.dataRemaining == 0 {
		if s.recvState == h3RecvTrailerPayload {
			for s.headerRead < len(s.headerBuf) {
				n, err := s.stream.Read(s.headerBuf[s.headerRead:])
				s.headerRead += n
				if s.headerRead == len(s.headerBuf) {
					break
				}
				if err != nil {
					if errors.Is(err, io.EOF) {
						s.recvErr = io.ErrUnexpectedEOF
						return 0, s.recvErr
					}
					return 0, err
				}
			}
			buf := s.headerBuf
			s.headerBuf = nil
			s.headerRead = 0
			s.recvState = h3RecvFrameType
			if err := s.validateTrailerHeaders(buf); err != nil {
				s.recvErr = err
				return 0, s.recvErr
			}
			s.parsedTrailer = true
			continue
		}
		frameType, frameLen, err := s.readFrameHeader()
		if err != nil {
			if errors.Is(err, io.EOF) && s.hasContentLength && s.dataReceived < s.declaredContentLength {
				s.recvErr = io.ErrUnexpectedEOF
				return 0, s.recvErr
			}
			return 0, err
		}
		switch frameType {
		case extenderH3FrameTypeData:
			if s.parsedTrailer {
				s.recvErr = errors.New("http3: DATA frame received after trailers")
				return 0, s.recvErr
			}
			if s.hasContentLength && frameLen > s.declaredContentLength-s.dataReceived {
				s.recvErr = fmt.Errorf("http3: DATA frame exceeds declared Content-Length %d", s.declaredContentLength)
				return 0, s.recvErr
			}
			if frameLen == 0 {
				continue
			}
			s.dataRemaining = frameLen
			s.recvState = h3RecvDataPayload
		case extenderH3FrameTypeHeaders:
			if s.parsedTrailer {
				s.recvErr = errors.New("http3: additional HEADERS frame received after trailers")
				return 0, s.recvErr
			}
			if s.hasContentLength && s.dataReceived < s.declaredContentLength {
				s.recvErr = io.ErrUnexpectedEOF
				return 0, s.recvErr
			}
			if s.maxResponseHeaderBytes > 0 && frameLen > uint64(s.maxResponseHeaderBytes) {
				s.recvErr = fmt.Errorf("http3: trailer HEADERS frame too large: %d bytes", frameLen)
				return 0, s.recvErr
			}
			s.headerBuf = make([]byte, frameLen)
			s.headerRead = 0
			s.recvState = h3RecvTrailerPayload
		}
	}
	if uint64(len(b)) > s.dataRemaining {
		b = b[:s.dataRemaining]
	}
	n, err := s.stream.Read(b)
	s.dataRemaining -= uint64(n)
	s.dataReceived += uint64(n)
	if s.dataRemaining == 0 {
		s.recvState = h3RecvFrameType
	}
	if errors.Is(err, io.EOF) {
		// The QUIC read can return the last bytes together with EOF. Judge
		// the body after counting them: an unfinished DATA frame or a
		// declared length that was not reached is a truncated response.
		if s.dataRemaining > 0 || (s.hasContentLength && s.dataReceived < s.declaredContentLength) {
			s.recvErr = io.ErrUnexpectedEOF
			return n, io.ErrUnexpectedEOF
		}
	}
	return n, err
}

func (s *extenderH3Stream) validateTrailerHeaders(buf []byte) error {
	decoder := qpack.NewDecoder()
	decodeNext := decoder.Decode(buf)
	var decodedSize uint64
	for {
		hf, err := decodeNext()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("http3: decoding response trailers: %w", err)
		}
		// RFC 9114 §4.2.2: decoded field section size is sum(len(name)+len(value)+32).
		decodedSize += uint64(len(hf.Name)) + uint64(len(hf.Value)) + 32
		if s.maxResponseHeaderBytes > 0 && decodedSize > uint64(s.maxResponseHeaderBytes) {
			return fmt.Errorf("http3: decoded response trailers exceed %d bytes", s.maxResponseHeaderBytes)
		}
		// RFC 9114 §4.3: pseudo-header fields MUST NOT appear in trailers.
		if strings.HasPrefix(hf.Name, ":") {
			return fmt.Errorf("http3: pseudo-header %q in trailers", hf.Name)
		}
		if hf.Name != strings.ToLower(hf.Name) || !httpguts.ValidHeaderFieldName(hf.Name) || !httpguts.ValidHeaderFieldValue(hf.Value) {
			return fmt.Errorf("http3: invalid trailer header field %q", hf.Name)
		}
	}
}

func (s *extenderH3Stream) Write(b []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !s.beginWrite() {
		return 0, net.ErrClosed
	}
	defer s.endWrite()
	var n int
	if s.bytesUnwrittenInFrame > 0 {
		var err error
		if n, err = s.continueDataFrame(b); err != nil {
			return n, err
		}
	}
	if n == len(b) {
		return n, nil
	}
	l := len(b) - n
	s.frameHeader = quicvarint.Append(s.frameHeader[:0], extenderH3FrameTypeData)
	s.frameHeader = quicvarint.Append(s.frameHeader, uint64(l))
	s.bytesUnwrittenInFrame = uint64(l)
	m, err := s.continueDataFrame(b[n:])
	return n + m, err
}

func (s *extenderH3Stream) continueDataFrame(b []byte) (int, error) {
	if len(s.frameHeader) > 0 {
		n, err := s.stream.Write(s.frameHeader)
		if err != nil {
			s.frameHeader = s.frameHeader[n:]
			return 0, err
		}
		s.frameHeader = s.frameHeader[:0]
	}
	n, err := s.stream.Write(b[:min(uint64(len(b)), s.bytesUnwrittenInFrame)])
	s.bytesUnwrittenInFrame -= uint64(n)
	return n, err
}

// beginWrite marks a write as in flight. It reports false once the stream
// is closed, so no write can start after Close has decided how to end it.
func (s *extenderH3Stream) beginWrite() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.closed.Load() {
		return false
	}
	s.inWrite = true
	return true
}

func (s *extenderH3Stream) endWrite() {
	incomplete := len(s.frameHeader) > 0 || s.bytesUnwrittenInFrame > 0
	s.stateMu.Lock()
	s.incompleteFrame = incomplete
	s.inWrite = false
	s.stateMu.Unlock()
}

// shutdown ends the stream. With abort false, no write in flight and no
// unfinished DATA frame, it ends the send side with a FIN so that bytes Write
// already accepted reach the peer. In every other case it resets the send
// side, which also wakes a blocked Write. It never calls Close on the QUIC
// stream after CancelWrite, which quic-go forbids, and it never closes the
// send side while a Write is running. It does not take writeMu or recvMu and
// reads only state published under stateMu.
func (s *extenderH3Stream) shutdown(abort bool) error {
	s.stateMu.Lock()
	s.closed.Store(true)
	if s.shut {
		s.stateMu.Unlock()
		return nil
	}
	graceful := !abort && !s.inWrite && !s.incompleteFrame
	s.shut = true
	s.stateMu.Unlock()

	s.stream.CancelRead(quic.StreamErrorCode(http3.ErrCodeNoError))
	if graceful {
		return s.stream.Close()
	}
	s.stream.CancelWrite(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
	_ = s.stream.SetDeadline(time.Now())
	return nil
}

// Close ends the stream after the bytes that Write already accepted. The
// conn that DialExtender returns closes the QUIC connection right after this,
// so a caller that needs delivery of a tail must wait for the peer first.
func (s *extenderH3Stream) Close() error {
	return s.shutdown(false)
}

// abort drops the stream at once. The control watcher uses it when the
// server rejects the request.
func (s *extenderH3Stream) abort() {
	_ = s.shutdown(true)
}

func (s *extenderH3Stream) StreamID() quic.StreamID {
	return s.stream.StreamID()
}

func (s *extenderH3Stream) Context() context.Context {
	return s.stream.Context()
}

func (s *extenderH3Stream) CancelRead(code quic.StreamErrorCode) {
	s.stream.CancelRead(code)
}

func (s *extenderH3Stream) CancelWrite(code quic.StreamErrorCode) {
	s.stream.CancelWrite(code)
}

func (s *extenderH3Stream) SetDeadline(t time.Time) error {
	return s.stream.SetDeadline(t)
}

func (s *extenderH3Stream) SetReadDeadline(t time.Time) error {
	return s.stream.SetReadDeadline(t)
}

func (s *extenderH3Stream) SetWriteDeadline(t time.Time) error {
	return s.stream.SetWriteDeadline(t)
}
