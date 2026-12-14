package extender

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/quic-go/qpack"
	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/quicvarint"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
)

// TestExtenderH3NewClientAgainstV064StyleServer verifies that the v0.66.0
// extender client sends an HTTP/3 POST / with an explicit non-zero
// content-length header followed by DATA frames carrying the ExtenderHeader
// and then bidirectional tunnel traffic, matching what deployed v0.64.1
// extender servers expect.
func TestExtenderH3NewClientAgainstV064StyleServer(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: testServerName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{testServerName},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}

	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	defer udpConn.Close()
	port := udpConn.LocalAddr().(*net.UDPAddr).Port

	type observedReq struct {
		method        string
		path          string
		contentType   string
		contentLength int64
		clHeader      string
		header        *protocol.ExtenderHeader
		err           error
	}
	observedCh := make(chan observedReq, 1)

	h3Server := &http3.Server{
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{http3.NextProtoH3},
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			obs := observedReq{
				method:        req.Method,
				path:          req.URL.Path,
				contentType:   req.Header.Get("Content-Type"),
				contentLength: req.ContentLength,
				clHeader:      req.Header.Get("Content-Length"),
			}
			// Enforce the exact v0.64.1 readExtenderHeader contract:
			// positive ContentLength and io.ReadFull(req.Body, buf).
			if req.ContentLength <= 0 {
				obs.err = fmt.Errorf("expected positive ContentLength, got %d", req.ContentLength)
				observedCh <- obs
				w.WriteHeader(http.StatusForbidden)
				return
			}
			buf := make([]byte, req.ContentLength)
			if _, err := io.ReadFull(req.Body, buf); err != nil {
				obs.err = fmt.Errorf("read header body: %w", err)
				observedCh <- obs
				w.WriteHeader(http.StatusForbidden)
				return
			}
			hdr := &protocol.ExtenderHeader{}
			if err := proto.Unmarshal(buf, hdr); err != nil {
				obs.err = fmt.Errorf("unmarshal header: %w", err)
				observedCh <- obs
				w.WriteHeader(http.StatusForbidden)
				return
			}
			obs.header = hdr
			observedCh <- obs

			respFrame, err := connect.ExtenderResponseFrame(&protocol.ExtenderResponse{})
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", connect.ExtenderContentType)
			w.WriteHeader(http.StatusOK)
			if err := http.NewResponseController(w).Flush(); err != nil {
				return
			}
			stream := w.(http3.HTTPStreamer).HTTPStream()
			defer stream.Close()
			if _, err := stream.Write(respFrame); err != nil {
				return
			}
			// Echo tunnel bytes back to prove full-duplex DATA streaming works
			// after the response frame.
			_, _ = io.Copy(stream, stream)
		}),
	}
	defer h3Server.Close()

	go func() {
		_ = h3Server.Serve(udpConn)
	}()

	cfg := &connect.ExtenderConfig{
		Profile: connect.ExtenderProfile{
			ConnectMode: connect.ExtenderConnectModeQuic,
			Port:        port,
			ServerName:  testServerName,
		},
		Ip:        netip.MustParseAddr("127.0.0.1"),
		Secret:    testSecret,
		PublicKey: pub,
	}
	settings := connect.DefaultConnectSettings()
	settings.ConnectTimeout = 10 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := connect.DialExtender(ctx, settings, cfg, &connect.ExtenderDial{
		DestinationHost: "example.com",
		DestinationPort: 443,
	})
	if err != nil {
		t.Fatalf("extender quic dial failed: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set conn deadline: %v", err)
	}

	obs := <-observedCh
	if obs.err != nil {
		t.Fatalf("server rejected request: %v", obs.err)
	}
	if obs.method != http.MethodPost || obs.path != "/" {
		t.Fatalf("unexpected method/path: %s %s", obs.method, obs.path)
	}
	if obs.contentType != connect.ExtenderContentType {
		t.Fatalf("unexpected content-type: %q", obs.contentType)
	}
	if obs.clHeader != strconv.FormatInt(obs.contentLength, 10) {
		t.Fatalf("unexpected Content-Length header %q vs ContentLength %d", obs.clHeader, obs.contentLength)
	}
	if obs.header.DestinationHost != "example.com" || obs.header.DestinationPort != 443 {
		t.Fatalf("unexpected destination: %s:%d", obs.header.DestinationHost, obs.header.DestinationPort)
	}

	payload := []byte("hello-extender-tunnel-over-v066")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write tunnel payload: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read echoed tunnel payload: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("echo mismatch: got %q want %q", got, payload)
	}
}

// TestExtenderH3NewServerAgainstOldStyleClient verifies that the v0.66.0
// extender server accepts a v0.64.1-style HTTP/3 client (HEADERS with
// content-length: N, accept-encoding: gzip, user-agent: quic-go HTTP/3,
// followed by DATA frame with headerBytes, then tunnel traffic).
func TestExtenderH3NewServerAgainstOldStyleClient(t *testing.T) {
	fixture := newExtenderFixture(t, "127.0.0.1", nil)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	quicConn, err := quic.DialAddr(
		ctx,
		fixture.authority(fixture.quicPort),
		&tls.Config{
			ServerName:         testServerName,
			InsecureSkipVerify: true,
			NextProtos:         []string{http3.NextProtoH3},
		},
		&quic.Config{},
	)
	if err != nil {
		t.Fatalf("quic dial: %v", err)
	}
	defer quicConn.CloseWithError(0, "")

	// Open HTTP/3 control stream and send SETTINGS frame (matches v0.64.1).
	ctrlStr, err := quicConn.OpenUniStream()
	if err != nil {
		t.Fatalf("open control stream: %v", err)
	}
	if err := ctrlStr.SetWriteDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatalf("set control stream write deadline: %v", err)
	}
	var ctrlBuf []byte
	ctrlBuf = quicvarint.Append(ctrlBuf, 0x0) // control stream
	ctrlBuf = quicvarint.Append(ctrlBuf, 0x4) // SETTINGS
	ctrlBuf = quicvarint.Append(ctrlBuf, 0x0) // empty settings payload
	if _, err := ctrlStr.Write(ctrlBuf); err != nil {
		t.Fatalf("write control stream: %v", err)
	}

	str, err := quicConn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open request stream: %v", err)
	}
	defer str.Close()
	if err := str.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatalf("set request stream deadline: %v", err)
	}

	// Build signed ExtenderHeader targeting the fixture's allowed destination.
	nonce := connect.NewId()
	ts := uint64(time.Now().UnixMilli())
	mac := hmac.New(sha256.New, []byte(testSecret))
	var tsBytes [8]byte
	binary.BigEndian.PutUint64(tsBytes[:], ts)
	mac.Write(tsBytes[:])
	mac.Write(nonce.Bytes())
	hdr := &protocol.ExtenderHeader{
		DestinationHost: "dest.example",
		DestinationPort: 443,
		Timestamp:       ts,
		Nonce:           nonce.Bytes(),
		Signature:       mac.Sum(nil),
	}
	headerBytes, err := proto.Marshal(hdr)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}

	// Send exact v0.64.1 requestWriter HEADERS frame (including accept-encoding: gzip).
	var qpackBuf bytes.Buffer
	enc := qpack.NewEncoder(&qpackBuf)
	for _, hf := range []qpack.HeaderField{
		{Name: ":authority", Value: testServerName},
		{Name: ":method", Value: http.MethodPost},
		{Name: ":path", Value: "/"},
		{Name: ":scheme", Value: "https"},
		{Name: "content-type", Value: connect.ExtenderContentType},
		{Name: "content-length", Value: strconv.Itoa(len(headerBytes))},
		{Name: "accept-encoding", Value: "gzip"},
		{Name: "user-agent", Value: "quic-go HTTP/3"},
	} {
		if err := enc.WriteField(hf); err != nil {
			t.Fatalf("encode header %s: %v", hf.Name, err)
		}
	}
	var reqWire []byte
	reqWire = quicvarint.Append(reqWire, 0x1) // HEADERS
	reqWire = quicvarint.Append(reqWire, uint64(qpackBuf.Len()))
	reqWire = append(reqWire, qpackBuf.Bytes()...)
	reqWire = quicvarint.Append(reqWire, 0x0) // DATA
	reqWire = quicvarint.Append(reqWire, uint64(len(headerBytes)))
	reqWire = append(reqWire, headerBytes...)
	if _, err := str.Write(reqWire); err != nil {
		t.Fatalf("write request: %v", err)
	}

	// Read response HEADERS frame.
	br := quicvarint.NewReader(str)
	ft, err := quicvarint.Read(br)
	if err != nil {
		t.Fatalf("read response frame type: %v", err)
	}
	if ft != 0x1 {
		t.Fatalf("expected HEADERS frame (1), got %d", ft)
	}
	fl, err := quicvarint.Read(br)
	if err != nil {
		t.Fatalf("read response frame len: %v", err)
	}
	respHdrBytes := make([]byte, fl)
	if _, err := io.ReadFull(str, respHdrBytes); err != nil {
		t.Fatalf("read response header bytes: %v", err)
	}
	dec := qpack.NewDecoder().Decode(respHdrBytes)
	var status string
	for {
		hf, err := dec()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode response header: %v", err)
		}
		if hf.Name == ":status" {
			status = hf.Value
		}
	}
	if status != "200" {
		t.Fatalf("expected 200 status, got %q", status)
	}

	// Wrap raw stream in DATA-frame reader/writer and read ExtenderResponseFrame.
	h3Conn := &rawH3DataConn{stream: str, br: br}
	if _, err := connect.ReadExtenderResponseFrame(h3Conn); err != nil {
		t.Fatalf("read extender response frame: %v", err)
	}

	// Perform an inner TLS + HTTP/1.1 GET /hello through the tunnel.
	innerTLS := tls.Client(h3Conn, &tls.Config{
		RootCAs:    fixture.destination.rootCas,
		ServerName: "dest.example",
	})
	if err := innerTLS.HandshakeContext(ctx); err != nil {
		t.Fatalf("inner tls handshake: %v", err)
	}
	defer innerTLS.Close()
	req, _ := http.NewRequest(http.MethodGet, "https://dest.example/hello", nil)
	if err := req.Write(innerTLS); err != nil {
		t.Fatalf("write inner request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(innerTLS), req)
	if err != nil {
		t.Fatalf("read inner response: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected inner 200, got %d", resp.StatusCode)
	}
}

type rawH3DataConn struct {
	stream *quic.Stream
	br     quicvarint.Reader
	rem    uint64
}

func (c *rawH3DataConn) Read(b []byte) (int, error) {
	for c.rem == 0 {
		ft, err := quicvarint.Read(c.br)
		if err != nil {
			return 0, err
		}
		fl, err := quicvarint.Read(c.br)
		if err != nil {
			return 0, err
		}
		if ft != 0x0 {
			if _, err := io.CopyN(io.Discard, c.stream, int64(fl)); err != nil {
				return 0, err
			}
			continue
		}
		c.rem = fl
	}
	if uint64(len(b)) > c.rem {
		b = b[:c.rem]
	}
	n, err := c.stream.Read(b)
	c.rem -= uint64(n)
	return n, err
}

func (c *rawH3DataConn) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	var hdr []byte
	hdr = quicvarint.Append(hdr, 0x0)
	hdr = quicvarint.Append(hdr, uint64(len(b)))
	if _, err := c.stream.Write(hdr); err != nil {
		return 0, err
	}
	return c.stream.Write(b)
}

func (c *rawH3DataConn) Close() error                       { return c.stream.Close() }
func (c *rawH3DataConn) LocalAddr() net.Addr                { return &net.UDPAddr{} }
func (c *rawH3DataConn) RemoteAddr() net.Addr               { return &net.UDPAddr{} }
func (c *rawH3DataConn) SetDeadline(t time.Time) error      { return c.stream.SetDeadline(t) }
func (c *rawH3DataConn) SetReadDeadline(t time.Time) error  { return c.stream.SetReadDeadline(t) }
func (c *rawH3DataConn) SetWriteDeadline(t time.Time) error { return c.stream.SetWriteDeadline(t) }
