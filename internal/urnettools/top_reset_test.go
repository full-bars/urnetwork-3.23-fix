package urnettools

import (
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/urnetwork/connect/internal/tui"
)

// openResetRow drives the menu to the given reset row and confirms it.
func openResetRow(t *testing.T, dir string, row int) *loopRig {
	t.Helper()
	m := topHeatGridModel(t, tui.DefaultTheme(), 3)
	m.providers = []Provider{{User: "u", Network: "tornado", StateDir: dir, Running: true}}
	src, _ := fakeSource(t)
	rig := startLoop(t, m, src, 100, 30)
	rig.waitFor(t, "FLOWING", func(s string) bool { return strings.Contains(s, "FLOWING") })
	rig.sim.InjectKey(tcell.KeyRune, 'm', 0)
	rig.waitFor(t, "menu", func(s string) bool { return strings.Contains(s, "Reset traffic") })
	for i := 0; i < row; i++ {
		rig.sim.InjectKey(tcell.KeyDown, 0, 0)
	}
	rig.sim.InjectKey(tcell.KeyEnter, 0, 0)
	rig.sim.InjectKey(tcell.KeyRune, 'R', 0)
	return rig
}

func quitTop(t *testing.T, rig *loopRig) {
	t.Helper()
	rig.sim.InjectKey(tcell.KeyRune, 'q', 0)
	if err := rig.wait(t); err != nil {
		t.Fatal(err)
	}
}

// Each reset row must send its own command: the two rows are adjacent and
// share the confirmation, so a swapped mapping would be easy to miss.
func TestTopResetRowsSendTheirCommand(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  int
		want string
	}{
		{"traffic", int(topMenuResetLifetime), "reset_lifetime_traffic"},
		{"clients", int(topMenuResetClients), "reset_unique_clients"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotCh := make(chan controlRequest, 1)
			dir := startScanTestSocket(t, func(c net.Conn, req controlRequest) {
				gotCh <- req
				_ = json.NewEncoder(c).Encode(controlResponse{OK: true})
			})
			rig := openResetRow(t, dir, tc.row)
			select {
			case req := <-gotCh:
				if req.Cmd != tc.want {
					t.Fatalf("row %d sent %q, want %q", tc.row, req.Cmd, tc.want)
				}
				if req.Value != "RESET" {
					t.Fatalf("row %d sent value %q, want RESET", tc.row, req.Value)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no reset request reached the socket")
			}
			quitTop(t, rig)
		})
	}
}

// A reset waits on a store the provider may take longer to rewrite than the
// socket timeout. The request must run off the UI goroutine, and a slow reply
// must not be reported as a failure.
func TestTopResetDoesNotBlockTheMenu(t *testing.T) {
	received := make(chan struct{})
	release := make(chan struct{})
	var receivedOnce, releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseAll)

	dir := startScanTestSocket(t, func(c net.Conn, req controlRequest) {
		if req.Cmd != "reset_lifetime_traffic" {
			return
		}
		receivedOnce.Do(func() { close(received) })
		<-release
		_ = json.NewEncoder(c).Encode(controlResponse{OK: true})
	})

	rig := openResetRow(t, dir, int(topMenuResetLifetime))
	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("the reset request never reached the provider")
	}

	// The reply is still held. Closing the menu must take effect now: with the
	// request on the UI goroutine the screen would sit on the menu.
	rig.sim.InjectKey(tcell.KeyRune, 'm', 0)
	rig.waitFor(t, "menu closed while the reset is in flight", func(s string) bool {
		return !strings.Contains(s, "Reset traffic")
	})

	releaseAll()
	txt := rig.waitFor(t, "reset result", func(s string) bool {
		return strings.Contains(s, "lifetime traffic reset") || strings.Contains(s, "reset failed")
	})
	if strings.Contains(txt, "reset failed") {
		t.Fatalf("a slow reply was reported as a failure:\n%s", txt)
	}
	quitTop(t, rig)
}

// A reply that never arrives is a deadline, not a failed reset: the request is
// already at the provider, which may still be rewriting the store.
func TestTopResetDeadlineIsNotAFailure(t *testing.T) {
	prev := topResetTimeout
	topResetTimeout = 50 * time.Millisecond
	t.Cleanup(func() { topResetTimeout = prev })

	hold := make(chan struct{})
	var holdOnce sync.Once
	releaseHold := func() { holdOnce.Do(func() { close(hold) }) }
	t.Cleanup(releaseHold)

	dir := startScanTestSocket(t, func(c net.Conn, req controlRequest) {
		if req.Cmd != "reset_unique_clients" {
			return
		}
		<-hold
	})

	rig := openResetRow(t, dir, int(topMenuResetClients))
	txt := rig.waitFor(t, "deadline note", func(s string) bool {
		return strings.Contains(s, "still applying") || strings.Contains(s, "reset failed")
	})
	if strings.Contains(txt, "reset failed") {
		t.Fatalf("a deadline was reported as a failed reset:\n%s", txt)
	}
	releaseHold()
	quitTop(t, rig)
}
