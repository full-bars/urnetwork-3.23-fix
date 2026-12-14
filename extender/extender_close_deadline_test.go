package extender

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

// blockedDeadlineStream models a flow-controlled writer which does not run
// between setting and clearing its deadline.
type blockedDeadlineStream struct {
	started   chan struct{}
	expired   chan struct{}
	cleared   chan struct{}
	canceled  chan struct{}
	once      sync.Once
	clearOnce sync.Once
}

func TestExtenderStreamCloseFlowControlledWithDeadlineRace(t *testing.T) {
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	cert := tlsServer.TLS.Certificates[0]
	tlsServer.Close()
	packet, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer packet.Close()
	streams := make(chan *streamConn, 1)
	release := make(chan struct{})
	server := &http3.Server{TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
		streams <- newStreamConn(w.(http3.HTTPStreamer).HTTPStream(), nil, nil)
		<-release
	})}
	go server.Serve(packet)
	defer server.Close()
	defer close(release)
	transport := &http3.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	defer transport.Close()
	client := &http.Client{Transport: transport}
	response, err := client.Get("https://" + packet.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	c := <-streams
	writeDone := make(chan struct{})
	go func() { _, _ = c.Write(make([]byte, 32<<20)); close(writeDone) }()
	select {
	case <-writeDone:
		t.Fatal("write did not block on flow control")
	case <-time.After(200 * time.Millisecond):
	}
	stop := make(chan struct{})
	setterDone := make(chan struct{})
	setterRunning := make(chan struct{})
	var setterOnce sync.Once
	go func() {
		defer close(setterDone)
		for {
			select {
			case <-stop:
				return
			default:
				_ = c.SetDeadline(time.Time{})
				setterOnce.Do(func() { close(setterRunning) })
			}
		}
	}()
	// Close must run while the deadline resets are already in progress.
	<-setterRunning
	done := make(chan struct{})
	go func() { _ = c.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(stop)
		<-setterDone
		_ = transport.Close()
		<-done
		t.Fatal("Close did not interrupt the flow-controlled writer")
	}
	close(stop)
	<-setterDone
	<-writeDone
}

func (s *blockedDeadlineStream) Read([]byte) (int, error) { return 0, net.ErrClosed }
func (s *blockedDeadlineStream) Write([]byte) (int, error) {
	close(s.started)
	<-s.canceled
	return 0, net.ErrClosed
}
func (s *blockedDeadlineStream) Close() error                    { return nil }
func (s *blockedDeadlineStream) CancelRead(quic.StreamErrorCode) {}
func (s *blockedDeadlineStream) CancelWrite(quic.StreamErrorCode) {
	s.once.Do(func() { close(s.canceled) })
}
func (s *blockedDeadlineStream) SetDeadline(t time.Time) error {
	if !t.IsZero() {
		close(s.expired)
		<-s.cleared
	} else {
		s.clearOnce.Do(func() { close(s.cleared) })
	}
	return nil
}
func (s *blockedDeadlineStream) SetReadDeadline(time.Time) error    { return nil }
func (s *blockedDeadlineStream) SetWriteDeadline(t time.Time) error { return s.SetDeadline(t) }

func TestExtenderStreamCloseWithConcurrentDeadlineReset(t *testing.T) {
	s := &blockedDeadlineStream{started: make(chan struct{}), expired: make(chan struct{}), cleared: make(chan struct{}), canceled: make(chan struct{})}
	c := &streamConn{stream: s}
	writeDone := make(chan struct{})
	go func() {
		_, _ = c.Write([]byte("blocked"))
		close(writeDone)
	}()
	<-s.started
	done := make(chan struct{})
	go func() { _ = c.Close(); close(done) }()
	select {
	case <-s.expired:
		_ = c.SetDeadline(time.Time{})
	case <-s.canceled:
		_ = c.SetDeadline(time.Time{})
	case <-done:
		_ = c.SetDeadline(time.Time{})
	case <-time.After(time.Second):
		t.Fatal("Close did not begin")
	}
	select {
	case <-s.cleared:
	default:
		t.Fatal("expected deadline reset to be issued")
	}
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		s.CancelWrite(0)
		<-done
		t.Fatal("Close waited for a flow-controlled write after its deadline was cleared")
	}
	select {
	case <-writeDone:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Write did not unblock after Close")
	}
}
