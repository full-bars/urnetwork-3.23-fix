package connect

import (
	"context"
	"errors"
	"testing"
)

func TestSinglePostAttempt(t *testing.T) {
	ctx := WithSinglePostAttempt(t.Context())
	strategy := NewClientStrategyWithDefaults(ctx)
	lost := errors.New("response lost")
	calls := 0
	result := strategy.serialEval(ctx, func(context.Context, *clientDialer) *evalResult {
		calls++
		if calls > 1 {
			t.Fatal("replayed an ambiguous POST")
		}
		return &evalResult{err: lost}
	}, func(context.Context, *clientDialer) *evalResult { return &evalResult{} })
	if calls != 1 || result == nil || !errors.Is(result.err, lost) {
		t.Fatalf("calls=%d result=%v", calls, result)
	}
}
