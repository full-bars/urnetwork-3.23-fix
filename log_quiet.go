package connect

import (
	"sync"
	"sync/atomic"
	"time"
)

// The quiet log level is opt-in (`urnet-tools set log-level quiet`). It hides
// the high-volume info lines at their call sites, so a hidden line costs one
// atomic load and no formatting. Warnings, errors and state changes are never
// gated by it. The counters and the backend health tracker (backend_health.go)
// keep the information the hidden lines carried.
var quietLog atomic.Bool

// SetQuietLog turns the quiet log level on or off and returns the old value.
func SetQuietLog(quiet bool) bool {
	previous := quietLog.Swap(quiet)
	if !quiet {
		quietContractEvents.reset()
	}
	return previous
}

// QuietLog reports whether the quiet log level is on.
func QuietLog() bool {
	return quietLog.Load()
}

// Contract totals since start. They are counted at every log level.
var (
	contractsOpenedTotal     atomic.Uint64
	contractsOpenedByteTotal atomic.Uint64
	contractsClosedTotal     atomic.Uint64
	contractsAckedByteTotal  atomic.Uint64
	contractsDeniedTotal     atomic.Uint64
)

// ContractTotals is the running count of contract events since start.
type ContractTotals struct {
	Opened      uint64
	OpenedBytes uint64
	Closed      uint64
	AckedBytes  uint64
	Denied      uint64
}

// ContractTotalsNow returns the contract totals since start.
func ContractTotalsNow() ContractTotals {
	return ContractTotals{
		Opened:      contractsOpenedTotal.Load(),
		OpenedBytes: contractsOpenedByteTotal.Load(),
		Closed:      contractsClosedTotal.Load(),
		AckedBytes:  contractsAckedByteTotal.Load(),
		Denied:      contractsDeniedTotal.Load(),
	}
}

// quietContractEventLimit is how many hidden "acquired" lines are kept for the
// `proxy activity` view, which reads them from the log in normal mode.
const quietContractEventLimit = 20

type quietContractRing struct {
	mu         sync.Mutex
	lines      []string
	generation uint64
}

var quietContractEvents quietContractRing

func (self *quietContractRing) add(line string) {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.lines = append(self.lines, line)
	if quietContractEventLimit < len(self.lines) {
		self.lines = append(self.lines[:0], self.lines[len(self.lines)-quietContractEventLimit:]...)
	}
	self.generation += 1
}

func (self *quietContractRing) reset() {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.lines = nil
	self.generation += 1
}

func noteQuietContractEvent(now time.Time, line string) {
	quietContractEvents.add(now.Format("0102 15:04:05") + " " + line)
}

// QuietContractEvents returns the last contract lines that the quiet level hid,
// and a generation number that changes when the list changes.
func QuietContractEvents() ([]string, uint64) {
	quietContractEvents.mu.Lock()
	defer quietContractEvents.mu.Unlock()
	return append([]string(nil), quietContractEvents.lines...), quietContractEvents.generation
}
