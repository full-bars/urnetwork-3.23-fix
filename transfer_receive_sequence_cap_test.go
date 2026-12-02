package connect

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

func TestPeerSlotLimitForRAM(t *testing.T) {
	const GiB = int64(1) << 30
	cases := []struct {
		name     string
		ramBytes int64
		known    bool
		want     int
	}{
		{name: "unknown_zero", ramBytes: 0, known: false, want: 4096},
		{name: "unknown_large", ramBytes: 16 * GiB, known: false, want: 4096},
		{name: "zero", ramBytes: 0, known: true, want: 4096},
		{name: "negative", ramBytes: -8 * GiB, known: true, want: 4096},
		{name: "1GiB", ramBytes: 1 * GiB, known: true, want: 4096},
		{name: "4GiB", ramBytes: 4 * GiB, known: true, want: 4096},
		{name: "8GiB", ramBytes: 8 * GiB, known: true, want: 8192},
		{name: "24GiB", ramBytes: 24 * GiB, known: true, want: 24576},
		{name: "32GiB", ramBytes: 32 * GiB, known: true, want: 32768},
		{name: "64GiB", ramBytes: 64 * GiB, known: true, want: 32768},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := peerSlotLimitForRAM(tc.ramBytes, tc.known); got != tc.want {
				t.Fatalf("peerSlotLimitForRAM(%d, %v) = %d, want %d", tc.ramBytes, tc.known, got, tc.want)
			}
		})
	}
}

func TestPeerSlotDefaultMatchesAccessor(t *testing.T) {
	want := defaultPeerSlotLimit()
	if want < peerSlotLimitMin || want > peerSlotLimitMax {
		t.Fatalf("defaultPeerSlotLimit() = %d, outside [%d, %d]", want, peerSlotLimitMin, peerSlotLimitMax)
	}
	if got := DefaultEncryptionSettings().MaxSessionCount; got != want {
		t.Fatalf("DefaultEncryptionSettings().MaxSessionCount = %d, want %d", got, want)
	}
	if got := DefaultReceiveBufferSettings().MaxPeerSequenceCount; got != want {
		t.Fatalf("DefaultReceiveBufferSettings().MaxPeerSequenceCount = %d, want %d", got, want)
	}
}

// Reaching MaxPeerSequenceCount must refuse new ordinary peer receive sequences
// without evicting live ones, return frame ownership once, and still allow
// platform control sequences.
func TestPeerReceiveSequenceCapRefusesNewPeerAndAllowsControl(t *testing.T) {
	if got := DefaultReceiveBufferSettings().MaxPeerSequenceCount; got != defaultPeerSlotLimit() {
		t.Fatalf("DefaultReceiveBufferSettings().MaxPeerSequenceCount = %d, want %d", got, defaultPeerSlotLimit())
	}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	settings := DefaultClientSettings()
	settings.ControlPingTimeout = 0
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.ReceiveBufferSettings.MaxPeerSequenceCount = 2
	settings.ReceiveBufferSettings.IdleTimeout = time.Minute
	settings.ReceiveBufferSettings.GapTimeout = time.Minute

	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	t.Cleanup(client.Cancel)
	buffer := NewReceiveBuffer(ctx, client, settings.ReceiveBufferSettings)

	makePack := func(source TransferPath, seqId Id, seqNum uint64) (*ReceivePack, []byte) {
		p := &ReceivePack{
			Source:     source,
			SequenceId: seqId,
			Pack: &protocol.Pack{
				MessageId:      NewId().Bytes(),
				SequenceNumber: seqNum,
			},
			MessageByteCount: 32,
			Ctx:              ctx,
		}
		return p, trackPackOwnership(p)
	}

	// Control workers do not occupy ordinary peer capacity.
	controlBuffer := NewReceiveBuffer(ctx, client, settings.ReceiveBufferSettings)
	for i := 0; i < 2; i++ {
		p, _ := makePack(SourceId(ControlId), NewId(), 1)
		p.EncryptionCompanion = i == 1
		if owned, admitted, err := controlBuffer.pack(p, time.Second); !owned || !admitted || err != nil {
			t.Fatalf("control pack: owned=%v admitted=%v err=%v", owned, admitted, err)
		}
	}
	ordinary, _ := makePack(SourceId(NewId()), NewId(), 1)
	if owned, admitted, err := controlBuffer.pack(ordinary, time.Second); !owned || !admitted || err != nil {
		t.Fatalf("ordinary pack after control: owned=%v admitted=%v err=%v", owned, admitted, err)
	}
	controlBuffer.Close()

	peerA, seqA := SourceId(NewId()), NewId()
	peerB, seqB := SourceId(NewId()), NewId()
	peerC, seqC := SourceId(NewId()), NewId()

	packA, _ := makePack(peerA, seqA, 1)
	if owned, admitted, err := buffer.pack(packA, time.Second); !owned || !admitted || err != nil {
		t.Fatalf("peerA pack: owned=%v admitted=%v err=%v", owned, admitted, err)
	}
	packB, _ := makePack(peerB, seqB, 1)
	if owned, admitted, err := buffer.pack(packB, time.Second); !owned || !admitted || err != nil {
		t.Fatalf("peerB pack: owned=%v admitted=%v err=%v", owned, admitted, err)
	}

	beforeDrops := client.receivePackHandoffDropCount.Load()
	packC, retainedC := makePack(peerC, seqC, 1)
	if owned, admitted, err := buffer.pack(packC, time.Second); !owned || admitted || err != nil {
		t.Fatalf("peerC pack at cap: owned=%v admitted=%v err=%v", owned, admitted, err)
	}
	assertPackOwnershipReleased(t, retainedC)
	if client.receivePackHandoffDropCount.Load() != beforeDrops+1 {
		t.Fatalf("handoff drop count = %d, want %d", client.receivePackHandoffDropCount.Load(), beforeDrops+1)
	}

	// Existing peers remain admitted and are not evicted.
	buffer.mutex.Lock()
	workersBeforeRetry := buffer.liveOrdinaryWorkers
	buffer.mutex.Unlock()
	packA2, _ := makePack(peerA, seqA, 2)
	if owned, admitted, err := buffer.pack(packA2, time.Second); !owned || !admitted || err != nil {
		t.Fatalf("peerA follow-up pack at cap: owned=%v admitted=%v err=%v", owned, admitted, err)
	}

	buffer.mutex.Lock()
	workersAfterRetry := buffer.liveOrdinaryWorkers
	buffer.mutex.Unlock()
	if workersAfterRetry != workersBeforeRetry {
		t.Fatalf("workers after existing peer retry = %d, want %d", workersAfterRetry, workersBeforeRetry)
	}

	// Platform control bypasses the peer cap.
	ctrlPack, _ := makePack(SourceId(ControlId), NewId(), 1)
	if owned, admitted, err := buffer.pack(ctrlPack, time.Second); !owned || !admitted || err != nil {
		t.Fatalf("control pack at cap: owned=%v admitted=%v err=%v", owned, admitted, err)
	}

	// Nonpositive MaxPeerSequenceCount falls back to the default (positive) bound.
	zeroSettings := DefaultReceiveBufferSettings()
	zeroSettings.MaxPeerSequenceCount = 0
	zeroBuf := NewReceiveBuffer(ctx, client, zeroSettings)
	zeroPack, _ := makePack(SourceId(NewId()), NewId(), 1)
	if owned, admitted, err := zeroBuf.pack(zeroPack, time.Second); !owned || !admitted || err != nil {
		t.Fatalf("zero MaxPeerSequenceCount pack: owned=%v admitted=%v err=%v", owned, admitted, err)
	}

	buffer.Close()
	zeroBuf.Close()
}

// A retiring worker remains charged after its map entry is replaced.
func TestPeerReceiveSequenceCapReplacementCountsRetiringWorker(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settings := DefaultClientSettings()
	settings.ControlPingTimeout = 0
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.ReceiveBufferSettings.MaxPeerSequenceCount = 1
	settings.ReceiveBufferSettings.IdleTimeout = time.Minute
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	buffer := NewReceiveBuffer(ctx, client, settings.ReceiveBufferSettings)
	defer buffer.Close()
	source, id := SourceId(NewId()), NewId()
	key := receiveSequenceId{Source: source, SequenceId: id}
	head := receiveSequenceHeadKey{Source: source}
	old := NewReceiveSequence(ctx, client, source, id, 0, false, settings.ReceiveBufferSettings)
	old.Cancel()
	defer old.receiveQueue.Clear()
	buffer.receiveSequences[key] = old
	buffer.headReceiveSequenceIds[head] = key
	buffer.liveOrdinaryWorkers = 1
	makePack := func(src TransferPath, seq Id) *ReceivePack {
		return &ReceivePack{Source: src, SequenceId: seq, Pack: &protocol.Pack{MessageId: NewId().Bytes(), SequenceNumber: 1}, Ctx: ctx}
	}
	if owned, admitted, err := buffer.pack(makePack(source, id), time.Second); !owned || !admitted || err != nil {
		t.Fatalf("replacement: owned=%v admitted=%v err=%v", owned, admitted, err)
	}
	buffer.mutex.Lock()
	count := buffer.liveOrdinaryWorkers
	buffer.mutex.Unlock()
	if count != 2 {
		t.Fatalf("workers with retiring replacement = %d, want 2", count)
	}
	settings.ReceiveBufferSettings.MaxPeerSequenceCount = 2
	if owned, admitted, err := buffer.pack(makePack(SourceId(NewId()), NewId()), time.Second); !owned || admitted || err != nil {
		t.Fatalf("new peer while worker retires: owned=%v admitted=%v err=%v", owned, admitted, err)
	}
	buffer.mutex.Lock()
	buffer.liveOrdinaryWorkers-- // The controlled retiring worker has exited.
	buffer.mutex.Unlock()
	if owned, admitted, err := buffer.pack(makePack(SourceId(NewId()), NewId()), time.Second); !owned || !admitted || err != nil {
		t.Fatalf("new peer after retirement: owned=%v admitted=%v err=%v", owned, admitted, err)
	}
}

// A peer that opens a newer sequence generation at the limit keeps its slot.
func TestPeerReceiveSequenceCapAdmitsNewGenerationOfLivePeer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settings := DefaultClientSettings()
	settings.ControlPingTimeout = 0
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.ReceiveBufferSettings.MaxPeerSequenceCount = 1
	settings.ReceiveBufferSettings.IdleTimeout = time.Minute
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	buffer := NewReceiveBuffer(ctx, client, settings.ReceiveBufferSettings)
	defer buffer.Close()
	source := SourceId(NewId())
	first, second := NewId(), NewId()
	makePack := func(seq Id) *ReceivePack {
		return &ReceivePack{Source: source, SequenceId: seq, Pack: &protocol.Pack{MessageId: NewId().Bytes(), SequenceNumber: 1}, Ctx: ctx}
	}
	if owned, admitted, err := buffer.pack(makePack(first), time.Second); !owned || !admitted || err != nil {
		t.Fatalf("first generation: owned=%v admitted=%v err=%v", owned, admitted, err)
	}
	if owned, admitted, err := buffer.pack(makePack(second), time.Second); !owned || !admitted || err != nil {
		t.Fatalf("second generation at the limit: owned=%v admitted=%v err=%v", owned, admitted, err)
	}
	buffer.mutex.Lock()
	_, ok := buffer.receiveSequences[receiveSequenceId{Source: source, SequenceId: second}]
	buffer.mutex.Unlock()
	if !ok {
		t.Fatal("second generation has no live sequence")
	}
}

// Replacements stop keeping their slot once retiring workers double the limit.
func TestPeerReceiveSequenceCapBoundsReplacementBacklog(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settings := DefaultClientSettings()
	settings.ControlPingTimeout = 0
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.ReceiveBufferSettings.MaxPeerSequenceCount = 1
	settings.ReceiveBufferSettings.IdleTimeout = time.Minute
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	buffer := NewReceiveBuffer(ctx, client, settings.ReceiveBufferSettings)
	defer buffer.Close()
	source := SourceId(NewId())
	first, second := NewId(), NewId()
	makePack := func(seq Id) *ReceivePack {
		return &ReceivePack{Source: source, SequenceId: seq, Pack: &protocol.Pack{MessageId: NewId().Bytes(), SequenceNumber: 1}, Ctx: ctx}
	}
	if owned, admitted, err := buffer.pack(makePack(first), time.Second); !owned || !admitted || err != nil {
		t.Fatalf("first generation: owned=%v admitted=%v err=%v", owned, admitted, err)
	}
	// Model a backlog of retiring workers that have not taken the lock yet. The
	// first generation retires while the replacement waits, because the wait does
	// not hold the buffer mutex. It drops its own count, so the backlog of the
	// other workers is set at the bound.
	buffer.mutex.Lock()
	buffer.liveOrdinaryWorkers = 2*settings.ReceiveBufferSettings.MaxPeerSequenceCount + 1
	buffer.mutex.Unlock()
	if owned, admitted, err := buffer.pack(makePack(second), time.Second); !owned || admitted || err != nil {
		t.Fatalf("replacement past the backlog bound: owned=%v admitted=%v err=%v", owned, admitted, err)
	}
}

// A refused newer generation must not leave the head index naming the replaced
// sequence.
func TestPeerReceiveSequenceRefusedGenerationClearsStaleHead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settings := DefaultClientSettings()
	settings.ControlPingTimeout = 0
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	settings.EncryptionSettings.MaxSessionCount = 1
	settings.EncryptionSettings.IdleTimeout = 0
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()
	// Another peer holds the only session slot, so a new peer is refused.
	held := client.EncryptionSessionManager().Acquire(NewId(), sequenceTlsRoleServer, false)
	if held == nil {
		t.Fatal("could not fill the session cap")
	}
	defer held.Release()
	buffer := NewReceiveBuffer(ctx, client, settings.ReceiveBufferSettings)
	defer buffer.Close()
	source := SourceId(NewId())
	first, second := NewId(), NewId()
	headKey := receiveSequenceHeadKey{Source: source}
	oldKey := receiveSequenceId{Source: source, SequenceId: first}
	old := NewReceiveSequence(ctx, client, source, first, 0, false, settings.ReceiveBufferSettings)
	old.Cancel()
	close(old.exit)
	defer old.receiveQueue.Clear()
	buffer.receiveSequences[oldKey] = old
	buffer.headReceiveSequenceIds[headKey] = oldKey
	buffer.liveOrdinaryWorkers = 1
	pack := &ReceivePack{Source: source, SequenceId: second, Pack: &protocol.Pack{MessageId: NewId().Bytes(), SequenceNumber: 1}, Ctx: ctx}
	if owned, admitted, err := buffer.pack(pack, time.Second); !owned || admitted || err != nil {
		t.Fatalf("refused generation: owned=%v admitted=%v err=%v", owned, admitted, err)
	}
	buffer.mutex.Lock()
	headId, ok := buffer.headReceiveSequenceIds[headKey]
	buffer.mutex.Unlock()
	if ok {
		t.Fatalf("head index still names %v after the refusal", headId.SequenceId)
	}
}

// BenchmarkPeerSlotHeapFootprint measures steady-state heap bytes per live
// receive sequence and per live peer encryption session.
func BenchmarkPeerSlotHeapFootprint(b *testing.B) {
	const count = 2048

	b.Run("receive_sequences", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			ctx, cancel := context.WithCancel(b.Context())
			settings := DefaultClientSettings()
			settings.ControlPingTimeout = 0
			settings.EncryptionSettings.Mode = EncryptionModeOff
			settings.ReceiveBufferSettings.MaxPeerSequenceCount = count + 64
			settings.ReceiveBufferSettings.IdleTimeout = time.Minute
			settings.ReceiveBufferSettings.GapTimeout = time.Minute

			client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
			buffer := NewReceiveBuffer(ctx, client, settings.ReceiveBufferSettings)

			runtime.GC()
			var before runtime.MemStats
			runtime.ReadMemStats(&before)

			for j := 0; j < count; j++ {
				p := &ReceivePack{
					Source:     SourceId(NewId()),
					SequenceId: NewId(),
					Pack: &protocol.Pack{
						MessageId:      NewId().Bytes(),
						SequenceNumber: 1,
					},
					MessageByteCount: 32,
					Ctx:              ctx,
				}
				if owned, admitted, err := buffer.pack(p, time.Second); !owned || !admitted || err != nil {
					b.Fatalf("pack %d: owned=%v admitted=%v err=%v", j, owned, admitted, err)
				}
			}

			runtime.GC()
			var after runtime.MemStats
			runtime.ReadMemStats(&after)

			var delta uint64
			if after.HeapAlloc > before.HeapAlloc {
				delta = after.HeapAlloc - before.HeapAlloc
			}
			bytesPerItem := float64(delta) / float64(count)
			b.ReportMetric(bytesPerItem, "heap-B/seq")
			b.Logf("receive_sequences: count=%d heap_delta=%d bytes_per_item=%.1f", count, delta, bytesPerItem)

			buffer.Close()
			client.Cancel()
			cancel()
		}
	})

	b.Run("encryption_sessions", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			ctx, cancel := context.WithCancel(b.Context())
			settings := DefaultClientSettings()
			settings.ControlPingTimeout = 0
			settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
			settings.EncryptionSettings.MaxSessionCount = count + 64
			settings.EncryptionSettings.IdleTimeout = 0

			client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
			mgr := client.EncryptionSessionManager()

			runtime.GC()
			var before runtime.MemStats
			runtime.ReadMemStats(&before)

			sessions := make([]*peerEncryptionSession, 0, count)
			for j := 0; j < count; j++ {
				s := mgr.Acquire(NewId(), sequenceTlsRoleServer, false)
				if s == nil {
					b.Fatalf("Acquire %d returned nil", j)
				}
				sessions = append(sessions, s)
			}

			runtime.GC()
			var after runtime.MemStats
			runtime.ReadMemStats(&after)

			var delta uint64
			if after.HeapAlloc > before.HeapAlloc {
				delta = after.HeapAlloc - before.HeapAlloc
			}
			bytesPerItem := float64(delta) / float64(count)
			b.ReportMetric(bytesPerItem, "heap-B/sess")
			b.Logf("encryption_sessions: count=%d heap_delta=%d bytes_per_item=%.1f", count, delta, bytesPerItem)

			for _, s := range sessions {
				s.Release()
			}
			client.Cancel()
			cancel()
		}
	})
}
