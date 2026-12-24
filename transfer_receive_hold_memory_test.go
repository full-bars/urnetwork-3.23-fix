package connect

// The receive hold holds out-of-order packs before any contract check. Its
// admission must account for the memory an item really retains: a pack with
// no frames still retains its wire buffer and a contract frame retains its
// decoded copy, neither of which message bytes measure.

import (
	"bytes"
	"context"
	"runtime"
	"testing"

	"github.com/urnetwork/connect/protocol"
)

const (
	receiveHoldEmptyPackCount         = 6600
	receiveHoldLargeContractPackCount = 700
	receiveHoldLargeContractByteCount = 8 * 1024
	receiveHoldEmptyPackCapacity      = 32 * 1024
	receiveHoldLargeContractCapacity  = 64 * 1024
)

func newReceiveHoldMemoryTestSequence(t *testing.T, capacity ByteCount) *ReceiveSequence {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	settings := DefaultReceiveBufferSettings()
	settings.ReceiveQueueMaxByteCount = capacity
	settings.ReceiveQueueMinByteCount = 0
	client := &Client{log: NewNoopLogger()}
	sequence := NewReceiveSequence(
		ctx,
		client,
		TransferPath{},
		NewId(),
		sequenceTlsRoleClient,
		false,
		settings,
	)
	return sequence
}

func makeReceiveHoldWirePack(t *testing.T, sequenceNumber uint64, contractByteCount int) *ReceivePack {
	t.Helper()

	pack := &protocol.Pack{
		MessageId:      NewId().Bytes(),
		SequenceNumber: sequenceNumber,
	}
	if 0 < contractByteCount {
		pack.ContractFrame = &protocol.Frame{
			MessageType:  protocol.MessageType_TransferContract,
			MessageBytes: bytes.Repeat([]byte{0x5a}, contractByteCount),
		}
	}
	wire, err := ProtoMarshal(&protocol.TransferFrame{Pack: pack})
	if err != nil {
		t.Fatal(err)
	}
	decoded := &protocol.TransferFrame{}
	if !unmarshalTransferFrame(wire, decoded, false) {
		MessagePoolReturn(wire)
		t.Fatal("could not decode the test transfer frame")
	}
	if decoded.Pack == nil {
		MessagePoolReturn(wire)
		t.Fatal("decoded transfer frame has no pack")
	}
	return &ReceivePack{
		Pack:               decoded.Pack,
		MessageByteCount:   MessageByteCount(decoded.Pack.Frames),
		TransferFrameBytes: wire,
	}
}

func receiveHoldItemPinnedBytes(item *receiveItem) ByteCount {
	byteCount := ByteCount(cap(item.transferFrameBytes))
	for _, frame := range item.frames {
		if frame != nil {
			byteCount += ByteCount(cap(frame.MessageBytes))
		}
	}
	if item.contractFrame != nil {
		byteCount += ByteCount(cap(item.contractFrame.MessageBytes))
	}
	return byteCount
}

func liveHeapAlloc() uint64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}

func makeReceiveHoldEmptyFramePack(t *testing.T, sequenceNumber uint64, frameCount int) *ReceivePack {
	t.Helper()

	frames := make([]*protocol.Frame, frameCount)
	for i := range frames {
		frames[i] = &protocol.Frame{}
	}
	wire, err := ProtoMarshal(&protocol.TransferFrame{Pack: &protocol.Pack{
		MessageId:      NewId().Bytes(),
		SequenceNumber: sequenceNumber,
		Frames:         frames,
	}})
	if err != nil {
		t.Fatal(err)
	}
	decoded := &protocol.TransferFrame{}
	if !unmarshalTransferFrame(wire, decoded, false) {
		MessagePoolReturn(wire)
		t.Fatal("could not decode the test transfer frame")
	}
	if decoded.Pack == nil {
		MessagePoolReturn(wire)
		t.Fatal("decoded transfer frame has no pack")
	}
	return &ReceivePack{
		Pack:               decoded.Pack,
		MessageByteCount:   MessageByteCount(decoded.Pack.Frames),
		TransferFrameBytes: wire,
	}
}

func makeReceiveHoldFramePack(t *testing.T, sequenceNumber uint64, frameByteCount int) *ReceivePack {
	t.Helper()

	wire := marshalSendPackTransferFrame(&sendPackFrame{
		path:           TransferPath{SourceId: NewId(), DestinationId: NewId()},
		messageId:      NewId(),
		sequenceId:     NewId(),
		sequenceNumber: sequenceNumber,
		tagSendTime:    1766500000000,
		frames: []*protocol.Frame{{
			MessageType:  protocol.MessageType_IpIpPacketToProvider,
			MessageBytes: make([]byte, frameByteCount),
			Raw:          true,
		}},
	})
	decoded := &protocol.TransferFrame{}
	if !unmarshalTransferFrame(wire, decoded, false) {
		MessagePoolReturn(wire)
		t.Fatal("could not decode the test transfer frame")
	}
	if decoded.Pack == nil {
		MessagePoolReturn(wire)
		t.Fatal("decoded transfer frame has no pack")
	}
	return &ReceivePack{
		Pack:               decoded.Pack,
		MessageByteCount:   MessageByteCount(decoded.Pack.Frames),
		TransferFrameBytes: wire,
	}
}

func TestReceiveHoldChargesDecodedFrameRecords(t *testing.T) {
	const frameCount = 16
	const frameRecordByteCount = ByteCount(96)

	base := makeReceiveHoldEmptyFramePack(t, 2, 0)
	t.Cleanup(func() {
		MessagePoolReturn(base.TransferFrameBytes)
	})
	framed := makeReceiveHoldEmptyFramePack(t, 3, frameCount)
	t.Cleanup(func() {
		MessagePoolReturn(framed.TransferFrameBytes)
	})

	got := receivePackRetainedByteCount(framed)
	want := receivePackRetainedByteCount(base) + frameCount*frameRecordByteCount
	if got != want {
		t.Fatalf("charge for %d empty frames = %d, want %d (base %d plus %d per frame record)",
			frameCount, got, want, receivePackRetainedByteCount(base), frameRecordByteCount)
	}
}

func TestReceiveHoldBoundsEmptyFramePacks(t *testing.T) {
	const frameCount = 64

	capacity := kib(4)
	retainedCapacity := receiveHoldRetainedMaxByteCount(capacity)
	if retainedCapacity != mib(16) {
		t.Fatalf("retained capacity for a %d byte hold = %d, want the 16 MiB floor", capacity, retainedCapacity)
	}
	probe := makeReceiveHoldEmptyFramePack(t, 2, frameCount)
	charge := receivePackRetainedByteCount(probe)
	MessagePoolReturn(probe.TransferFrameBytes)
	if charge <= 0 {
		t.Fatalf("empty-frame pack charge = %d", charge)
	}
	// admission rejects at maxQueueByteCount <= queueByteCount+charge
	wantHeld := int((retainedCapacity - 1) / charge)

	sequence := newReceiveHoldMemoryTestSequence(t, capacity)
	t.Cleanup(func() {
		for _, item := range sequence.receiveQueue.Clear() {
			item.messagePoolReturn()
		}
	})

	admitted := 0
	for i := 0; i < wantHeld+2; i += 1 {
		receivePack := makeReceiveHoldEmptyFramePack(t, uint64(i+2), frameCount)
		ok, err := sequence.receive(receivePack)
		if err != nil {
			MessagePoolReturn(receivePack.TransferFrameBytes)
			t.Fatalf("pack %d: receive error = %v", i, err)
		}
		if ok {
			admitted += 1
		} else {
			MessagePoolReturn(receivePack.TransferFrameBytes)
		}
	}
	if admitted != wantHeld {
		t.Fatalf("held %d empty-frame packs, want %d under the %d byte retained limit", admitted, wantHeld, retainedCapacity)
	}
}

func TestReceiveHoldHoldsAsManyFullSizeAndSmallPacksAsBefore(t *testing.T) {
	capacity := DefaultReceiveBufferSettings().ReceiveQueueMaxByteCount
	cases := []struct {
		name           string
		frameByteCount int
		wantHeld       int
	}{
		// Before the retained byte limit, the hold admitted
		// floor((capacity - 1) / messageByteCount) packs at the default capacity.
		{"full_size", 1440, 1820},
		{"small", 576, 4551},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sequence := newReceiveHoldMemoryTestSequence(t, capacity)
			t.Cleanup(func() {
				for _, item := range sequence.receiveQueue.Clear() {
					item.messagePoolReturn()
				}
			})

			held := 0
			refused := false
			for i := 0; i <= c.wantHeld; i += 1 {
				receivePack := makeReceiveHoldFramePack(t, uint64(i+2), c.frameByteCount)
				ok, err := sequence.receive(receivePack)
				if err != nil {
					MessagePoolReturn(receivePack.TransferFrameBytes)
					t.Fatalf("pack %d: receive error = %v", i, err)
				}
				if !ok {
					MessagePoolReturn(receivePack.TransferFrameBytes)
					refused = true
					break
				}
				held += 1
			}
			if !refused {
				t.Fatalf("hold admitted all %d offered packs", c.wantHeld+1)
			}
			if held != c.wantHeld {
				t.Fatalf("held %d %d-byte packs, want %d as before 9a3ec1e191",
					held, c.frameByteCount, c.wantHeld)
			}
		})
	}
}

func runReceiveHoldMemoryCase(
	t *testing.T,
	name string,
	capacity ByteCount,
	count int,
	contractByteCount int,
) {
	t.Helper()

	sequence := newReceiveHoldMemoryTestSequence(t, capacity)
	t.Cleanup(func() {
		for _, item := range sequence.receiveQueue.Clear() {
			item.messagePoolReturn()
		}
	})

	ClearMessagePools()
	heapBefore := liveHeapAlloc()

	admitted := 0
	for i := 0; i < count; i += 1 {
		receivePack := makeReceiveHoldWirePack(t, uint64(i+2), contractByteCount)
		ok, err := sequence.receive(receivePack)
		if err != nil {
			MessagePoolReturn(receivePack.TransferFrameBytes)
			t.Fatalf("%s pack %d: receive error = %v", name, i, err)
		}
		if ok {
			admitted += 1
		} else {
			MessagePoolReturn(receivePack.TransferFrameBytes)
		}
	}

	heldCount, heldMessageBytes := sequence.receiveQueue.QueueSize()
	retainedCapacity := receiveHoldRetainedMaxByteCount(capacity)
	pinnedBytes := ByteCount(0)
	chargedBytes := ByteCount(0)
	for _, item := range sequence.receiveQueue.UnorderedItems(nil) {
		pinnedBytes += receiveHoldItemPinnedBytes(item)
		chargedBytes += item.QueueByteCount()
	}
	ClearMessagePools()
	heapAfter := liveHeapAlloc()
	heapHeld := int64(heapAfter) - int64(heapBefore)
	if heapHeld < 0 {
		heapHeld = 0
	}
	t.Logf("%s: offered=%d admitted=%d held=%d message_bytes=%d pinned_bytes=%d charged_bytes=%d queue_charge=%d heap_held_approx=%d capacity=%d retained_capacity=%d",
		name, count, admitted, heldCount, heldMessageBytes, pinnedBytes, chargedBytes,
		sequence.receiveQueue.queueByteCount, heapHeld, capacity, retainedCapacity)

	if admitted >= count {
		t.Fatalf("%s: hold admitted all %d packs (held=%d, pinned=%d, message_bytes=%d) with capacity %d",
			name, count, heldCount, pinnedBytes, heldMessageBytes, capacity)
	}
	if heldMessageBytes > capacity {
		t.Fatalf("%s: hold message bytes %d over its %d byte window", name, heldMessageBytes, capacity)
	}
	if pinnedBytes > retainedCapacity {
		t.Fatalf("%s: hold pinned %d bytes of backing memory over its %d byte retained capacity (message_bytes=%d, queue_charge=%d)",
			name, pinnedBytes, retainedCapacity, heldMessageBytes, sequence.receiveQueue.queueByteCount)
	}
	if sequence.receiveQueue.queueByteCount > retainedCapacity {
		t.Fatalf("%s: queue retained total = %d over its %d byte retained capacity",
			name, sequence.receiveQueue.queueByteCount, retainedCapacity)
	}
	if sequence.receiveQueue.queueByteCount < chargedBytes {
		t.Fatalf("%s: queue retained total = %d, less than the held items' charge %d",
			name, sequence.receiveQueue.queueByteCount, chargedBytes)
	}
}

func TestReceiveHoldCountsRetainedMemoryForEmptyPacks(t *testing.T) {
	runReceiveHoldMemoryCase(
		t,
		"empty_packs",
		receiveHoldEmptyPackCapacity,
		receiveHoldEmptyPackCount,
		0,
	)
}

func TestReceiveHoldCountsRetainedMemoryForLargeContractFrames(t *testing.T) {
	runReceiveHoldMemoryCase(
		t,
		"large_contract_frames",
		receiveHoldLargeContractCapacity,
		receiveHoldLargeContractPackCount,
		receiveHoldLargeContractByteCount,
	)
}
