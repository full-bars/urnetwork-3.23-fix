package connect

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var backendTestStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestBackendHealthFailingNeedsErrorsAndTime(t *testing.T) {
	tracker := NewBackendHealthTracker()
	states := []BackendProxyState{{Index: 1, Address: "192.0.2.1:1080", Up: true}}
	at := func(m int) time.Time { return backendTestStart.Add(time.Duration(m) * time.Minute) }

	// errors that are too few, or too new, are not failing
	tracker.Record(1, "boom", at(0))
	tracker.Record(1, "boom", at(0))
	if failing, _ := tracker.Check(states, at(10)); len(failing) != 0 {
		t.Fatalf("two errors must not flag: %v", failing)
	}
	tracker.Record(1, "HTTP 401 Unauthorized", at(1))
	if failing, _ := tracker.Check(states, at(4)); len(failing) != 0 {
		t.Fatalf("a streak under the limit must not flag: %v", failing)
	}
	failing, _ := tracker.Check(states, at(5))
	if len(failing) != 1 || failing[0].Error != "HTTP 401 Unauthorized" || failing[0].Since != 5*time.Minute {
		t.Fatalf("failing=%v", failing)
	}
	// logged once per streak
	if failing, _ := tracker.Check(states, at(6)); len(failing) != 0 {
		t.Fatalf("logged twice: %v", failing)
	}
	tracker.Record(1, "", at(7))
	_, recovered := tracker.Check(states, at(7))
	if len(recovered) != 1 {
		t.Fatalf("recovered=%v", recovered)
	}
	if _, recovered := tracker.Check(states, at(8)); len(recovered) != 0 {
		t.Fatalf("recovered twice")
	}
}

func TestBackendHealthSilentProxyIsNeverFailing(t *testing.T) {
	tracker := NewBackendHealthTracker()
	states := []BackendProxyState{{Index: 1, Up: true}}
	if failing, _ := tracker.Check(states, backendTestStart.Add(24*time.Hour)); len(failing) != 0 {
		t.Fatalf("no evidence, failing=%v", failing)
	}
	w := tracker.TakeWindow(states, backendTestStart)
	if w.Idle != 1 || w.Normal != 0 || len(w.Failing) != 0 {
		t.Fatalf("window=%+v", w)
	}
}

func TestBackendHealthWindowClasses(t *testing.T) {
	tracker := NewBackendHealthTracker()
	for range 3 {
		tracker.Record(2, "refused", backendTestStart)
	}
	tracker.Record(1, "", backendTestStart)
	tracker.Record(3, "refused", backendTestStart)
	states := []BackendProxyState{
		{Index: 1, Up: true},
		{Index: 2, Up: true},
		{Index: 3, Up: true},
		{Index: 4, Up: true},
		{Index: 5},
		{Index: 6, Held: true},
		{Index: 7, Starting: true},
	}
	w := tracker.TakeWindow(states, backendTestStart.Add(10*time.Minute))
	if w.Total != 7 || w.Normal != 1 || len(w.Failing) != 1 || w.Errors != 1 || w.Idle != 1 || w.Down != 1 || w.Held != 1 || w.Start != 1 {
		t.Fatalf("window=%+v", w)
	}
	if w.Ok != 1 || w.Err != 4 {
		t.Fatalf("requests ok=%d err=%d", w.Ok, w.Err)
	}
	if next := tracker.TakeWindow(states, backendTestStart.Add(11*time.Minute)); next.Ok != 0 || next.Err != 0 {
		t.Fatalf("window not reset: %+v", next)
	}
}

func TestBackendHealthForgetAndDirectSlot(t *testing.T) {
	tracker := NewBackendHealthTracker()
	for range 3 {
		tracker.Record(0, "refused", backendTestStart)
		tracker.Record(4, "refused", backendTestStart)
	}
	tracker.Forget(4)
	// the direct slot is judged even when the registry has no entry
	failing, _ := tracker.Check([]BackendProxyState{{Index: 4, Up: true}}, backendTestStart.Add(time.Hour))
	if len(failing) != 1 || failing[0].Index != 0 || failing[0].Name() != "proxy[0] (direct)" {
		t.Fatalf("failing=%v", failing)
	}
}

func TestQuietSelectLineAndBackendOutcome(t *testing.T) {
	previous := QuietLog()
	defer SetQuietLog(previous)

	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hello" {
			w.WriteHeader(status)
		}
	}))
	defer server.Close()

	recorder := newRecordingLogger()
	settings := DefaultClientStrategySettings()
	settings.EnableResilient = false
	settings.RequestTimeout, settings.ConnectTimeout = 5*time.Minute, time.Minute
	settings.Log = recorder
	strategy := NewClientStrategy(t.Context(), settings)
	defer strategy.Close()

	request := func() {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/x", nil)
		if err != nil {
			t.Fatal(err)
		}
		hello, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/hello", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := strategy.HttpSerial(r, hello); err != nil {
			t.Fatal(err)
		}
	}
	window := func() BackendWindow {
		return BackendHealth().TakeWindow(nil, backendTestStart)
	}
	// the first requests make the dialer a known good one, which is the path
	// that logs the select line
	SetQuietLog(false)
	request()
	window()
	recorder.reset()
	request()
	if len(recorder.linesWith("[net][s]select")) != 1 {
		t.Fatalf("normal level lines: %v", recorder.lines())
	}
	SetQuietLog(true)
	recorder.reset()
	request()
	if lines := recorder.linesWith("[net][s]select"); len(lines) != 0 {
		t.Fatalf("quiet level still logs: %v", lines)
	}
	status = http.StatusUnauthorized
	request()
	if w := window(); w.Ok != 2 || w.Err != 1 {
		t.Fatalf("outcomes ok=%d err=%d", w.Ok, w.Err)
	}
}

func TestQuietContractEventsKeepTheNewest(t *testing.T) {
	previous := QuietLog()
	defer SetQuietLog(previous)
	SetQuietLog(true)
	SetQuietLog(false)
	SetQuietLog(true)
	for i := range quietContractEventLimit + 5 {
		noteQuietContractEvent(backendTestStart, "event "+strings.Repeat("x", i))
	}
	lines, _ := QuietContractEvents()
	if len(lines) != quietContractEventLimit || !strings.HasSuffix(lines[len(lines)-1], strings.Repeat("x", quietContractEventLimit+4)) {
		t.Fatalf("lines=%d", len(lines))
	}
	SetQuietLog(false)
	if lines, _ := QuietContractEvents(); len(lines) != 0 {
		t.Fatal("events stay after quiet is off")
	}
}

// backendRequestCause runs one serial request that cannot succeed and returns
// the cause the tracker recorded for the direct slot. The hello request works,
// so only the handler of the request decides the failure.
func backendRequestCause(t *testing.T, handle http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hello" {
			handle(w, r)
		}
	}))
	defer server.Close()

	settings := DefaultClientStrategySettings()
	settings.EnableResilient = false
	settings.RequestTimeout, settings.ConnectTimeout = 2*time.Second, 2*time.Second
	strategy := NewClientStrategy(t.Context(), settings)
	defer strategy.Close()

	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	hello, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	BackendHealth().Forget(0)
	defer BackendHealth().Forget(0)
	if _, err := strategy.HttpSerial(r, hello); err == nil {
		t.Fatal("the request must fail")
	}
	BackendHealth().mu.Lock()
	defer BackendHealth().mu.Unlock()
	record := BackendHealth().records[0]
	if record == nil {
		t.Fatal("nothing recorded")
	}
	return record.lastError
}

// rawResponse writes exactly these bytes and closes the connection.
func rawResponse(t *testing.T, w http.ResponseWriter, raw string) {
	conn, buffer, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	defer conn.Close()
	buffer.WriteString(raw)
	buffer.Flush()
}

func TestBackendHealthRecordsBodyReadFailure(t *testing.T) {
	cause := backendRequestCause(t, func(w http.ResponseWriter, r *http.Request) {
		rawResponse(t, w, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nshort")
	})
	if !strings.Contains(cause, "unexpected EOF") {
		t.Fatalf("cause=%q", cause)
	}
}

func TestBackendHealthDeadlineKeepsCause(t *testing.T) {
	var calls atomic.Int32
	cause := backendRequestCause(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			rawResponse(t, w, "not http\r\n\r\n")
			return
		}
		<-r.Context().Done()
	})
	if !strings.Contains(cause, "malformed HTTP") {
		t.Fatalf("cause=%q", cause)
	}
}

func TestBackendHealthResetKeepsRecovery(t *testing.T) {
	tracker := NewBackendHealthTracker()
	states := []BackendProxyState{{Index: 1, Up: true}, {Index: 2, Up: true}}
	at := func(m int) time.Time { return backendTestStart.Add(time.Duration(m) * time.Minute) }
	for _, index := range []int{1, 2} {
		for range 3 {
			tracker.Record(index, "boom", at(0))
		}
	}
	tracker.Check(states, at(5))
	// both recover while nothing checks, and 2 fails again
	tracker.Record(1, "", at(6))
	tracker.Record(2, "", at(6))
	tracker.Record(2, "boom", at(7))
	tracker.ResetReported()
	_, recovered := tracker.Check(states, at(8))
	if len(recovered) != 1 || recovered[0].Index != 1 {
		t.Fatalf("recovered=%v", recovered)
	}
}
