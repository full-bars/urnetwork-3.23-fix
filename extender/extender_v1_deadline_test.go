// The header deadline of a v1 request (EXTENDER.md A9).

package extender

import (
	"context"
	"net"
	"testing"
	"time"
)

// A connection that hands out one byte per read and never ends, and that keeps
// the read deadline it was given last. It has no clock of its own.
type trickleConn struct {
	net.Conn
	readCount     int
	readDeadlines []time.Time
}

func (self *trickleConn) Read(b []byte) (int, error) {
	self.readCount += 1
	b[0] = 0xff
	return 1, nil
}

func (self *trickleConn) SetDeadline(deadline time.Time) error {
	return self.SetReadDeadline(deadline)
}

func (self *trickleConn) SetReadDeadline(deadline time.Time) error {
	self.readDeadlines = append(self.readDeadlines, deadline)
	return nil
}

// The header budget is set once, before the first byte, and covers the whole v1
// header. A deadline that each read renewed let a client that sent one byte at a
// time hold its connection for hours before any secret was checked.
func TestExtenderV1HeaderReadsDoNotRenewTheDeadline(t *testing.T) {
	server := NewExtenderServer(context.Background(), nil, nil, nil, &net.Dialer{}, DefaultExtenderSettings())
	defer server.Close()
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	conn := &trickleConn{Conn: serverConn}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// the header does not parse, so the request ends with its last byte
	server.handleV1Connection(ctx, cancel, conn, 64)
	if conn.readCount != 64 {
		t.Fatalf("reads = %d, expected the 64 bytes of the header", conn.readCount)
	}
	if count := len(conn.readDeadlines); count != 0 {
		t.Fatalf("the header reads changed the deadline %d times, expected the header budget to stand", count)
	}
}

// The same over the wire: a client that keeps sending is dropped at the header
// deadline, though each byte arrives well inside the relay read timeout.
func TestExtenderDropsAV1ClientThatTricklesItsHeader(t *testing.T) {
	fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
		settings.HeaderTimeout = 2 * time.Second
		settings.ReadTimeout = 60 * time.Second
	})
	conn := dialHandshakedExtenderConn(t, fixture)
	if _, err := conn.Write([]byte{0, 0, 4, 0}); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	written := make(chan struct{})
	go func() {
		defer close(written)
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
			if _, err := conn.Write([]byte{1}); err != nil {
				return
			}
		}
	}()
	defer func() {
		close(stop)
		<-written
	}()

	// the server sends nothing on v1, so the read ends only when it closes
	conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	_, err := conn.Read(make([]byte, 1))
	if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatal("a client that trickles its header was still connected ten header budgets later")
	}
	if err == nil {
		t.Fatal("the extender answered an unfinished header")
	}
}
