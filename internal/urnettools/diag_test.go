package urnettools

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeDiagProvider listens on <dir>/provider.sock and answers every request
// with reply, after delay. The directory is made under /tmp because a unix
// socket path is limited to about 100 bytes and t.TempDir() can exceed it.
func fakeDiagProvider(t *testing.T, reply controlResponse, delay time.Duration) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix socket")
	}
	dir, err := socketTempDir("/tmp", os.TempDir(), "dg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "provider.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				line, _ := bufio.NewReader(c).ReadBytes('\n')
				var req controlRequest
				json.Unmarshal(line, &req)
				if req.Cmd != "diag" {
					json.NewEncoder(c).Encode(controlResponse{Error: "unknown command " + req.Cmd})
					return
				}
				time.Sleep(delay)
				json.NewEncoder(c).Encode(reply)
			}()
		}
	}()
	return dir
}

func socketTempDir(preferred, configured, prefix string) (string, error) {
	dir, err := os.MkdirTemp(preferred, prefix)
	if err != nil {
		return os.MkdirTemp(configured, prefix)
	}
	return dir, err
}

func TestSocketTempDirFallsBackToConfiguredBase(t *testing.T) {
	base := t.TempDir()
	dir, err := socketTempDir(filepath.Join(base, "missing"), base, "dg")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if filepath.Dir(dir) != base {
		t.Fatalf("directory %q is not under configured base %q", dir, base)
	}
}

func okDiagReply() controlResponse {
	b, _ := json.Marshal(diagReply{
		Dir:   "/home/u/.urnetwork/diag/20261103T202500Z",
		Files: []string{"summary.txt", "heap.pb.gz", "goroutine.txt", "cpu.pb.gz"},
		Notes: []string{"a note"}, RSSBytes: 4952 << 20, HeapInuse: 3 << 30, HeapSys: 4 << 30,
		Goroutines: 91234, UptimeSeconds: 39720, Clients: 12,
	})
	return controlResponse{OK: true, Value: string(b)}
}

func runDiagForTest(t *testing.T, args []string, p Provider) (stdout, stderr string, err error) {
	t.Helper()
	var out, errb bytes.Buffer
	err = runDiagCmd(args, []Provider{p}, &out, &errb)
	return out.String(), errb.String(), err
}

func stubDiagLogs(t *testing.T, text, source string) {
	t.Helper()
	prev := diagLogsFn
	diagLogsFn = func(Provider) (string, string) { return text, source }
	t.Cleanup(func() { diagLogsFn = prev })
}

func TestDiagCmdPrintsPathAndHeadlines(t *testing.T) {
	stubDiagLogs(t, "", "test stub")
	dir := fakeDiagProvider(t, okDiagReply(), 0)
	out, progress, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err != nil {
		t.Fatalf("diag: %v", err)
	}
	for _, want := range []string{
		"Diagnostic bundle: /home/u/.urnetwork/diag/20261103T202500Z",
		"memory (RSS) 4.8 GiB", "heap in use 3.0 GiB (light capture, no forced GC)", "heap reserved 4.0 GiB",
		"goroutines 91234", "clients 12", "uptime 11h2m0s",
		"files: summary.txt, heap.pb.gz, goroutine.txt, cpu.pb.gz", "note: a note",
		"Read summary.txt first", "session tokens",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(progress, "No forced garbage collection") || !strings.Contains(progress, "few seconds") {
		t.Errorf("progress line should describe the light capture: %q", progress)
	}
}

func TestDiagCmdRejectsArguments(t *testing.T) {
	for _, args := range [][]string{{"--json"}, {"now"}, {"--interval", "5s"}} {
		_, _, err := runDiagForTest(t, args, Provider{StateDir: "/x", Running: true})
		if err == nil || !strings.Contains(err.Error(), "unexpected argument") || !strings.Contains(err.Error(), "usage: urnet-tools diag") {
			t.Errorf("args %v: err = %v, want the unexpected-argument refusal with usage", args, err)
		}
	}
	out, _, err := runDiagForTest(t, []string{"--help"}, Provider{StateDir: "/x", Running: true})
	if err != nil || !strings.Contains(out, "usage: urnet-tools diag") || !strings.Contains(out, "--profile") || !strings.Contains(out, "--share") {
		t.Errorf("help: out=%q err=%v, want usage naming both flags", out, err)
	}
}

func TestDiagCmdProviderNotRunning(t *testing.T) {
	stubDiagLogs(t, "recent log line\n", "test stub")
	dir := t.TempDir()
	out, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: false})
	if err != nil {
		t.Fatalf("a stopped provider now gets a stuck-provider collection, got: %v", err)
	}
	for _, want := range []string{"did not answer", "is not running", "Diagnostic bundle (collected by urnet-tools itself)", "missing:", "heap profile"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "diag"))
	if len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), "-stuck") {
		t.Fatalf("stuck bundle entries = %v, want one -stuck dir", entries)
	}
	summary, _ := os.ReadFile(filepath.Join(dir, "diag", entries[0].Name(), "summary.txt"))
	if !strings.Contains(string(summary), "MISSING") || !strings.Contains(string(summary), "urnet-tools status") {
		t.Errorf("stuck summary lacks missing/next guidance:\n%s", summary)
	}
	logs, _ := os.ReadFile(filepath.Join(dir, "diag", entries[0].Name(), "logs.txt"))
	if !strings.Contains(string(logs), "recent log line") {
		t.Errorf("stuck logs.txt lacks the collected line:\n%s", logs)
	}
}

func TestDiagCmdSocketMissing(t *testing.T) {
	stubDiagLogs(t, "log line from the stuck box\n", "test stub")
	dir := t.TempDir()
	out, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err != nil {
		t.Fatalf("a missing socket now collects what the tool can reach itself, got: %v", err)
	}
	for _, want := range []string{"did not answer", "control socket " + filepath.Join(dir, "provider.sock") + " is not available", "Diagnostic bundle (collected by urnet-tools itself)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestDiagCmdSocketNotPermitted(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open any socket")
	}
	dir := fakeDiagProvider(t, okDiagReply(), 0)
	sock := filepath.Join(dir, "provider.sock")
	if err := os.Chmod(sock, 0); err != nil {
		t.Fatal(err)
	}
	_, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err == nil || !strings.Contains(err.Error(), "owner-only") || !strings.Contains(err.Error(), "sudo") {
		t.Fatalf("err = %v, want a permission message that says who to run it as", err)
	}
}

func TestDiagCmdOldProvider(t *testing.T) {
	dir := fakeDiagProvider(t, controlResponse{Error: `unknown command "diag"`}, 0)
	_, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err == nil || !strings.Contains(err.Error(), "too old to know `diag`") || !strings.Contains(err.Error(), "urnet-tools update") {
		t.Fatalf("err = %v", err)
	}
}

func TestDiagCmdPassesProviderRefusalThrough(t *testing.T) {
	msg := "diag: not enough free space on the filesystem holding /x/diag: need 320.0 MiB, have 100.0 MiB, short by 220.0 MiB. Free some space and run it again"
	dir := fakeDiagProvider(t, controlResponse{Error: msg}, 0)
	_, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err == nil || !strings.Contains(err.Error(), "short by 220.0 MiB") || strings.HasPrefix(err.Error(), "diag: ") {
		t.Fatalf("err = %v, want the provider's message with its prefix dropped", err)
	}
}

func TestDiagCmdProviderDoesNotAnswer(t *testing.T) {
	stubDiagLogs(t, "", "test stub")
	prev := diagLightTimeout
	diagLightTimeout = 150 * time.Millisecond
	t.Cleanup(func() { diagLightTimeout = prev })
	dir := fakeDiagProvider(t, okDiagReply(), 2*time.Second)
	out, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err != nil {
		t.Fatalf("a timeout now collects a stuck-provider bundle, got: %v", err)
	}
	for _, want := range []string{"did not answer", "Diagnostic bundle (collected by urnet-tools itself)", filepath.Join(dir, "diag")} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestDiagCmdUnreadableReply(t *testing.T) {
	dir := fakeDiagProvider(t, controlResponse{OK: true, Value: "not json"}, 0)
	_, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err == nil || !strings.Contains(err.Error(), "different versions") {
		t.Fatalf("err = %v", err)
	}
}

func TestDiagCmdIsRegistered(t *testing.T) {
	var found bool
	for _, c := range buildRootCmd().Commands() {
		if c.Name() == "diag" {
			found = true
		}
	}
	if !found {
		t.Fatal("diag is not registered on the root command")
	}
}
