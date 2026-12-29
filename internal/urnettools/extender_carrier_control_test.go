package urnettools

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExtenderCarrierControl(t *testing.T) {
	for _, carrier := range []struct{ key, canonical string }{
		{"extender-tcp443", "extender_tcp443"},
		{"extender-udp443", "extender_udp443"},
		{"extender-udp4053", "extender_udp4053"},
		{"extender-udp53", "extender_udp53"},
	} {
		t.Run(carrier.key, func(t *testing.T) {
			key, canonical := carrier.key, carrier.canonical
			for _, alias := range []string{key, canonical} {
				if got, ok := canonicalControlKey(alias); !ok || got != canonical {
					t.Fatalf("canonicalControlKey(%q) = %q, %v", alias, got, ok)
				}
			}
			for _, value := range []string{"on", "off", "ON", "OFF"} {
				if err := validateControlValue(canonical, value); err != nil {
					t.Fatal(err)
				}
			}
			for _, value := range []string{"", "invalid", "true", " off "} {
				if err := validateControlValue(canonical, value); err == nil {
					t.Fatalf("accepted %q", value)
				}
			}
			found := false
			for _, line := range setKeyHelps {
				found = found || strings.Contains(line, key)
			}
			if !found {
				t.Fatalf("missing help for %s", key)
			}
			dir := t.TempDir()
			p := Provider{StateDir: dir}
			for _, value := range []string{"on", "off"} {
				if err := applySetOverride(p, key, value, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := applySetOverride(p, key, "invalid", false); err == nil {
				t.Fatal("invalid value accepted")
			}
			data, err := os.ReadFile(filepath.Join(dir, "pending_overrides.json"))
			if err != nil {
				t.Fatal(err)
			}
			var ops []pendingOp
			if err := json.Unmarshal(data, &ops); err != nil {
				t.Fatal(err)
			}
			if len(ops) != 2 || ops[0] != (pendingOp{Op: "set", Key: canonical, Value: "on"}) || ops[1] != (pendingOp{Op: "set", Key: canonical, Value: "off"}) {
				t.Fatalf("unexpected queue: %+v", ops)
			}
		})
	}
}

func TestExtenderCarrierControlLiveOff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket test")
	}
	for _, carrier := range []struct{ key, canonical string }{
		{"extender-tcp443", "extender_tcp443"},
		{"extender-udp443", "extender_udp443"},
		{"extender-udp4053", "extender_udp4053"},
		{"extender-udp53", "extender_udp53"},
	} {
		t.Run(carrier.key, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "carrier-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			listener, err := net.Listen("unix", filepath.Join(dir, "provider.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			requests := make(chan controlRequest, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				var req controlRequest
				if json.NewDecoder(conn).Decode(&req) != nil {
					return
				}
				requests <- req
				_ = json.NewEncoder(conn).Encode(controlResponse{OK: true})
			}()
			if err := applySetOverride(Provider{StateDir: dir}, carrier.key, "off", false); err != nil {
				t.Fatal(err)
			}
			if got := <-requests; got.Cmd != "set" || got.Key != carrier.canonical || got.Value != "off" {
				t.Fatalf("request: %+v", got)
			}
		})
	}
}
