package extender

import (
	"context"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

// Sends part of a hello and then times out, recording every deadline set.
type halfHelloConn struct {
	net.Conn
	sent      bool
	deadlines []time.Time
}

func (self *halfHelloConn) Read(p []byte) (int, error) {
	if !self.sent {
		self.sent = true
		// a handshake record header that promises more than follows
		return copy(p, []byte{0x16, 0x03, 0x01, 0x02, 0x00, 0x01}), nil
	}
	return 0, os.ErrDeadlineExceeded
}

func (self *halfHelloConn) SetDeadline(t time.Time) error {
	self.deadlines = append(self.deadlines, t)
	return nil
}

func (self *halfHelloConn) Write(p []byte) (int, error)      { return len(p), nil }
func (self *halfHelloConn) Close() error                     { return nil }
func (self *halfHelloConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (self *halfHelloConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (self *halfHelloConn) SetReadDeadline(time.Time) error  { return nil }
func (self *halfHelloConn) SetWriteDeadline(time.Time) error { return nil }

var _ io.ReadWriteCloser = (*halfHelloConn)(nil)

// The peek and the handshake share one budget: a half-sent hello is not held
// for a second HeaderTimeout.
func TestCamouflagePeekAndHandshakeShareOneDeadline(t *testing.T) {
	settings := DefaultExtenderSettings()
	settings.CamouflageEnabled = true
	settings.IdentityKeySeed = make([]byte, 32)
	server := NewExtenderServer(context.Background(), nil, nil, nil, &net.Dialer{}, settings)
	defer server.CloseAndWait()

	conn := &halfHelloConn{}
	server.HandleExtenderConnection(context.Background(), conn)

	if len(conn.deadlines) < 2 {
		t.Fatalf("expected a peek and a handshake deadline, got %d", len(conn.deadlines))
	}
	for _, deadline := range conn.deadlines[1:] {
		if !deadline.Equal(conn.deadlines[0]) {
			t.Fatalf("the hello got a second budget: %v then %v", conn.deadlines[0], deadline)
		}
	}
}
