package main

import (
	"context"
	"testing"
	"testing/synctest"
)

// stopLifetimeTestWorkers cancels the workers a lifetime test started and waits
// for them to exit. A cleanup restores the globals those workers read only
// after this returns, so no worker can run on past the state that drove it. A
// nil channel is a worker that was never started.
func stopLifetimeTestWorkers(cancel context.CancelFunc, done ...<-chan struct{}) {
	if cancel != nil {
		cancel()
	}
	for _, ch := range done {
		if ch != nil {
			<-ch
		}
	}
}

// The wait is what makes the order safe: a cleanup must not restore the state a
// worker reads while that worker is still running, however long it takes.
func TestLifetimeWorkerJoinWaitsForBlockedWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		worker := make(chan struct{})
		cancelCalled := make(chan struct{})
		restored := make(chan struct{})
		go func() {
			stopLifetimeTestWorkers(func() { close(cancelCalled) }, worker, nil)
			close(restored)
		}()
		synctest.Wait()
		select {
		case <-cancelCalled:
		default:
			t.Fatal("the cleanup did not cancel the workers")
		}
		select {
		case <-restored:
			t.Fatal("the cleanup restored state while a worker was still running")
		default:
		}
		close(worker)
		<-restored
	})
}
