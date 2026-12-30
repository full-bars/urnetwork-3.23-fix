package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
)

func mustParseArgs(t *testing.T, args ...string) docopt.Opts {
	t.Helper()
	opts, err := parseProviderArgs(mainUsage(), args)
	if err != nil {
		t.Fatalf("parse %q: %v", args, err)
	}
	return opts
}

func seedRawProxyConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(withTempHome(t), ".urnetwork", "proxy")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func requireBytes(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s was changed to %q, want %q", path, got, want)
	}
}

// A damaged list must survive every command that would rewrite it. Before, the
// failed read counted as an empty list and the save replaced the file.
func TestDamagedProxyConfigIsNeverOverwritten(t *testing.T) {
	for _, damaged := range []string{
		"{",
		"",
		`{"servers":{"192.0.2.9:1080:alice:canarypass": 5}}`,
	} {
		for _, args := range [][]string{
			{"proxy", "add", "192.0.2.1:1080", "-f"},
			{"proxy", "remove", "192.0.2.1:1080"},
			{"proxy", "remove", "--all"},
			{"proxy", "remove", "--match=example", "--yes"},
			{"proxy", "auth", "add", "lab", "bob", "pw", "-f"},
			{"proxy", "auth", "remove", "lab"},
		} {
			t.Run(damaged+"/"+strings.Join(args, " "), func(t *testing.T) {
				path := seedRawProxyConfig(t, damaged)
				opts := mustParseArgs(t, args...)
				var err error
				switch {
				case args[1] == "auth" && args[2] == "add":
					err = proxyAuthAdd(opts)
				case args[1] == "auth":
					err = proxyAuthRemove(opts)
				case args[1] == "add":
					err = proxyAdd(opts)
				default:
					err = proxyRemove(opts)
				}
				if err == nil {
					t.Fatal("the command reported success")
				}
				if !strings.Contains(err.Error(), path) {
					t.Fatalf("the error does not name the file: %v", err)
				}
				if strings.Contains(err.Error(), "canarypass") {
					t.Fatalf("the error quotes a credential: %v", err)
				}
				requireBytes(t, path, damaged)
			})
		}
	}
}

func TestUnreadableProxyConfigIsNotAnEmptyOne(t *testing.T) {
	path := filepath.Join(withTempHome(t), ".urnetwork", "proxy")
	// a directory fails the read for every user, root included
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadProxyConfig(); err == nil {
		t.Fatal("an unreadable config was read as empty")
	}
}

func TestMissingProxyConfigIsEmpty(t *testing.T) {
	withTempHome(t)
	if cfg, err := loadProxyConfig(); err != nil || len(cfg.Servers) != 0 {
		t.Fatalf("cfg=%v err=%v", cfg, err)
	}
	if err := proxyAdd(mustParseArgs(t, "proxy", "add", "192.0.2.1:1080")); err != nil {
		t.Fatal(err)
	}
	if _, ok := readProxyConfig().Servers["192.0.2.1:1080"]; !ok {
		t.Fatal("the first add on a new host was not stored")
	}
}

// A hot reload compares the list with the running proxies. An unknown list must
// be an error there, or the reload stops every running proxy.
func TestDamagedProxyConfigIsNotAnEmptyDesiredSet(t *testing.T) {
	seedRawProxyConfig(t, "{")
	if _, err := resolveDesiredProxySet("", nil); err == nil {
		t.Fatal("the reload would act on zero proxies")
	}
	if _, err := currentDesiredProxyAddresses(); err == nil {
		t.Fatal("addresses: want an error")
	}
	if _, err := currentDesiredProxyIdentities(); err == nil {
		t.Fatal("identities: want an error")
	}
	if _, trusted := paidDesiredSet(&ProxyState{}); trusted {
		t.Fatal("the grader trusts an unreadable list")
	}
}

func TestNullProxyAuthIsRefusedAndRepairable(t *testing.T) {
	const content = `{"auths":{"lab":null},"servers":{"192.0.2.7:1080":""}}`
	path := seedRawProxyConfig(t, content)

	err := proxyAdd(mustParseArgs(t, "proxy", "add", "lab@192.0.2.1:1080"))
	if err == nil || !strings.Contains(err.Error(), `"lab"`) || !strings.Contains(err.Error(), "proxy auth remove") {
		t.Fatalf("err = %v, want the key and the repair command", err)
	}
	requireBytes(t, path, content)

	// the healthy proxy keeps running
	if settings, err := loadProxySettings(); err != nil || len(settings) != 1 {
		t.Fatalf("settings=%v err=%v", settings, err)
	}

	// the command the message names repairs the entry
	if err := proxyAuthAdd(mustParseArgs(t, "proxy", "auth", "add", "lab", "alice", "pw", "-f")); err != nil {
		t.Fatal(err)
	}
	if auth := readProxyConfig().Auths["lab"]; auth == nil || auth.User != "alice" || auth.Password != "pw" {
		t.Fatalf("lab = %+v, want the given credentials", auth)
	}
	if err := proxyAdd(mustParseArgs(t, "proxy", "add", "lab@192.0.2.1:1080")); err != nil {
		t.Fatal(err)
	}
	if err := proxyAuthRemove(mustParseArgs(t, "proxy", "auth", "remove", "lab")); err != nil {
		t.Fatal(err)
	}
	if auths := readProxyConfig().Auths; len(auths) != 0 {
		t.Fatalf("auths = %v, want none", auths)
	}
}

func TestNullProxyAuthErrorHidesAKeyThatLooksLikeALogin(t *testing.T) {
	err := checkProxyAuths(&ProxyConfig{Auths: map[string]*ProxyAuth{"alice:canarypass": nil}})
	if err == nil || strings.Contains(err.Error(), "canarypass") {
		t.Fatalf("err = %v", err)
	}
}

func TestProxyAddUnreadableFileChangesNothing(t *testing.T) {
	const content = `{"auths":null,"servers":{"192.0.2.7:1080":""}}`
	path := seedRawProxyConfig(t, content)
	missing := filepath.Join(t.TempDir(), "absent")

	// The URL would be stored and fetched first if files were read in order.
	err := proxyAdd(mustParseArgs(t, "proxy", "add", "http://127.0.0.1:1/list", "192.0.2.1:1080", "--proxy_file="+missing))
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), missing) {
		t.Fatalf("err = %v, want the missing path", err)
	}
	requireBytes(t, path, content)
	if urlState, err := readProxyURLState(); err != nil || len(urlState.Sources) != 0 {
		t.Fatalf("a URL source was stored by a failed add: %+v err=%v", urlState, err)
	}
}

// failSaves makes every atomic write fail as a full disk does.
func failSaves(t *testing.T) {
	t.Helper()
	sync := atomicFileSync
	atomicFileSync = func(*os.File) error { return syscall.ENOSPC }
	t.Cleanup(func() { atomicFileSync = sync })
}

func TestProxyAddAnnouncesOnlyAfterTheSave(t *testing.T) {
	const content = `{"auths":null,"servers":{"192.0.2.7:1080":""}}`
	path := seedRawProxyConfig(t, content)
	failSaves(t)

	var err error
	out := captureStdout(t, func() {
		err = proxyAdd(mustParseArgs(t, "proxy", "add", "192.0.2.1:1080"))
	})
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("err = %v, want the write error", err)
	}
	if strings.Contains(out, "added server") {
		t.Fatalf("a failed save printed %q", out)
	}
	requireBytes(t, path, content)
}

func TestProxyAddFileBackedAnnouncesOnlyAfterTheWrite(t *testing.T) {
	withTempHome(t)
	const content = "192.0.2.7:1080:u:p\n"
	source := filepath.Join(t.TempDir(), "proxies.txt")
	if err := os.WriteFile(source, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeProxyState(&ProxyState{Source: source, Proxies: map[string]ProxyEntry{}}); err != nil {
		t.Fatal(err)
	}
	failSaves(t)

	var err error
	out := captureStdout(t, func() {
		err = proxyAdd(mustParseArgs(t, "proxy", "add", "192.0.2.1:1080:u:p"))
	})
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("err = %v, want the write error", err)
	}
	if strings.Contains(out, "added server") {
		t.Fatalf("a failed write printed %q", out)
	}
	requireBytes(t, source, content)
}

// The whole command: exit status, no stack trace, nothing written.
func TestProxyCommandsExitCleanlyOnBadInput(t *testing.T) {
	home := t.TempDir()
	for _, tc := range []struct {
		name, config, want string
		args               []string
	}{
		{"missing file", "", "/absent/list", []string{"proxy", "add", "--proxy_file=/absent/list"}},
		{"damaged config", "{", "is damaged", []string{"proxy", "add", "192.0.2.1:1080"}},
		{"null auth", `{"auths":{"lab":null},"servers":{}}`, "has no credentials", []string{"proxy", "add", "lab@192.0.2.1:1080"}},
		{"memory", "", "--max-memory=bogus", []string{"auth", "--max-memory=bogus"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(home, ".urnetwork", "proxy")
			if err := os.RemoveAll(filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
			if tc.config != "" {
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tc.config), 0600); err != nil {
					t.Fatal(err)
				}
			}
			run := runProviderChild(t, home, tc.args, time.Minute)
			requireCleanExit(t, run, tc.want)
			if tc.config != "" {
				requireBytes(t, path, tc.config)
			} else if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("a proxy config was written: %v", err)
			}
		})
	}
}

func requireCleanExit(t *testing.T, run providerRun, want string) {
	t.Helper()
	var exit *exec.ExitError
	if !run.exited || !errors.As(run.exitErr, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("exited=%v err=%v, want exit 1\n%s", run.exited, run.exitErr, run.output)
	}
	if strings.Contains(run.output, "goroutine ") || !strings.Contains(run.output, want) {
		t.Fatalf("output, want %q and no stack trace:\n%s", want, run.output)
	}
}
