package connect

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math/big"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/quic-go/qpack"
	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/quicvarint"

	"github.com/urnetwork/connect/protocol"
)

func TestExtenderH3RetryMarkerIsNotExported(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "net_extender_h3_stream.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(f, func(node ast.Node) bool {
		if id, ok := node.(*ast.Ident); ok && id.Name == "ErrExtenderH3Retryable" {
			t.Error("unused retry marker must not be exported")
		}
		return true
	})
}

func newTestH3TLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "front.example"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"front.example"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
		}},
		NextProtos: []string{http3.NextProtoH3},
	}
}

func startRawQuicH3Server(t *testing.T, onConn func(context.Context, *quic.Conn)) int {
	t.Helper()
	return startRawQuicH3ServerWithConfig(t, &quic.Config{}, onConn)
}

func startRawQuicH3ServerWithConfig(t *testing.T, quicCfg *quic.Config, onConn func(context.Context, *quic.Conn)) int {
	t.Helper()
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	tr := &quic.Transport{Conn: udpConn}
	ln, err := tr.Listen(newTestH3TLSConfig(t), quicCfg)
	if err != nil {
		tr.Close()
		udpConn.Close()
		t.Fatalf("quic listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		ln.Close()
		tr.Close()
		udpConn.Close()
	})
	go func() {
		for {
			conn, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			go onConn(ctx, conn)
		}
	}()
	return udpConn.LocalAddr().(*net.UDPAddr).Port
}

func writeServerControlSettings(t *testing.T, conn *quic.Conn) *quic.SendStream {
	t.Helper()
	ctrl, err := conn.OpenUniStream()
	if err != nil {
		return nil
	}
	var b []byte
	b = quicvarint.Append(b, extenderH3StreamTypeControl)
	b = quicvarint.Append(b, extenderH3FrameTypeSettings)
	b = quicvarint.Append(b, 0)
	_, _ = ctrl.Write(b)
	return ctrl
}

func writeGoawayFrame(ctrl *quic.SendStream, cutoff uint64) error {
	var payload []byte
	payload = quicvarint.Append(payload, cutoff)
	var b []byte
	b = quicvarint.Append(b, 0x7) // GOAWAY
	b = quicvarint.Append(b, uint64(len(payload)))
	b = append(b, payload...)
	_, err := ctrl.Write(b)
	return err
}

func dialLocalTestExtender(port int, timeout time.Duration) (net.Conn, *protocol.ExtenderResponse, error) {
	cfg := &ExtenderConfig{
		Profile: ExtenderProfile{
			ConnectMode: ExtenderConnectModeQuic,
			Port:        port,
			ServerName:  "front.example",
		},
		Ip:     netip.MustParseAddr("127.0.0.1"),
		Secret: "test-secret",
	}
	settings := DefaultConnectSettings()
	settings.ConnectTimeout = timeout
	ctx, cancel := context.WithTimeout(context.Background(), timeout+2*time.Second)
	defer cancel()
	return DialExtender(ctx, settings, cfg, &ExtenderDial{
		DestinationHost: "dest.example",
		DestinationPort: 443,
	})
}

func TestExtenderH3DialFailsPromptlyOnGoawayCutoffZero(t *testing.T) {
	port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
		ctrl := writeServerControlSettings(t, conn)
		if ctrl == nil {
			return
		}
		// Accept the client request stream and hold it open without responding,
		// while sending GOAWAY with cutoff 0 on the server control stream.
		_, err := conn.AcceptStream(ctx)
		if err != nil {
			return
		}
		_ = writeGoawayFrame(ctrl, 0)
		<-ctx.Done()
	})

	start := time.Now()
	conn, _, err := dialLocalTestExtender(port, 2*time.Second)
	elapsed := time.Since(start)
	if conn != nil {
		conn.Close()
		t.Fatal("expected dial to fail on GOAWAY(0), got open conn")
	}
	if err == nil {
		t.Fatal("expected error on GOAWAY(0)")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("dial waited %v instead of failing promptly on GOAWAY(0): %v", elapsed, err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatalf("dial timed out instead of failing with GOAWAY error: %v", err)
	}
	if !errors.Is(err, errExtenderH3Retryable) {
		t.Fatalf("expected ErrExtenderH3Retryable, got %v", err)
	}
}

func TestExtenderH3DialGoawayWithStalledUniStream(t *testing.T) {
	port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
		stalled, err := conn.OpenUniStream()
		if err != nil {
			return
		}
		// A partial two-byte varint exposes the stream while leaving its type unreadable.
		if _, err = stalled.Write([]byte{0x40}); err != nil {
			return
		}
		ctrl := writeServerControlSettings(t, conn)
		if ctrl == nil {
			return
		}
		if _, err = conn.AcceptStream(ctx); err != nil {
			return
		}
		_ = writeGoawayFrame(ctrl, 0)
		<-ctx.Done()
	})
	start := time.Now()
	conn, _, err := dialLocalTestExtender(port, 2*time.Second)
	if conn != nil {
		conn.Close()
		t.Fatal("expected GOAWAY failure")
	}
	if !errors.Is(err, errExtenderH3Retryable) {
		t.Fatalf("expected GOAWAY failure: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("GOAWAY delayed by stalled stream: %v", elapsed)
	}
}

func TestExtenderH3DialFailsPromptlyOnControlStreamClose(t *testing.T) {
	port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
		ctrl := writeServerControlSettings(t, conn)
		if ctrl == nil {
			return
		}
		_, err := conn.AcceptStream(ctx)
		if err != nil {
			return
		}
		_ = ctrl.Close()
		<-ctx.Done()
	})

	start := time.Now()
	conn, _, err := dialLocalTestExtender(port, 2*time.Second)
	elapsed := time.Since(start)
	if conn != nil {
		conn.Close()
		t.Fatal("expected dial to fail on closed control stream, got open conn")
	}
	if err == nil {
		t.Fatal("expected error on closed control stream")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("dial waited %v instead of failing promptly on closed control stream: %v", elapsed, err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatalf("dial timed out instead of failing on closed control stream: %v", err)
	}
	if !errors.Is(err, errExtenderH3Retryable) {
		t.Fatalf("expected ErrExtenderH3Retryable, got %v", err)
	}
}

func TestExtenderH3DialPreservesConnectionCloseError(t *testing.T) {
	port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
		if writeServerControlSettings(t, conn) == nil {
			return
		}
		if _, err := conn.AcceptStream(ctx); err != nil {
			return
		}
		_ = conn.CloseWithError(0x123, "known-close-reason")
	})
	conn, _, err := dialLocalTestExtender(port, 2*time.Second)
	if conn != nil {
		conn.Close()
		t.Fatal("expected connection close")
	}
	var applicationErr *quic.ApplicationError
	if !errors.As(err, &applicationErr) || applicationErr.ErrorCode != 0x123 || applicationErr.ErrorMessage != "known-close-reason" {
		t.Fatalf("expected server application error, got %v", err)
	}
}

func TestExtenderH3UnknownUniStreamStopCode(t *testing.T) {
	observed := make(chan error, 1)
	port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
		uni, err := conn.OpenUniStream()
		if err != nil {
			observed <- err
			return
		}
		if _, err := uni.Write(quicvarint.Append(nil, 0x41)); err != nil {
			observed <- err
			return
		}
		select {
		case <-uni.Context().Done():
			observed <- context.Cause(uni.Context())
		case <-ctx.Done():
			observed <- ctx.Err()
		}
	})
	result := make(chan struct{})
	go func() {
		defer close(result)
		conn, _, _ := dialLocalTestExtender(port, 2*time.Second)
		if conn != nil {
			conn.Close()
		}
	}()
	select {
	case err := <-observed:
		var streamErr *quic.StreamError
		if !errors.As(err, &streamErr) || streamErr.ErrorCode != quic.StreamErrorCode(http3.ErrCodeStreamCreationError) {
			t.Fatalf("unexpected STOP_SENDING: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("unknown stream not canceled")
	}
	<-result
}

func TestExtenderH3DialDrainsOnGoawayIncludingStream(t *testing.T) {
	dialed := make(chan struct{})
	port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
		ctrl := writeServerControlSettings(t, conn)
		if ctrl == nil {
			return
		}
		str, err := conn.AcceptStream(ctx)
		if err != nil {
			return
		}
		// Cutoff 4 includes the in-flight client stream 0 (0 < 4).
		_ = writeGoawayFrame(ctrl, 4)
		// Drain request HEADERS + signed-header DATA frame.
		h3s := newExtenderH3Stream(str, ExtenderMaxHeaderByteCount)
		// Read request HEADERS frame manually.
		br := quicvarint.NewReader(str)
		ft, err := quicvarint.Read(br)
		if err != nil || ft != extenderH3FrameTypeHeaders {
			return
		}
		fl, err := quicvarint.Read(br)
		if err != nil {
			return
		}
		if _, err := io.CopyN(io.Discard, str, int64(fl)); err != nil {
			return
		}
		// Read the signed-header DATA frame.
		ft, err = quicvarint.Read(br)
		if err != nil || ft != extenderH3FrameTypeData {
			return
		}
		fl, err = quicvarint.Read(br)
		if err != nil {
			return
		}
		if _, err := io.CopyN(io.Discard, str, int64(fl)); err != nil {
			return
		}

		// Send 200 OK HEADERS + ExtenderResponseFrame DATA.
		respHdr := encodeQPACKFields(t,
			qpack.HeaderField{Name: ":status", Value: "200"},
			qpack.HeaderField{Name: "content-type", Value: ExtenderContentType},
		)
		var out []byte
		out = appendH3Frame(out, extenderH3FrameTypeHeaders, respHdr)
		respFrame, err := ExtenderResponseFrame(&protocol.ExtenderResponse{})
		if err != nil {
			return
		}
		out = appendH3Frame(out, extenderH3FrameTypeData, respFrame)
		if _, err := str.Write(out); err != nil {
			return
		}

		// Send another GOAWAY(4) only after the client confirmed the dial, so
		// the frame reaches an established tunnel.
		select {
		case <-dialed:
		case <-ctx.Done():
			return
		}
		_ = writeGoawayFrame(ctrl, 4)

		// Echo one tunnel DATA frame back.
		// A QUIC read can return only a prefix, so read the whole payload.
		buf := make([]byte, len("drain-after-goaway-ok"))
		if _, err := io.ReadFull(h3s, buf); err != nil {
			return
		}
		_, _ = h3s.Write(buf)
	})

	conn, _, err := dialLocalTestExtender(port, 3*time.Second)
	if err != nil {
		t.Fatalf("dial failed despite GOAWAY cutoff including stream 0: %v", err)
	}
	defer conn.Close()
	close(dialed)
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	want := []byte("drain-after-goaway-ok")
	if _, err := conn.Write(want); err != nil {
		t.Fatalf("write tunnel payload: %v", err)
	}
	got := make([]byte, len(want))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read echoed tunnel payload: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("echo mismatch: got %q want %q", got, want)
	}
}

func TestExtenderH3GoawayValidation(t *testing.T) {
	t.Run("trailing byte closes with H3_FRAME_ERROR", func(t *testing.T) {
		closed := make(chan error, 1)
		port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
			ctrl := writeServerControlSettings(t, conn)
			if ctrl == nil {
				return
			}
			// GOAWAY payload: varint 4 (0x04) followed by an extra byte (0x99).
			var frame []byte
			frame = quicvarint.Append(frame, extenderH3FrameTypeGoaway)
			frame = quicvarint.Append(frame, 2)
			frame = append(frame, 0x04, 0x99)
			_, _ = ctrl.Write(frame)
			select {
			case <-conn.Context().Done():
				closed <- context.Cause(conn.Context())
			case <-ctx.Done():
			}
		})
		if conn, _, err := dialLocalTestExtender(port, 2*time.Second); err == nil {
			conn.Close()
			t.Fatal("dial succeeded after malformed GOAWAY payload")
		}
		select {
		case cause := <-closed:
			var appErr *quic.ApplicationError
			if !errors.As(cause, &appErr) || appErr.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeFrameError) {
				t.Fatalf("connection closed with %v, want H3_FRAME_ERROR", cause)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("connection stayed open after malformed GOAWAY payload")
		}
	})

	t.Run("non-client-bidi stream ID closes with H3_ID_ERROR", func(t *testing.T) {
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
			if _, err := tunnel.Read(make([]byte, 1)); err != nil {
				return
			}
			_ = writeGoawayFrame(ctrl, 1)
			select {
			case <-conn.Context().Done():
				closed <- context.Cause(conn.Context())
			case <-ctx.Done():
			}
		})
		conn, _, err := dialLocalTestExtender(port, 2*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		if _, err := conn.Write([]byte("x")); err != nil {
			t.Fatalf("write: %v", err)
		}
		select {
		case cause := <-closed:
			var appErr *quic.ApplicationError
			if !errors.As(cause, &appErr) || appErr.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeIDError) {
				t.Fatalf("connection closed with %v, want H3_ID_ERROR", cause)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("connection stayed open after invalid GOAWAY stream ID")
		}
	})

	t.Run("increasing cutoff after response closes with H3_ID_ERROR", func(t *testing.T) {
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
			if _, err := tunnel.Read(make([]byte, 1)); err != nil {
				return
			}
			_ = writeGoawayFrame(ctrl, 4)
			_ = writeGoawayFrame(ctrl, 8)
			select {
			case <-conn.Context().Done():
				closed <- context.Cause(conn.Context())
			case <-ctx.Done():
			}
		})
		conn, _, err := dialLocalTestExtender(port, 2*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		if _, err := conn.Write([]byte("x")); err != nil {
			t.Fatalf("write: %v", err)
		}
		select {
		case cause := <-closed:
			var appErr *quic.ApplicationError
			if !errors.As(cause, &appErr) || appErr.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeIDError) {
				t.Fatalf("connection closed with %v, want H3_ID_ERROR", cause)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("connection stayed open after increasing GOAWAY cutoff")
		}
	})
}

func TestExtenderH3DialRejectsNewRequestAfterGoawayAboveStreamID(t *testing.T) {
	t.Run("watcher rejects attach after GOAWAY(4)", func(t *testing.T) {
		canceled := false
		w := &extenderH3ControlWatcher{
			cancelSetup: func() { canceled = true },
		}
		w.handleGoaway(4)
		if !canceled {
			t.Fatal("expected cancelSetup when GOAWAY arrives before request stream")
		}
		if !errors.Is(w.err(), errExtenderH3Retryable) {
			t.Fatalf("expected retryable error, got %v", w.err())
		}
		raw := newRaceCheckRawStream(nil, false, false)
		s := newExtenderH3Stream(raw, ExtenderMaxHeaderByteCount)
		if err := w.attachStream(s); !errors.Is(err, errExtenderH3Retryable) {
			t.Fatalf("expected retryable error from attachStream, got %v", err)
		}
		if !raw.canceledWrite.Load() {
			t.Fatal("expected attachStream to abort stream after prior GOAWAY")
		}
	})

	t.Run("dial fails promptly when GOAWAY(4) arrives before stream opens", func(t *testing.T) {
		// MaxIncomingStreams: -1 withholds client bidi stream credit so
		// OpenStreamSync waits while the server delivers GOAWAY(4).
		port := startRawQuicH3ServerWithConfig(t, &quic.Config{MaxIncomingStreams: -1}, func(ctx context.Context, conn *quic.Conn) {
			ctrl := writeServerControlSettings(t, conn)
			if ctrl == nil {
				return
			}
			_ = writeGoawayFrame(ctrl, 4)
			<-ctx.Done()
		})
		start := time.Now()
		conn, _, err := dialLocalTestExtender(port, 2*time.Second)
		elapsed := time.Since(start)
		if conn != nil {
			conn.Close()
			t.Fatal("expected dial to fail on GOAWAY(4) before request stream")
		}
		if !errors.Is(err, errExtenderH3Retryable) {
			t.Fatalf("expected retryable error, got %v", err)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("dial waited %v instead of failing promptly: %v", elapsed, err)
		}
	})
}

func TestExtenderH3ControlStreamSettingsAndFramePlacement(t *testing.T) {
	t.Run("truncated SETTINGS closes with H3_FRAME_ERROR", func(t *testing.T) {
		closed := make(chan error, 1)
		port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
			ctrl, err := conn.OpenUniStream()
			if err != nil {
				return
			}
			var b []byte
			b = quicvarint.Append(b, extenderH3StreamTypeControl)
			// SETTINGS with 1-byte payload: setting ID 0x6 with no value.
			b = appendH3Frame(b, extenderH3FrameTypeSettings, []byte{0x06})
			_, _ = ctrl.Write(b)
			select {
			case <-conn.Context().Done():
				closed <- context.Cause(conn.Context())
			case <-ctx.Done():
			}
		})
		if conn, _, err := dialLocalTestExtender(port, 2*time.Second); err == nil {
			conn.Close()
			t.Fatal("dial succeeded after truncated SETTINGS")
		}
		select {
		case cause := <-closed:
			var appErr *quic.ApplicationError
			if !errors.As(cause, &appErr) || appErr.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeFrameError) {
				t.Fatalf("connection closed with %v, want H3_FRAME_ERROR", cause)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("connection stayed open after truncated SETTINGS")
		}
	})

	t.Run("duplicate or reserved SETTINGS closes with H3_SETTINGS_ERROR", func(t *testing.T) {
		cases := []struct {
			name    string
			payload []byte
		}{
			{
				name: "duplicate setting ID",
				payload: func() []byte {
					var p []byte
					p = quicvarint.Append(p, 0x06)
					p = quicvarint.Append(p, 1024)
					p = quicvarint.Append(p, 0x06)
					p = quicvarint.Append(p, 2048)
					return p
				}(),
			},
			{
				name: "reserved HTTP/2 setting ID 0x2",
				payload: func() []byte {
					var p []byte
					p = quicvarint.Append(p, 0x02)
					p = quicvarint.Append(p, 1)
					return p
				}(),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				closed := make(chan error, 1)
				port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
					ctrl, err := conn.OpenUniStream()
					if err != nil {
						return
					}
					var b []byte
					b = quicvarint.Append(b, extenderH3StreamTypeControl)
					b = appendH3Frame(b, extenderH3FrameTypeSettings, tc.payload)
					_, _ = ctrl.Write(b)
					select {
					case <-conn.Context().Done():
						closed <- context.Cause(conn.Context())
					case <-ctx.Done():
					}
				})
				if conn, _, err := dialLocalTestExtender(port, 2*time.Second); err == nil {
					conn.Close()
					t.Fatalf("dial succeeded after %s", tc.name)
				}
				select {
				case cause := <-closed:
					var appErr *quic.ApplicationError
					if !errors.As(cause, &appErr) || appErr.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeSettingsError) {
						t.Fatalf("connection closed with %v, want H3_SETTINGS_ERROR", cause)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("connection stayed open after %s", tc.name)
				}
			})
		}
	})

	t.Run("forbidden frame after SETTINGS closes with H3_FRAME_UNEXPECTED", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			frameType uint64
		}{
			{name: "second SETTINGS", frameType: extenderH3FrameTypeSettings},
			{name: "DATA", frameType: extenderH3FrameTypeData},
			{name: "HEADERS", frameType: extenderH3FrameTypeHeaders},
			{name: "MAX_PUSH_ID", frameType: extenderH3FrameTypeMaxPushID},
		} {
			t.Run(tc.name, func(t *testing.T) {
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
					if _, err := tunnel.Read(make([]byte, 1)); err != nil {
						return
					}
					_, _ = ctrl.Write(appendH3Frame(nil, tc.frameType, nil))
					select {
					case <-conn.Context().Done():
						closed <- context.Cause(conn.Context())
					case <-ctx.Done():
					}
				})
				conn, _, err := dialLocalTestExtender(port, 2*time.Second)
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				defer conn.Close()
				if _, err := conn.Write([]byte("x")); err != nil {
					t.Fatalf("write: %v", err)
				}
				select {
				case cause := <-closed:
					var appErr *quic.ApplicationError
					if !errors.As(cause, &appErr) || appErr.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeFrameUnexpected) {
						t.Fatalf("connection closed with %v, want H3_FRAME_UNEXPECTED", cause)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("connection stayed open after %s on control stream", tc.name)
				}
			})
		}
	})

	t.Run("unknown setting and unknown control frame are accepted", func(t *testing.T) {
		port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
			ctrl, err := conn.OpenUniStream()
			if err != nil {
				return
			}
			var settingsPayload []byte
			settingsPayload = quicvarint.Append(settingsPayload, 0x33) // unknown setting
			settingsPayload = quicvarint.Append(settingsPayload, 1)
			var b []byte
			b = quicvarint.Append(b, extenderH3StreamTypeControl)
			b = appendH3Frame(b, extenderH3FrameTypeSettings, settingsPayload)
			b = appendH3Frame(b, 0x42, []byte("ext")) // unknown extension frame
			_, _ = ctrl.Write(b)
			tunnel := serveExtenderTunnel(t, ctx, conn)
			if tunnel == nil {
				return
			}
			// A QUIC read can return only a prefix, so read the whole payload.
			buf := make([]byte, len("ok"))
			if _, err := io.ReadFull(tunnel, buf); err != nil {
				return
			}
			_, _ = tunnel.Write(buf)
		})
		conn, _, err := dialLocalTestExtender(port, 2*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		want := []byte("ok")
		if _, err := conn.Write(want); err != nil {
			t.Fatalf("write: %v", err)
		}
		got := make([]byte, len(want))
		if _, err := io.ReadFull(conn, got); err != nil {
			t.Fatalf("read: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("got %q want %q", got, want)
		}
	})
}

func TestExtenderH3QpackStreamLifecycle(t *testing.T) {
	openQpack := func(conn *quic.Conn, streamType uint64) *quic.SendStream {
		s, err := conn.OpenUniStream()
		if err != nil {
			return nil
		}
		_, _ = s.Write(quicvarint.Append(nil, streamType))
		return s
	}

	for _, tc := range []struct {
		name       string
		streamType uint64
	}{
		{name: "encoder", streamType: extenderH3StreamTypeQpackEncoder},
		{name: "decoder", streamType: extenderH3StreamTypeQpackDecoder},
	} {
		t.Run("duplicate "+tc.name+" closes with H3_STREAM_CREATION_ERROR", func(t *testing.T) {
			closed := make(chan error, 1)
			port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
				if writeServerControlSettings(t, conn) == nil {
					return
				}
				s1 := openQpack(conn, tc.streamType)
				if s1 == nil {
					return
				}
				tunnel := serveExtenderTunnel(t, ctx, conn)
				if tunnel == nil {
					return
				}
				if _, err := tunnel.Read(make([]byte, 1)); err != nil {
					return
				}
				_ = openQpack(conn, tc.streamType)
				select {
				case <-conn.Context().Done():
					closed <- context.Cause(conn.Context())
				case <-ctx.Done():
				}
			})
			conn, _, err := dialLocalTestExtender(port, 2*time.Second)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			if _, err := conn.Write([]byte("x")); err != nil {
				t.Fatalf("write: %v", err)
			}
			select {
			case cause := <-closed:
				var appErr *quic.ApplicationError
				if !errors.As(cause, &appErr) || appErr.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeStreamCreationError) {
					t.Fatalf("connection closed with %v, want H3_STREAM_CREATION_ERROR", cause)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("connection stayed open after duplicate QPACK %s stream", tc.name)
			}
		})

		t.Run("closing "+tc.name+" closes with H3_CLOSED_CRITICAL_STREAM", func(t *testing.T) {
			closed := make(chan error, 1)
			port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
				if writeServerControlSettings(t, conn) == nil {
					return
				}
				s1 := openQpack(conn, tc.streamType)
				if s1 == nil {
					return
				}
				tunnel := serveExtenderTunnel(t, ctx, conn)
				if tunnel == nil {
					return
				}
				if _, err := tunnel.Read(make([]byte, 1)); err != nil {
					return
				}
				_ = s1.Close()
				select {
				case <-conn.Context().Done():
					closed <- context.Cause(conn.Context())
				case <-ctx.Done():
				}
			})
			conn, _, err := dialLocalTestExtender(port, 2*time.Second)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			if _, err := conn.Write([]byte("x")); err != nil {
				t.Fatalf("write: %v", err)
			}
			select {
			case cause := <-closed:
				var appErr *quic.ApplicationError
				if !errors.As(cause, &appErr) || appErr.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeClosedCriticalStream) {
					t.Fatalf("connection closed with %v, want H3_CLOSED_CRITICAL_STREAM", cause)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("connection stayed open after closing QPACK %s stream", tc.name)
			}
		})
	}

	t.Run("one open encoder and decoder stream allowed", func(t *testing.T) {
		port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
			if writeServerControlSettings(t, conn) == nil {
				return
			}
			_ = openQpack(conn, extenderH3StreamTypeQpackEncoder)
			_ = openQpack(conn, extenderH3StreamTypeQpackDecoder)
			tunnel := serveExtenderTunnel(t, ctx, conn)
			if tunnel == nil {
				return
			}
			// A QUIC read can return only a prefix, so read the whole payload.
			buf := make([]byte, len("qpack-ok"))
			if _, err := io.ReadFull(tunnel, buf); err != nil {
				return
			}
			_, _ = tunnel.Write(buf)
		})
		conn, _, err := dialLocalTestExtender(port, 2*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		want := []byte("qpack-ok")
		if _, err := conn.Write(want); err != nil {
			t.Fatalf("write: %v", err)
		}
		got := make([]byte, len(want))
		if _, err := io.ReadFull(conn, got); err != nil {
			t.Fatalf("read: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("got %q want %q", got, want)
		}
	})
}

func TestExtenderH3ControlStreamSurvivesSetupDeadlineAfterResponse(t *testing.T) {
	closed := make(chan error, 1)
	releaseCtrl := make(chan struct{})
	port := startRawQuicH3Server(t, func(ctx context.Context, conn *quic.Conn) {
		ctrl, err := conn.OpenUniStream()
		if err != nil {
			return
		}
		// Write the first byte of a 2-byte varint for stream type 0 (0x40, 0x00)
		// so AcceptUniStream receives the stream before the response arrives.
		if _, err := ctrl.Write([]byte{0x40}); err != nil {
			return
		}
		tunnel := serveExtenderTunnel(t, ctx, conn)
		if tunnel == nil {
			return
		}
		select {
		case <-releaseCtrl:
		case <-ctx.Done():
			return
		}
		// Finish the control stream type varint, send SETTINGS, then close the
		// control stream to verify the watcher is still monitoring it.
		var rest []byte
		rest = append(rest, 0x00)
		rest = appendH3Frame(rest, extenderH3FrameTypeSettings, nil)
		_, _ = ctrl.Write(rest)
		_ = ctrl.Close()
		select {
		case <-conn.Context().Done():
			closed <- context.Cause(conn.Context())
		case <-ctx.Done():
		}
	})

	setupTimeout := 150 * time.Millisecond
	pastSetup, cancelPast := context.WithTimeout(context.Background(), setupTimeout+80*time.Millisecond)
	defer cancelPast()

	conn, _, err := dialLocalTestExtender(port, setupTimeout)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Wait until the original setup deadline has elapsed before the server
	// finishes writing the control stream type.
	<-pastSetup.Done()
	close(releaseCtrl)

	select {
	case cause := <-closed:
		var appErr *quic.ApplicationError
		if !errors.As(cause, &appErr) || appErr.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeClosedCriticalStream) {
			t.Fatalf("connection closed with %v, want H3_CLOSED_CRITICAL_STREAM", cause)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("control stream was abandoned after setup deadline expired")
	}
}
