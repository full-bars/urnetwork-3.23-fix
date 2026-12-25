// The bound on the server name a certificate is issued for (EXTENDER.md B3).

package extender

import (
	"context"
	"crypto/tls"
	"net"
	"strings"
	"testing"
	"time"
)

// Runs one outer handshake with a server name against a server that listens on
// nothing, and returns the client's error.
func handshakeWithServerName(t *testing.T, server *ExtenderServer, serverName string) error {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		server.HandleExtenderConnection(context.Background(), serverConn)
	}()
	defer func() {
		clientConn.Close()
		<-served
	}()
	clientConn.SetDeadline(time.Now().Add(30 * time.Second))
	return tls.Client(clientConn, &tls.Config{
		ServerName:         serverName,
		InsecureSkipVerify: true,
		NextProtos:         []string{"http/1.1"},
	}).Handshake()
}

// The leaf cache bounds how many names it holds and not how long they are, so a
// name longer than any host name is refused before a certificate is issued: 1024
// names of 60 kB would hold over 300 MB. The refusal is the alert a server with no
// certificate for a name sends.
func TestExtenderRefusesAnOverlongServerName(t *testing.T) {
	server := NewExtenderServer(context.Background(), nil, nil, nil, &net.Dialer{}, DefaultExtenderSettings())
	defer server.Close()

	for _, byteCount := range []int{extenderServerNameMaxByteCount + 1, 14000, 60000} {
		err := handshakeWithServerName(t, server, strings.Repeat("x", byteCount))
		if err == nil {
			t.Fatalf("a server name of %d bytes was given a certificate", byteCount)
		}
		if !strings.Contains(err.Error(), "unrecognized name") {
			t.Fatalf("a server name of %d bytes failed with %v, expected the unrecognized name alert", byteCount, err)
		}
	}
	if count := len(server.certificates.serverNameEntries); count != 0 {
		t.Fatalf("cached leaves = %d, expected none for the refused names", count)
	}
}

// Every name up to the bound is still served its own leaf, a name that is not a
// plain host name included.
func TestExtenderServesServerNamesUpToTheBound(t *testing.T) {
	server := NewExtenderServer(context.Background(), nil, nil, nil, &net.Dialer{}, DefaultExtenderSettings())
	defer server.Close()

	serverNames := []string{
		"",
		"one.example",
		"under_score.example",
		strings.Repeat("x", extenderServerNameMaxByteCount),
	}
	for _, serverName := range serverNames {
		if err := handshakeWithServerName(t, server, serverName); err != nil {
			t.Fatalf("a server name of %d bytes was refused: %v", len(serverName), err)
		}
		if _, ok := server.certificates.serverNameEntries[serverName]; !ok {
			t.Fatalf("the leaf of a server name of %d bytes was not cached", len(serverName))
		}
	}
}
