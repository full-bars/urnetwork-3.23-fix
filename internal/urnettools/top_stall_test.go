package urnettools

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

// stallScreen is a simulation screen whose first draw blocks until release, the
// way a write to a terminal that stopped reading does. Draw and WriteTerminal
// share one lock, as on the real screen.
type stallScreen struct {
	tcellui.Screen
	started  chan struct{}
	release  chan struct{}
	drawn    chan int // width of each finished draw
	wrote    chan struct{}
	mu       sync.Mutex
	draws    atomic.Int32
	closes   atomic.Int32
	startOne sync.Once
	freeOne  sync.Once
}

func (s *stallScreen) Draw(b *tui.Buffer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.draws.Add(1)
	s.startOne.Do(func() { close(s.started) })
	<-s.release
	s.Screen.Draw(b)
	select {
	case s.drawn <- b.Width():
	default:
	}
}

func (s *stallScreen) WriteTerminal([]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case s.wrote <- struct{}{}:
	default:
	}
	return nil
}

func (s *stallScreen) Close()   { s.closes.Add(1); s.Screen.Close() }
func (s *stallScreen) unblock() { s.freeOne.Do(func() { close(s.release) }) }

type stallRun struct {
	sim    tcell.SimulationScreen
	scr    *stallScreen
	polls  chan string // network of each polled provider
	done   chan error
	cancel context.CancelFunc
}

// startStalledTop runs top over two providers and returns once its first draw
// is blocked.
func startStalledTop(t *testing.T) *stallRun {
	t.Helper()
	sim := tcell.NewSimulationScreen("UTF-8")
	wrapped, err := tcellui.Wrap(sim)
	if err != nil {
		t.Fatal(err)
	}
	sim.SetSize(100, 30)
	scr := &stallScreen{Screen: wrapped, started: make(chan struct{}), release: make(chan struct{}),
		drawn: make(chan int, 64), wrote: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	t.Cleanup(scr.unblock)
	r := &stallRun{sim: sim, scr: scr, polls: make(chan string, 64), done: make(chan error, 1), cancel: cancel}
	src := topSourceFunc(func(p Provider) (*NodeSnapshot, error) {
		select {
		case r.polls <- p.Network:
		default:
		}
		return &NodeSnapshot{State: "flowing"}, nil
	})
	m := newTopModel(topProviders(2), 0, 100*time.Millisecond, tui.DefaultTheme(), time.Now)
	m.clip = &topClipboard{
		env:  topClipEnv{GOOS: "linux", SSH: true},
		term: func(seq string) error { return scr.WriteTerminal([]byte(seq)) },
		save: func(string, time.Time) (string, error) { return "", errors.New("not saved in tests") },
		now:  time.Now,
	}
	go func() { r.done <- runTop(ctx, scr, m, src, 5*time.Millisecond) }()
	select {
	case <-scr.started:
	case <-time.After(3 * time.Second):
		t.Fatal("draw did not start")
	}
	return r
}

// waitPoll reads polls until one is for network.
func (r *stallRun) waitPoll(t *testing.T, network, why string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case got := <-r.polls:
			if got == network {
				return
			}
		case <-deadline:
			t.Fatal(why)
		}
	}
}

func (r *stallRun) finish(t *testing.T) {
	t.Helper()
	select {
	case err := <-r.done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("top did not end")
	}
	if n := r.scr.closes.Load(); n != 1 {
		t.Fatalf("close count = %d", n)
	}
}

func TestTopPollsAndReadsKeysWhileTerminalWriteStalls(t *testing.T) {
	r := startStalledTop(t)
	for range 3 {
		r.waitPoll(t, "tornado", "poll stopped while draw was blocked")
	}
	r.sim.InjectKey(tcell.KeyTab, 0, tcell.ModNone)
	r.waitPoll(t, "alpha", "Tab was not read while draw was blocked")
	if n := r.scr.draws.Load(); n != 1 {
		t.Fatalf("draws while blocked = %d", n)
	}
	r.cancel()
	select {
	case <-r.done:
		t.Fatal("returned before the blocked draw completed and the terminal was restored")
	case <-time.After(50 * time.Millisecond):
	}
	r.scr.unblock()
	r.finish(t)
}

func TestTopCopyKeyDoesNotBlockWhileTerminalWriteStalls(t *testing.T) {
	r := startStalledTop(t)
	// keys are read in order, so a poll of the second provider means the c
	// before it was handled and did not hold the loop
	r.sim.InjectKey(tcell.KeyRune, 'c', tcell.ModNone)
	r.sim.InjectKey(tcell.KeyTab, 0, tcell.ModNone)
	r.waitPoll(t, "alpha", "the copy key blocked the loop while draw was blocked")
	r.scr.unblock()
	r.cancel()
	r.finish(t)
}

func TestTopRedrawsAtNewSizeAfterResizeDuringStall(t *testing.T) {
	r := startStalledTop(t)
	r.sim.SetSize(120, 40)
	if err := r.sim.PostEvent(tcell.NewEventResize(120, 40)); err != nil {
		t.Fatal(err)
	}
	r.sim.InjectKey(tcell.KeyTab, 0, tcell.ModNone)
	r.waitPoll(t, "alpha", "input was not read while draw was blocked")
	r.scr.unblock()
	deadline := time.After(3 * time.Second)
	for width := 0; width != 120; {
		select {
		case width = <-r.scr.drawn:
		case <-deadline:
			t.Fatalf("no frame at the new width, last was %d", width)
		}
	}
	r.cancel()
	r.finish(t)
}

func TestTopSendsPendingCopyWhenQuittingDuringStall(t *testing.T) {
	r := startStalledTop(t)
	r.sim.InjectKey(tcell.KeyRune, 'c', tcell.ModNone)
	r.sim.InjectKey(tcell.KeyRune, 'q', tcell.ModNone)
	// nothing shows from outside that q was read, so give it time to be
	time.Sleep(100 * time.Millisecond)
	r.scr.unblock()
	r.finish(t)
	select {
	case <-r.scr.wrote:
	default:
		t.Fatal("the copy was dropped")
	}
}

// lateSizeScreen answers its first Size slowly, so a source that answers at once
// is ahead of the drawer's first report.
type lateSizeScreen struct {
	tcellui.Screen
	once  sync.Once
	first chan string
}

func (s *lateSizeScreen) Size() (int, int) {
	s.once.Do(func() { time.Sleep(100 * time.Millisecond) })
	return s.Screen.Size()
}

func (s *lateSizeScreen) Draw(b *tui.Buffer) {
	select {
	case s.first <- b.String():
	default:
	}
	s.Screen.Draw(b)
}

func TestTopFirstFrameIsDrawnBeforeAnyResult(t *testing.T) {
	sim := tcell.NewSimulationScreen("UTF-8")
	wrapped, err := tcellui.Wrap(sim)
	if err != nil {
		t.Fatal(err)
	}
	sim.SetSize(100, 30)
	scr := &lateSizeScreen{Screen: wrapped, first: make(chan string, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := topSourceFunc(func(Provider) (*NodeSnapshot, error) {
		return nil, errors.New("answered-at-once")
	})
	m := newTopModel(topProviders(1), 0, 100*time.Millisecond, tui.DefaultTheme(), time.Now)
	done := make(chan error, 1)
	go func() { done <- runTop(ctx, scr, m, src, 5*time.Millisecond) }()
	select {
	case frame := <-scr.first:
		if strings.Contains(frame, "answered-at-once") {
			t.Fatalf("the first frame waited for a result:\n%s", frame)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("nothing was drawn")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
