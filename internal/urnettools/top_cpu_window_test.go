package urnettools

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

func TestCPUWindowClearedOnLossAndLateReplyDropped(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.applyCPU(m.gen, m.lossSeq, panelCPUFixture(), nil, m.now())
	if m.panelCPU == nil {
		t.Fatal("a current reply was dropped")
	}
	// A request starts, then the provider is lost before it answers.
	started := m.lossSeq
	m.lost(m.now(), errors.New("no answer"))
	if m.panelCPU != nil {
		t.Fatal("loss kept the CPU window")
	}
	m.applyCPU(m.gen, started, panelCPUFixture(), nil, m.now())
	if m.panelCPU != nil {
		t.Fatal("a reply sampled before the loss came back")
	}
	// A request that started after the loss is kept.
	m.applyCPU(m.gen, m.lossSeq, panelCPUFixture(), nil, m.now())
	if m.panelCPU == nil {
		t.Fatal("a reply after the loss was dropped")
	}
	// A reply for another selection is dropped.
	m.panelCPU = nil
	m.applyCPU(m.gen-1, m.lossSeq, panelCPUFixture(), nil, m.now())
	if m.panelCPU != nil {
		t.Fatal("a reply for another selection was kept")
	}
}

func TestCPUWindowClearedOnProviderRestart(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.apply(0, topFlowing(t), nil)
	m.applyCPU(m.gen, m.lossSeq, panelCPUFixture(), nil, clock.Now())
	if m.cpuWin() == nil {
		t.Fatal("a fresh window is hidden")
	}
	restarted := topFlowing(t)
	restarted.StartedAt = "2026-12-18T09:00:00Z"
	m.apply(m.gen, restarted, nil)
	if m.cpuWin() != nil || m.panelCPU != nil || !m.panelCPUAt.IsZero() {
		t.Fatal("the restart kept the old process's CPU window")
	}
}

func TestCPUWindowExpires(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.apply(0, topFlowing(t), nil)
	m.applyCPU(m.gen, m.lossSeq, panelCPUFixture(), nil, clock.Now())
	if m.cpuWin() == nil {
		t.Fatal("a fresh window is hidden")
	}
	clock.t = topBase.Add(topCPUWindowMaxAge)
	if m.cpuWin() == nil {
		t.Fatal("a window at the limit is hidden")
	}
	// A window older than the limit is shown as unavailable on both pages,
	// including the legend percentages, even with a fresh snapshot.
	clock.t = topBase.Add(topCPUWindowMaxAge + time.Second)
	m.apply(0, topFlowing(t), nil)
	if m.cpuWin() != nil {
		t.Fatal("an old window is still current")
	}
	for _, page := range []string{"panel", "flow"} {
		m.selectPageID(page)
		b := tui.New(120, 40)
		renderFresh(m, b)
		text := b.String()
		if !strings.Contains(text, "Sample expired") || strings.Contains(text, "samples, ") || strings.Contains(text, "% H3") {
			t.Errorf("%s page shows an old window:\n%s", page, text)
		}
	}
	// The provider's own AgeMS plays no part: the fetch time decides.
	old := panelCPUFixture()
	old.AgeMS = 60000
	m.applyCPU(m.gen, m.lossSeq, old, nil, clock.Now())
	if m.cpuWin() == nil {
		t.Fatal("a window fetched now is hidden because of its AgeMS")
	}
}

func TestCPUWindowFailedFetchClearsIt(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.applyCPU(m.gen, m.lossSeq, panelCPUFixture(), nil, clock.Now())
	m.applyCPU(m.gen, m.lossSeq, nil, errors.New("timeout"), clock.Now())
	if m.cpuWin() != nil || panelCPUStatus(m.cpuWin()) == "" {
		t.Fatal("a failed fetch kept the window")
	}
	// A failed fetch of another selection changes nothing.
	m.applyCPU(m.gen, m.lossSeq, panelCPUFixture(), nil, clock.Now())
	m.applyCPU(m.gen-1, m.lossSeq, nil, errors.New("timeout"), clock.Now())
	if m.cpuWin() == nil {
		t.Fatal("a failed fetch for another selection cleared the window")
	}
	// An invalid reply (nil window, no error) clears it too.
	m.applyCPU(m.gen, m.lossSeq, nil, nil, clock.Now())
	if m.cpuWin() != nil {
		t.Fatal("an empty reply kept the window")
	}
	// Lamps stay off without a current window.
	if lamps := panelLampStates(false, m.cpuWin(), 0, 0); lamps[2] || lamps[5] {
		t.Fatalf("lamps lit without a window: %v", lamps)
	}
}

func TestCPUWindowFailureMessages(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	for _, tc := range []struct {
		err  error
		want string
	}{
		{os.ErrDeadlineExceeded, "Request timed out"},
		{errCPURejected, "Request rejected"},
		{errCPUReply, "Invalid CPU reply"},
		{errors.New("private socket path"), "Socket request failed"},
	} {
		m.applyCPU(m.gen, m.lossSeq, nil, tc.err, topBase)
		if got := m.cpuStatus(m.cpuWin()); got != tc.want {
			t.Fatalf("got %q want %q", got, tc.want)
		}
		for _, width := range []int{72, 120} {
			b := tui.New(width, 1)
			drawCPUStatus(b, 0, tc.want, m.theme)
			if !strings.Contains(b.String(), "CPU breakdown  "+tc.want) {
				t.Fatal(b.String())
			}
		}
	}
}
