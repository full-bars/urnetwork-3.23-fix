package connect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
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

type fragmentedH3Stream struct{ *deadlineInjectStream }

func (s *fragmentedH3Stream) Read(b []byte) (int, error) {
	if len(b) > 7 {
		b = b[:7]
	}
	return s.deadlineInjectStream.Read(b)
}

func TestExtenderH3UnknownFrameBoundedSkip(t *testing.T) {
	t.Run("fragmented 1 MiB", func(t *testing.T) {
		wire := appendH3Frame(nil, 0x42, make([]byte, 1<<20))
		wire = appendH3Frame(wire, extenderH3FrameTypeHeaders, encodeQPACKFields(t, qpack.HeaderField{Name: ":status", Value: "200"}))
		raw := &fragmentedH3Stream{&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}}
		resp, err := newExtenderH3Stream(raw, ExtenderMaxHeaderByteCount).ReadResponse()
		if err != nil {
			t.Fatalf("skip unknown frame: %v", err)
		}
		if resp.StatusCode != 200 {
			t.Fatalf("status = %d", resp.StatusCode)
		}
	})
	t.Run("over 16 MiB", func(t *testing.T) {
		wire := quicvarint.Append(nil, 0x42)
		wire = quicvarint.Append(wire, (16<<20)+1)
		raw := &deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}
		if _, err := newExtenderH3Stream(raw, ExtenderMaxHeaderByteCount).ReadResponse(); err == nil {
			t.Fatal("expected oversized frame error")
		}
	})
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

type raceCheckRawStream struct {
	mu            sync.Mutex
	readData      []byte
	readPos       int
	blockRead     bool
	blockWrite    bool
	readEntered   chan struct{}
	readOnce      sync.Once
	writeEntered  chan struct{}
	writeOnce     sync.Once
	unblockCh     chan struct{}
	unblockOnce   sync.Once
	inWrite       atomic.Int32
	concurrentErr atomic.Bool
	canceledRead  atomic.Bool
	canceledWrite atomic.Bool
	ctx           context.Context
	cancel        context.CancelFunc
}

func newRaceCheckRawStream(readData []byte, blockRead, blockWrite bool) *raceCheckRawStream {
	ctx, cancel := context.WithCancel(context.Background())
	return &raceCheckRawStream{
		readData:     readData,
		blockRead:    blockRead,
		blockWrite:   blockWrite,
		readEntered:  make(chan struct{}),
		writeEntered: make(chan struct{}),
		unblockCh:    make(chan struct{}),
		ctx:          ctx,
		cancel:       cancel,
	}
}

func (s *raceCheckRawStream) unblock() {
	s.unblockOnce.Do(func() {
		close(s.unblockCh)
		s.cancel()
	})
}

func (s *raceCheckRawStream) Read(b []byte) (int, error) {
	if s.blockRead {
		s.readOnce.Do(func() { close(s.readEntered) })
		<-s.unblockCh
		return 0, net.ErrClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readPos >= len(s.readData) {
		return 0, io.EOF
	}
	if len(b) > 4 {
		b = b[:4]
	}
	n := copy(b, s.readData[s.readPos:])
	s.readPos += n
	return n, nil
}

func (s *raceCheckRawStream) Write(b []byte) (int, error) {
	s.inWrite.Add(1)
	defer s.inWrite.Add(-1)
	if s.blockWrite {
		s.writeOnce.Do(func() { close(s.writeEntered) })
		<-s.unblockCh
		return 0, net.ErrClosed
	}
	// Return partial write to exercise bytesUnwrittenInFrame mutation.
	if len(b) > 2 {
		return 2, h3TestTimeoutError{}
	}
	return len(b), nil
}

func (s *raceCheckRawStream) Close() error {
	if s.inWrite.Load() > 0 {
		s.concurrentErr.Store(true)
	}
	s.unblock()
	return nil
}

func (s *raceCheckRawStream) StreamID() quic.StreamID  { return 0 }
func (s *raceCheckRawStream) Context() context.Context { return s.ctx }
func (s *raceCheckRawStream) CancelRead(quic.StreamErrorCode) {
	s.canceledRead.Store(true)
	s.unblock()
}
func (s *raceCheckRawStream) CancelWrite(quic.StreamErrorCode) {
	s.canceledWrite.Store(true)
	s.unblock()
}
func (s *raceCheckRawStream) SetDeadline(t time.Time) error {
	if !t.IsZero() && !t.After(time.Now()) {
		s.unblock()
	}
	return nil
}
func (s *raceCheckRawStream) SetReadDeadline(t time.Time) error {
	if !t.IsZero() && !t.After(time.Now()) {
		s.unblock()
	}
	return nil
}
func (s *raceCheckRawStream) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() && !t.After(time.Now()) {
		s.unblock()
	}
	return nil
}

func TestExtenderH3StreamConcurrentReadAndCloseRace(t *testing.T) {
	payload := bytes.Repeat([]byte("abcdefgh"), 16)
	var wire []byte
	for i := 0; i < 8; i++ {
		wire = appendH3Frame(wire, extenderH3FrameTypeData, payload)
	}
	for iter := 0; iter < 100; iter++ {
		raw := newRaceCheckRawStream(wire, false, false)
		s := newExtenderH3Stream(raw, ExtenderMaxHeaderByteCount)
		var wg sync.WaitGroup
		wg.Add(3)
		for r := 0; r < 2; r++ {
			go func() {
				defer wg.Done()
				buf := make([]byte, 13)
				for {
					_, err := s.Read(buf)
					if err != nil {
						return
					}
				}
			}()
		}
		go func() {
			defer wg.Done()
			_ = s.Close()
		}()
		wg.Wait()
	}
}

func TestExtenderH3StreamConcurrentWriteAndCloseRace(t *testing.T) {
	data := bytes.Repeat([]byte("w"), 64)
	for iter := 0; iter < 100; iter++ {
		raw := newRaceCheckRawStream(nil, false, false)
		s := newExtenderH3Stream(raw, ExtenderMaxHeaderByteCount)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				_, err := s.Write(data)
				if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			_ = s.Close()
		}()
		wg.Wait()
		if raw.concurrentErr.Load() {
			t.Fatalf("iter %d: raw Close called concurrently with raw Write", iter)
		}
	}
}

func TestExtenderH3StreamCloseInterruptsBlockedIO(t *testing.T) {
	raw := newRaceCheckRawStream(nil, true, true)
	s := newExtenderH3Stream(raw, ExtenderMaxHeaderByteCount)

	readDone := make(chan error, 1)
	writeDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		_, err := s.Read(buf)
		readDone <- err
	}()
	go func() {
		_, err := s.Write([]byte("blocked"))
		writeDone <- err
	}()

	select {
	case <-raw.readEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Read did not enter fake stream")
	}
	select {
	case <-raw.writeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Write did not enter fake stream")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("expected Read error after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read did not unblock on Close")
	}
	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("expected Write error after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Write did not unblock on Close")
	}
	if raw.concurrentErr.Load() {
		t.Fatal("raw Close called concurrently with blocked raw Write")
	}
	if !raw.canceledRead.Load() || !raw.canceledWrite.Load() {
		t.Fatalf("expected CancelRead and CancelWrite on Close, got read=%v write=%v", raw.canceledRead.Load(), raw.canceledWrite.Load())
	}
}

type partialWriteRawStream struct {
	limit         int
	closed        atomic.Bool
	canceledRead  atomic.Bool
	canceledWrite atomic.Bool
}

func (s *partialWriteRawStream) Read([]byte) (int, error) { return 0, io.EOF }
func (s *partialWriteRawStream) Write(b []byte) (int, error) {
	if s.limit > 0 && len(b) > s.limit {
		n := s.limit
		s.limit = 0
		return n, h3TestTimeoutError{}
	}
	return len(b), nil
}
func (s *partialWriteRawStream) Close() error {
	s.closed.Store(true)
	return nil
}
func (s *partialWriteRawStream) StreamID() quic.StreamID          { return 0 }
func (s *partialWriteRawStream) Context() context.Context         { return context.Background() }
func (s *partialWriteRawStream) CancelRead(quic.StreamErrorCode)  { s.canceledRead.Store(true) }
func (s *partialWriteRawStream) CancelWrite(quic.StreamErrorCode) { s.canceledWrite.Store(true) }
func (s *partialWriteRawStream) SetDeadline(time.Time) error      { return nil }
func (s *partialWriteRawStream) SetReadDeadline(time.Time) error  { return nil }
func (s *partialWriteRawStream) SetWriteDeadline(time.Time) error { return nil }

func TestExtenderH3StreamCloseResetsAfterIncompleteDataWrite(t *testing.T) {
	t.Run("incomplete payload resets on close", func(t *testing.T) {
		raw := &partialWriteRawStream{limit: 3}
		s := newExtenderH3Stream(raw, ExtenderMaxHeaderByteCount)
		// Frame header is 2 bytes (type=0, len=10), so it succeeds; payload
		// write returns (3, timeout) leaving 7 bytes unwritten in the frame.
		n, err := s.Write(bytes.Repeat([]byte("a"), 10))
		if n != 3 || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("got n=%d err=%v, want n=3 timeout", n, err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if !raw.canceledWrite.Load() {
			t.Fatal("expected CancelWrite after incomplete DATA payload write")
		}
		if raw.closed.Load() {
			t.Fatal("Close sent FIN after incomplete DATA payload write")
		}
	})

	t.Run("incomplete frame header resets on close", func(t *testing.T) {
		raw := &partialWriteRawStream{limit: 1}
		s := newExtenderH3Stream(raw, ExtenderMaxHeaderByteCount)
		// Frame header is 2 bytes (type=0, len=10), so only 1 header byte writes.
		n, err := s.Write(bytes.Repeat([]byte("a"), 10))
		if n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("got n=%d err=%v, want n=0 timeout", n, err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if !raw.canceledWrite.Load() {
			t.Fatal("expected CancelWrite after incomplete DATA frame header write")
		}
		if raw.closed.Load() {
			t.Fatal("Close sent FIN after incomplete DATA frame header write")
		}
	})

	t.Run("completed retry sends FIN on close", func(t *testing.T) {
		raw := &partialWriteRawStream{limit: 3}
		s := newExtenderH3Stream(raw, ExtenderMaxHeaderByteCount)
		payload := bytes.Repeat([]byte("a"), 10)
		n, err := s.Write(payload)
		if n != 3 || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("first write: got n=%d err=%v, want n=3 timeout", n, err)
		}
		m, err := s.Write(payload[n:])
		if err != nil || m != len(payload)-n {
			t.Fatalf("retry write: got m=%d err=%v", m, err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if !raw.closed.Load() {
			t.Fatal("expected FIN after retry finished DATA frame")
		}
		if raw.canceledWrite.Load() {
			t.Fatal("unexpected CancelWrite after completed DATA frame")
		}
	})
}

func TestExtenderH3ResponseParserStrictness(t *testing.T) {
	validResp := func() []byte {
		return appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: ":status", Value: "200"},
		))
	}

	cases := []struct {
		name     string
		maxBytes int
		wire     []byte
		wantErr  bool
	}{
		{
			name:     "decoded field section exceeds limit despite small compressed size",
			maxBytes: 64,
			// Static table references compress to ~3 bytes, but decoded size is
			// (7+3+32) + (12+24+32) > 64 bytes.
			wire: appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
				qpack.HeaderField{Name: ":status", Value: "200"},
				qpack.HeaderField{Name: "content-type", Value: "application/octet-stream"},
			)),
			wantErr: true,
		},
		{
			name:     "reject SETTINGS on request stream",
			maxBytes: 1024,
			wire:     append(appendH3Frame(nil, 0x4, nil), validResp()...),
			wantErr:  true,
		},
		{
			name:     "reject GOAWAY on request stream",
			maxBytes: 1024,
			wire:     append(appendH3Frame(nil, 0x7, []byte{0}), validResp()...),
			wantErr:  true,
		},
		{
			name:     "reject CANCEL_PUSH on request stream",
			maxBytes: 1024,
			wire:     append(appendH3Frame(nil, 0x3, []byte{0}), validResp()...),
			wantErr:  true,
		},
		{
			name:     "reject PUSH_PROMISE on request stream",
			maxBytes: 1024,
			wire:     append(appendH3Frame(nil, 0x5, []byte{0}), validResp()...),
			wantErr:  true,
		},
		{
			name:     "reject MAX_PUSH_ID on request stream",
			maxBytes: 1024,
			wire:     append(appendH3Frame(nil, 0xd, []byte{0}), validResp()...),
			wantErr:  true,
		},
		{
			name:     "reject oversized unknown frame skip",
			maxBytes: 1024,
			wire: func() []byte {
				var b []byte
				b = quicvarint.Append(b, 0x42)
				b = quicvarint.Append(b, (16<<20)+1)
				return b
			}(),
			wantErr: true,
		},
		{
			name:     "reject 101 Switching Protocols",
			maxBytes: 1024,
			wire: append(
				appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
					qpack.HeaderField{Name: ":status", Value: "101"},
				)),
				validResp()...,
			),
			wantErr: true,
		},
		{
			name:     "reject duplicate :status",
			maxBytes: 1024,
			wire: appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
				qpack.HeaderField{Name: ":status", Value: "200"},
				qpack.HeaderField{Name: ":status", Value: "200"},
			)),
			wantErr: true,
		},
		{
			name:     "reject missing :status",
			maxBytes: 1024,
			wire: appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
				qpack.HeaderField{Name: "content-type", Value: ExtenderContentType},
			)),
			wantErr: true,
		},
		{
			name:     "reject :status after regular header",
			maxBytes: 1024,
			wire: appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
				qpack.HeaderField{Name: "content-type", Value: ExtenderContentType},
				qpack.HeaderField{Name: ":status", Value: "200"},
			)),
			wantErr: true,
		},
		{
			name:     "reject unknown pseudo-header in response",
			maxBytes: 1024,
			wire: appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
				qpack.HeaderField{Name: ":status", Value: "200"},
				qpack.HeaderField{Name: ":path", Value: "/"},
			)),
			wantErr: true,
		},
		{
			name:     "accept valid 103 interim followed by 200",
			maxBytes: 1024,
			wire: append(
				appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
					qpack.HeaderField{Name: ":status", Value: "103"},
				)),
				validResp()...,
			),
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := &deadlineInjectStream{data: tc.wire, timeoutAt: len(tc.wire) + 1}
			s := newExtenderH3Stream(raw, tc.maxBytes)
			resp, err := s.ReadResponse()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got status=%d headers=%v", resp.StatusCode, resp.Header)
				}
				if errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("expected explicit protocol error, got unexpected EOF: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.StatusCode != 200 {
				t.Fatalf("got status %d, want 200", resp.StatusCode)
			}
		})
	}
}

func TestExtenderH3ResponseContentLengthValidationAndEnforcement(t *testing.T) {
	t.Run("reject conflicting Content-Length headers", func(t *testing.T) {
		wire := appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: ":status", Value: "200"},
			qpack.HeaderField{Name: "content-length", Value: "4"},
			qpack.HeaderField{Name: "content-length", Value: "5"},
		))
		s := newExtenderH3Stream(&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}, ExtenderMaxHeaderByteCount)
		if _, err := s.ReadResponse(); err == nil {
			t.Fatal("expected error for conflicting Content-Length headers")
		}
	})

	t.Run("reject malformed Content-Length header", func(t *testing.T) {
		for _, bad := range []string{"", "-1", "+4", "abc"} {
			wire := appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
				qpack.HeaderField{Name: ":status", Value: "200"},
				qpack.HeaderField{Name: "content-length", Value: bad},
			))
			s := newExtenderH3Stream(&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}, ExtenderMaxHeaderByteCount)
			if _, err := s.ReadResponse(); err == nil {
				t.Fatalf("expected error for malformed Content-Length %q", bad)
			}
		}
	})

	t.Run("normalize identical duplicate Content-Length headers", func(t *testing.T) {
		wire := appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: ":status", Value: "200"},
			qpack.HeaderField{Name: "content-length", Value: " 4 "},
			qpack.HeaderField{Name: "content-length", Value: "4"},
		))
		wire = appendH3Frame(wire, extenderH3FrameTypeData, []byte("abcd"))
		s := newExtenderH3Stream(&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}, ExtenderMaxHeaderByteCount)
		resp, err := s.ReadResponse()
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		if got := resp.Header.Values("Content-Length"); len(got) != 1 || got[0] != "4" {
			t.Fatalf("got Content-Length values %v, want [4]", got)
		}
		if resp.ContentLength != 4 {
			t.Fatalf("got resp.ContentLength=%d, want 4", resp.ContentLength)
		}
		got, err := io.ReadAll(s)
		if err != nil || string(got) != "abcd" {
			t.Fatalf("ReadAll: got %q err=%v", got, err)
		}
	})

	t.Run("reject DATA beyond Content-Length 0 before exposing bytes", func(t *testing.T) {
		wire := appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: ":status", Value: "200"},
			qpack.HeaderField{Name: "content-length", Value: "0"},
		))
		wire = appendH3Frame(wire, extenderH3FrameTypeData, []byte{0, 0, 0, 0})
		s := newExtenderH3Stream(&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}, ExtenderMaxHeaderByteCount)
		if _, err := s.ReadResponse(); err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		buf := make([]byte, 8)
		n, err := s.Read(buf)
		if err == nil || err == io.EOF || n != 0 {
			t.Fatalf("expected a framing error with 0 bytes exposed, got n=%d err=%v", n, err)
		}
	})

	t.Run("reject premature EOF before declared Content-Length", func(t *testing.T) {
		wire := appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: ":status", Value: "200"},
			qpack.HeaderField{Name: "content-length", Value: "10"},
		))
		wire = appendH3Frame(wire, extenderH3FrameTypeData, []byte("short"))
		s := newExtenderH3Stream(&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}, ExtenderMaxHeaderByteCount)
		if _, err := s.ReadResponse(); err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		if _, err := io.ReadAll(s); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected io.ErrUnexpectedEOF for truncated body, got %v", err)
		}
	})

	t.Run("omitted Content-Length streams unbounded DATA", func(t *testing.T) {
		wire := appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: ":status", Value: "200"},
		))
		wire = appendH3Frame(wire, extenderH3FrameTypeData, []byte("part1"))
		wire = appendH3Frame(wire, extenderH3FrameTypeData, []byte("part2"))
		s := newExtenderH3Stream(&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}, ExtenderMaxHeaderByteCount)
		resp, err := s.ReadResponse()
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		if resp.ContentLength != -1 {
			t.Fatalf("got resp.ContentLength=%d, want -1", resp.ContentLength)
		}
		got, err := io.ReadAll(s)
		if err != nil || string(got) != "part1part2" {
			t.Fatalf("ReadAll: got %q err=%v", got, err)
		}
	})
}

func TestExtenderH3TrailerValidationAndPostTrailerFrames(t *testing.T) {
	okHead := func() []byte {
		var w []byte
		w = appendH3Frame(w, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: ":status", Value: "200"},
		))
		w = appendH3Frame(w, extenderH3FrameTypeData, []byte("body"))
		return w
	}

	t.Run("reject pseudo-header in trailers", func(t *testing.T) {
		wire := appendH3Frame(okHead(), extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: ":status", Value: "200"},
		))
		s := newExtenderH3Stream(&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}, ExtenderMaxHeaderByteCount)
		if _, err := s.ReadResponse(); err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		if _, err := io.ReadAll(s); err == nil {
			t.Fatal("expected error for pseudo-header in trailers")
		}
	})

	t.Run("reject uppercase header name in trailers", func(t *testing.T) {
		wire := appendH3Frame(okHead(), extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: "X-Upper", Value: "bad"},
		))
		s := newExtenderH3Stream(&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}, ExtenderMaxHeaderByteCount)
		if _, err := s.ReadResponse(); err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		if _, err := io.ReadAll(s); err == nil {
			t.Fatal("expected error for uppercase trailer header name")
		}
	})

	t.Run("reject decoded trailer size exceeding limit", func(t *testing.T) {
		wire := appendH3Frame(okHead(), extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: "content-type", Value: "application/octet-stream"},
			qpack.HeaderField{Name: "x-trailer", Value: "overflow"},
		))
		s := newExtenderH3Stream(&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}, 64)
		if _, err := s.ReadResponse(); err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		if _, err := io.ReadAll(s); err == nil {
			t.Fatal("expected error for decoded trailer exceeding maxResponseHeaderBytes")
		}
	})

	t.Run("reject DATA after valid trailers on ReadAll", func(t *testing.T) {
		wire := appendH3Frame(okHead(), extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: "x-trailer", Value: "done"},
		))
		wire = appendH3Frame(wire, extenderH3FrameTypeData, []byte("trailing-data"))
		s := newExtenderH3Stream(&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}, ExtenderMaxHeaderByteCount)
		if _, err := s.ReadResponse(); err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		if _, err := io.ReadAll(s); err == nil {
			t.Fatal("expected error for DATA frame after trailers")
		}
	})

	t.Run("reject second HEADERS after valid trailers on ReadAll", func(t *testing.T) {
		trailer := encodeQPACKFields(t, qpack.HeaderField{Name: "x-trailer", Value: "done"})
		wire := appendH3Frame(okHead(), extenderH3FrameTypeHeaders, trailer)
		wire = appendH3Frame(wire, extenderH3FrameTypeHeaders, trailer)
		s := newExtenderH3Stream(&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}, ExtenderMaxHeaderByteCount)
		if _, err := s.ReadResponse(); err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		if _, err := io.ReadAll(s); err == nil {
			t.Fatal("expected error for second HEADERS frame after trailers")
		}
	})

	t.Run("skip unknown extension frame after valid trailers", func(t *testing.T) {
		wire := appendH3Frame(okHead(), extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: "x-trailer", Value: "done"},
		))
		wire = appendH3Frame(wire, 0x42, []byte("ext"))
		s := newExtenderH3Stream(&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}, ExtenderMaxHeaderByteCount)
		if _, err := s.ReadResponse(); err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		got, err := io.ReadAll(s)
		if err != nil || string(got) != "body" {
			t.Fatalf("ReadAll: got %q err=%v", got, err)
		}
	})
}

type fragmentedFuzzStream struct {
	data      []byte
	pos       int
	chunkSize int
	timeoutAt int
	timedOut  bool
	readCalls int
}

func (s *fragmentedFuzzStream) Read(b []byte) (int, error) {
	s.readCalls++
	if !s.timedOut && s.timeoutAt > 0 && s.pos >= s.timeoutAt {
		s.timedOut = true
		return 0, h3TestTimeoutError{}
	}
	if s.pos >= len(s.data) {
		return 0, io.EOF
	}
	limit := len(s.data) - s.pos
	if limit > s.chunkSize {
		limit = s.chunkSize
	}
	if !s.timedOut && s.timeoutAt > 0 && s.pos+limit > s.timeoutAt {
		limit = s.timeoutAt - s.pos
	}
	if limit > len(b) {
		limit = len(b)
	}
	n := copy(b[:limit], s.data[s.pos:s.pos+limit])
	s.pos += n
	return n, nil
}

func (s *fragmentedFuzzStream) Write(b []byte) (int, error)      { return len(b), nil }
func (s *fragmentedFuzzStream) Close() error                     { return nil }
func (s *fragmentedFuzzStream) StreamID() quic.StreamID          { return 0 }
func (s *fragmentedFuzzStream) Context() context.Context         { return context.Background() }
func (s *fragmentedFuzzStream) CancelRead(quic.StreamErrorCode)  {}
func (s *fragmentedFuzzStream) CancelWrite(quic.StreamErrorCode) {}
func (s *fragmentedFuzzStream) SetDeadline(time.Time) error      { return nil }
func (s *fragmentedFuzzStream) SetReadDeadline(time.Time) error  { return nil }
func (s *fragmentedFuzzStream) SetWriteDeadline(time.Time) error { return nil }

func FuzzExtenderH3ResponseParser(f *testing.F) {
	var okWire []byte
	var hdrBuf bytes.Buffer
	enc := qpack.NewEncoder(&hdrBuf)
	_ = enc.WriteField(qpack.HeaderField{Name: ":status", Value: "200"})
	_ = enc.WriteField(qpack.HeaderField{Name: "content-type", Value: ExtenderContentType})
	_ = enc.Close()
	okWire = appendH3Frame(okWire, 0x42, []byte("ext"))
	okWire = appendH3Frame(okWire, extenderH3FrameTypeHeaders, hdrBuf.Bytes())
	okWire = appendH3Frame(okWire, extenderH3FrameTypeData, []byte("hello tunnel"))
	okWire = appendH3Frame(okWire, extenderH3FrameTypeHeaders, nil)

	f.Add(okWire, uint8(1), uint8(3))
	f.Add(okWire, uint8(5), uint8(0))
	f.Add(appendH3Frame(nil, 0x4, []byte{0}), uint8(2), uint8(1))
	f.Add([]byte{0x01, 0x02, 0x00, 0x00}, uint8(1), uint8(2))

	f.Fuzz(func(t *testing.T, data []byte, frag uint8, timeoutByte uint8) {
		if len(data) > 4096 {
			data = data[:4096]
		}
		chunk := int(frag%16) + 1
		timeoutAt := 0
		if len(data) > 0 && timeoutByte > 0 {
			timeoutAt = int(timeoutByte) % len(data)
		}
		raw := &fragmentedFuzzStream{
			data:      data,
			chunkSize: chunk,
			timeoutAt: timeoutAt,
		}
		s := newExtenderH3Stream(raw, ExtenderMaxHeaderByteCount)

		var respStatus int
		for tries := 0; tries < 4; tries++ {
			resp, err := s.ReadResponse()
			if errors.Is(err, os.ErrDeadlineExceeded) {
				continue
			}
			if err != nil {
				return
			}
			if resp == nil {
				t.Fatal("ReadResponse returned nil response with nil error")
			}
			if resp.StatusCode < 200 || resp.StatusCode > 999 {
				t.Fatalf("unexpected final status code %d", resp.StatusCode)
			}
			respStatus = resp.StatusCode
			break
		}
		if respStatus == 0 {
			return
		}

		buf := make([]byte, 32)
		total := 0
		maxSteps := len(data) + 16
		for step := 0; step < maxSteps; step++ {
			n, err := s.Read(buf)
			total += n
			if total > len(data) {
				t.Fatalf("read %d payload bytes from %d-byte input", total, len(data))
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				continue
			}
			if err != nil {
				return
			}
		}
	})
}

// eofWithLastReadStream returns the final bytes of the wire together with
// io.EOF in one call, as quic-go can when a FIN arrives with the last data.
type eofWithLastReadStream struct {
	*deadlineInjectStream
}

func (s *eofWithLastReadStream) Read(b []byte) (int, error) {
	n, err := s.deadlineInjectStream.Read(b)
	if err == nil && s.deadlineInjectStream.pos >= len(s.deadlineInjectStream.data) {
		return n, io.EOF
	}
	return n, err
}

func TestExtenderH3ContentLengthCheckedWhenLastDataReadReturnsEOF(t *testing.T) {
	read := func(t *testing.T, declared string) ([]byte, error) {
		t.Helper()
		wire := appendH3Frame(nil, extenderH3FrameTypeHeaders, encodeQPACKFields(t,
			qpack.HeaderField{Name: ":status", Value: "200"},
			qpack.HeaderField{Name: "content-length", Value: declared},
		))
		wire = appendH3Frame(wire, extenderH3FrameTypeData, []byte("short"))
		s := newExtenderH3Stream(&eofWithLastReadStream{&deadlineInjectStream{data: wire, timeoutAt: len(wire) + 1}}, ExtenderMaxHeaderByteCount)
		if _, err := s.ReadResponse(); err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		return io.ReadAll(s)
	}
	t.Run("short body is an unexpected EOF", func(t *testing.T) {
		got, err := read(t, "10")
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("ReadAll = %q, %v, want io.ErrUnexpectedEOF", got, err)
		}
	})
	t.Run("complete body ends normally", func(t *testing.T) {
		got, err := read(t, "5")
		if err != nil || string(got) != "short" {
			t.Fatalf("ReadAll = %q, %v, want short and nil", got, err)
		}
	})
}
