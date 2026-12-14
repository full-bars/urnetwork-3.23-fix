package connect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/quic-go/qpack"
	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/quicvarint"
	"golang.org/x/net/http/httpguts"
)

const (
	extenderH3StreamTypeControl   = 0x0
	extenderH3FrameTypeData       = 0x0
	extenderH3FrameTypeHeaders    = 0x1
	extenderH3FrameTypeSettings   = 0x4
	extenderH3SettingMaxFieldSect = 0x6
	extenderH3DefaultUserAgent    = "quic-go HTTP/3"
	extenderH3Max1xxResponses     = 5
)

// openExtenderH3ControlStream opens the client HTTP/3 control stream and sends
// a minimal SETTINGS frame. The stream stays open for the life of the QUIC
// connection, since closing the control stream is H3_CLOSED_CRITICAL_STREAM.
func openExtenderH3ControlStream(conn *quic.Conn, maxFieldSectionSize int) (*quic.SendStream, error) {
	str, err := conn.OpenUniStream()
	if err != nil {
		return nil, err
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
	return str, nil
}

// extenderH3Stream frames one HTTP/3 request/response and subsequent DATA
// tunnel directly on a QUIC bidirectional stream. This preserves the exact
// wire format expected by deployed extender servers (POST / with an explicit
// content-length header followed by DATA frames) without depending on
// http3.RequestStream.SendRequestHeader, which forces content-length: 0 for
// http.NoBody starting in quic-go v0.65.0.
type extenderH3Stream struct {
	stream                 *quic.Stream
	byteReader             quicvarint.Reader
	maxResponseHeaderBytes int

	frameHeader           []byte
	bytesUnwrittenInFrame uint64

	dataRemaining uint64
	parsedTrailer bool
}

func newExtenderH3Stream(stream *quic.Stream, maxResponseHeaderBytes int) *extenderH3Stream {
	return &extenderH3Stream{
		stream:                 stream,
		byteReader:             quicvarint.NewReader(stream),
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
	_, err = s.stream.Write(frame)
	return err
}

func (s *extenderH3Stream) ReadResponse() (*http.Response, error) {
	decoder := qpack.NewDecoder()
	for num1xx := 0; ; {
		frameType, frameLen, err := s.readFrameHeader()
		if err != nil {
			return nil, err
		}
		if frameType != extenderH3FrameTypeHeaders {
			return nil, fmt.Errorf("http3: expected response HEADERS frame, got type %d", frameType)
		}
		if s.maxResponseHeaderBytes > 0 && frameLen > uint64(s.maxResponseHeaderBytes) {
			return nil, fmt.Errorf("http3: response HEADERS frame too large: %d bytes (max: %d)", frameLen, s.maxResponseHeaderBytes)
		}
		buf := make([]byte, frameLen)
		if _, err := io.ReadFull(s.stream, buf); err != nil {
			return nil, err
		}
		status := 0
		headers := make(http.Header)
		decodeNext := decoder.Decode(buf)
		for {
			hf, err := decodeNext()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("http3: decoding response headers: %w", err)
			}
			if hf.Name == ":status" {
				code, err := strconv.Atoi(hf.Value)
				if err != nil || code < 100 || code > 999 {
					return nil, fmt.Errorf("http3: invalid :status %q", hf.Value)
				}
				status = code
				continue
			}
			if strings.HasPrefix(hf.Name, ":") {
				continue
			}
			headers.Add(hf.Name, hf.Value)
		}
		if status == 0 {
			return nil, errors.New("http3: missing :status header in response")
		}
		if 100 <= status && status <= 199 {
			num1xx++
			if num1xx > extenderH3Max1xxResponses {
				return nil, errors.New("http3: too many 1xx informational responses")
			}
			continue
		}
		return &http.Response{
			StatusCode: status,
			Header:     headers,
			Proto:      "HTTP/3.0",
			ProtoMajor: 3,
			ProtoMinor: 0,
		}, nil
	}
}

func (s *extenderH3Stream) readFrameHeader() (uint64, uint64, error) {
	for {
		frameType, err := quicvarint.Read(s.byteReader)
		if err != nil {
			return 0, 0, err
		}
		frameLen, err := quicvarint.Read(s.byteReader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0, 0, io.ErrUnexpectedEOF
			}
			return 0, 0, err
		}
		switch frameType {
		case extenderH3FrameTypeData, extenderH3FrameTypeHeaders:
			return frameType, frameLen, nil
		case 0x2, 0x6, 0x8, 0x9:
			return 0, 0, fmt.Errorf("http3: reserved frame type %d", frameType)
		default:
			if _, err := io.CopyN(io.Discard, s.stream, int64(frameLen)); err != nil {
				return 0, 0, err
			}
		}
	}
}

func (s *extenderH3Stream) Read(b []byte) (int, error) {
	for s.dataRemaining == 0 {
		frameType, frameLen, err := s.readFrameHeader()
		if err != nil {
			return 0, err
		}
		switch frameType {
		case extenderH3FrameTypeData:
			if s.parsedTrailer {
				return 0, errors.New("http3: DATA frame received after trailers")
			}
			if frameLen == 0 {
				continue
			}
			s.dataRemaining = frameLen
		case extenderH3FrameTypeHeaders:
			if s.parsedTrailer {
				return 0, errors.New("http3: additional HEADERS frame received after trailers")
			}
			if s.maxResponseHeaderBytes > 0 && frameLen > uint64(s.maxResponseHeaderBytes) {
				return 0, fmt.Errorf("http3: trailer HEADERS frame too large: %d bytes", frameLen)
			}
			if _, err := io.CopyN(io.Discard, s.stream, int64(frameLen)); err != nil {
				return 0, err
			}
			s.parsedTrailer = true
			return 0, io.EOF
		}
	}
	if len(b) == 0 {
		return 0, nil
	}
	if uint64(len(b)) > s.dataRemaining {
		b = b[:s.dataRemaining]
	}
	n, err := s.stream.Read(b)
	s.dataRemaining -= uint64(n)
	if errors.Is(err, io.EOF) && s.dataRemaining > 0 {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func (s *extenderH3Stream) Write(b []byte) (int, error) {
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

func (s *extenderH3Stream) Close() error {
	if s.bytesUnwrittenInFrame > 0 {
		s.stream.CancelWrite(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
		return errors.New("http3: stream reset after a Write failed partway through a DATA frame")
	}
	return s.stream.Close()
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
