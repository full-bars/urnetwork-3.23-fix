package urnettools

import (
	"errors"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

func TestCPUWindowClearedOnLossAndLateReplyDropped(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.applyCPU(m.gen, m.lossSeq, panelCPUFixture(), nil)
	if m.panelCPU == nil {
		t.Fatal("a current reply was dropped")
	}
	// A request starts, then the provider is lost before it answers.
	started := m.lossSeq
	m.lost(m.now(), errors.New("no answer"))
	if m.panelCPU != nil {
		t.Fatal("loss kept the CPU window")
	}
	m.applyCPU(m.gen, started, panelCPUFixture(), nil)
	if m.panelCPU != nil {
		t.Fatal("a reply sampled before the loss came back")
	}
	// A request that started after the loss is kept.
	m.applyCPU(m.gen, m.lossSeq, panelCPUFixture(), nil)
	if m.panelCPU == nil {
		t.Fatal("a reply after the loss was dropped")
	}
	// A reply for another selection is dropped.
	m.panelCPU = nil
	m.applyCPU(m.gen-1, m.lossSeq, panelCPUFixture(), nil)
	if m.panelCPU != nil {
		t.Fatal("a reply for another selection was kept")
	}
}
