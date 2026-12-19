package connect

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestAPIConnectionCapAndReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultClientStrategySettings()
		settings.HttpMaxConnsPerHost = 2
		var dials atomic.Int32
		release := make(chan struct{})
		d := &clientDialer{settings: settings}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := &ClientStrategy{dialers: map[*clientDialer]bool{d: true}}
		strategy.listenForNetworkChanges(ctx)
		defer strategy.Close()
		d.httpDialTlsContext = func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			<-release
			return nil, errors.New("test dial closed")
		}
		start := func(client *http.Client, count int) <-chan struct{} {
			done := make(chan struct{}, count)
			for range count {
				go func() { _, _ = client.Get("https://example.invalid/"); done <- struct{}{} }()
			}
			return done
		}
		oldClient := d.HttpClient()
		oldDone := start(oldClient, 4)
		synctest.Wait()
		if got := dials.Load(); got != 2 {
			t.Errorf("old pool started %d dials, want 2", got)
		}
		NetworkChanged()
		newClient := strategy.httpClientForDialer(d)
		if newClient == oldClient {
			t.Error("close reused old client")
		}
		newDone := start(newClient, 2)
		synctest.Wait()
		if strategy.httpClientForDialer(d) != newClient {
			t.Error("worker retired the new pool twice")
		}
		if got := dials.Load(); got != 4 {
			t.Errorf("new pool total dials %d, want 4", got)
		}
		close(release)
		for range 4 {
			<-oldDone
		}
		for range 2 {
			<-newDone
		}
		d.Close()
	})
}

func TestAPIPlainHTTPPoolIsUncappedAndClosed(t *testing.T) {
	settings := DefaultClientStrategySettings()
	d := &clientDialer{settings: settings}
	client := d.HttpClient()
	transport := client.Transport.(*http.Transport)
	plain := d.plainHTTPTransport
	if plain == nil || plain.MaxConnsPerHost != 0 || transport.MaxConnsPerHost != 2 {
		t.Fatalf("unexpected transport limits: https=%d plain=%v", transport.MaxConnsPerHost, plain)
	}
	d.Close()
	if d.httpClient != nil || d.plainHTTPTransport != nil {
		t.Fatal("close retained a transport")
	}
}

func TestAPIConnectionListenerStopsOnContextCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		d := &clientDialer{settings: DefaultClientStrategySettings()}
		strategy := &ClientStrategy{dialers: map[*clientDialer]bool{d: true}}
		strategy.listenForNetworkChanges(ctx)
		defer strategy.Close()
		before := d.HttpClient()
		cancel()
		synctest.Wait()
		NetworkChanged()
		if got := strategy.httpClientForDialer(d); got != before {
			t.Fatal("cancelled strategy still receives network changes")
		}
	})
}

// NetworkChanged must return while pool retirement is blocked on the strategy.
func TestAPIConnectionNetworkChangeDoesNotBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		d := &clientDialer{settings: DefaultClientStrategySettings()}
		strategy := &ClientStrategy{dialers: map[*clientDialer]bool{d: true}}
		strategy.listenForNetworkChanges(ctx)
		defer strategy.Close()
		before := strategy.httpClientForDialer(d)
		strategy.mutex.Lock()
		NetworkChanged()
		strategy.mutex.Unlock()
		synctest.Wait()
		if strategy.httpClientForDialer(d) == before {
			t.Error("old pool survived network change")
		}
	})
}

func TestAPIConnectionStrategyCloseReleasesPools(t *testing.T) {
	d := &clientDialer{settings: DefaultClientStrategySettings()}
	strategy := &ClientStrategy{dialers: map[*clientDialer]bool{d: true}}
	strategy.listenForNetworkChanges(context.Background())
	_ = strategy.httpClientForDialer(d)
	strategy.Close()
	if d.httpClient != nil || d.plainHTTPTransport != nil {
		t.Fatal("strategy close retained a pool")
	}
}
