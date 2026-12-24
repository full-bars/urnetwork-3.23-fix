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
	receiveHoldEmptyPackCount         = 64
	receiveHoldLargeContractPackCount = 8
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
	t.Logf("%s: offered=%d admitted=%d held=%d message_bytes=%d pinned_bytes=%d charged_bytes=%d queue_charge=%d heap_held_approx=%d capacity=%d",
		name, count, admitted, heldCount, heldMessageBytes, pinnedBytes, chargedBytes,
		sequence.receiveQueue.queueByteCount, heapHeld, capacity)

	if admitted >= count {
		t.Fatalf("%s: hold admitted all %d packs (held=%d, pinned=%d, message_bytes=%d) with capacity %d",
			name, count, heldCount, pinnedBytes, heldMessageBytes, capacity)
	}
	if pinnedBytes > capacity {
		t.Fatalf("%s: hold pinned %d bytes of backing memory over its %d byte capacity (message_bytes=%d, queue_charge=%d)",
			name, pinnedBytes, capacity, heldMessageBytes, sequence.receiveQueue.queueByteCount)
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
