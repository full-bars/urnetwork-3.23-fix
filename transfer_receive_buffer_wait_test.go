package connect

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// These tests cover the replacement of a receive sequence by a newer generation
// of the same peer. The old sequence exits only after its receive callback
// returns. A callback may call a ReceiveBuffer method that takes the buffer
// mutex, so the replacement must not hold that mutex while it waits for the
// old sequence to exit.
//
// The old sequence is a stand-in. It has no run loop. A helper goroutine plays
// the run loop: it waits until the replacement cancels the old sequence, runs
// the callback, and only then closes the exit channel.

const receiveBufferWaitGuard = 10 * time.Second

type receiveBufferWaitFixture struct {
	ctx      context.Context
	cancel   context.CancelFunc
	settings *ClientSettings
	client   *Client
	buffer   *ReceiveBuffer
	source   TransferPath
	first    Id
	second   Id
}

func newReceiveBufferWaitFixture(t *testing.T, limit int) *receiveBufferWaitFixture {
	return newReceiveBufferWaitFixtureWithBufferContext(t, limit, nil)
}

// newReceiveBufferWaitFixtureWithBufferContext builds a buffer whose context
// the test can cancel on its own. A nil wrap uses the client context.
func newReceiveBufferWaitFixtureWithBufferContext(
	t *testing.T,
	limit int,
	wrap func(context.Context) context.Context,
) *receiveBufferWaitFixture {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	settings := DefaultClientSettings()
	settings.ControlPingTimeout = 0
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.ReceiveBufferSettings.MaxPeerSequenceCount = limit
	settings.ReceiveBufferSettings.IdleTimeout = time.Minute
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	t.Cleanup(client.Cancel)
	bufferCtx := ctx
	if wrap != nil {
		bufferCtx = wrap(ctx)
	}
	// Cancelling the context ends every sequence. The cleanup does not call
	// buffer.Close, which would block forever if a test finds the mutex held.
	buffer := NewReceiveBuffer(bufferCtx, client, settings.ReceiveBufferSettings)
	first := NewId()
	second := NewId()
	if !first.LessThan(second) {
		first, second = second, first
	}
	return &receiveBufferWaitFixture{
		ctx:      ctx,
		cancel:   cancel,
		settings: settings,
		client:   client,
		buffer:   buffer,
		source:   SourceId(NewId()),
		first:    first,
		second:   second,
	}
}

func (self *receiveBufferWaitFixture) makePack(seq Id) *ReceivePack {
	return &ReceivePack{
		Source:     self.source,
		SequenceId: seq,
		Pack:       &protocol.Pack{MessageId: NewId().Bytes(), SequenceNumber: 1},
		Ctx:        self.ctx,
	}
}

func (self *receiveBufferWaitFixture) key(seq Id) receiveSequenceId {
	return receiveSequenceId{Source: self.source, SequenceId: seq}
}

// installOldHead puts a live-looking sequence for the first generation in the
// buffer, counted as one ordinary worker.
func (self *receiveBufferWaitFixture) installOldHead(t *testing.T) *ReceiveSequence {
	old := NewReceiveSequence(self.ctx, self.client, self.source, self.first, 0, false, self.settings.ReceiveBufferSettings)
	t.Cleanup(func() { old.receiveQueue.Clear() })
	self.buffer.mutex.Lock()
	self.buffer.receiveSequences[self.key(self.first)] = old
	self.buffer.headReceiveSequenceIds[receiveSequenceHeadKey{Source: self.source}] = self.key(self.first)
	self.buffer.liveOrdinaryWorkers++
	self.buffer.mutex.Unlock()
	return old
}

// runLoopExitsAfter models the run loop of the old sequence. It cannot exit
// until the receive callback returns.
func runLoopExitsAfter(old *ReceiveSequence, callback func()) {
	go func() {
		<-old.ctx.Done()
		callback()
		close(old.exit)
	}()
}

type receiveBufferPackResult struct {
	owned    bool
	admitted bool
	err      error
}

func (self *receiveBufferWaitFixture) packAsync(seq Id) <-chan receiveBufferPackResult {
	done := make(chan receiveBufferPackResult, 1)
	go func() {
		owned, admitted, err := self.buffer.pack(self.makePack(seq), time.Second)
		done <- receiveBufferPackResult{owned: owned, admitted: admitted, err: err}
	}()
	return done
}

func awaitReceiveBufferPack(t *testing.T, done <-chan receiveBufferPackResult) receiveBufferPackResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(receiveBufferWaitGuard):
		t.Fatal("pack did not return: it waits for a receive sequence whose callback needs the buffer mutex")
		return receiveBufferPackResult{}
	}
}

func (self *receiveBufferWaitFixture) snapshot() (liveWorkers int, hasFirst bool, hasSecond bool, head receiveSequenceId, hasHead bool) {
	self.buffer.mutex.Lock()
	defer self.buffer.mutex.Unlock()
	_, hasFirst = self.buffer.receiveSequences[self.key(self.first)]
	_, hasSecond = self.buffer.receiveSequences[self.key(self.second)]
	head, hasHead = self.buffer.headReceiveSequenceIds[receiveSequenceHeadKey{Source: self.source}]
	return self.buffer.liveOrdinaryWorkers, hasFirst, hasSecond, head, hasHead
}

// A callback that calls a buffer method must not keep a newer generation from
// replacing the old sequence. A read only call lets the replacement open. Close,
// Cancel and Flush cancel the sequences they can see, and they cannot see the
// pending replacement, so it drops its pack and the sender retries.
func TestReceiveBufferReplaceDoesNotHoldMutexWhileWaiting(t *testing.T) {
	methods := []struct {
		name  string
		drops bool
		call  func(f *receiveBufferWaitFixture)
	}{
		{"ReceiveQueueSizeAndMessageTypes", false, func(f *receiveBufferWaitFixture) {
			f.buffer.ReceiveQueueSizeAndMessageTypes(f.source, f.first)
		}},
		{"Flush", true, func(f *receiveBufferWaitFixture) { f.buffer.Flush() }},
		{"Cancel", true, func(f *receiveBufferWaitFixture) { f.buffer.Cancel() }},
		{"Close", true, func(f *receiveBufferWaitFixture) { f.buffer.Close() }},
	}
	for _, method := range methods {
		t.Run(method.name, func(t *testing.T) {
			f := newReceiveBufferWaitFixture(t, 4)
			old := f.installOldHead(t)
			runLoopExitsAfter(old, func() { method.call(f) })

			result := awaitReceiveBufferPack(t, f.packAsync(f.second))
			if method.drops {
				if !result.owned || result.admitted || result.err != nil {
					t.Fatalf("replacement after %s: owned=%v admitted=%v err=%v", method.name, result.owned, result.admitted, result.err)
				}
				_, _, hasSecond, _, _ := f.snapshot()
				if hasSecond {
					t.Fatalf("a replacement opened after %s ran during the wait", method.name)
				}
				return
			}
			if !result.owned || !result.admitted || result.err != nil {
				t.Fatalf("replacement: owned=%v admitted=%v err=%v", result.owned, result.admitted, result.err)
			}
			select {
			case <-old.exit:
			default:
				t.Fatal("the new generation was admitted before the old sequence exited")
			}
			live, hasFirst, hasSecond, head, hasHead := f.snapshot()
			if hasFirst || !hasSecond {
				t.Fatalf("sequences after replacement: first=%v second=%v", hasFirst, hasSecond)
			}
			if !hasHead || head != f.key(f.second) {
				t.Fatalf("head index = %v (present %v), want the second generation", head, hasHead)
			}
			if live != 2 {
				t.Fatalf("live ordinary workers = %d, want 2 (the retiring old worker and the new one)", live)
			}
		})
	}
}

// A Flush that finished before the replacement started does not stop it.
func TestReceiveBufferReplaceAfterFlushOpensSequence(t *testing.T) {
	f := newReceiveBufferWaitFixture(t, 4)
	old := f.installOldHead(t)
	f.buffer.Flush()
	runLoopExitsAfter(old, func() {})

	result := awaitReceiveBufferPack(t, f.packAsync(f.second))
	if !result.owned || !result.admitted || result.err != nil {
		t.Fatalf("replacement after an earlier flush: owned=%v admitted=%v err=%v", result.owned, result.admitted, result.err)
	}
	_, _, hasSecond, _, _ := f.snapshot()
	if !hasSecond {
		t.Fatal("the new generation has no live sequence")
	}
}

// A peer that replaces its sequence keeps its slot even when its old worker is
// gone and another peer takes the freed slot while the replacement waits.
func TestReceiveBufferReplaceKeepsSlotWhenWorkerRetiresDuringWait(t *testing.T) {
	f := newReceiveBufferWaitFixture(t, 1)
	old := f.installOldHead(t)
	runLoopExitsAfter(old, func() {
		// The old worker cleanup, then a new peer takes the freed slot.
		f.buffer.mutex.Lock()
		delete(f.buffer.receiveSequences, f.key(f.first))
		delete(f.buffer.headReceiveSequenceIds, receiveSequenceHeadKey{Source: f.source})
		f.buffer.liveOrdinaryWorkers--
		f.buffer.liveOrdinaryWorkers++
		f.buffer.mutex.Unlock()
	})

	result := awaitReceiveBufferPack(t, f.packAsync(f.second))
	if !result.owned || !result.admitted || result.err != nil {
		t.Fatalf("replacement at the limit: owned=%v admitted=%v err=%v", result.owned, result.admitted, result.err)
	}
	_, _, hasSecond, _, _ := f.snapshot()
	if !hasSecond {
		t.Fatal("the new generation has no live sequence")
	}
}

// The buffer context can end while the replacement waits. The pack is dropped,
// the old sequence is gone and no index names a removed sequence.
func TestReceiveBufferReplaceDuringBufferCancel(t *testing.T) {
	var cancelBuffer context.CancelFunc
	f := newReceiveBufferWaitFixtureWithBufferContext(t, 4, func(parent context.Context) context.Context {
		var bufferCtx context.Context
		bufferCtx, cancelBuffer = context.WithCancel(parent)
		return bufferCtx
	})
	old := f.installOldHead(t)
	runLoopExitsAfter(old, func() { cancelBuffer() })

	result := awaitReceiveBufferPack(t, f.packAsync(f.second))
	if !result.owned || result.admitted || result.err != nil {
		t.Fatalf("pack after buffer cancel: owned=%v admitted=%v err=%v", result.owned, result.admitted, result.err)
	}
	live, hasFirst, hasSecond, head, hasHead := f.snapshot()
	if hasFirst || hasSecond {
		t.Fatalf("sequences after cancel: first=%v second=%v", hasFirst, hasSecond)
	}
	if hasHead {
		t.Fatalf("head index still names %v after the replacement was dropped", head)
	}
	if live != 1 {
		t.Fatalf("live ordinary workers = %d, want 1 (the old worker that has not run its cleanup)", live)
	}
}

// Two packs of the same newer generation arrive during one wait. One sequence
// results and both packs are admitted.
func TestReceiveBufferConcurrentReplacementsOfOneGeneration(t *testing.T) {
	f := newReceiveBufferWaitFixture(t, 4)
	old := f.installOldHead(t)
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)
	runLoopExitsAfter(old, func() {
		f.buffer.ReceiveQueueSizeAndMessageTypes(f.source, f.first)
		<-release
	})

	a := f.packAsync(f.second)
	b := f.packAsync(f.second)
	// The first pack cancels the old sequence before it waits. The second pack
	// arrives before or after that point, and the result is the same.
	select {
	case <-old.ctx.Done():
	case <-time.After(receiveBufferWaitGuard):
		t.Fatal("no pack cancelled the old sequence")
	}
	closeRelease()

	for i, done := range []<-chan receiveBufferPackResult{a, b} {
		result := awaitReceiveBufferPack(t, done)
		if !result.owned || !result.admitted || result.err != nil {
			t.Fatalf("pack %d: owned=%v admitted=%v err=%v", i, result.owned, result.admitted, result.err)
		}
	}
	live, hasFirst, hasSecond, _, _ := f.snapshot()
	if hasFirst || !hasSecond {
		t.Fatalf("sequences: first=%v second=%v", hasFirst, hasSecond)
	}
	if live != 2 {
		t.Fatalf("live ordinary workers = %d, want 2", live)
	}
}

// A late pack of the old generation can arrive while the replacement waits.
// The newer generation still ends up live and the old one does not.
func TestReceiveBufferLateOldGenerationPackDuringWait(t *testing.T) {
	f := newReceiveBufferWaitFixture(t, 4)
	old := f.installOldHead(t)
	runLoopExitsAfter(old, func() {
		_, _, _ = f.buffer.pack(f.makePack(f.first), time.Second)
	})

	result := awaitReceiveBufferPack(t, f.packAsync(f.second))
	if !result.owned || !result.admitted || result.err != nil {
		t.Fatalf("replacement: owned=%v admitted=%v err=%v", result.owned, result.admitted, result.err)
	}
	deadline := time.After(receiveBufferWaitGuard)
	for {
		_, hasFirst, hasSecond, head, hasHead := f.snapshot()
		if hasSecond && hasHead && head == f.key(f.second) && !hasFirst {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("no convergence: first=%v second=%v head=%v present=%v", hasFirst, hasSecond, head, hasHead)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A late pack of the replaced generation must not open a second worker for its
// id while the original callback still runs, because the newer generation waits
// for the sequence in the map.
func TestReceiveBufferLatePackDroppedWhileReplacementWaits(t *testing.T) {
	f := newReceiveBufferWaitFixture(t, 4)
	old := f.installOldHead(t)
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)
	runLoopExitsAfter(old, func() { <-release })

	second := f.packAsync(f.second)
	select {
	case <-old.ctx.Done():
	case <-time.After(receiveBufferWaitGuard):
		t.Fatal("the replacement did not cancel the old sequence")
	}

	// The late pack is dropped. It does not open a second worker for the id.
	lateResult := awaitReceiveBufferPack(t, f.packAsync(f.first))
	if lateResult.admitted {
		t.Fatalf("the late pack was admitted while the original callback still ran: owned=%v err=%v", lateResult.owned, lateResult.err)
	}
	f.buffer.mutex.Lock()
	current := f.buffer.receiveSequences[f.key(f.first)]
	f.buffer.mutex.Unlock()
	if current != old {
		t.Fatal("a second worker replaced the old sequence before its callback returned")
	}

	closeRelease()
	if result := awaitReceiveBufferPack(t, second); !result.owned || !result.admitted || result.err != nil {
		t.Fatalf("replacement: owned=%v admitted=%v err=%v", result.owned, result.admitted, result.err)
	}
	_, hasFirst, hasSecond, head, hasHead := f.snapshot()
	if !hasSecond || hasFirst || !hasHead || head != f.key(f.second) {
		t.Fatalf("after the release: first=%v second=%v head=%v present=%v", hasFirst, hasSecond, head, hasHead)
	}
}

// The admission bound is exact. The old worker has already exited and the
// fixture sets the worker count, so the guard sees the count it is tested with.
func TestReceiveBufferReplaceAdmissionBound(t *testing.T) {
	const limit = 2
	cases := []struct {
		name     string
		workers  int
		admitted bool
	}{
		{"one_below_twice_the_limit", 2*limit - 1, true},
		{"twice_the_limit", 2 * limit, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newReceiveBufferWaitFixture(t, limit)
			old := f.installOldHead(t)
			close(old.exit)
			f.buffer.mutex.Lock()
			f.buffer.liveOrdinaryWorkers = tc.workers
			f.buffer.mutex.Unlock()

			result := awaitReceiveBufferPack(t, f.packAsync(f.second))
			if !result.owned || result.admitted != tc.admitted || result.err != nil {
				t.Fatalf("replacement with %d workers at limit %d: owned=%v admitted=%v err=%v, want admitted=%v",
					tc.workers, limit, result.owned, result.admitted, result.err, tc.admitted)
			}
		})
	}
}
