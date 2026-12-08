package connect

import (
	"context"
	"net/http/httptrace"
)

// net_http_trace.go -- a request's client trace ends at the request.
//
// A client trace (httptrace) is a value of its request's context, and the
// request's dial runs under that context. A request the dial makes on the way,
// a name lookup over DoH, would run under the same trace, and its connection
// and its headers would read as those of the request that waits for the dial:
// the api race read such a lookup as a dialer that had connected, so alt
// whodis was not started on a network where only it works and DoH answers, a
// preferred route's dial lost the bound that leaves the others their share, and
// the hedge that opens them never ran (2026-12-03). So a request made to serve
// another is made under untracedContext.

// Capture httptrace's opaque key through its public lookup rather than naming
// a private standard-library type.
type traceKeyRecorder struct {
	context.Context
	key any
}

func (self *traceKeyRecorder) Value(key any) any {
	self.key = key
	return nil
}

var clientTraceContextKey = func() any {
	probe := &traceKeyRecorder{Context: context.Background()}
	httptrace.ContextClientTrace(probe)
	return probe.key
}()

// The context without the client's HTTP or network trace. Its other values,
// deadline and cancellation remain the parent's. A new child trace works as
// usual. Always install the sentinel: a custom parent may expose a network
// trace even if it hides its HTTP trace.
func untracedContext(ctx context.Context) context.Context {
	masked := &clientTraceFilterContext{Context: ctx}
	// WithClientTrace installs the standard library's own network trace,
	// shadowing the parent's private nettrace key. A new trace avoids sharing
	// hooks that WithClientTrace can mutate during composition.
	sentinel := httptrace.WithClientTrace(masked, &httptrace.ClientTrace{
		ConnectStart: func(string, string) {},
	})
	return &clientTraceFilterContext{Context: sentinel}
}

// Mask exactly the key used by httptrace, leaving other context values alone.
type clientTraceFilterContext struct {
	context.Context
}

func (self *clientTraceFilterContext) Value(key any) any {
	if key == clientTraceContextKey {
		return nil
	}
	return self.Context.Value(key)
}
