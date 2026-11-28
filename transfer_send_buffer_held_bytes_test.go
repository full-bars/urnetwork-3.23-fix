package connect

import (
	"testing"

	"github.com/urnetwork/connect/protocol"
)

func TestSendBufferHeldBytesDoesNotDecodeQueuedFrames(t *testing.T) {
	destination := NewId()
	queue := &transferQueue[*sendItem]{}
	buffer := &SendBuffer{
		sendSequences: map[sendSequenceId]*SendSequence{
			{Destination: DestinationId(destination)}: {resendQueue: queue},
		},
	}
	emptyAllocs := testing.AllocsPerRun(5, func() { buffer.HeldBytes(destination) })
	frame, err := ProtoMarshal(&protocol.TransferFrame{Pack: &protocol.Pack{
		Frames: []*protocol.Frame{{MessageBytes: []byte("held")}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer MessagePoolReturn(frame)
	for range 16 {
		queue.orderedItems = append(queue.orderedItems, &sendItem{transferFrameBytes: frame})
		queue.byteCount += ByteCount(len(frame))
	}
	if got := buffer.HeldBytes(destination); got != int64(queue.byteCount) {
		t.Fatalf("held bytes = %d, want %d", got, queue.byteCount)
	}
	fullAllocs := testing.AllocsPerRun(5, func() { buffer.HeldBytes(destination) })
	if fullAllocs > emptyAllocs {
		t.Fatalf("queued frames added allocations to a size read: empty %.0f, full %.0f", emptyAllocs, fullAllocs)
	}
}
