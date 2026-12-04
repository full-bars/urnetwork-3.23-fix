package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestStatsFindingDelayedCatchUpRetriesBusy(t *testing.T) {
	busy := errors.New("busy")
	ticks := make(chan time.Time, 2)
	ticks <- time.Time{}
	ticks <- time.Time{}
	attempts := 0
	imported := 0
	err := retryMetricsCatchUp(context.Background(), ticks, func() error {
		attempts++
		if attempts < 3 {
			return busy
		}
		imported = 5
		return nil
	}, func(err error) bool { return errors.Is(err, busy) })
	if err != nil || attempts != 3 || imported != 5 {
		t.Fatalf("error=%v attempts=%d imported=%d", err, attempts, imported)
	}
}

func TestStatsFindingDelayedCatchUpStopsOnOtherErrors(t *testing.T) {
	failed := errors.New("failed")
	attempts := 0
	err := retryMetricsCatchUp(context.Background(), nil, func() error { attempts++; return failed }, func(error) bool { return false })
	if !errors.Is(err, failed) || attempts != 1 {
		t.Fatalf("error=%v attempts=%d", err, attempts)
	}
}

func TestStatsFindingDelayedCatchUpStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	attempts := 0
	busy := errors.New("busy")
	err := retryMetricsCatchUp(ctx, nil, func() error { attempts++; return busy }, func(err error) bool { return errors.Is(err, busy) })
	if !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Fatalf("error=%v attempts=%d", err, attempts)
	}
}
