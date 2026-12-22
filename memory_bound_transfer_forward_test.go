// Memory bounds of transfer forward sequences: one sequence and one goroutine
// per destination a client forwards to (ForwardBuffer.Pack,
// runForwardSequence), each kept for IdleTimeout after its last frame, and at
// most ForwardBufferSettings.MaxSequenceCount of them live.
//
// Real clients run inside a synctest bubble on one in-memory gateway route the
// test drains. Counts come from the forward buffer's maps and from the
// sequences' worker-done channels, read after a quiescence barrier.
package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

// Forwards one frame to each of count new destinations through the resident's
// entry point, which keys the sequence by the frame's destination, and waits
// until every accepted frame has reached the route. A refused frame stays the
// caller's and is returned here. Returns how many were accepted.
func forwardToNewDestinations(fixture *forwardAdmissionFixture, count int, timeout time.Duration) int {
	fixture.t.Helper()
	accepted := 0
	for range count {
		if ok, _ := fixture.forward(NewId(), timeout); ok {
			accepted += 1
		}
		synctest.Wait()
		fixture.drain()
	}
	return accepted
}

type forwardSequenceCensus struct {
	indexed int
	active  int
}

func (self *forwardAdmissionFixture) forwardCensus() forwardSequenceCensus {
	buffer := self.client.forwardBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return forwardSequenceCensus{
		indexed: len(buffer.forwardSequences),
		active:  len(buffer.activeForwardSequences),
	}
}

// A forward sequence lives only while its destination is active. However many
// destinations a client has forwarded to, once IdleTimeout passes with no frame
// it keeps no forward sequence or goroutine for them: 16 destinations and 256
// retire to the same zero. Below MaxSequenceCount, a forwarder holds one
// sequence for each destination it forwarded to within the last IdleTimeout.
func TestMemoryBoundTransferForwardSequenceRetiresIdleDestinations(t *testing.T) {
	for _, destinationCount := range []int{16, 256} {
		synctest.Test(t, func(t *testing.T) {
			fixture := newForwardAdmissionFixture(t, -1, 0)
			idleTimeout := fixture.client.settings.ForwardBufferSettings.IdleTimeout

			if accepted := forwardToNewDestinations(fixture, destinationCount, time.Second); accepted != destinationCount {
				t.Fatalf("%d of %d forwarded frames accepted", accepted, destinationCount)
			}
			live := fixture.forwardCensus()
			if live.indexed != destinationCount || live.active != destinationCount {
				t.Fatalf("%d forwarded destinations: %+v", destinationCount, live)
			}

			time.Sleep(idleTimeout + time.Second)
			synctest.Wait()
			retired := fixture.forwardCensus()
			if retired.indexed != 0 || retired.active != 0 || fixture.finished() != uint64(destinationCount) {
				t.Fatalf("idle destinations kept forward state after IdleTimeout: %+v finished=%d",
					retired, fixture.finished())
			}
		})
	}
}

// MaxSequenceCount bounds the forward sequences a client keeps live, however
// many destinations it forwards to: 256 new destinations, each forwarded one
// frame through the resident's entry point and channel depth, leave at most
// the cap's sequences and goroutines. A forwarder held or refused for a new
// destination is within the bound; the first destination must be accepted, and
// every sequence that made room has finished.
func TestMemoryBoundTransferForwardSequenceCountCapped(t *testing.T) {
	const destinationCount = 256
	const maxSequenceCount = 8
	synctest.Test(t, func(t *testing.T) {
		fixture := newForwardAdmissionFixture(t, maxSequenceCount, 0)
		accepted := forwardToNewDestinations(fixture, destinationCount, time.Second)
		census := fixture.forwardCensus()
		finished := fixture.finished()
		if accepted == 0 {
			t.Fatal("the first forwarded destination was refused")
		}
		if maxSequenceCount < census.active || maxSequenceCount < census.indexed {
			t.Errorf("%d forwarded destinations keep %d live forward sequences (%d indexed, %d active), more than the cap of %d",
				destinationCount, census.active, census.indexed, census.active, maxSequenceCount)
		}
		if finished != uint64(accepted-census.active) {
			t.Errorf("%d forward sequences finished, want the %d that made room", finished, accepted-census.active)
		}
	})
}
