package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProxyListWatchWarnsRemindsAndRecovers(t *testing.T) {
	t.Cleanup(func() { proxyListDamage.Store(nil) })
	path := filepath.Join(t.TempDir(), "proxy")
	write := func(body string) {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var lines []string
	reloads := 0
	w := &proxyListWatch{
		path: path,
		off:  true,
		load: func() error {
			_, err := readProxyConfigAt(path)
			return err
		},
		reload: func() { reloads++ },
		log:    func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) },
	}
	start := time.Unix(1_800_000_000, 0)
	step := func(after time.Duration, wantLines int) {
		t.Helper()
		w.check(start.Add(after))
		if len(lines) != wantLines {
			t.Fatalf("after %s: %d lines, want %d: %q", after, len(lines), wantLines, lines)
		}
	}
	last := func(parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(lines[len(lines)-1], p) {
				t.Errorf("line lacks %q: %s", p, lines[len(lines)-1])
			}
		}
	}

	write(`{"servers":`)
	step(0, 1)
	last(path, "saved proxies are OFF", "Repair the file", "move it away")
	if d := proxyListDamage.Load(); d == nil || d.Path != path || !d.Off {
		t.Fatalf("state = %+v", d)
	}
	step(proxyListRemindEvery-time.Second, 1)
	step(proxyListRemindEvery, 2)

	write(`{"servers":{}}`)
	step(proxyListRemindEvery+time.Second, 3)
	last(path, "readable again")
	if reloads != 1 || proxyListDamage.Load() != nil {
		t.Fatalf("reloads=%d state=%+v", reloads, proxyListDamage.Load())
	}
	step(2*proxyListRemindEvery, 3)

	// damaged while running: the loaded proxies keep going
	write(`null`)
	step(3*proxyListRemindEvery, 4)
	last("Running proxies are unchanged", "restart")
	if d := proxyListDamage.Load(); d == nil || d.Off {
		t.Fatalf("state = %+v", d)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	step(3*proxyListRemindEvery+time.Second, 5)
	last("was removed")
}
