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
		d.Close()
		newClient := d.HttpClient()
		if newClient == oldClient {
			t.Error("close reused old client")
		}
		newDone := start(newClient, 2)
		synctest.Wait()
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
