package connect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/quic-go/qpack"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/quicvarint"

	"github.com/urnetwork/connect/protocol"
)

// serveExtenderTunnel accepts the request stream, drains the request, sends
// the 200 response with the extender response frame and returns the stream
// wrapped for tunnel reads and writes.
func serveExtenderTunnel(t *testing.T, ctx context.Context, conn *quic.Conn) *extenderH3Stream {
	t.Helper()
	str, err := conn.AcceptStream(ctx)
	if err != nil {
		return nil
	}
	br := quicvarint.NewReader(str)
	for _, want := range []uint64{extenderH3FrameTypeHeaders, extenderH3FrameTypeData} {
		ft, err := quicvarint.Read(br)
		if err != nil || ft != want {
			return nil
		}
		fl, err := quicvarint.Read(br)
		if err != nil {
			return nil
		}
		if _, err := io.CopyN(io.Discard, str, int64(fl)); err != nil {
			return nil
		}
	}
	respHdr := encodeQPACKFields(t,
		qpack.HeaderField{Name: ":status", Value: "200"},
		qpack.HeaderField{Name: "content-type", Value: ExtenderContentType},
	)
	var out []byte
	out = appendH3Frame(out, extenderH3FrameTypeHeaders, respHdr)
	respFrame, err := ExtenderResponseFrame(&protocol.ExtenderResponse{})
	if err != nil {
		return nil
	}
	out = appendH3Frame(out, extenderH3FrameTypeData, respFrame)
	if _, err := str.Write(out); err != nil {
		return nil
	}
	return newExtenderH3Stream(str, ExtenderMaxHeaderByteCount)
}

func TestExtenderH3ClientCloseDeliversAcceptedBytes(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 16*1024)
	type result struct {
		got []byte
		err error
	}
	received := make(chan result, 1)
	release := make(chan struct{})
	port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
		ctrl := writeServerControlSettings(t, conn)
		if ctrl == nil {
			return
		}
		tunnel := serveExtenderTunnel(t, ctx, conn)
		if tunnel == nil {
			return
		}
		// Read only after the client closed, so the bytes are still unsent
		// or unread when Close runs.
		select {
		case <-release:
		case <-ctx.Done():
			return
		}
		got, err := io.ReadAll(tunnel)
		received <- result{got, err}
	})

	conn, _, err := dialLocalTestExtender(port, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if n, err := conn.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("write: n=%d err=%v", n, err)
	}
	// Close the stream only. Closing the conn also closes the QUIC
	// connection, which ends delivery of anything still unsent.
	tunnel, ok := conn.(*streamConn)
	if !ok {
		t.Fatalf("dialed conn is %T", conn)
	}
	defer conn.Close()
	if err := tunnel.stream.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	close(release)
	select {
	case r := <-received:
		if r.err != nil {
			t.Fatalf("peer read ended with %v after %d of %d bytes", r.err, len(r.got), len(payload))
		}
		if !bytes.Equal(r.got, payload) {
			t.Fatalf("peer received %d bytes, want %d identical bytes", len(r.got), len(payload))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("peer did not finish reading")
	}
}

func TestExtenderH3DialRejectsGoawayBeforeSettings(t *testing.T) {
	closed := make(chan error, 1)
	port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
		ctrl, err := conn.OpenUniStream()
		if err != nil {
			return
		}
		var b []byte
		b = quicvarint.Append(b, extenderH3StreamTypeControl)
		_, _ = ctrl.Write(b)
		_ = writeGoawayFrame(ctrl, 4)
		select {
		case <-conn.Context().Done():
			closed <- context.Cause(conn.Context())
		case <-ctx.Done():
		}
	})
	if _, _, err := dialLocalTestExtender(port, 3*time.Second); err == nil {
		t.Fatal("dial succeeded after a control stream without SETTINGS")
	}
	select {
	case cause := <-closed:
		var appErr *quic.ApplicationError
		if !errors.As(cause, &appErr) || appErr.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeMissingSettings) {
			t.Fatalf("connection closed with %v, want H3_MISSING_SETTINGS", cause)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("connection stayed open")
	}
}

func TestExtenderH3ControlStreamCloseAfterResponseIsFatal(t *testing.T) {
	closed := make(chan error, 1)
	port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
		ctrl := writeServerControlSettings(t, conn)
		if ctrl == nil {
			return
		}
		tunnel := serveExtenderTunnel(t, ctx, conn)
		if tunnel == nil {
			return
		}
		// Wait until the client holds the response before closing control.
		if _, err := tunnel.Read(make([]byte, 1)); err != nil {
			return
		}
		_ = ctrl.Close()
		select {
		case <-conn.Context().Done():
			closed <- context.Cause(conn.Context())
		case <-ctx.Done():
		}
	})
	conn, _, err := dialLocalTestExtender(port, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("x")); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("read succeeded after the server closed its control stream")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("read waited for the deadline: %v", err)
	}
	select {
	case cause := <-closed:
		var appErr *quic.ApplicationError
		if !errors.As(cause, &appErr) || appErr.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeClosedCriticalStream) {
			t.Fatalf("connection closed with %v, want H3_CLOSED_CRITICAL_STREAM", cause)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("connection stayed open")
	}
}

func TestExtenderH3ResponseTransitionReturnsRecordedAbort(t *testing.T) {
	abort := errors.New("recorded abort")
	w := &extenderH3ControlWatcher{abortErr: abort}
	if err := w.markResponseReceived(); !errors.Is(err, abort) {
		t.Fatalf("got %v, want the recorded abort", err)
	}
	if w.responseGot {
		t.Fatal("response recorded after an abort")
	}
	w = &extenderH3ControlWatcher{}
	if err := w.markResponseReceived(); err != nil || !w.responseGot {
		t.Fatalf("got %v responseGot=%v, want nil and true", err, w.responseGot)
	}
}
