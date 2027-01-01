package connect

import (
	"context"
	"github.com/urnetwork/connect/protocol"
	"testing"
	"testing/synctest"
	"time"
)

func TestAstra39CanceledReturnReleasesLimiter(t *testing.T) {
	clock, p, src, path, packet := newProviderShareLimitReceiveFixture(t)
	defer MessagePoolReturn(packet)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.receiveTransfer(ctx, src, TransferKey{}, protocol.ProvideMode_Public, path, packet)
	}()
	requireProviderShareLimiterWait(t, clock, time.Duration(len(packet))*time.Microsecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled return remains in limiter")
	}
	next, cancelNext := context.WithCancel(context.Background())
	defer cancelNext()
	nextDone := make(chan bool, 1)
	go func() { nextDone <- p.settings.ShareLimiter.Wait(next, ByteCount(len(packet))) }()
	requireProviderShareLimiterWait(t, clock, time.Duration(len(packet))*time.Microsecond)
	clock.fire <- clock.nowTime
	if !<-nextDone {
		t.Fatal("live flow refused")
	}
}

func TestAstra39FullQueueCancellationFreesLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f := newReturnRefusedFixture(t, ctx, false)
		defer f.client.Cancel()
		firstSeq, firstConn, firstDone := f.seq, f.conn, f.done
		defer func() { firstSeq.Cancel(); firstConn.Close(); <-firstDone }()
		synctest.Wait()
		clock := newProviderShareLimiterTestClock(t)
		limiter := newProviderShareLimiterForTest(clock, 1000*1000)
		if !limiter.Wait(ctx, 200*1000) {
			t.Fatal("burst refused")
		}
		f.provider.settings.ShareLimiter = limiter
		f.bufferSize = 1
		f.start(t, ctx, 40001, false)
		defer f.close()
		synctest.Wait()
		var firstWait time.Duration
		select {
		case firstWait = <-clock.waits:
		default:
			t.Fatal("flow did not reach limiter")
		}
		f.conn.stateLock.Lock()
		reads := f.conn.next
		f.conn.stateLock.Unlock()
		if reads < 2 {
			t.Fatalf("queue never filled: %d reads", reads)
		}
		f.seq.Cancel()
		synctest.Wait()
		live := make(chan bool, 1)
		go func() { live <- limiter.Wait(ctx, ByteCount(firstWait/time.Microsecond)) }()
		synctest.Wait()
		select {
		case got := <-clock.waits:
			if got != firstWait {
				t.Fatalf("live flow wait %s, want %s", got, firstWait)
			}
		default:
			t.Fatal("live flow never reached limiter")
		}
		clock.fire <- clock.nowTime
		if !<-live {
			t.Fatal("live flow refused")
		}
	})
}

func TestAstra39OwedCloseLimiterDeadlineAndOneAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock, p, src, path, packet := newProviderShareLimitReceiveFixture(t)
		defer MessagePoolReturn(packet)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.receiveTransfer(oneShotReturnContext{ctx}, src, TransferKey{}, protocol.ProvideMode_Public, path, packet)
		}()
		synctest.Wait()
		select {
		case <-clock.waits:
		default:
			t.Fatal("owed close did not enter limiter")
		}
		<-time.After(time.Second)
		<-done
		calls := 0
		if p.retryReturnSend(oneShotReturnContext{context.Background()}, func() bool { calls++; return false }) || calls != 1 {
			t.Fatalf("one-shot attempts = %d", calls)
		}
	})
}
