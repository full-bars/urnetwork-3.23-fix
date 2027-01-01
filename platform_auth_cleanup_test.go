package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	quic "github.com/quic-go/quic-go"

	"github.com/urnetwork/connect/protocol"
)

// A connection judged once stays judged for its whole life, however many newer
// connections the policy sees: the server proves only on a connection's first
// answer, so judging it again would report a verified connection as failed.
func TestPlatformAuthJudgedConnectionOutlivesCapacity(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	for _, http2 := range []bool{false, true} {
		front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
		settings := DefaultPlatformAuthSettings()
		settings.HttpConnectionCapacity = 1
		policy := newPlatformAuthTestPolicy(t, root, settings)
		now := platformAuthTestNow
		policy.setNowForTest(func() time.Time { return now })
		_, clientA := newPlatformAuthTestApiServer(t, front, http2)
		_, clientB := newPlatformAuthTestApiServer(t, front, http2)
		for _, client := range []*http.Client{clientA, clientB, clientA} {
			platformAuthTestApiRequest(t, policy, client)
		}
		now = now.Add(settings.HttpConnectionGrace)
		outcomes := platformAuthTestOutcomes(policy)
		if outcomes[PlatformAuthOutcomeVerified] != 2 || len(outcomes) != 1 {
			t.Errorf("http2 %t: outcomes = %v, want two verified connections", http2, outcomes)
		}
	}

	// a connection checked at its dial
	settings := DefaultPlatformAuthSettings()
	settings.HttpConnectionCapacity = 1
	policy := newPlatformAuthTestPolicy(t, root, settings)
	connA := &net.TCPConn{}
	connB := &net.TCPConn{}
	policy.markHttpConnectionChecked(connA)
	policy.markHttpConnectionChecked(connB)
	policy.observeHttpResponse(platformAuthTestApiHost, protocol.PlatformServiceApi, connA, 1, "")
	if outcomes := platformAuthTestOutcomes(policy); len(outcomes) != 0 {
		t.Errorf("a connection checked at its dial was judged again: %v", outcomes)
	}
}

// The verdicts of connections that are gone are dropped, so connection churn
// does not grow the policy, and a live connection's is kept.
func TestPlatformAuthGoneConnectionVerdictsAreDropped(t *testing.T) {
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
	live := &net.TCPConn{}
	policy.markHttpConnectionChecked(live)
	gone := func() {
		for range 200 {
			policy.markHttpConnectionChecked(&net.TCPConn{})
		}
	}
	gone()
	// clears the weak keys of the connections nothing holds
	runtime.GC()
	gone()
	if count := len(policy.httpJudged); 201 < count {
		t.Errorf("%d verdicts kept after 200 connections were collected", count)
	}
	policy.observeHttpResponse(platformAuthTestApiHost, protocol.PlatformServiceApi, live, 1, "")
	if outcomes := platformAuthTestOutcomes(policy); len(outcomes) != 0 {
		t.Errorf("a live connection was judged again: %v", outcomes)
	}
	runtime.KeepAlive(live)
}

// A followed redirect is an answer too: the proof on it counts, and each hop
// is asked and judged by its own destination.
func TestPlatformAuthRedirectsAreObservedPerHop(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
	tlsCertificate, pool := platformAuthTestTlsCertificate(t)
	for _, c := range []struct {
		name     string
		apiHosts []string
		target   string
		noFollow bool
		verified uint64
		// what the redirect target saw of the ask
		targetAsked bool
		targetHits  int32
	}{
		{name: "same host", apiHosts: []string{platformAuthTestApiHost}, target: "/end", verified: 1, targetAsked: true, targetHits: 1},
		{name: "cross api host", apiHosts: []string{platformAuthTestApiHost, platformAuthTestConnectHost}, target: "https://" + platformAuthTestConnectHost + "/end", verified: 2, targetAsked: true, targetHits: 1},
		{name: "unchecked host", apiHosts: []string{platformAuthTestApiHost}, target: "https://" + platformAuthTestConnectHost + "/end", verified: 1, targetAsked: false, targetHits: 1},
		{name: "not followed", apiHosts: []string{platformAuthTestApiHost}, target: "/end", noFollow: true, verified: 1, targetHits: 0},
	} {
		for _, http2 := range []bool{false, true} {
			roots, err := protocol.NewPlatformRoots(protocol.PlatformRootKey{Kind: protocol.PlatformKeyKindMlDsa87, PublicKey: root.PublicKey().Bytes()})
			if err != nil {
				t.Fatal(err)
			}
			policy := NewPlatformAuthPolicy(roots, c.apiHosts, nil, "2026.12.9", DefaultPlatformAuthSettings())
			now := platformAuthTestNow
			policy.setNowForTest(func() time.Time { return now })
			policy.SetPostQuantum(true)

			var targetAsked atomic.Bool
			var targetHits atomic.Int32
			type connKey struct{}
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proved := r.Context().Value(connKey{}).(*atomic.Bool)
				asks, _ := ParsePlatformAuthRequestHeader(r.Header.Get(PlatformAuthRequestHeader))
				if asks && proved.CompareAndSwap(false, true) {
					w.Header().Set(PlatformAuthProofHeader, front.proofHeader(t, protocol.PlatformServiceApi, r.TLS))
				}
				if r.URL.Path == "/start" {
					http.Redirect(w, r, c.target, http.StatusFound)
					return
				}
				targetHits.Add(1)
				targetAsked.Store(asks)
			}))
			server.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
				return context.WithValue(ctx, connKey{}, &atomic.Bool{})
			}
			server.EnableHTTP2 = http2
			server.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCertificate}}
			server.StartTLS()
			address := server.Listener.Addr().String()
			transport := &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13},
				DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, address)
				},
				ForceAttemptHTTP2: http2,
			}
			ctx := context.Background()
			if c.noFollow {
				ctx = WithHttpRedirectsDisabled(ctx)
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+platformAuthTestApiHost+"/start", nil)
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Transport: transport, CheckRedirect: apiCheckRedirect}
			armed, attempt := policy.armHttpRequest(request)
			response, err := attempt.do(httpClientForRequest(client, armed), armed)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
			transport.CloseIdleConnections()
			server.Close()

			now = now.Add(policy.settings.HttpConnectionGrace)
			outcomes := platformAuthTestOutcomes(policy)
			if outcomes[PlatformAuthOutcomeVerified] != c.verified || len(outcomes) != 1 {
				t.Errorf("%s http2 %t: outcomes = %v, want %d verified", c.name, http2, outcomes, c.verified)
			}
			if targetHits.Load() != c.targetHits || targetAsked.Load() != c.targetAsked {
				t.Errorf("%s http2 %t: target hits %d asked %t, want %d %t", c.name, http2, targetHits.Load(), targetAsked.Load(), c.targetHits, c.targetAsked)
			}
		}
	}
}

// The proof is released once the 101's check ran: an H1+ session lives long
// and must not keep it. Bytes the platform sent behind the 101 stay readable.
func TestPlatformAuthUpgradedConnectionReleasesProof(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	policy := newPlatformAuthTestPolicy(t, root, nil)
	tlsCertificate, pool := platformAuthTestTlsCertificate(t)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		// one small write, so the frame is prefetched with the 101
		buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + H1FramerProtocol + "\r\n" +
			PlatformAuthProofHeader + ": cHJvb2Y\r\n\r\n")
		framed, err := NewFramedMessageConn(&platformAuthTestWriterConn{Conn: conn, writer: buffered.Writer}, H1FramerProtocol, 1024, nil)
		if err != nil {
			return
		}
		framed.WriteMessage(websocket.BinaryMessage, []byte("prefetched"))
		buffered.Flush()
		// hold the connection until the client closes
		io.Copy(io.Discard, conn)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCertificate}}
	server.StartTLS()
	defer server.Close()
	address := server.Listener.Addr().String()
	dialer := &websocket.Dialer{
		NetDialTLSContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
			return (&tls.Dialer{Config: &tls.Config{RootCAs: pool, ServerName: platformAuthTestConnectHost, MinVersion: tls.VersionTLS13}}).DialContext(ctx, network, address)
		},
	}
	check := policy.h1Check("wss://" + platformAuthTestConnectHost + "/")
	ctx := platformAuthTestWithoutH1UpgradeProbe(context.Background())
	conn, err := dialH1MessagesWithinDeadline(ctx, "wss://"+platformAuthTestConnectHost+"/", http.Header{}, dialer, H1FramerProtocol, 1024, true, nil, "", check)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// the proof was read and judged
	if outcomes := platformAuthTestOutcomes(policy); outcomes[protocol.PlatformAuthReasonMalformed] != 1 {
		t.Fatalf("outcomes = %v", outcomes)
	}
	upgraded := conn.(*FramedMessageConn).Conn.(*httpUpgradeConn)
	if upgraded.platformAuthProof != "" {
		t.Errorf("the upgraded connection holds %d bytes of proof", len(upgraded.platformAuthProof))
	}
	if upgraded.reader == nil || upgraded.reader.Buffered() == 0 {
		t.Fatal("the test sent nothing ahead of the first read")
	}
	_, message, err := conn.ReadMessage()
	if err != nil || string(message) != "prefetched" {
		t.Fatalf("prefetched message = %q, %v", message, err)
	}
}

// Writes go to writer; the rest is the conn's.
type platformAuthTestWriterConn struct {
	net.Conn
	writer io.Writer
}

func (self *platformAuthTestWriterConn) Write(p []byte) (int, error) {
	return self.writer.Write(p)
}

// A QUIC connection to a server that runs serve on it, and the context of a
// refusing or logging check. Test only.
func newPlatformAuthTestQuicPair(t *testing.T, serverConfig *quic.Config, serve func(conn *quic.Conn)) *quic.Conn {
	t.Helper()
	tlsCertificate, pool := platformAuthTestTlsCertificate(t)
	listener, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{tlsCertificate}, NextProtos: []string{"platform-auth-test"}, MinVersion: tls.VersionTLS13}, serverConfig)
	if err != nil {
		t.Fatal(err)
	}
	var served sync.WaitGroup
	served.Add(1)
	go func() {
		defer served.Done()
		conn, err := listener.Accept(context.Background())
		if err != nil {
			return
		}
		serve(conn)
	}()
	conn, err := quic.DialAddr(context.Background(), listener.Addr().String(), &tls.Config{RootCAs: pool, ServerName: platformAuthTestConnectHost, NextProtos: []string{"platform-auth-test"}, MinVersion: tls.VersionTLS13}, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.CloseWithError(0, "")
		listener.Close()
		served.Wait()
	})
	return conn
}

// Whether the client told the server to stop sending on stream, while the
// connection stays up. The wait only bounds a failing run.
func platformAuthTestStopped(conn *quic.Conn, stream *quic.SendStream) bool {
	select {
	case <-stream.Context().Done():
		return conn.Context().Err() == nil
	case <-time.After(5 * time.Second):
		return false
	}
}

// An answer the client gives up on is canceled, so the stream does not stay
// attached to the working connection: a partial answer that stalls, one past
// the reader's limit, and one that starts only after the client stopped
// waiting.
func TestPlatformAuthQuicAbandonedAnswerIsCanceled(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	for _, c := range []struct {
		name   string
		answer []byte
		// the answer starts after the client's check ended
		late    bool
		outcome string
	}{
		{name: "partial", answer: []byte{1}, outcome: PlatformAuthOutcomeUnavailable},
		{name: "past the limit", answer: make([]byte, protocol.PlatformAuthProofMaxSize+1024), outcome: protocol.PlatformAuthReasonMalformed},
		{name: "late", answer: []byte{1}, late: true, outcome: PlatformAuthOutcomeUnavailable},
	} {
		settings := DefaultPlatformAuthSettings()
		settings.QuicProofTimeout = time.Second
		policy := newPlatformAuthTestPolicy(t, root, settings)
		checked := make(chan struct{})
		stopped := make(chan bool, 1)
		conn := newPlatformAuthTestQuicPair(t, &quic.Config{}, func(serverConn *quic.Conn) {
			if c.late {
				<-checked
			}
			stream, err := serverConn.OpenUniStream()
			if err != nil {
				stopped <- false
				return
			}
			// never closed: only the client can end it
			stream.Write(c.answer)
			stopped <- platformAuthTestStopped(serverConn, stream)
		})
		if err := policy.runQuicCheck(context.Background(), platformAuthTestConnectHost, protocol.PlatformServiceConnect, conn, ""); err != nil {
			t.Fatalf("%s: a log mode check refused: %v", c.name, err)
		}
		close(checked)
		if !<-stopped {
			t.Errorf("%s: the answer stream was left open", c.name)
		}
		if outcomes := platformAuthTestOutcomes(policy); outcomes[c.outcome] != 1 {
			t.Errorf("%s: outcomes = %v, want one %s", c.name, outcomes, c.outcome)
		}
	}
}

// A request that cannot be written is reset, not left half open, and its
// report is kept for the next.
func TestPlatformAuthQuicFailedRequestWriteIsCanceled(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	policy := newPlatformAuthTestPolicy(t, root, nil)
	policy.note(platformAuthTestConnectHost, PlatformAuthOutcomeUnavailable)
	readErrs := make(chan error, 1)
	conn := newPlatformAuthTestQuicPair(t, &quic.Config{}, func(serverConn *quic.Conn) {
		// the wait only bounds a failing run
		acceptCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stream, err := serverConn.AcceptUniStream(acceptCtx)
		if err != nil {
			readErrs <- err
			return
		}
		_, err = io.ReadAll(stream)
		readErrs <- err
	})
	err := policy.runQuicCheck(platformAuthTestPastDeadline{context.Background()}, platformAuthTestConnectHost, protocol.PlatformServiceConnect, conn, "")
	if err == nil {
		t.Fatal("the write did not fail")
	}
	var streamErr *quic.StreamError
	if readErr := <-readErrs; !errors.As(readErr, &streamErr) || !streamErr.Remote {
		t.Errorf("the request stream was not reset: %v", readErr)
	}
	if report := policy.takeReport(); report[PlatformAuthOutcomeUnavailable] != 1 {
		t.Errorf("report = %v, want the unsent one kept", report)
	}
}

// A context whose deadline passed and that is never done, so the request
// stream's write fails every time. Test only.
type platformAuthTestPastDeadline struct {
	context.Context
}

func (platformAuthTestPastDeadline) Deadline() (time.Time, bool) {
	return time.Unix(1, 0), true
}
