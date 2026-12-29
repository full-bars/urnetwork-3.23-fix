package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect"
)

func TestProxySecretCatchAllFlow(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	// ---- Add proxy via command line with canary credentials ----
	canaryUser := "canary-user-7731"
	canaryPass := "canary-pass-9042"
	canaryToken := "canary-token-5518"

	line := "example.com:1080:" + canaryUser + ":" + canaryPass
	addOutput := captureOutput(t, func() {
		proxyAdd(docopt.Opts{"<key_address>": []string{line}, "-f": true})
	})
	if _, ok := readProxyConfig().Servers[line]; !ok {
		t.Fatal("proxy was not added")
	}

	// ---- Import proxy from file with canary credentials ----
	source := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(source, []byte(line+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	importOutput := captureOutput(t, func() {
		proxyAdd(docopt.Opts{"<key_address>": []string{}, "--file": source, "-f": true})
	})
	if _, ok := readProxyConfig().Servers[line]; !ok {
		t.Fatal("proxy was not imported")
	}
	if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte("test-network-jwt"), 0600); err != nil {
		t.Fatal(err)
	}
	hang := hangServer(t)
	started := runProviderChild(t, home, []string{"provide", "--api_url=" + hang.URL, "--connect_url=ws://127.0.0.1:1"}, providerStartWindow)
	assertNoGateRefusal(t, started)

	// ---- Register the canary proxy in connect and drive control requests ----
	address := "socks5://" + canaryUser + ":" + canaryPass + "@example.com:1080?token=" + canaryToken
	const index = 991733
	connect.RegisterProxy(index, address, address)
	defer connect.UnregisterProxy(index)
	connect.RecordProxyAuthFailure(index, errors.New(address))
	report := connect.ProxyHealthHeartbeat(true)
	now := time.Now()
	for _, cell := range connect.ProxyCells(now) {
		if cell.Index == index {
			report.NewlyDead = append(report.NewlyDead, connect.ProxyEvent{Index: index, Address: cell.Addr})
		}
	}
	writeProxyHealthState(home, report, now)
	writeProxyTrafficState(home, report, now)
	writeProxyHealthEvents(home, report, now)
	resetProxyAuditStatus(t)
	key := identityKey("example.com:1080?token="+canaryToken, canaryUser)
	h := newGovHarness(key)
	h.act = true
	h.twoBadTicks(key)

	// Collect all control reply output
	var controlBuilder strings.Builder
	for _, cmd := range []string{"status", "snapshot", "proxy_cells", "proxy_cell_detail", "audit"} {
		resp := handleControlRequest(newControlState(), controlRequest{Cmd: cmd})
		data, err := json.Marshal(resp)
		if err != nil {
			t.Fatalf("marshal %s: %v", cmd, err)
		}
		controlBuilder.WriteString(string(data))
	}

	// ---- Scan control output for canary strings ----
	for _, secret := range []string{canaryUser, canaryPass, canaryToken} {
		if strings.Contains(addOutput+importOutput+started.output+controlBuilder.String(), secret) {
			t.Error("canary found in add, import, startup or control output")
		}
	}

	// ---- Walk test home for any files containing canary strings ----
	privateConfig := filepath.Join(home, ".urnetwork", "proxy")
	proxyStateFile := filepath.Join(home, ".urnetwork", "proxy.state")
	err := filepath.WalkDir(home, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if path == privateConfig {
			// Private proxy configuration holds credentials by design and must be mode 0600.
			info, err := os.Stat(path)
			if err != nil {
				return err
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
				t.Errorf("private proxy configuration is not mode 0600: %s", path)
			}
			if !strings.Contains(string(data), canaryPass) {
				t.Errorf("private proxy configuration does not hold the imported credentials: %s", path)
			}
			return nil
		}
		if path == proxyStateFile {
			// proxy.state v2 keys entries by ProxySettings.Key() (address +
			// username for shared-gateway identity), never by password or token,
			// and must stay mode 0600.
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
				t.Errorf("proxy.state is not mode 0600: %s", path)
			}
			for _, secret := range []string{canaryPass, canaryToken} {
				if strings.Contains(string(data), secret) {
					t.Errorf("%s contains a canary secret", path)
				}
			}
			return nil
		}
		for _, secret := range []string{canaryUser, canaryPass, canaryToken} {
			if strings.Contains(string(data), secret) {
				t.Errorf("%s contains a canary secret", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan test home: %v", err)
	}
}
