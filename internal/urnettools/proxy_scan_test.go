package urnettools

import (
	"bufio"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

func TestProxyScanCommandWiring(t *testing.T) {
	dir := shortSocketDir(t)
	ln, err := net.Listen("unix", filepath.Join(dir, "provider.sock"))
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	gotCh := make(chan controlRequest, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			return
		}
		var req controlRequest
		if err := json.Unmarshal(line, &req); err != nil {
			return
		}
		gotCh <- req
		_ = json.NewEncoder(conn).Encode(controlResponse{OK: true, Value: "started"})
	}()

	p := Provider{StateDir: dir, User: "test"}
	if err := cmdProxyScanTarget(p, false); err != nil {
		t.Fatalf("scan target: %v", err)
	}
	got := <-gotCh
	if got.Cmd != "proxy_scan" {
		t.Fatalf("command=%q, want proxy_scan", got.Cmd)
	}
}

func TestProxyHelpListsScan(t *testing.T) {
	help := newProxyCmd().Long
	if !strings.Contains(help, "scan") {
		t.Fatalf("proxy help does not list scan: %s", help)
	}
}

func TestProxyScanRejectsEmptyStateDir(t *testing.T) {
	prev := sendProxyScanRequest
	t.Cleanup(func() { sendProxyScanRequest = prev })
	called := false
	sendProxyScanRequest = func(sockPath string) (controlResponse, error) {
		called = true
		return controlResponse{OK: true, Value: "started"}, nil
	}

	if err := cmdProxyScanTarget(Provider{User: "test"}, false); err == nil {
		t.Fatal("expected error when StateDir is empty, got nil")
	}
	if called {
		t.Fatal("sendProxyScanRequest was called with empty StateDir")
	}
	if err := cmdProxyScanTarget(Provider{User: "test"}, true); err != nil {
		t.Fatalf("dry-run with empty StateDir failed: %v", err)
	}
}
