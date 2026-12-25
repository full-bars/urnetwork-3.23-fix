// The deadlines on the client's side of a request (EXTENDER.md A5, A9): a client
// that stops reading, or that never sends the rest of its request, releases what
// it holds on every http version.

package extender

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/urnetwork/connect"
)

// Waits until the condition holds, for state that settles only once the server's
// own goroutines have unwound, which on a stalled tls client takes the 5 s its
// close waits to be told of.
func waitForExtender(t *testing.T, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !condition() {
		if deadline.Before(time.Now()) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The proxied slots in use.
func proxiedSlotCount(server *ExtenderServer) int {
	server.proxy.stateLock.Lock()
	defer server.proxy.stateLock.Unlock()
	return server.proxy.connectionCount
}

// A connection whose reads stop, as those of a client that stops reading its
// socket, until it is released.
type stallableConn struct {
	net.Conn
	stalled  atomic.Bool
	released chan struct{}
}

func (self *stallableConn) Read(b []byte) (int, error) {
	if self.stalled.Load() {
		<-self.released
	}
	return self.Conn.Read(b)
}

// A client that takes the response headers and then stops reading holds its
// proxied slot for the idle bound and no longer. The watchdog of the relay ends
// only the upstream request, so the blocked write needs a deadline of its own.
func TestExtenderProxyReleasesAClientThatStopsReading(t *testing.T) {
	cases := []struct {
		description string
		protoMajor  int
		nextProtos  []string
		// the client stops reading its socket, and not only the response
		stallSocket bool
	}{
		{description: "http/1.1", protoMajor: 1},
		{description: "h2 stream", protoMajor: 2, nextProtos: []string{"h2"}},
		{description: "h2 connection", protoMajor: 2, nextProtos: []string{"h2"}, stallSocket: true},
		{description: "h3", protoMajor: 3},
	}
	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
				settings.ProxyIdleTimeout = 2 * time.Second
				// the response is far larger than any window or socket buffer
				settings.ProxyMaxResponseByteCount = 0
			})

			released := make(chan struct{})
			defer close(released)
			conns := make(chan *stallableConn, 1)
			var transport http.RoundTripper
			if c.protoMajor == 3 {
				h3Transport := newRawExtenderH3Transport(fixture, testSpoofName)
				// the client is alive, so nothing but the bound releases the slot
				h3Transport.QUICConfig = &quic.Config{KeepAlivePeriod: 500 * time.Millisecond}
				defer h3Transport.Close()
				transport = h3Transport
			} else {
				httpTransport := &http.Transport{
					DialTLSContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
						conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", fixture.authority(fixture.tcpPort))
						if err != nil {
							return nil, err
						}
						conn.(*net.TCPConn).SetReadBuffer(4096)
						stallable := &stallableConn{Conn: conn, released: released}
						tlsConn := tls.Client(stallable, &tls.Config{
							ServerName:         testSpoofName,
							InsecureSkipVerify: true,
							NextProtos:         c.nextProtos,
						})
						if err := tlsConn.HandshakeContext(ctx); err != nil {
							conn.Close()
							return nil, err
						}
						conns <- stallable
						return tlsConn, nil
					},
					ForceAttemptHTTP2: true,
				}
				defer httpTransport.CloseIdleConnections()
				transport = httpTransport
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+testSpoofName+"/bytes?n=33554432", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := transport.RoundTrip(request)
			if err != nil {
				t.Fatal(err)
			}
			if c.stallSocket {
				(<-conns).stalled.Store(true)
			}
			if response.ProtoMajor != c.protoMajor {
				t.Fatalf("request used HTTP/%d, expected %d", response.ProtoMajor, c.protoMajor)
			}
			if response.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, expected %d", response.StatusCode, http.StatusOK)
			}
			if count := proxiedSlotCount(fixture.server); count != 1 {
				t.Fatalf("proxied slots = %d, expected the stalled exchange to hold one", count)
			}
			waitForExtender(t, "the slot of a client that stopped reading", func() bool {
				return proxiedSlotCount(fixture.server) == 0
			})
		})
	}
}

// The deadlines end a client that stopped and not one that is slow: a client that
// pauses for longer than the header budget, and within the idle bound, still gets
// every byte, and so does its next request on the same connection.
func TestExtenderProxyDeliversEveryByteToASlowClient(t *testing.T) {
	const bodyByteCount = 4 * 1024 * 1024
	for protoMajor, nextProtos := range map[int][]string{1: {"http/1.1"}, 2: {"h2"}, 3: nil} {
		t.Run("http/"+strconv.Itoa(protoMajor), func(t *testing.T) {
			fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
				settings.HeaderTimeout = 1 * time.Second
				settings.ProxyIdleTimeout = 20 * time.Second
				settings.ProxyMaxResponseByteCount = 0
			})
			var client *http.Client
			if protoMajor == 3 {
				h3Transport := newRawExtenderH3Transport(fixture, testSpoofName)
				defer h3Transport.Close()
				client = &http.Client{Transport: h3Transport}
			} else {
				client = newRawExtenderHttpClientWithServerName(fixture, testSpoofName, nextProtos)
				defer client.CloseIdleConnections()
			}
			client.Timeout = 30 * time.Second
			for i := range 2 {
				response, err := client.Get("https://" + testSpoofName + "/bytes?n=" + strconv.Itoa(bodyByteCount))
				if err != nil {
					t.Fatal(err)
				}
				if response.ProtoMajor != protoMajor {
					t.Fatalf("request used HTTP/%d, expected %d", response.ProtoMajor, protoMajor)
				}
				headByteCount, err := io.CopyN(io.Discard, response.Body, 64*1024)
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(1500 * time.Millisecond)
				tailByteCount, err := io.Copy(io.Discard, response.Body)
				response.Body.Close()
				if err != nil {
					t.Fatalf("request %d ended after %d bytes: %v", i, headByteCount+tailByteCount, err)
				}
				if byteCount := headByteCount + tailByteCount; byteCount != bodyByteCount {
					t.Fatalf("request %d delivered %d bytes, expected %d", i, byteCount, bodyByteCount)
				}
			}
		})
	}
}

// The body of an h3 request has the budget the tcp server's read timeout gives
// one, for the whole body and not per read: a client that sends a byte now and
// then is released too, and so is one that is not a proxied request.
func TestExtenderReleasesAnH3RequestWhoseBodyNeverEnds(t *testing.T) {
	cases := []struct {
		description string
		contentType string
		stage       string
	}{
		{description: "proxied", contentType: "text/plain", stage: "proxy request"},
		{description: "extender", contentType: connect.ExtenderContentType, stage: "header decode"},
	}
	for _, c := range cases {
		t.Run(c.description, func(t *testing.T) {
			fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
				settings.HeaderTimeout = 2 * time.Second
			})
			h3Transport := newRawExtenderH3Transport(fixture, testSpoofName)
			h3Transport.QUICConfig = &quic.Config{KeepAlivePeriod: 500 * time.Millisecond}
			defer h3Transport.Close()

			bodyReader, bodyWriter := io.Pipe()
			defer bodyReader.Close()
			go func() {
				for {
					if _, err := bodyWriter.Write([]byte{1}); err != nil {
						return
					}
					time.Sleep(200 * time.Millisecond)
				}
			}()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+testSpoofName+"/", bodyReader)
			if err != nil {
				t.Fatal(err)
			}
			// within the bound of an extender header, and more than is ever sent
			request.ContentLength = connect.ExtenderMaxHeaderByteCount
			request.Header.Set("Content-Type", c.contentType)
			go func() {
				if response, err := h3Transport.RoundTrip(request); err == nil {
					response.Body.Close()
				}
			}()

			extenderErr, ok := fixture.nextError()
			if !ok {
				t.Fatal("the request whose body never ends was not dropped at the header budget")
			}
			if !strings.Contains(extenderErr.Error(), c.stage) {
				t.Fatalf("attributed error = %v, expected the %s stage", extenderErr, c.stage)
			}
			waitForExtender(t, "the slot of the dropped request", func() bool {
				return proxiedSlotCount(fixture.server) == 0
			})
		})
	}
}

// The headers of an h3 request have the same budget.
func TestExtenderReleasesAnH3StreamWhoseHeadersNeverEnd(t *testing.T) {
	fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
		settings.HeaderTimeout = 2 * time.Second
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := quic.DialAddr(
		ctx,
		fixture.authority(fixture.quicPort),
		&tls.Config{
			ServerName:         testSpoofName,
			InsecureSkipVerify: true,
			NextProtos:         []string{http3.NextProtoH3},
		},
		&quic.Config{KeepAlivePeriod: 500 * time.Millisecond},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseWithError(0, "")
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// the type of a HEADERS frame, and nothing after it
	if _, err := stream.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	stream.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, err = stream.Read(make([]byte, 1))
	if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatal("the stream was still open five header budgets later")
	}
	if err == nil {
		t.Fatal("the extender answered an unfinished request")
	}
}

// The budget of the request ends with the request: a stream the extender has
// taken over is read for as long as its service wants.
func TestExtenderH3ServiceStreamOutlivesTheRequestBudget(t *testing.T) {
	const headerTimeout = 1 * time.Second
	received := make(chan error, 1)
	taken := make(chan struct{})
	fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
		settings.HeaderTimeout = headerTimeout
		settings.GossipConnHandler = func(conn net.Conn) {
			close(taken)
			_, err := io.ReadFull(conn, make([]byte, 1))
			received <- err
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, _, err := connect.DialExtender(
		ctx,
		fixture.connectSettings(),
		fixture.extenderConfig(connect.ExtenderCarrierQuic),
		&connect.ExtenderDial{Service: connect.ExtenderServiceGossip},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	select {
	case <-taken:
	case <-ctx.Done():
		t.Fatal("the service never received the stream")
	}
	// the budget started before the stream was taken over, so it is over here
	select {
	case err := <-received:
		t.Fatalf("the service's read ended with the request budget: %v", err)
	case <-time.After(2 * headerTimeout):
	}
	if _, err := conn.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-received:
		if err != nil {
			t.Fatalf("the service's read failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the service never received the byte")
	}
}
