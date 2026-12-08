package connect

import (
	"context"
	"errors"
	"net"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"time"
)

func TestUntracedContextPreservesTraceTypedValues(t *testing.T) {
	type valueKey struct{}
	stored := &httptrace.ClientTrace{}
	ctx, cancel := context.WithCancelCause(context.WithValue(context.Background(), valueKey{}, stored))
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{ConnectStart: func(string, string) {}})
	untraced := untracedContext(traced)
	if got := untraced.Value(valueKey{}); got != stored {
		t.Fatalf("ordinary trace-typed value was hidden: %v", got)
	}
	if got := httptrace.ContextClientTrace(untraced); got != nil {
		t.Fatalf("parent trace still visible: %v", got)
	}
	cause := errors.New("parent canceled for test")
	cancel(cause)
	if untraced.Err() != context.Canceled || context.Cause(untraced) != cause {
		t.Fatalf("cancellation or cause lost: err=%v cause=%v", untraced.Err(), context.Cause(untraced))
	}
}

// Run on a host where loopback transport tests are allowed, not local WSL.
func TestUntracedContextDialHidesParentNetTrace(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var parentStarts, parentDone, childStarts, childDone atomic.Int32
	parent := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		ConnectStart: func(string, string) { parentStarts.Add(1) },
		ConnectDone:  func(string, string, error) { parentDone.Add(1) },
	})
	deadline := time.Now().Add(time.Minute)
	parent, cancel := context.WithDeadline(parent, deadline)
	defer cancel()
	ctx := untracedContext(parent)
	if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) {
		t.Fatal("deadline not preserved")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if parentStarts.Load() != 0 || parentDone.Load() != 0 {
		t.Fatalf("parent callbacks ran: start=%d done=%d", parentStarts.Load(), parentDone.Load())
	}
	// A custom parent can hide the HTTP trace while still exposing nettrace.
	// This exercises the case where a nil HTTP trace cannot be a fast path.
	hiddenHTTP := &clientTraceFilterContext{Context: parent}
	if httptrace.ContextClientTrace(hiddenHTTP) != nil {
		t.Fatal("fixture did not hide the HTTP trace")
	}
	conn, err = (&net.Dialer{}).DialContext(untracedContext(hiddenHTTP), "tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if parentStarts.Load() != 0 || parentDone.Load() != 0 {
		t.Fatalf("network-only parent callbacks ran: start=%d done=%d", parentStarts.Load(), parentDone.Load())
	}
	child := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		ConnectStart: func(string, string) { childStarts.Add(1) },
		ConnectDone:  func(string, string, error) { childDone.Add(1) },
	})
	conn, err = (&net.Dialer{}).DialContext(child, "tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if parentStarts.Load() != 0 || parentDone.Load() != 0 {
		t.Fatalf("parent callbacks ran: start=%d done=%d", parentStarts.Load(), parentDone.Load())
	}
	if childStarts.Load() != 1 || childDone.Load() != 1 {
		t.Fatalf("child callbacks: start=%d done=%d", childStarts.Load(), childDone.Load())
	}
}
