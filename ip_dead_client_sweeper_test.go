package connect

import (
	"testing"
	"time"
)

func TestDeadClientSweeperKeepsRunningAfterPanic(t *testing.T) {
	swept := make(chan struct{})
	calls := 0
	sweeper := newDeadClientSweeper(func() []*RemoteUserNatProvider {
		calls++
		if calls == 1 {
			panic("test sweep failure")
		}
		close(swept)
		return nil
	})
	ticks := make(chan time.Time, 2)
	ticks <- time.Time{}
	ticks <- time.Time{}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		HandleError(func() { sweeper.runTicks(stop, ticks) })
	}()
	defer func() {
		close(stop)
		<-stopped
	}()
	select {
	case <-swept:
	case <-stopped:
		t.Fatal("sweeper stopped after one panic")
	}
}
