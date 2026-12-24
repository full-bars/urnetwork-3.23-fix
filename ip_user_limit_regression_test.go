package connect

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestUserLimitEvictsBeforeInserting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	source := TransferPath{SourceId: NewId()}
	ip := net.IPv4(192, 0, 2, 1)
	t.Run("udp", func(t *testing.T) {
		settings := DefaultUdpBufferSettings()
		settings.UserLimit = 2
		settings.Log = NewNoopLogger()
		b := newUdpBuffer[int](ctx, nil, settings, nil)
		var counters natFlowCounters
		counters.init()
		b.flowCounters = &counters.udp
		old := NewUdpSequence(ctx, nil, source, 0, 4, ip, 1, ip, 2, settings)
		next := NewUdpSequence(ctx, nil, source, 0, 4, ip, 3, ip, 4, settings)
		defer old.Close()
		defer next.Close()
		b.sequences[1] = old
		b.sequences[2] = next
		b.sourceSequences[source] = map[int]*UdpSequence{1: old, 2: next}
		counters.udp.indexed()
		counters.udp.indexed()
		b.udpSend(3, ip, ip, source, TransferKey{}, 0, 4, &parsedUdp{}, time.Second, nil)
		b.mutex.Lock()
		defer b.mutex.Unlock()
		if len(b.sourceSequences[source]) > 2 {
			t.Fatalf("source has %d indexed flows, limit 2", len(b.sourceSequences[source]))
		}
		if b.sequences[1] == old && b.sequences[2] == next {
			t.Fatal("neither held worker was evicted")
		}
		for id, seq := range map[int]*UdpSequence{1: old, 2: next} {
			if seq.ctx.Err() != nil && b.sequences[id] == seq {
				t.Fatal("canceled flow remains indexed")
			}
		}
		// an evicted flow leaves the live count with the index
		if got, want := counters.udp.flowCount.Load(), int64(len(b.sequences)); got != want {
			t.Fatalf("udp flowCount = %d, indexed flows = %d", got, want)
		}
	})
	t.Run("tcp", func(t *testing.T) {
		settings := DefaultTcpBufferSettings()
		settings.UserLimit = 2
		settings.Log = NewNoopLogger()
		b := newTcpBuffer[int](ctx, nil, settings, nil)
		var counters natFlowCounters
		counters.init()
		b.flowCounters = &counters.tcp
		old := NewTcpSequence(ctx, nil, source, 0, 4, ip, 1, ip, 2, settings)
		next := NewTcpSequence(ctx, nil, source, 0, 4, ip, 3, ip, 4, settings)
		defer old.Close()
		defer next.Close()
		b.sequences[1] = old
		b.sequences[2] = next
		b.sourceSequences[source] = map[int]*TcpSequence{1: old, 2: next}
		counters.tcp.indexed()
		counters.tcp.indexed()
		b.tcpSend(3, ip, ip, source, TransferKey{}, 0, 4, &parsedTcp{syn: true}, time.Second, nil)
		b.mutex.Lock()
		defer b.mutex.Unlock()
		if len(b.sourceSequences[source]) > 2 {
			t.Fatalf("source has %d indexed flows, limit 2", len(b.sourceSequences[source]))
		}
		if b.sequences[1] == old && b.sequences[2] == next {
			t.Fatal("neither held worker was evicted")
		}
		for id, seq := range map[int]*TcpSequence{1: old, 2: next} {
			if seq.ctx.Err() != nil && b.sequences[id] == seq {
				t.Fatal("canceled flow remains indexed")
			}
		}
		// an evicted flow leaves the live count with the index
		if got, want := counters.tcp.flowCount.Load(), int64(len(b.sequences)); got != want {
			t.Fatalf("tcp flowCount = %d, indexed flows = %d", got, want)
		}
	})
}
