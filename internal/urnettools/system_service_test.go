//go:build linux

package urnettools

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeSystemService sets up the installer's --system units in a temp directory
// and a systemctl that refuses every change, as systemd does for a plain user.
// The fake applies a request when it sees the request file, as the root path
// units would.
func fakeSystemService(t *testing.T, active, enabled string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	user := currentUserName()
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("urnetwork.service", systemUnitMarker+". Remove with: urnet-tools uninstall\n[Service]\nUser="+user+
		"\nExecStart="+dir+"/bin/urnetwork provide\nAmbientCapabilities=CAP_NET_BIND_SERVICE\n")
	for _, verb := range []string{"start", "stop", "restart", "enable", "disable", "uninstall"} {
		write("urnetwork-"+verb+".path", systemUnitMarker+"\n[Path]\nPathChanged="+dir+"/."+verb+"-request\n")
	}
	script := `#!/bin/sh
d='` + dir + `'
echo "$*" >> "$d/calls"
case "$*" in
  *LoadState*) echo loaded ;;
  is-active*.path) echo active ;;
  show*)
    a=` + active + ` p=1 e=` + enabled + `
    # as ConditionFileNotEmpty: an empty request does nothing
    for v in start restart stop enable disable uninstall; do
      [ -s "$d/.$v-request" ] && cp "$d/.$v-request" "$d/ran-$v"
    done
    [ -s "$d/.start-request" ] && a=active p=2
    [ -s "$d/.restart-request" ] && a=active p=3
    [ -s "$d/.stop-request" ] && a=inactive p=0
    [ -s "$d/.enable-request" ] && e=enabled
    [ -s "$d/.disable-request" ] && e=disabled
    [ -s "$d/.uninstall-request" ] && rm -f "$d/urnetwork.service"
    printf 'ActiveState=%s\nMainPID=%s\nUnitFileState=%s\n' $a $p $e ;;
  *) echo "Access denied" >&2; exit 4 ;;
esac
`
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")

	oldDir, oldEUID, oldTimeout, oldPoll := systemUnitDir, systemServiceEUID, systemRequestTimeout, systemRequestPoll
	systemUnitDir, systemServiceEUID = dir, func() int { return 1000 }
	systemRequestTimeout, systemRequestPoll = time.Second, time.Millisecond
	resetUnitCache := func() {
		isUserUnitCacheMu.Lock()
		delete(isUserUnitCache, "urnetwork.service")
		isUserUnitCacheMu.Unlock()
		systemServiceRemoved = false
	}
	resetUnitCache()
	t.Cleanup(func() {
		systemUnitDir, systemServiceEUID, systemRequestTimeout, systemRequestPoll = oldDir, oldEUID, oldTimeout, oldPoll
		resetUnitCache()
	})
	return dir
}

func systemProvider() Provider {
	return Provider{Unit: "urnetwork.service", User: currentUserName()}
}

// requested reports whether the fake path unit ran verb. The installer looks
// for the tag in the tool before it sets up the system service.
func requested(dir, verb string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "ran-"+verb))
	return err == nil && strings.HasPrefix(string(data), "urnet-tools-system-request-1 ")
}

func TestSystemServiceLifecycleWithoutSudo(t *testing.T) {
	for _, tc := range []struct{ action, active, want string }{
		{"restart", "active", "restart"},
		{"restart", "inactive", "start"},
		{"stop", "active", "stop"},
		{"start", "inactive", "start"},
	} {
		t.Run(tc.action+" "+tc.active, func(t *testing.T) {
			dir := fakeSystemService(t, tc.active, "enabled")
			if err := unitCommand(systemProvider(), tc.action); err != nil {
				t.Fatal(err)
			}
			if !requested(dir, tc.want) {
				t.Fatalf("no %s request", tc.want)
			}
		})
	}
}

func TestSystemServiceUpdateRestartWithoutSudo(t *testing.T) {
	dir := fakeSystemService(t, "active", "enabled")
	if err := restartProvider(systemProvider()); err != nil {
		t.Fatal(err)
	}
	if !requested(dir, "restart") {
		t.Fatal("no restart request")
	}
}

func TestSystemServiceAutoStartWithoutSudo(t *testing.T) {
	for _, tc := range []struct {
		on            bool
		enabled, want string
	}{{true, "disabled", "enable"}, {false, "enabled", "disable"}} {
		t.Run(tc.want, func(t *testing.T) {
			dir := fakeSystemService(t, "active", tc.enabled)
			if err := setAutoStart(systemProvider(), tc.on); err != nil {
				t.Fatal(err)
			}
			if !requested(dir, tc.want) {
				t.Fatalf("no %s request", tc.want)
			}
		})
	}
}

// The update timer stays the user's, also after uninstall removed the unit.
func TestSystemServiceUninstallWithoutSudo(t *testing.T) {
	dir := fakeSystemService(t, "active", "enabled")
	oldSocket, oldDisable := uninstallSocketReachableFn, systemdTimerDisableFn
	var timer []string
	uninstallSocketReachableFn = func(Provider) bool { return false }
	systemdTimerDisableFn = func(args ...string) error { timer = args; return nil }
	defer func() { uninstallSocketReachableFn, systemdTimerDisableFn = oldSocket, oldDisable }()

	p := systemProvider()
	if err := stopProviderUnixBeforeUninstall(p); err != nil {
		t.Fatal(err)
	}
	if !requested(dir, "uninstall") {
		t.Fatal("no uninstall request")
	}
	cleanupLifecycle(p)
	if got := strings.Join(timer, " "); got != "--user disable --now urnetwork-update.timer" {
		t.Fatalf("timer cleanup = %q", got)
	}
}

func TestSystemServiceWithoutRequestUnitSaysWhatToRun(t *testing.T) {
	dir := fakeSystemService(t, "active", "enabled")
	if err := os.Remove(filepath.Join(dir, "urnetwork-stop.path")); err != nil {
		t.Fatal(err)
	}
	err := unitCommand(systemProvider(), "stop")
	if err == nil || !strings.Contains(err.Error(), "install --system") {
		t.Fatalf("err = %v", err)
	}
}

func TestSystemServiceOfAnotherUserIsNotOurs(t *testing.T) {
	fakeSystemService(t, "active", "enabled")
	if systemServiceOwnedBy("urnetwork.service", "somebody-else") || systemServiceOwnedBy("other.service", currentUserName()) {
		t.Fatal("claimed a unit that is not ours")
	}
}

func TestSystemServiceUpdateDoesNotAskForSetcap(t *testing.T) {
	dir := fakeSystemService(t, "active", "enabled")
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "bin", "urnetwork")
	for _, f := range []string{src, dst} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("\x7fELF"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldSysctl := updateSysctlReadFile
	updateSysctlReadFile = func(string) ([]byte, error) { return []byte("1024\n"), nil }
	defer func() { updateSysctlReadFile = oldSysctl }()

	var warnings bytes.Buffer
	run := func(string, ...string) ([]byte, error) { return nil, context.Canceled }
	if err := installProviderBinaryWithRunner(src, dst, "", "linux", &warnings, run); err != nil {
		t.Fatal(err)
	}
	if warnings.Len() != 0 {
		t.Fatalf("warnings: %s", warnings.String())
	}
}

func TestSystemServiceUpdateTimerStartsTheUpdate(t *testing.T) {
	if got := renderUpdateTimer("urnetwork-update.timer", "daily"); !strings.Contains(got, "\nUnit=urnetwork-update.service\n") {
		t.Fatalf("timer:\n%s", got)
	}
}

// Older releases wrote a timer that started the provider instead of the update.
func TestUpdateTimerWithWrongUnitLineIsRepaired(t *testing.T) {
	const timer = "urnetwork-update.timer"
	for _, tc := range []struct{ old, want string }{
		{"Unit=urnetwork.service", "Unit=urnetwork-update.service"},
		{"Unit=my-own-update.service", "Unit=my-own-update.service"},
	} {
		got := retimeUpdateTimer(timer, "[Timer]\nOnCalendar=daily\n"+tc.old+"\n", "weekly")
		if want := "[Timer]\nOnCalendar=weekly\n" + tc.want + "\n"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
