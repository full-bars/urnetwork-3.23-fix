package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"golang.org/x/net/proxy"
)

func startLoopbackTCPServer(t *testing.T, handler func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				handler(conn)
			}(c)
		}
	}()
	return ln.Addr().String()
}

func TestHTTPProxyConfirmTargetHostPort(t *testing.T) {
	if got := httpProxyConfirmTargetHostPort(""); got != "api.bringyour.com:443" {
		t.Fatalf("default target = %q, want api.bringyour.com:443", got)
	}
	if got := httpProxyConfirmTargetHostPort("https://example.test"); got != "example.test:443" {
		t.Fatalf("https target = %q, want example.test:443", got)
	}
	if got := httpProxyConfirmTargetHostPort("http://example.test:8080/v1"); got != "example.test:8080" {
		t.Fatalf("custom port target = %q, want example.test:8080", got)
	}
}

func TestProbeHTTPProxyConnect_Cases(t *testing.T) {
	t.Run("http_407_with_basic_auth", func(t *testing.T) {
		var gotReq string
		var mu sync.Mutex
		addr := startLoopbackTCPServer(t, func(c net.Conn) {
			br := bufio.NewReader(c)
			var lines []string
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				lines = append(lines, line)
				if line == "\r\n" {
					break
				}
			}
			mu.Lock()
			gotReq = strings.Join(lines, "")
			mu.Unlock()
			_, _ = c.Write([]byte("HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n"))
		})

		ps := &connect.ProxySettings{
			Index:   1,
			Network: "tcp",
			Address: addr,
			Auth:    &proxy.Auth{User: "alice", Password: "secret"},
		}
		ok := probeHTTPProxyConnect(context.Background(), ps, "api.bringyour.com:443", time.Second, nil)
		if !ok {
			t.Fatal("expected HTTP 407 CONNECT reply to be confirmed")
		}
		mu.Lock()
		req := gotReq
		mu.Unlock()
		wantAuth := "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret"))
		if !strings.Contains(req, "CONNECT api.bringyour.com:443 HTTP/1.1\r\n") ||
			!strings.Contains(req, "Host: api.bringyour.com:443\r\n") ||
			!strings.Contains(req, wantAuth+"\r\n") {
			t.Fatalf("unexpected CONNECT request:\n%q", req)
		}
	})

	t.Run("http_200_closes_immediately_without_extra_data", func(t *testing.T) {
		extraBytes := make(chan int, 1)
		addr := startLoopbackTCPServer(t, func(c net.Conn) {
			br := bufio.NewReader(c)
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					extraBytes <- -1
					return
				}
				if line == "\r\n" {
					break
				}
			}
			_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			buf := make([]byte, 32)
			n, _ := br.Read(buf)
			extraBytes <- n
		})

		ps := &connect.ProxySettings{Index: 2, Network: "tcp", Address: addr}
		if !probeHTTPProxyConnect(context.Background(), ps, "api.bringyour.com:443", time.Second, nil) {
			t.Fatal("expected HTTP 200 CONNECT reply to be confirmed")
		}
		if n := <-extraBytes; n != 0 {
			t.Fatalf("client sent %d extra bytes after 200 reply, want 0", n)
		}
	})

	t.Run("dead_port_not_confirmed", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()

		ps := &connect.ProxySettings{Index: 3, Network: "tcp", Address: addr}
		if probeHTTPProxyConnect(context.Background(), ps, "api.bringyour.com:443", 300*time.Millisecond, nil) {
			t.Fatal("dead port must not be confirmed")
		}
	})

	t.Run("silent_port_respects_timeout_and_stays_unconfirmed", func(t *testing.T) {
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		addr := startLoopbackTCPServer(t, func(c net.Conn) {
			buf := make([]byte, 256)
			_, _ = c.Read(buf)
			<-release
		})

		ps := &connect.ProxySettings{Index: 4, Network: "tcp", Address: addr}
		start := time.Now()
		if probeHTTPProxyConnect(context.Background(), ps, "api.bringyour.com:443", 120*time.Millisecond, nil) {
			t.Fatal("silent port must not be confirmed")
		}
		if elapsed := time.Since(start); elapsed > 800*time.Millisecond {
			t.Fatalf("probe took %v, expected bounded by 120ms timeout", elapsed)
		}
	})

	t.Run("socks5_server_not_confirmed", func(t *testing.T) {
		addr := startLoopbackTCPServer(t, func(c net.Conn) {
			buf := make([]byte, 64)
			_, _ = c.Read(buf)
			_, _ = c.Write([]byte{0x05, 0x00})
		})

		ps := &connect.ProxySettings{Index: 5, Network: "tcp", Address: addr}
		if probeHTTPProxyConnect(context.Background(), ps, "api.bringyour.com:443", time.Second, nil) {
			t.Fatal("SOCKS5 reply must not be confirmed as HTTP")
		}
	})
}

func TestHTTPProxyConfirmer_CapConcurrencyAndOnePerProxy(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var totalCalls atomic.Int32
	var seenMu sync.Mutex
	seenIndices := make([]int, 0, 20)

	c := newHTTPProxyConfirmer(nil)
	c.maxPerRun = 20
	c.maxConcurrent = 3
	c.probeFn = func(ctx context.Context, ps *connect.ProxySettings, targetHostPort string, timeout time.Duration, dialFn httpProxyConfirmDialFunc) bool {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		totalCalls.Add(1)
		seenMu.Lock()
		seenIndices = append(seenIndices, ps.Index)
		seenMu.Unlock()
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)
		return true
	}

	// Schedule 30 proxies; also schedule proxy 1 twice to verify one-per-proxy.
	for i := 1; i <= 30; i++ {
		ps := &connect.ProxySettings{
			Index:   i,
			Network: "tcp",
			Address: fmt.Sprintf("127.0.0.1:%d", 20000+i),
		}
		c.Schedule(context.Background(), ps, DefaultApiUrl, nil)
	}
	dup := &connect.ProxySettings{Index: 1, Network: "tcp", Address: "127.0.0.1:20001"}
	if c.Schedule(context.Background(), dup, DefaultApiUrl, nil) {
		t.Fatal("duplicate proxy must not be scheduled twice")
	}

	c.Wait()

	if got := totalCalls.Load(); got != 20 {
		t.Fatalf("total confirmations = %d, want 20", got)
	}
	if got := maxInFlight.Load(); got > 3 {
		t.Fatalf("max concurrent confirmations = %d, want <= 3", got)
	}
	if got := maxInFlight.Load(); got < 2 {
		t.Fatalf("expected concurrent confirmations, maxInFlight = %d", got)
	}
}

func TestHTTPProxyTracker_ConfirmedBlockAndNoLeak(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	tracker := newHTTPProxyTracker(func() time.Time { return now })
	tracker.SetTotalProxies(5)

	lines := tracker.RecordConfirmedHTTP(3, "198.51.100.3:8080|secretuser", "198.51.100.3:8080")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines (proxy confirmed + block), got %#v", lines)
	}
	if lines[0] != "proxy 3 is an HTTP proxy. URnetwork needs SOCKS5." {
		t.Fatalf("line[0] = %q", lines[0])
	}
	if !strings.Contains(lines[1], "==== PROXY CONFIG PROBLEM ====") ||
		!strings.Contains(lines[1], "1 of 5 proxies are HTTP proxies. URnetwork providers only support SOCKS5 proxies.") {
		t.Fatalf("line[1] = %q", lines[1])
	}
	joined := strings.Join(lines, "\n")
	for _, forbidden := range []string{"198.51.100.3", "secretuser", "CONNECT", "Proxy-Authorization"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("confirmed output leaked %q:\n%s", forbidden, joined)
		}
	}
	if !tracker.IsConfirmedHTTP("198.51.100.3:8080|secretuser") {
		t.Fatal("expected IsConfirmedHTTP to be true")
	}

	// Silence io import check if needed.
	_ = io.EOF
}
