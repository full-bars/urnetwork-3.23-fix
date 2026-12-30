package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The parts of the summary add up to its total, and nothing that is down or
// held is called connecting.
func TestProxySummaryCounts(t *testing.T) {
	got := proxySummaryCounts(SnapshotProxies{Up: 100, Degraded: 400, Parked: 500, DirectState: "up"}, nil)
	want := "  Total proxies:      1000\n" +
		"  Up:                 100\n" +
		"  Connecting:         0\n" +
		"  Waiting to retry:   0\n" +
		"  Failing to log in:  0\n" +
		"  Dropped:            400\n" +
		"  Dead:               0\n" +
		"  Held by platform:   0\n" +
		"  Held by trim cap:   500\n" +
		"  Direct:             up\n"
	if got != want {
		t.Fatalf("got:\n%swant:\n%s", got, want)
	}
	if got := proxySummaryCounts(SnapshotProxies{}, errNoProvider); got != "  Live counts:        n/a (the provider is not running)\n" {
		t.Fatalf("stopped: %q", got)
	}
	got = proxyActivityCounts(SnapshotProxies{}, errors.New("i/o timeout"))
	if got != "Proxy counts: n/a (the provider did not answer: i/o timeout)" {
		t.Fatalf("silent: %q", got)
	}
}

func TestLiveProxyCounts(t *testing.T) {
	// a unix socket path has a short limit, so not t.TempDir()
	home, err := os.MkdirTemp("", "h")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	if _, _, err := liveProxyCounts(); !errors.Is(err, errNoProvider) {
		t.Fatalf("no socket: err = %v", err)
	}

	if err := os.MkdirAll(filepath.Join(home, ".urnetwork"), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(home, ".urnetwork", "provider.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	asked := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		line, _ := bufio.NewReader(conn).ReadString('\n')
		asked <- line
		_ = json.NewEncoder(conn).Encode(controlResponse{OK: true, Snapshot: &NodeSnapshot{Proxies: SnapshotProxies{Up: 7}}})
	}()
	px, _, err := liveProxyCounts()
	if err != nil || px.Up != 7 {
		t.Fatalf("counts = %+v, err = %v", px, err)
	}
	if got := <-asked; !strings.Contains(got, `"snapshot"`) {
		t.Fatalf("asked %q", got)
	}
}
