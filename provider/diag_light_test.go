package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A light capture must not force a GC and must not take the CPU
// profile: those two were most of the measured cost.
func TestDiagLightCaptureSkipsGCAndCPU(t *testing.T) {
	env, clock := newDiagTestEnv(t)
	env.deep = false
	gcCalls := 0
	env.runGC = func() { gcCalls++ }
	cpuStarted := false
	env.startCPU = func(w io.Writer) error { cpuStarted = true; _, err := w.Write([]byte("cpu")); return err }
	res, err := runDiag(context.Background(), env)
	if err != nil {
		t.Fatalf("runDiag light: %v", err)
	}
	if gcCalls != 0 {
		t.Errorf("light capture forced %d GCs, want 0", gcCalls)
	}
	if cpuStarted {
		t.Error("light capture started the CPU profiler")
	}
	if res.Deep {
		t.Error("light result reports Deep=true")
	}
	if _, err := os.Stat(filepath.Join(res.Dir, "cpu.pb.gz")); !os.IsNotExist(err) {
		t.Errorf("light capture wrote cpu.pb.gz: %v", err)
	}
	if _, err := os.Stat(filepath.Join(res.Dir, "heap.pb.gz")); err != nil {
		t.Errorf("light capture should still write the heap profile: %v", err)
	}
	summary, _ := os.ReadFile(filepath.Join(res.Dir, "summary.txt"))
	text := string(summary)
	for _, want := range []string{"Capture mode: light", "no forced GC", "VERDICT", "mostly healthy", "Proxies by state: 38 up", "timeout: 9"} {
		if !strings.Contains(text, want) {
			t.Errorf("light summary lacks %q:\n%s", want, text)
		}
	}
	// The verdict stands above the headline numbers.
	if strings.Index(text, "VERDICT") > strings.Index(text, "HEADLINE NUMBERS") {
		t.Error("verdict is not at the top of summary.txt")
	}
	_ = clock
}

func TestDiagDeepCaptureForcesGCAndCPU(t *testing.T) {
	env, _ := newDiagTestEnv(t)
	gcCalls := 0
	env.runGC = func() { gcCalls++ }
	res, err := runDiag(context.Background(), env)
	if err != nil {
		t.Fatalf("runDiag deep: %v", err)
	}
	if gcCalls != 1 {
		t.Errorf("deep capture forced %d GCs, want 1", gcCalls)
	}
	if !res.Deep {
		t.Error("deep result reports Deep=false")
	}
	if _, err := os.Stat(filepath.Join(res.Dir, "cpu.pb.gz")); err != nil {
		t.Errorf("deep capture should write cpu.pb.gz: %v", err)
	}
}

func TestDiagExtraTextFiles(t *testing.T) {
	env, _ := newDiagTestEnv(t)
	env.settingsText = func() string { return "proxy_url_max = 12  # source: socket\n" }
	env.metricsText = func() string { return "urnetwork_up 1\n" }
	env.logText = func() (string, string, error) {
		return "line with socks5://proxyuser:proxypass@proxy.example.com:1080 and token=abc123secret\n", "/dev/shm/urnetwork.log", nil
	}
	res, err := runDiag(context.Background(), env)
	if err != nil {
		t.Fatalf("runDiag: %v", err)
	}
	for _, name := range []string{"settings.txt", "metrics.txt", "logs.txt"} {
		if _, err := os.Stat(filepath.Join(res.Dir, name)); err != nil {
			t.Errorf("%s missing: %v", name, err)
		}
	}
	logs, _ := os.ReadFile(filepath.Join(res.Dir, "logs.txt"))
	text := string(logs)
	if strings.Contains(text, "proxypass") || strings.Contains(text, "proxyuser") || strings.Contains(text, "abc123secret") {
		t.Errorf("logs.txt carries credentials:\n%s", text)
	}
	if !strings.Contains(text, "proxy.example.com:1080") {
		t.Errorf("logs.txt lost the proxy address:\n%s", text)
	}
}

func TestDiagScrubKeepsProxyAddress(t *testing.T) {
	in := "dial socks5://alice:s3cr3tpass@198.51.100.7:1080 failed; bare bob:hunter2@proxy.example.com:3128 too; webhook https://discord.com/api/webhooks/123/SECRETTOKEN here; jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.signaturepart; password = letmein123; user charlie99 (user dave88)"
	out := diagScrubText(in)
	for _, secret := range []string{"s3cr3tpass", "alice", "hunter2", "bob:", "SECRETTOKEN", "eyJhbGci", "letmein123", "charlie99", "dave88"} {
		if strings.Contains(out, secret) {
			t.Errorf("scrubbed text still has %q:\n%s", secret, out)
		}
	}
	for _, keep := range []string{"198.51.100.7:1080", "proxy.example.com:3128"} {
		if !strings.Contains(out, keep) {
			t.Errorf("scrubbed text lost proxy address %q:\n%s", keep, out)
		}
	}
}

func TestDiagTopErrorsSorted(t *testing.T) {
	got := diagTopErrors(map[string]uint64{"b": 2, "a": 5, "c": 5, "d": 1}, 2)
	if len(got) != 2 || got[0].Category != "a" || got[1].Category != "c" {
		t.Fatalf("top errors = %+v, want a then c", got)
	}
}

func TestDiagLightDeadlineIsShort(t *testing.T) {
	env := productionDiagEnv(t.TempDir(), false)
	if env.deadline != diagLightDeadline {
		t.Errorf("light deadline = %v, want %v", env.deadline, diagLightDeadline)
	}
	env = productionDiagEnv(t.TempDir(), true)
	if env.deadline != diagTotalDeadline {
		t.Errorf("deep deadline = %v, want %v", env.deadline, diagTotalDeadline)
	}
	_ = time.Now
}

func TestDiagRealLightCapture(t *testing.T) {
	env := productionDiagEnv(t.TempDir(), false)
	res, err := runDiag(context.Background(), env)
	if err != nil {
		t.Fatalf("real light capture: %v", err)
	}
	if res.Deep {
		t.Error("light result reports Deep=true")
	}
	if _, err := os.Stat(filepath.Join(res.Dir, "cpu.pb.gz")); !os.IsNotExist(err) {
		t.Errorf("real light capture wrote cpu.pb.gz: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(res.Dir, "heap.pb.gz"))
	if err != nil || len(b) < 2 || b[0] != 0x1f || b[1] != 0x8b {
		t.Fatalf("light heap profile is not gzip data: %v (len %d)", err, len(b))
	}
	summary, _ := os.ReadFile(filepath.Join(res.Dir, "summary.txt"))
	if !strings.Contains(string(summary), "Capture mode: light") {
		t.Errorf("real light summary lacks the light mode line:\n%s", summary)
	}
	for _, name := range []string{"settings.txt", "metrics.txt"} {
		if _, err := os.Stat(filepath.Join(res.Dir, name)); err != nil {
			t.Errorf("real light capture lacks %s: %v", name, err)
		}
	}
}
