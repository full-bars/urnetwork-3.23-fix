package connect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/net/proxy"
)

func TestClassifySocks5GreetingReply(t *testing.T) {
	cases := []struct {
		name  string
		reply []byte
		want  ProxyDialStage
	}{
		{"empty", nil, ProxyDialStageGreetingSilent},
		{"http 400", []byte("HTTP/1.1 400 Bad Request\r\n"), ProxyDialStageGreetingHTTP},
		{"http 407", []byte("HTTP/1.0 407 Proxy Authentication Required\r\n"), ProxyDialStageGreetingHTTP},
		{"http prefix only", []byte("HTTP"), ProxyDialStageGreetingHTTP},
		{"valid no auth", []byte{0x05, 0x00}, ProxyDialStageConnect},
		{"valid userpass auth", []byte{0x05, 0x02}, ProxyDialStageAuth},
		{"no acceptable method", []byte{0x05, 0xff}, ProxyDialStageAuth},
		{"truncated 1 byte", []byte{0x05}, ProxyDialStageGreetingNonSocks},
		{"non socks banner", []byte("SSH-2.0-OpenSSH"), ProxyDialStageGreetingNonSocks},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifySocks5GreetingReply(tc.reply); got != tc.want {
				t.Fatalf("ClassifySocks5GreetingReply(%q) = %v, want %v", tc.reply, got, tc.want)
			}
		})
	}
}

func startFakeProxyServer(t *testing.T, handler func(net.Conn)) string {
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

func readGreeting(conn net.Conn) bool {
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil {
		return false
	}
	if head[1] == 0 {
		return true
	}
	methods := make([]byte, int(head[1]))
	_, err := io.ReadFull(conn, methods)
	return err == nil
}

func TestProxyDialStage_AllStages(t *testing.T) {
	t.Run("tcp_connect_refused", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()

		ps := &ProxySettings{Index: 1, Network: "tcp", Address: addr}
		defer ClearProxyDialOutcome(ps.Key())
		dial := ps.NewDialContext(context.Background(), &net.Dialer{Timeout: time.Second})
		_, err = dial(context.Background(), "tcp", "127.0.0.1:443")
		if err == nil {
			t.Fatal("expected dial error")
		}
		stage, _, ok := ProxyDialStageOf(err)
		if !ok || stage != ProxyDialStageTCPConnect {
			t.Fatalf("stage = (%v, %v), want (%v, true)", stage, ok, ProxyDialStageTCPConnect)
		}
	})

	t.Run("http_400_reply", func(t *testing.T) {
		addr := startFakeProxyServer(t, func(c net.Conn) {
			readGreeting(c)
			_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n"))
		})
		ps := &ProxySettings{Index: 2, Network: "tcp", Address: addr}
		defer ClearProxyDialOutcome(ps.Key())
		dial := ps.NewDialContext(context.Background(), &net.Dialer{Timeout: time.Second})
		_, err := dial(context.Background(), "tcp", "127.0.0.1:443")
		if err == nil {
			t.Fatal("expected dial error")
		}
		stage, reply, ok := ProxyDialStageOf(err)
		if !ok || stage != ProxyDialStageGreetingHTTP {
			t.Fatalf("stage = (%v, %v, reply=%q), want %v", stage, ok, reply, ProxyDialStageGreetingHTTP)
		}
		if !bytes.HasPrefix(reply, []byte("HTTP/")) {
			t.Fatalf("captured reply = %q, want HTTP/ prefix", reply)
		}
	})

	t.Run("http_407_reply", func(t *testing.T) {
		addr := startFakeProxyServer(t, func(c net.Conn) {
			readGreeting(c)
			_, _ = c.Write([]byte("HTTP/1.0 407 Proxy Authentication Required\r\n\r\n"))
		})
		ps := &ProxySettings{Index: 3, Network: "tcp", Address: addr}
		defer ClearProxyDialOutcome(ps.Key())
		dial := ps.NewDialContext(context.Background(), &net.Dialer{Timeout: time.Second})
		_, err := dial(context.Background(), "tcp", "127.0.0.1:443")
		if err == nil {
			t.Fatal("expected dial error")
		}
		stage, _, ok := ProxyDialStageOf(err)
		if !ok || stage != ProxyDialStageGreetingHTTP {
			t.Fatalf("stage = (%v, %v), want %v", stage, ok, ProxyDialStageGreetingHTTP)
		}
	})

	t.Run("silent_eof_zero_bytes", func(t *testing.T) {
		addr := startFakeProxyServer(t, func(c net.Conn) {
			readGreeting(c)
		})
		ps := &ProxySettings{Index: 4, Network: "tcp", Address: addr}
		defer ClearProxyDialOutcome(ps.Key())
		dial := ps.NewDialContext(context.Background(), &net.Dialer{Timeout: time.Second})
		_, err := dial(context.Background(), "tcp", "127.0.0.1:443")
		if err == nil {
			t.Fatal("expected dial error")
		}
		stage, _, ok := ProxyDialStageOf(err)
		if !ok || stage != ProxyDialStageGreetingSilent {
			t.Fatalf("stage = (%v, %v), want %v", stage, ok, ProxyDialStageGreetingSilent)
		}
	})

	t.Run("silent_timeout", func(t *testing.T) {
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		addr := startFakeProxyServer(t, func(c net.Conn) {
			readGreeting(c)
			<-release
		})
		ps := &ProxySettings{Index: 5, Network: "tcp", Address: addr}
		defer ClearProxyDialOutcome(ps.Key())
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		dial := ps.NewDialContext(ctx, &net.Dialer{Timeout: time.Second})
		_, err := dial(ctx, "tcp", "127.0.0.1:443")
		if err == nil {
			t.Fatal("expected dial timeout")
		}
		stage, _, ok := ProxyDialStageOf(err)
		if !ok || stage != ProxyDialStageGreetingSilent {
			t.Fatalf("stage = (%v, %v), want %v", stage, ok, ProxyDialStageGreetingSilent)
		}
		out, ok := LastProxyDialOutcome(ps.Key())
		if !ok || out.Stage != ProxyDialStageGreetingSilent {
			t.Fatalf("LastProxyDialOutcome = (%+v, %v), want %v", out, ok, ProxyDialStageGreetingSilent)
		}
	})

	t.Run("truncated_greeting_reply", func(t *testing.T) {
		addr := startFakeProxyServer(t, func(c net.Conn) {
			readGreeting(c)
			_, _ = c.Write([]byte{0x05})
		})
		ps := &ProxySettings{Index: 6, Network: "tcp", Address: addr}
		defer ClearProxyDialOutcome(ps.Key())
		dial := ps.NewDialContext(context.Background(), &net.Dialer{Timeout: time.Second})
		_, err := dial(context.Background(), "tcp", "127.0.0.1:443")
		if err == nil {
			t.Fatal("expected dial error")
		}
		stage, _, ok := ProxyDialStageOf(err)
		if !ok || stage != ProxyDialStageGreetingNonSocks {
			t.Fatalf("stage = (%v, %v), want %v", stage, ok, ProxyDialStageGreetingNonSocks)
		}
	})

	t.Run("socks5_auth_rejected", func(t *testing.T) {
		addr := startFakeProxyServer(t, func(c net.Conn) {
			if !readGreeting(c) {
				return
			}
			_, _ = c.Write([]byte{0x05, 0x02})
			buf := make([]byte, 64)
			_, _ = c.Read(buf)
			_, _ = c.Write([]byte{0x01, 0x01})
		})
		ps := &ProxySettings{
			Index:   7,
			Network: "tcp",
			Address: addr,
			Auth:    &proxy.Auth{User: "u", Password: "p"},
		}
		defer ClearProxyDialOutcome(ps.Key())
		dial := ps.NewDialContext(context.Background(), &net.Dialer{Timeout: time.Second})
		_, err := dial(context.Background(), "tcp", "127.0.0.1:443")
		if err == nil {
			t.Fatal("expected auth error")
		}
		stage, _, ok := ProxyDialStageOf(err)
		if !ok || stage != ProxyDialStageAuth {
			t.Fatalf("stage = (%v, %v), want %v", stage, ok, ProxyDialStageAuth)
		}
	})

	t.Run("socks5_connect_failed", func(t *testing.T) {
		addr := startFakeProxyServer(t, func(c net.Conn) {
			if !readGreeting(c) {
				return
			}
			_, _ = c.Write([]byte{0x05, 0x00})
			buf := make([]byte, 64)
			_, _ = c.Read(buf)
			// REP=0x04 (host unreachable)
			_, _ = c.Write([]byte{0x05, 0x04, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		})
		ps := &ProxySettings{Index: 8, Network: "tcp", Address: addr}
		defer ClearProxyDialOutcome(ps.Key())
		dial := ps.NewDialContext(context.Background(), &net.Dialer{Timeout: time.Second})
		_, err := dial(context.Background(), "tcp", "127.0.0.1:443")
		if err == nil {
			t.Fatal("expected connect error")
		}
		stage, _, ok := ProxyDialStageOf(err)
		if !ok || stage != ProxyDialStageConnect {
			t.Fatalf("stage = (%v, %v), want %v", stage, ok, ProxyDialStageConnect)
		}
	})

	t.Run("socks5_established", func(t *testing.T) {
		addr := startFakeProxyServer(t, func(c net.Conn) {
			if !readGreeting(c) {
				return
			}
			_, _ = c.Write([]byte{0x05, 0x00})
			buf := make([]byte, 64)
			_, _ = c.Read(buf)
			_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 80})
			_, _ = c.Write([]byte("hello"))
		})
		ps := &ProxySettings{Index: 9, Network: "tcp", Address: addr}
		defer ClearProxyDialOutcome(ps.Key())
		dial := ps.NewDialContext(context.Background(), &net.Dialer{Timeout: time.Second})
		conn, err := dial(context.Background(), "tcp", "127.0.0.1:443")
		if err != nil {
			t.Fatalf("unexpected dial error: %v", err)
		}
		defer conn.Close()
		out, ok := LastProxyDialOutcome(ps.Key())
		if !ok || out.Stage != ProxyDialStageEstablished {
			t.Fatalf("LastProxyDialOutcome = (%+v, %v), want %v", out, ok, ProxyDialStageEstablished)
		}
		got := make([]byte, 5)
		if _, err := io.ReadFull(conn, got); err != nil {
			t.Fatalf("read payload: %v", err)
		}
		if string(got) != "hello" {
			t.Fatalf("payload = %q, want hello", got)
		}
	})
}

func TestProxyHealthErrorSummary_Stages(t *testing.T) {
	base := errors.New("boom")
	cases := []struct {
		stage ProxyDialStage
		want  string
	}{
		{ProxyDialStageGreetingHTTP, "http proxy (needs socks5)"},
		{ProxyDialStageGreetingNonSocks, "http proxy (needs socks5)"},
		{ProxyDialStageGreetingSilent, "socks5 handshake silent (http proxy?)"},
		{ProxyDialStageAuth, "socks5 auth rejected"},
		{ProxyDialStageTCPConnect, "proxy tcp connect failed"},
		{ProxyDialStageConnect, "proxy tunnel failed"},
	}
	for _, tc := range cases {
		err := WrapProxyDialStage(1, tc.stage, nil, base)
		if got := proxyHealthErrorSummary(err); got != tc.want {
			t.Fatalf("stage %v: summary = %q, want %q", tc.stage, got, tc.want)
		}
	}
}
