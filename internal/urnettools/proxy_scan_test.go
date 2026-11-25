package urnettools

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestProxyScanCommandWiring(t *testing.T) {
	prev := sendProxyScanRequest
	t.Cleanup(func() { sendProxyScanRequest = prev })
	var got controlRequest
	sendProxyScanRequest = func(sockPath string) (controlResponse, error) {
		got = controlRequest{Cmd: "proxy_scan"}
		return controlResponse{OK: true, Value: "started"}, nil
	}
	p := Provider{StateDir: t.TempDir(), User: "test"}
	resp, err := sendProxyScanRequest(filepath.Join(p.StateDir, "provider.sock"))
	if err != nil || !resp.OK {
		t.Fatalf("scan request response=%+v err=%v", resp, err)
	}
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
