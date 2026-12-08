package connect

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"testing"
	"time"
)

// Only the trace is hidden: the deadline, the cancel and its cause, and every
// other value are the parent's, a context without a trace keeps its values, and a
// trace set under it traces alone, without the one it hides.
func TestUntracedContextHidesOnlyTheTrace(t *testing.T) {
	type valueKey struct{}
	parent := context.WithValue(context.Background(), valueKey{}, "value")
	if untracedContext(parent).Value(valueKey{}) != "value" {
		t.Error("a context without a trace lost its value")
	}
	deadline := time.Now().Add(time.Hour)
	deadlineCtx, deadlineCancel := context.WithDeadline(parent, deadline)
	defer deadlineCancel()
	causeCtx, causeCancel := context.WithCancelCause(deadlineCtx)
	defer causeCancel(nil)
	outerCount := 0
	tracedCtx := httptrace.WithClientTrace(causeCtx, &httptrace.ClientTrace{WroteHeaders: func() { outerCount += 1 }})

	untracedCtx := untracedContext(tracedCtx)
	if httptrace.ContextClientTrace(untracedCtx) != nil {
		t.Error("the trace is visible")
	}
	if untracedCtx.Value(valueKey{}) != "value" {
		t.Error("another value is hidden")
	}
	if got, ok := untracedCtx.Deadline(); !ok || !got.Equal(deadline) {
		t.Error("the deadline is not the parent's")
	}

	innerCount := 0
	innerCtx := httptrace.WithClientTrace(untracedCtx, &httptrace.ClientTrace{WroteHeaders: func() { innerCount += 1 }})
	httptrace.ContextClientTrace(innerCtx).WroteHeaders()
	if innerCount != 1 || outerCount != 0 {
		t.Errorf("a trace set under it must trace alone: inner=%d outer=%d", innerCount, outerCount)
	}

	causeCancel(context.Canceled)
	if untracedCtx.Err() == nil {
		t.Error("the cancel is not the parent's")
	}
}

// A DoH lookup that a request's dial makes reports nothing to the trace of
// the request, on each of the client's request forms.
func TestDohLookupReportsNothingToTheTraceItRunsUnder(t *testing.T) {
	var seenTrace *httptrace.ClientTrace
	httpClient := &http.Client{Transport: dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		seenTrace = httptrace.ContextClientTrace(request.Context())
		return &http.Response{
			Status:     "200 OK",
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader([]byte{})),
			Request:    request,
		}, nil
	})}
	traced := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{WroteHeaders: func() {}})
	if httptrace.ContextClientTrace(traced) == nil {
		t.Fatal("the fixture's trace is not set")
	}

	dohQueryJson(traced, httpClient, "https://doh.example/resolve", "A", "api.example")
	if seenTrace != nil {
		t.Error("the json query ran under the caller's trace")
	}
	seenTrace = &httptrace.ClientTrace{}
	dohQueryWire(traced, httpClient, "https://doh.example/dns-query", "A", "api.example")
	if seenTrace != nil {
		t.Error("the wire query ran under the caller's trace")
	}
	seenTrace = &httptrace.ClientTrace{}
	dohQueryWireRaw(traced, httpClient, "https://doh.example/dns-query", 1, "api.example")
	if seenTrace != nil {
		t.Error("the raw wire query ran under the caller's trace")
	}
}
