package urnettools

import (
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const urnetSecretProbe = "urnet-tools-s3cr3t-do-not-print"

func TestParseExtenderSecretLines(t *testing.T) {
	got := parseExtenderSecretLines("# comment\n\n one \ntwo\none\n")
	if len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Fatalf("parsed %v", got)
	}
	if empty := parseExtenderSecretLines("# only\n"); len(empty) != 0 {
		t.Fatalf("comment-only parsed %v", empty)
	}
}

func TestParsePrivateExtenderLines(t *testing.T) {
	entries, order, err := parsePrivateExtenderLines("203.0.113.5 one\n[2001:db8::1] two\n198.51.100.8=three\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 3 || order[0] != netip.MustParseAddr("203.0.113.5") || entries[order[0]] != "one" {
		t.Fatalf("entries=%v order=%v", entries, order)
	}
	if entries[netip.MustParseAddr("2001:db8::1")] != "two" || entries[netip.MustParseAddr("198.51.100.8")] != "three" {
		t.Fatalf("entries=%v", entries)
	}
	for _, bad := range []string{"203.0.113.5", "not-an-ip " + urnetSecretProbe, "203.0.113.5 ", "0.0.0.0 x"} {
		_, _, err := parsePrivateExtenderLines(bad)
		if err == nil {
			t.Errorf("accepted %q", bad)
			continue
		}
		if strings.Contains(err.Error(), urnetSecretProbe) {
			t.Errorf("error leaks the secret: %v", err)
		}
	}
}

func TestIsExtenderSecretsAndPrivateArgs(t *testing.T) {
	for _, args := range [][]string{
		{"secrets"},
		{"secrets", "set"},
		{"secrets", "set", "--from-file", "x"},
		{"--state-dir", "/tmp/x", "secrets"},
	} {
		if !isExtenderSecretsArgs(args) {
			t.Errorf("isExtenderSecretsArgs(%v) = false", args)
		}
		if isExtenderPrivateArgs(args) {
			t.Errorf("isExtenderPrivateArgs(%v) = true", args)
		}
	}
	for _, args := range [][]string{
		{"private"},
		{"private", "set", "203.0.113.5"},
		{"--from-file=x", "private", "set"},
	} {
		if !isExtenderPrivateArgs(args) {
			t.Errorf("isExtenderPrivateArgs(%v) = false", args)
		}
		if isExtenderSecretsArgs(args) {
			t.Errorf("isExtenderSecretsArgs(%v) = true", args)
		}
	}
	for _, args := range [][]string{{"status"}, {"on"}, {"events", "--since", "1h"}} {
		if isExtenderSecretsArgs(args) || isExtenderPrivateArgs(args) {
			t.Errorf("classified %v as secrets/private", args)
		}
	}
}

func TestExtenderSecretFilesWriteReadClear(t *testing.T) {
	dir := t.TempDir()
	p := Provider{StateDir: dir}

	live, err := setExtenderSecretFile(p, []string{"one", "two"})
	if err != nil {
		t.Fatal(err)
	}
	if live {
		t.Fatal("no socket exists, so the reload cannot be live")
	}
	path := filepath.Join(dir, extenderSecretsFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "one\ntwo\n" {
		t.Fatalf("state file = %q", data)
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("state file mode = %v, %v", info, err)
	}

	if _, err := clearExtenderSecretFile(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("clear left the state file: %v", err)
	}
	if _, err := clearExtenderSecretFile(p); err != nil {
		t.Fatalf("clearing an already open extender failed: %v", err)
	}

	entries := map[netip.Addr]string{
		netip.MustParseAddr("2001:db8::1"): "two",
		netip.MustParseAddr("203.0.113.5"): "one",
	}
	order := []netip.Addr{netip.MustParseAddr("203.0.113.5"), netip.MustParseAddr("2001:db8::1")}
	if _, err := setPrivateExtenderFile(p, entries, order); err != nil {
		t.Fatal(err)
	}
	privatePath := filepath.Join(dir, extenderPrivateExtendersFileName)
	data, err = os.ReadFile(privatePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "203.0.113.5 one\n2001:db8::1 two\n" {
		t.Fatalf("private file = %q", data)
	}
	if info, err := os.Stat(privatePath); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("private file mode = %v, %v", info, err)
	}
	if _, err := clearPrivateExtenderFile(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(privatePath); !os.IsNotExist(err) {
		t.Fatalf("clear left the private file: %v", err)
	}
}

func TestExtenderSecretFilesSendReloadCommands(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  string
		goFn func(p Provider) (bool, error)
	}{
		{"secrets", "extender_secrets_reload", func(p Provider) (bool, error) { return setExtenderSecretFile(p, []string{"x"}) }},
		{"private", "extender_private_reload", func(p Provider) (bool, error) {
			addr := netip.MustParseAddr("203.0.113.5")
			return setPrivateExtenderFile(p, map[netip.Addr]string{addr: "s"}, []netip.Addr{addr})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sockPath := filepath.Join(dir, "provider.sock")
			listener, err := net.Listen("unix", sockPath)
			if err != nil {
				t.Skipf("unix socket unavailable: %v", err)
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
			live, err := tc.goFn(Provider{StateDir: dir, Running: true})
			if err != nil {
				t.Fatal(err)
			}
			if !live {
				t.Fatal("reload with a live socket was not reported live")
			}
			select {
			case req := <-requests:
				if req.Cmd != tc.cmd {
					t.Fatalf("control cmd = %q, want %q", req.Cmd, tc.cmd)
				}
				if req.Key != "" || req.Value != "" {
					t.Fatalf("reload request carried extra fields: %+v", req)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no control request arrived")
			}
		})
	}
}

// Cross-user elevation re-executes the command under sudo, so it must happen
// before stdin is read or the elevated child gets an empty stream.
func TestExtenderSecretsElevatesBeforeReadingStdin(t *testing.T) {
	dir := t.TempDir()
	origProc, origStop := discoverProcessesFn, discoverStoppedFn
	origPriv := isPrivileged
	origElevate := elevateSelfFunc
	origInput := extenderSecretsInput
	t.Cleanup(func() {
		discoverProcessesFn, discoverStoppedFn = origProc, origStop
		isPrivileged = origPriv
		elevateSelfFunc = origElevate
		extenderSecretsInput = origInput
	})
	discoverProcessesFn = func() []Provider {
		return []Provider{{User: "other-user", Unit: "urnetwork.service", StateDir: dir}}
	}
	discoverStoppedFn = func([]Provider) []Provider { return nil }
	isPrivileged = func() bool { return false }
	var elevated [][]string
	elevateSelfFunc = func(args []string) error {
		elevated = append(elevated, append([]string{}, args...))
		return nil
	}
	read := false
	extenderSecretsInput = readerFunc(func([]byte) (int, error) {
		read = true
		return 0, io.EOF
	})

	if err := cmdExtenderSecrets([]string{"secrets", "set"}); err != nil {
		t.Fatalf("secrets set: %v", err)
	}
	if err := cmdExtenderPrivate([]string{"private", "set", "203.0.113.5"}); err != nil {
		t.Fatalf("private set: %v", err)
	}
	if read {
		t.Fatal("stdin was read before cross-user elevation")
	}
	if len(elevated) != 2 {
		t.Fatalf("elevation calls = %v", elevated)
	}
	if _, err := os.Stat(filepath.Join(dir, extenderSecretsFileName)); !os.IsNotExist(err) {
		t.Fatalf("parent wrote a secret file after elevation: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, extenderPrivateExtendersFileName)); !os.IsNotExist(err) {
		t.Fatalf("parent wrote a private extender file after elevation: %v", err)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// The subcommand word is part of the argv the dispatcher receives, so
// `extender secrets set` and `extender private set` must skip it.
func TestExtenderSecretsCommandsAcceptSubcommandWord(t *testing.T) {
	dir := t.TempDir()
	origProc, origStop := discoverProcessesFn, discoverStoppedFn
	t.Cleanup(func() { discoverProcessesFn, discoverStoppedFn = origProc, origStop })
	discoverProcessesFn = func() []Provider {
		return []Provider{{User: currentUserName(), Unit: "urnetwork.service", StateDir: dir}}
	}
	discoverStoppedFn = func([]Provider) []Provider { return nil }
	origInput := extenderSecretsInput
	t.Cleanup(func() { extenderSecretsInput = origInput })

	captureStdout(t, func() {
		if err := cmdExtenderSecrets([]string{"secrets", "status"}); err != nil {
			t.Errorf("secrets status: %v", err)
		}
		if err := cmdExtenderPrivate([]string{"private", "status"}); err != nil {
			t.Errorf("private status: %v", err)
		}
	})
	extenderSecretsInput = strings.NewReader(urnetSecretProbe + "\n")
	captureStdout(t, func() {
		if err := cmdExtenderSecrets([]string{"secrets", "set"}); err != nil {
			t.Errorf("secrets set: %v", err)
		}
	})
	if _, err := os.Stat(filepath.Join(dir, extenderSecretsFileName)); err != nil {
		t.Fatalf("secrets set did not write its file: %v", err)
	}
	extenderSecretsInput = strings.NewReader("private-secret\n")
	captureStdout(t, func() {
		if err := cmdExtenderPrivate([]string{"private", "set", "203.0.113.5"}); err != nil {
			t.Errorf("private set: %v", err)
		}
	})
	if _, err := os.Stat(filepath.Join(dir, extenderPrivateExtendersFileName)); err != nil {
		t.Fatalf("private set did not write its file: %v", err)
	}
}

// Status never prints a secret value: the state file, the env var and the
// private-extender file all report counts and addresses only.
func TestExtenderSecretStatusPrintsNoSecrets(t *testing.T) {
	dir := t.TempDir()
	p := Provider{StateDir: dir}
	if _, err := setExtenderSecretFile(p, []string{urnetSecretProbe}); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		if err := printExtenderSecretsStatus(p); err != nil {
			t.Errorf("status: %v", err)
		}
	})
	if !strings.Contains(out, "1 shared secret(s)") || !strings.Contains(out, "private") {
		t.Fatalf("status output:\n%s", out)
	}
	if strings.Contains(out, urnetSecretProbe) {
		t.Fatalf("status leaked the secret:\n%s", out)
	}

	// Empty state dir + env fallback (also no secret printed).
	if _, err := clearExtenderSecretFile(p); err != nil {
		t.Fatal(err)
	}
	t.Setenv("URNETWORK_EXTENDER_SECRETS", "a,"+urnetSecretProbe+",a")
	out = captureStdout(t, func() {
		if err := printExtenderSecretsStatus(p); err != nil {
			t.Errorf("status env: %v", err)
		}
	})
	if !strings.Contains(out, "2 shared secret(s)") || !strings.Contains(out, "URNETWORK_EXTENDER_SECRETS") {
		t.Fatalf("env status output:\n%s", out)
	}
	if strings.Contains(out, urnetSecretProbe) {
		t.Fatalf("env status leaked the secret:\n%s", out)
	}

	t.Setenv("URNETWORK_EXTENDER_SECRETS", "")
	out = captureStdout(t, func() {
		if err := printExtenderSecretsStatus(p); err != nil {
			t.Errorf("status open: %v", err)
		}
	})
	if !strings.Contains(out, "none") || !strings.Contains(out, "open") {
		t.Fatalf("open status output:\n%s", out)
	}

	// Private extender status lists addresses, never the secret.
	addr := netip.MustParseAddr("203.0.113.5")
	if _, err := setPrivateExtenderFile(p, map[netip.Addr]string{addr: urnetSecretProbe}, []netip.Addr{addr}); err != nil {
		t.Fatal(err)
	}
	out = captureStdout(t, func() {
		if err := printPrivateExtenderStatus(p); err != nil {
			t.Errorf("private status: %v", err)
		}
	})
	if !strings.Contains(out, "203.0.113.5") {
		t.Fatalf("private status missing address:\n%s", out)
	}
	if strings.Contains(out, urnetSecretProbe) {
		t.Fatalf("private status leaked the secret:\n%s", out)
	}
	if _, err := clearPrivateExtenderFile(p); err != nil {
		t.Fatal(err)
	}
	out = captureStdout(t, func() {
		if err := printPrivateExtenderStatus(p); err != nil {
			t.Errorf("private status empty: %v", err)
		}
	})
	if !strings.Contains(out, "none") {
		t.Fatalf("empty private status:\n%s", out)
	}
}

// The provider's live reading wins over the shell's environment and files: a
// secret configured in the service unit shows as private even when the login
// shell has none, and a cleared secret shows as open even when the shell has
// a stale variable.
func TestExtenderSecretStatusUsesProviderReading(t *testing.T) {
	dir := t.TempDir()
	p := Provider{StateDir: dir}
	t.Setenv("URNETWORK_EXTENDER_SECRETS", "")
	t.Setenv("URNETWORK_EXTENDER_SECRETS_FILE", "")
	prev := socketExtenderFn
	t.Cleanup(func() { socketExtenderFn = prev })

	socketExtenderFn = func(Provider) (*ExtenderReading, error) {
		return &ExtenderReading{Known: true, Source: SourceControlSocket, Private: true, SecretCount: 2, SecretSource: "urnet-tools (state file)"}, nil
	}
	out := captureStdout(t, func() {
		if err := printExtenderSecretsStatus(p); err != nil {
			t.Errorf("status: %v", err)
		}
	})
	if !strings.Contains(out, "2 shared secret(s)") || !strings.Contains(out, "private") || strings.Contains(out, "open") {
		t.Fatalf("provider private reading did not win:\\n%s", out)
	}

	// Reverse: the shell has a stale variable, the provider is open.
	t.Setenv("URNETWORK_EXTENDER_SECRETS", urnetSecretProbe)
	socketExtenderFn = func(Provider) (*ExtenderReading, error) {
		return &ExtenderReading{Known: true, Source: SourceControlSocket, Private: false}, nil
	}
	out = captureStdout(t, func() {
		if err := printExtenderSecretsStatus(p); err != nil {
			t.Errorf("status: %v", err)
		}
	})
	if !strings.Contains(out, "open") || strings.Contains(out, "private") {
		t.Fatalf("provider open reading did not win:\\n%s", out)
	}
	if strings.Contains(out, urnetSecretProbe) {
		t.Fatalf("status leaked the secret:\\n%s", out)
	}

	// Private extender override status also follows the provider.
	socketExtenderFn = func(Provider) (*ExtenderReading, error) {
		return &ExtenderReading{
			Known:                  true,
			Source:                 SourceControlSocket,
			PrivateExtenders:       []string{"203.0.113.5"},
			PrivateExtendersSource: "urnet-tools (state file)",
		}, nil
	}
	out = captureStdout(t, func() {
		if err := printPrivateExtenderStatus(p); err != nil {
			t.Errorf("private status: %v", err)
		}
	})
	if !strings.Contains(out, "203.0.113.5") || !strings.Contains(out, "urnet-tools (state file)") {
		t.Fatalf("private status did not follow provider:\\n%s", out)
	}
	addr := netip.MustParseAddr("203.0.113.5")
	if _, err := setPrivateExtenderFile(p, map[netip.Addr]string{addr: urnetSecretProbe}, []netip.Addr{addr}); err != nil {
		t.Fatal(err)
	}
	socketExtenderFn = func(Provider) (*ExtenderReading, error) {
		return &ExtenderReading{Known: true, Source: SourceControlSocket}, nil
	}
	out = captureStdout(t, func() {
		if err := printPrivateExtenderStatus(p); err != nil {
			t.Errorf("private status: %v", err)
		}
	})
	if !strings.Contains(out, "none") {
		t.Fatalf("provider cleared override did not win over the local file:\\n%s", out)
	}
}

func TestExtenderBlockShowsPrivateModeWithoutSecrets(t *testing.T) {
	out := renderExtender(t, ExtenderReading{
		Source: SourceControlSocket, Known: true, Setting: "on",
		Running: true, RoleState: "serving", Activating: true,
		Private: true, SecretCount: 2, SecretSource: "urnet-tools (state file)",
		PrivateExtenders:       []string{"203.0.113.5"},
		PrivateExtendersSource: "urnet-tools (state file)",
		Ports:                  []ExtenderPort{{Name: "tcp 443", Up: true}},
	})
	for _, want := range []string{
		"Private mode:      2 shared secret(s) from urnet-tools (state file)",
		"public activation and discovery skipped",
		"Private extender:  203.0.113.5 (from urnet-tools (state file))",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("block missing %q:\n%s", want, out)
		}
	}
}

func TestExtenderBlockShowsPrivateExtenderConfigError(t *testing.T) {
	errText := "private extender state file: line 1: invalid private extender IP address"
	out := renderExtender(t, ExtenderReading{
		Source: SourceControlSocket, Known: true, Setting: "on",
		PrivateExtendersError: errText,
	})
	if !strings.Contains(out, "Private extender:  INVALID: "+errText) {
		t.Fatalf("block missing INVALID error:\n%s", out)
	}
	prev := socketExtenderFn
	t.Cleanup(func() { socketExtenderFn = prev })
	socketExtenderFn = func(Provider) (*ExtenderReading, error) {
		return &ExtenderReading{Known: true, Source: SourceControlSocket, PrivateExtendersError: errText}, nil
	}
	out = captureStdout(t, func() {
		if err := printPrivateExtenderStatus(Provider{StateDir: t.TempDir()}); err != nil {
			t.Errorf("private status: %v", err)
		}
	})
	if !strings.Contains(out, "INVALID: "+errText) {
		t.Fatalf("private status missing INVALID error:\n%s", out)
	}
}
