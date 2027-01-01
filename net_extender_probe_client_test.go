package connect

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// Waits for a signal from the test's own goroutine, failing instead of
// hanging if the owner never reaches it.
func waitProbeClientSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

// The end of the request closes the socket the client dialed and refuses a
// later dial without touching the transport's dialer again.
func TestOwnOneRequestHttpClientRetiresSocketAndRefusesLaterDials(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()

	dialCount := 0
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
				dialCount++
				if 1 < dialCount {
					return nil, errors.New("unexpected second dial")
				}
				return clientConn, nil
			},
		},
	}
	release := ownOneRequestHttpClient(client)

	// The server side answers the request and keeps the connection open; the
	// read blocks until retirement closes the client's socket.
	socketClosed := make(chan struct{})
	go func() {
		defer close(socketClosed)
		reader := bufio.NewReader(serverConn)
		if _, err := http.ReadRequest(reader); err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		if _, err := io.WriteString(serverConn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"); err != nil {
			t.Errorf("write response: %v", err)
			return
		}
		var buf [1]byte
		serverConn.Read(buf[:])
	}()

	response, err := client.Get("http://probe.invalid/hello")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(body) != "ok" {
		t.Fatalf("body = %q, expected %q", body, "ok")
	}
	if dialCount != 1 {
		t.Fatalf("dial count = %d, expected 1", dialCount)
	}

	release()
	waitProbeClientSignal(t, socketClosed, "the client socket to close")

	_, err = client.Get("http://probe.invalid/again")
	if err == nil {
		t.Fatal("a request after retirement passed")
	}
	if !errors.Is(err, errExtenderProbeClientRetired) {
		t.Fatalf("error after retirement = %v, expected the retirement refusal", err)
	}
	if dialCount != 1 {
		t.Fatalf("dial count = %d after retirement, expected 1", dialCount)
	}
	// The owner's release is idempotent.
	release()
}

// A dial still in flight is canceled when the request ends.
func TestOwnOneRequestHttpClientCancelsDialInFlight(t *testing.T) {
	dialStarted := make(chan struct{})
	dialCanceled := make(chan struct{})
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
				close(dialStarted)
				<-ctx.Done()
				close(dialCanceled)
				return nil, ctx.Err()
			},
		},
	}
	release := ownOneRequestHttpClient(client)

	requestErr := make(chan error, 1)
	go func() {
		_, err := client.Get("http://probe.invalid/hello")
		requestErr <- err
	}()
	waitProbeClientSignal(t, dialStarted, "the dial to start")

	release()
	waitProbeClientSignal(t, dialCanceled, "the dial context to be canceled")

	select {
	case err := <-requestErr:
		if err == nil {
			t.Fatal("the canceled request passed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the canceled request to return")
	}
}

// A dial that answers after retirement is refused and its connection closed.
func TestOwnOneRequestHttpClientRefusesDialReturningAfterRetire(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()

	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
				close(dialStarted)
				<-releaseDial
				return clientConn, nil
			},
		},
	}
	release := ownOneRequestHttpClient(client)

	requestErr := make(chan error, 1)
	go func() {
		_, err := client.Get("http://probe.invalid/hello")
		requestErr <- err
	}()
	waitProbeClientSignal(t, dialStarted, "the dial to start")

	release()
	close(releaseDial)

	select {
	case err := <-requestErr:
		if !errors.Is(err, errExtenderProbeClientRetired) {
			t.Fatalf("request error = %v, expected the retirement refusal", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the refused request to return")
	}

	// The connection the transport received has been closed on the other end.
	socketClosed := make(chan struct{})
	go func() {
		defer close(socketClosed)
		var buf [1]byte
		serverConn.Read(buf[:])
	}()
	waitProbeClientSignal(t, socketClosed, "the returned connection to close")
}
