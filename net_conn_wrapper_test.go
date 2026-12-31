package connect

import (
	"context"
	"net"
	"testing"
)

type wrappedTestConn struct {
	net.Conn
}

// ConnWrapper sees every connection the settings dial, and no failed dial.
func TestConnectSettingsConnWrapper(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()

	wrapped := 0
	settings := DefaultConnectSettings()
	settings.ConnWrapper = func(conn net.Conn) net.Conn {
		wrapped += 1
		return &wrappedTestConn{Conn: conn}
	}
	conn, err := settings.DialContext(context.Background(), "tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if _, ok := conn.(*wrappedTestConn); !ok || wrapped != 1 {
		t.Fatalf("conn is %T after %d wraps", conn, wrapped)
	}

	listener.Close()
	if conn, err := settings.DialContext(context.Background(), "tcp", address); err == nil {
		conn.Close()
		t.Fatal("the closed listener accepted a dial")
	}
	if wrapped != 1 {
		t.Fatalf("a failed dial was wrapped")
	}
}
