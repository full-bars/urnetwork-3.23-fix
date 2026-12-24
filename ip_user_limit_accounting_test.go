package connect

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestUserLimitRetirementSessionAccounting(t *testing.T) {
	ctx := context.Background()
	source := TransferPath{SourceId: NewId()}
	ip := net.IPv4(192, 0, 2, 1)
	t.Run("udp", func(t *testing.T) {
		settings := DefaultUdpBufferSettings()
		bw := &ProxyBandwidth{}
		b := newUdpBuffer[int](ctx, nil, settings, bw)
		var counters natFlowCounters
		counters.init()
		b.flowCounters = &counters.udp
		old := NewUdpSequence(ctx, nil, source, 0, 4, ip, 1, ip, 2, settings)
		next := NewUdpSequence(ctx, nil, source, 0, 4, ip, 3, ip, 4, settings)
		defer next.Close()
		b.sequences[1] = old
		b.sourceSequences[source] = map[int]*UdpSequence{1: old}
		bw.Clients.Add(1)
		bw.AddSession(source, time.Now())
		b.flowCounters.indexed()
		b.removeSequenceWithLock(1, old)
		if bw.Clients.Load() != 0 || len(bw.sessions) != 0 {
			t.Fatal("retirement did not release session")
		}
		if got := counters.udp.flowCount.Load(); got != 0 {
			t.Fatalf("udp flow count after retirement = %d, want 0", got)
		}
		b.sequences[1] = next
		b.sourceSequences[source] = map[int]*UdpSequence{1: next}
		bw.Clients.Add(1)
		bw.AddSession(source, time.Now())
		b.removeSequenceWithLock(1, old)
		if bw.Clients.Load() != 1 || len(bw.sessions) != 1 || b.sequences[1] != next {
			t.Fatal("stale cleanup removed replacement session")
		}
		b.removeSequenceWithLock(1, next)
		if bw.Clients.Load() != 0 || len(bw.sessions) != 0 {
			t.Fatal("replacement cleanup did not release session")
		}
	})
	t.Run("tcp", func(t *testing.T) {
		settings := DefaultTcpBufferSettings()
		bw := &ProxyBandwidth{}
		b := newTcpBuffer[int](ctx, nil, settings, bw)
		var counters natFlowCounters
		counters.init()
		b.flowCounters = &counters.tcp
		old := NewTcpSequence(ctx, nil, source, 0, 4, ip, 1, ip, 2, settings)
		next := NewTcpSequence(ctx, nil, source, 0, 4, ip, 3, ip, 4, settings)
		defer old.Close()
		defer next.Close()
		b.sequences[1] = old
		b.sourceSequences[source] = map[int]*TcpSequence{1: old}
		bw.Clients.Add(1)
		bw.AddSession(source, time.Now())
		b.flowCounters.indexed()
		b.removeSequenceWithLock(1, old)
		if bw.Clients.Load() != 0 || len(bw.sessions) != 0 {
			t.Fatal("retirement did not release session")
		}
		if got := counters.tcp.flowCount.Load(); got != 0 {
			t.Fatalf("tcp flow count after retirement = %d, want 0", got)
		}
		b.sequences[1] = next
		b.sourceSequences[source] = map[int]*TcpSequence{1: next}
		bw.Clients.Add(1)
		bw.AddSession(source, time.Now())
		b.removeSequenceWithLock(1, old)
		if bw.Clients.Load() != 1 || len(bw.sessions) != 1 || b.sequences[1] != next {
			t.Fatal("stale cleanup removed replacement session")
		}
		b.removeSequenceWithLock(1, next)
		if bw.Clients.Load() != 0 || len(bw.sessions) != 0 {
			t.Fatal("replacement cleanup did not release session")
		}
	})
}
