package connect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/quic-go/qpack"
	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/quicvarint"
)

type h3TestTimeoutError struct{}

func (h3TestTimeoutError) Error() string   { return "i/o timeout" }
func (h3TestTimeoutError) Timeout() bool   { return true }
func (h3TestTimeoutError) Temporary() bool { return true }
func (h3TestTimeoutError) Unwrap() error   { return os.ErrDeadlineExceeded }

var _ net.Error = h3TestTimeoutError{}

type deadlineInjectStream struct {
	data       []byte
	pos        int
	timeoutAt  int
	timedOut   bool
	everyByte  bool
	nextIsTime bool
}

func (s *deadlineInjectStream) Read(b []byte) (int, error) {
	if s.everyByte {
		if s.nextIsTime {
			s.nextIsTime = false
			return 0, h3TestTimeoutError{}
		}
		if s.pos >= len(s.data) {
			return 0, io.EOF
		}
		if len(b) == 0 {
			return 0, nil
		}
		b[0] = s.data[s.pos]
		s.pos++
		s.nextIsTime = true
		return 1, nil
	}
	if !s.timedOut && s.pos >= s.timeoutAt {
		s.timedOut = true
		return 0, h3TestTimeoutError{}
	}
	if s.pos >= len(s.data) {
		return 0, io.EOF
	}
	limit := len(s.data) - s.pos
	if !s.timedOut && s.pos+limit > s.timeoutAt {
		limit = s.timeoutAt - s.pos
	}
	if limit > len(b) {
		limit = len(b)
	}
	n := copy(b[:limit], s.data[s.pos:s.pos+limit])
	s.pos += n
	if !s.timedOut && s.pos >= s.timeoutAt && n < len(b) {
		s.timedOut = true
		return n, h3TestTimeoutError{}
	}
	return n, nil
}

func (s *deadlineInjectStream) Write(b []byte) (int, error)      { return len(b), nil }
func (s *deadlineInjectStream) Close() error                     { return nil }
func (s *deadlineInjectStream) StreamID() quic.StreamID          { return 0 }
func (s *deadlineInjectStream) Context() context.Context         { return context.Background() }
func (s *deadlineInjectStream) CancelRead(quic.StreamErrorCode)  {}
func (s *deadlineInjectStream) CancelWrite(quic.StreamErrorCode) {}
func (s *deadlineInjectStream) SetDeadline(time.Time) error      { return nil }
func (s *deadlineInjectStream) SetReadDeadline(time.Time) error  { return nil }
func (s *deadlineInjectStream) SetWriteDeadline(time.Time) error { return nil }

func encodeQPACKFields(t *testing.T, fields ...qpack.HeaderField) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := qpack.NewEncoder(&buf)
	for _, f := range fields {
		if err := enc.WriteField(f); err != nil {
			t.Fatalf("encode QPACK field %+v: %v", f, err)
		}
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("close QPACK encoder: %v", err)
	}
	return buf.Bytes()
}

func appendH3Frame(dst []byte, frameType uint64, payload []byte) []byte {
	dst = quicvarint.Append(dst, frameType)
	dst = quicvarint.Append(dst, uint64(len(payload)))
	return append(dst, payload...)
}

func TestExtenderH3StreamReadDeadlineResumesEveryByteBoundary(t *testing.T) {
	unknown1 := bytes.Repeat([]byte("u"), 70) // 2-byte type (0x42), 2-byte len (70)
	respHeaders := encodeQPACKFields(t,
		qpack.HeaderField{Name: ":status", Value: "200"},
		qpack.HeaderField{Name: "content-type", Value: ExtenderContentType},
		qpack.HeaderField{Name: "x-test", Value: "deadline-ok"},
	)
	unknown2 := bytes.Repeat([]byte("v"), 68)
	dataPayload := bytes.Repeat([]byte("0123456789"), 7) // 70 bytes, 2-byte len
	trailerHeaders := encodeQPACKFields(t,
		qpack.HeaderField{Name: "x-trailer", Value: "done"},
	)

	var wire []byte
	wire = appendH3Frame(wire, 0x42, unknown1)
	wire = appendH3Frame(wire, extenderH3FrameTypeHeaders, respHeaders)
	wire = appendH3Frame(wire, 0x43, unknown2)
	wire = appendH3Frame(wire, extenderH3FrameTypeData, dataPayload)
	wire = appendH3Frame(wire, extenderH3FrameTypeHeaders, trailerHeaders)

	runOnce := func(t *testing.T, raw *deadlineInjectStream) {
		t.Helper()
		s := newExtenderH3Stream(raw, ExtenderMaxHeaderByteCount)

		var respStatus int
		var respHeader string
		for {
			resp, err := s.ReadResponse()
			if errors.Is(err, os.ErrDeadlineExceeded) {
				continue
			}
			if err != nil {
				t.Fatalf("ReadResponse failed: %v", err)
			}
			respStatus = resp.StatusCode
			respHeader = resp.Header.Get("X-Test")
			break
		}
		if respStatus != 200 || respHeader != "deadline-ok" {
			t.Fatalf("unexpected response: status=%d x-test=%q", respStatus, respHeader)
		}

		var got bytes.Buffer
		buf := make([]byte, 16)
		for {
			n, err := s.Read(buf)
			if n > 0 {
				got.Write(buf[:n])
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				continue
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Read failed: %v (got %d bytes so far)", err, got.Len())
			}
		}
		if !bytes.Equal(got.Bytes(), dataPayload) {
			t.Fatalf("DATA mismatch: got %q want %q", got.Bytes(), dataPayload)
		}
	}

	for cut := 1; cut < len(wire); cut++ {
		raw := &deadlineInjectStream{
			data:      wire,
			timeoutAt: cut,
		}
		runOnce(t, raw)
	}

	// Also inject a timeout before every single byte.
	runOnce(t, &deadlineInjectStream{
		data:       wire,
		everyByte:  true,
		nextIsTime: true,
	})
}
