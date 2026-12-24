package connect

import (
	"testing"
	"time"
)

// The other window tests hand acks to a sequence directly. These take the path a
// received frame takes: encoded by the receiver, decoded, then delivered.

func TestDecodedAckKeepsTheReceiveWindow(t *testing.T) {
	ack := &sendAckFrame{
		messageId:              NewId(),
		sequenceId:             NewId(),
		receiveWindowByteCount: 2_621_440,
		receiveWindowSet:       true,
	}
	marshaled, err := ProtoMarshal(buildEquivalentAckFrame(ack).Ack)
	if err != nil {
		t.Fatal(err)
	}
	defer MessagePoolReturn(marshaled)
	decoded, ok := decodeAck(marshaled)
	if !ok || decoded.ReceiveWindowByteCount == nil || *decoded.ReceiveWindowByteCount != 2_621_440 {
		t.Fatalf("decoded window = %v ok = %t, want 2621440", decoded.GetReceiveWindowByteCount(), ok)
	}
}

func TestSenderLearnsTheWindowItsPeerAdvertises(t *testing.T) {
	before := TransferWindowStatsNow()
	runWindowPath(t, windowPathCell{
		roundTrip: 100 * time.Millisecond, megabits: 100, flows: 1, advertised: kib(320),
	}, 2*time.Second, 2*time.Second)
	after := TransferWindowStatsNow()
	if d := histogramDelta(before.PeerWindow, after.PeerWindow, float64(kib(320))); d < 1 {
		t.Fatalf("no sample of the peer's 320 KiB window (delta %d, unadvertised %d)",
			d, after.PeerWindowUnknown-before.PeerWindowUnknown)
	}
}
