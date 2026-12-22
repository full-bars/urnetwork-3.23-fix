package connect

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientStrategyApiTransportsCapConnectionsPerHost(t *testing.T) {
	if DefaultClientStrategySettings().HttpMaxConnsPerHost != 2 {
		t.Fatalf("default HttpMaxConnsPerHost = %d, want 2", DefaultClientStrategySettings().HttpMaxConnsPerHost)
	}

	for _, capValue := range []int{2, 5, 0, -1} {
		settings := DefaultClientStrategySettings()
		settings.HttpMaxConnsPerHost = capValue
		dialer := &clientDialer{settings: settings}
		client := dialer.HttpClient()
		tr := client.Transport.(*http.Transport)
		if tr.MaxConnsPerHost != capValue {
			t.Fatalf("HttpMaxConnsPerHost=%d: Transport.MaxConnsPerHost = %d, want %d", capValue, tr.MaxConnsPerHost, capValue)
		}
	}
}

func TestHttpMaxConnsPerHostBurstCompletesOnTheCappedConnections(t *testing.T) {
	var serverConnCount atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	server.EnableHTTP2 = true
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			serverConnCount.Add(1)
		}
	}
	server.StartTLS()
	defer server.Close()

	settings := DefaultClientStrategySettings()
	settings.HttpMaxConnsPerHost = 2

	var dialCount atomic.Int32
	dialRelease := make(chan struct{})
	twoDialsStarted := make(chan struct{})
	dialer := &clientDialer{
		settings: settings,
		httpDialTlsContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			if dialCount.Add(1) == 2 {
				close(twoDialsStarted)
			}
			select {
			case <-dialRelease:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			tlsConfig := server.TLS.Clone()
			tlsConfig.InsecureSkipVerify = true
			tlsConfig.NextProtos = []string{"h2", "http/1.1"}
			return (&tls.Dialer{Config: tlsConfig}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}

	client := dialer.HttpClient()
	const burst = 8
	var wg sync.WaitGroup
	errs := make(chan error, burst)
	for range burst {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(server.URL + "/hello")
			if err != nil {
				errs <- err
				return
			}
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}()
	}

	select {
	case <-twoDialsStarted:
	case <-time.After(5 * time.Second):
		close(dialRelease)
		t.Fatal("timed out waiting for two dials")
	}
	// Give any uncapped goroutines a moment to attempt extra dials if broken.
	time.Sleep(50 * time.Millisecond)
	if got := dialCount.Load(); got != 2 {
		close(dialRelease)
		t.Fatalf("dials in flight = %d, want 2", got)
	}
	close(dialRelease)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("burst request failed: %v", err)
		}
	}
	if got := serverConnCount.Load(); got > 2 {
		t.Fatalf("server saw %d connections, want at most 2", got)
	}
}
