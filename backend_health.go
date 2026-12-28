package connect

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"
)

// The backend health tracker answers one question the per-request select lines
// used to answer: does each proxy that should be up still reach the platform
// API. It records the outcome of every API request by proxy slot (slot 0 is the
// direct path). It only reads time passed in by the caller.
//
// A proxy is "failing" when it has BackendFailMinErrors failures with no success
// between them, and the first of them is BackendFailAfter old. A proxy that
// makes no requests gives no evidence, so it is never failing: idle proxies make
// requests only when a client needs a contract or a token needs renewal.
const (
	BackendFailAfter     = 5 * time.Minute
	BackendFailMinErrors = 3
)

type backendRecord struct {
	lastSuccess time.Time
	// failure streak since the last success
	streak      int
	streakStart time.Time
	lastError   string
	// ok and errors since the last summary window was taken
	windowOk  uint64
	windowErr uint64
	// reported is true after the failing line was logged for this streak
	reported bool
	// recovered is true when a reported proxy has had a success since
	recovered bool
}

type BackendHealthTracker struct {
	mu      sync.Mutex
	records map[int]*backendRecord
}

func NewBackendHealthTracker() *BackendHealthTracker {
	return &BackendHealthTracker{records: map[int]*backendRecord{}}
}

var backendHealth = NewBackendHealthTracker()

// BackendHealth is the process-wide tracker.
func BackendHealth() *BackendHealthTracker {
	return backendHealth
}

// Record notes the outcome of one API request for a proxy slot. An empty
// errorText is a success.
func (self *BackendHealthTracker) Record(index int, errorText string, now time.Time) {
	self.mu.Lock()
	defer self.mu.Unlock()
	r, ok := self.records[index]
	if !ok {
		r = &backendRecord{}
		self.records[index] = r
	}
	if errorText == "" {
		r.windowOk += 1
		r.lastSuccess = now
		if r.reported {
			r.recovered = true
			r.reported = false
		}
		r.streak = 0
		r.streakStart = time.Time{}
		r.lastError = ""
		return
	}
	r.windowErr += 1
	if r.streak == 0 {
		r.streakStart = now
	}
	r.streak += 1
	r.lastError = errorText
}

// ResetReported lets every current failure be reported again. A recovery that
// no Check has returned yet stays pending, unless the slot failed again.
func (self *BackendHealthTracker) ResetReported() {
	self.mu.Lock()
	defer self.mu.Unlock()
	for _, r := range self.records {
		r.reported = false
		r.recovered = r.recovered && r.streak == 0
	}
}

// Forget drops a slot that was removed or that changed identity.
func (self *BackendHealthTracker) Forget(index int) {
	self.mu.Lock()
	defer self.mu.Unlock()
	delete(self.records, index)
}

func (self *backendRecord) failing(now time.Time) bool {
	return BackendFailMinErrors <= self.streak && BackendFailAfter <= now.Sub(self.streakStart)
}

// BackendProxyState is what the transport registry knows about one slot.
type BackendProxyState struct {
	Index   int
	Address string
	// Up is true while the slot has a live platform transport.
	Up bool
	// Starting is true while a slot still connects for the first time, or waits
	// for its turn under the reconnect budget.
	Starting bool
	// Held is true while the platform holds the slot (client limit).
	Held bool
}

// BackendProxyProblem names one slot for a log line.
type BackendProxyProblem struct {
	Index   int
	Address string
	Error   string
	Since   time.Duration
}

func (self BackendProxyProblem) Name() string {
	if self.Address == "" || self.Address == "direct" {
		if self.Index == 0 {
			return "proxy[0] (direct)"
		}
		return fmt.Sprintf("proxy[%d]", self.Index)
	}
	return fmt.Sprintf("proxy[%d] (%s)", self.Index, self.Address)
}

// Check returns the slots that started to fail and the slots that recovered
// since the last call. Each slot is returned once per failure streak. A held or
// starting slot is not returned: the registry lines already report it.
func (self *BackendHealthTracker) Check(states []BackendProxyState, now time.Time) (failing []BackendProxyProblem, recovered []BackendProxyProblem) {
	self.mu.Lock()
	defer self.mu.Unlock()
	for _, state := range withDirectSlot(states, self.records) {
		r, ok := self.records[state.Index]
		if !ok {
			continue
		}
		if r.recovered {
			r.recovered = false
			recovered = append(recovered, BackendProxyProblem{Index: state.Index, Address: state.Address})
		}
		if state.Held || state.Starting || r.reported || !r.failing(now) {
			continue
		}
		r.reported = true
		failing = append(failing, BackendProxyProblem{
			Index:   state.Index,
			Address: state.Address,
			Error:   r.lastError,
			Since:   now.Sub(r.streakStart),
		})
	}
	sortBackendProblems(failing)
	sortBackendProblems(recovered)
	return
}

// BackendWindow is the health of the whole pool over one summary window.
type BackendWindow struct {
	Total   int
	Normal  int
	Errors  int // errors only, too few or too new to call it failing
	Idle    int // up, and no requests in the window
	Down    int // no platform transport
	Held    int
	Start   int
	Failing []BackendProxyProblem
	Ok      uint64
	Err     uint64
}

// TakeWindow classifies every slot and resets the request counts.
func (self *BackendHealthTracker) TakeWindow(states []BackendProxyState, now time.Time) BackendWindow {
	self.mu.Lock()
	defer self.mu.Unlock()
	w := BackendWindow{}
	for _, state := range withDirectSlot(states, self.records) {
		w.Total += 1
		r := self.records[state.Index]
		switch {
		case state.Held:
			w.Held += 1
		case state.Starting:
			w.Start += 1
		case r != nil && r.failing(now):
			w.Failing = append(w.Failing, BackendProxyProblem{
				Index:   state.Index,
				Address: state.Address,
				Error:   r.lastError,
				Since:   now.Sub(r.streakStart),
			})
		case !state.Up:
			w.Down += 1
		case r != nil && 0 < r.windowOk:
			w.Normal += 1
		case r != nil && 0 < r.windowErr:
			w.Errors += 1
		default:
			w.Idle += 1
		}
	}
	for _, r := range self.records {
		w.Ok += r.windowOk
		w.Err += r.windowErr
		r.windowOk = 0
		r.windowErr = 0
	}
	sortBackendProblems(w.Failing)
	return w
}

// withDirectSlot adds slot 0 when the registry has no entry for it (a node with
// no proxies), so direct requests are still judged.
func withDirectSlot(states []BackendProxyState, records map[int]*backendRecord) []BackendProxyState {
	for _, state := range states {
		if state.Index == 0 {
			return states
		}
	}
	if _, ok := records[0]; ok {
		return append([]BackendProxyState{{Index: 0, Address: "direct", Up: true}}, states...)
	}
	return states
}

func sortBackendProblems(problems []BackendProxyProblem) {
	sort.Slice(problems, func(i int, j int) bool { return problems[i].Index < problems[j].Index })
}

// backendResponseError is the error text of an HTTP answer that means the
// request did not work. Other statuses count as reaching the backend.
func backendResponseError(status int) string {
	switch {
	case status == http.StatusUnauthorized, status == http.StatusForbidden,
		status == http.StatusTooManyRequests, 500 <= status:
		return fmt.Sprintf("HTTP %d %s", status, http.StatusText(status))
	}
	return ""
}

// noteBackendRequest records the outcome of one logical API request made by
// this strategy. A request that ends because its owner stopped says nothing.
func (self *ClientStrategy) noteBackendRequest(ctxErr error, result *httpResult, err error) {
	if self.ctx.Err() != nil || errors.Is(ctxErr, context.Canceled) {
		return
	}
	index := 0
	if self.settings != nil && self.settings.ProxySettings != nil {
		index = self.settings.ProxySettings.Index
	}
	errorText := ""
	if err != nil {
		errorText = errText(err)
	} else if result != nil && result.response != nil {
		errorText = backendResponseError(result.response.StatusCode)
	}
	backendHealth.Record(index, errorText, time.Now())
}
