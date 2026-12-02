package connect

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A finished TLS transport must relinquish pending bytes and refuse both writers.
func TestClosedHandshakeTransportReleasesBuffers(t *testing.T) {
	tr := newSequenceTlsTransport(t.Context())
	tr.Deliver([]byte{1})
	_, _ = tr.Write([]byte{2})
	tr.Close()
	tr.Deliver([]byte{3})
	if _, err := tr.Write([]byte{4}); err == nil {
		t.Error("write accepted after close")
	}
	if len(tr.inboxBuf)+len(tr.outboxBuf) != 0 {
		t.Error("closed transport retained bytes")
	}
}

// Model an already full staging buffer with no TLS reader. The next byte must
// retire only this transport and relinquish the allocation.
func TestHandshakeInboxStopsAtCapacity(t *testing.T) {
	if sequenceHandshakeInboxLimit != 512*1024 {
		t.Fatalf("handshake inbox limit = %d, want %d", sequenceHandshakeInboxLimit, 512*1024)
	}
	tr := newSequenceTlsTransport(t.Context())
	tr.inboxBuf = make([]byte, sequenceHandshakeInboxLimit)
	tr.Deliver([]byte{1})
	if tr.ctx.Err() == nil || len(tr.inboxBuf) != 0 {
		t.Fatal("full handshake inbox accepted more work")
	}
	other := newSequenceTlsTransport(t.Context())
	defer other.Close()
	other.Deliver([]byte{9})
	var out [1]byte
	if n, err := other.Read(out[:]); n != 1 || out[0] != 9 || err != nil {
		t.Fatal("independent transport lost service")
	}
}

// Reaching MaxSessionCount must refuse new peers without evicting live ones,
// keep existing sessions reusable, and block new send/receive sequences until
// a live session exits.
func TestPeerSessionCapRefusesNewPeerWithoutEviction(t *testing.T) {
	wantDefault := defaultPeerSlotLimit()
	if got := DefaultEncryptionSettings().MaxSessionCount; got != wantDefault {
		t.Fatalf("DefaultEncryptionSettings().MaxSessionCount = %d, want %d", got, wantDefault)
	}
	if got := (&EncryptionSettings{}).sessionLimit(); got != wantDefault {
		t.Fatalf("zero MaxSessionCount sessionLimit() = %d, want %d", got, wantDefault)
	}
	if got := (&EncryptionSettings{MaxSessionCount: -5}).sessionLimit(); got != wantDefault {
		t.Fatalf("negative MaxSessionCount sessionLimit() = %d, want %d", got, wantDefault)
	}
	if got := (&EncryptionSettings{MaxSessionCount: 3}).sessionLimit(); got != 3 {
		t.Fatalf("positive MaxSessionCount sessionLimit() = %d, want 3", got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	settings := DefaultClientSettings()
	settings.ControlPingTimeout = 0
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	sendBudget := NewTransferMemoryBudget(1 << 20)
	receiveBudget := NewTransferMemoryBudget(1 << 20)
	settings.SendBufferSettings.ResendQueueBudget = sendBudget
	settings.ReceiveBufferSettings.ReceiveQueueBudget = receiveBudget
	settings.EncryptionSettings.MaxSessionCount = 2
	settings.EncryptionSettings.IdleTimeout = 0

	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	t.Cleanup(client.Cancel)

	mgr := client.EncryptionSessionManager()
	peerA, peerB, peerC := NewId(), NewId(), NewId()

	sessA := mgr.Acquire(peerA, sequenceTlsRoleServer, false)
	if sessA == nil {
		t.Fatal("first peer session was not created")
	}
	defer sessA.Release()

	sessB := mgr.Acquire(peerB, sequenceTlsRoleServer, false)
	if sessB == nil {
		t.Fatal("second peer session was not created")
	}
	releasedB := false
	defer func() {
		if !releasedB {
			sessB.Release()
		}
	}()

	// Cap reached: a third peer is refused on Acquire and DeliverEncryptedControl.
	if got := mgr.Acquire(peerC, sequenceTlsRoleServer, false); got != nil {
		got.Release()
		t.Fatal("session created past MaxSessionCount")
	}
	mgr.DeliverEncryptedControl(peerC, sequenceTlsRoleServer, &protocol.EncryptedControl{
		ControlType: protocol.EncryptedControlType_EncryptedControlHandshake,
		Payload:     []byte{0x16, 0x03, 0x01, 0x00, 0x01, 0x01},
	})
	if got := mgr.Lookup(peerC, sequenceTlsRoleServer, false); got != nil {
		t.Fatal("DeliverEncryptedControl created session past MaxSessionCount")
	}

	// Existing sessions stay intact and reusable.
	if got := mgr.Lookup(peerA, sequenceTlsRoleServer, false); got != sessA {
		t.Fatal("peerA session was evicted at cap")
	}
	if got := mgr.Lookup(peerB, sequenceTlsRoleServer, false); got != sessB {
		t.Fatal("peerB session was evicted at cap")
	}
	reusedA := mgr.Acquire(peerA, sequenceTlsRoleServer, false)
	if reusedA != sessA {
		t.Fatal("existing peerA session was not reused at cap")
	}
	reusedA.Release()

	// SendBuffer and ReceiveBuffer refuse to create sequences for peerC when
	// session acquisition is refused at the cap.
	sendPack := &SendPack{
		Destination: DestinationId(peerC),
		Frame: &protocol.Frame{
			MessageType:  protocol.MessageType_TestSimpleMessage,
			MessageBytes: []byte("blocked"),
		},
		AckCallback:      func(error) {},
		MessageByteCount: ByteCount(len("blocked")),
		Ctx:              ctx,
	}
	if ok, err := client.sendBuffer.Pack(sendPack, 100*time.Millisecond); ok || err == nil {
		t.Fatalf("sendBuffer.Pack accepted peerC at session cap: ok=%v err=%v", ok, err)
	}
	// Key publication can register a floor for a control-id sequence at any
	// time, so compare the budget with the floors of the sequences that exist.
	// A floor leaked by the refused peer is not in that sum.
	// Hold each queue's state lock so teardown cannot clear a floor between the
	// census and the budget read.
	client.sendBuffer.mutex.Lock()
	wantFloor := int64(0)
	var queues []*resendQueue
	for _, sendSequence := range client.sendBuffer.sendSequences {
		sendSequence.resendQueue.stateLock.Lock()
		queues = append(queues, sendSequence.resendQueue)
		if sendSequence.resendQueue.floorRegistered {
			wantFloor += int64(sendSequence.resendQueue.minByteCount)
		}
	}
	gotFloor := sendBudget.floorByteCount.Load()
	for _, queue := range queues {
		queue.stateLock.Unlock()
	}
	client.sendBuffer.mutex.Unlock()
	if gotFloor != wantFloor {
		t.Errorf("send floor after refusal = %d, want %d from the live sequences", gotFloor, wantFloor)
	}
	client.sendBuffer.mutex.Lock()
	// Key publication can install a sequence to the control id, so count only
	// the refused peer's sequences.
	sendCount := 0
	for id := range client.sendBuffer.sendSequences {
		if id.Destination.DestinationId == peerC {
			sendCount++
		}
	}
	client.sendBuffer.mutex.Unlock()
	if sendCount != 0 {
		t.Fatalf("sendBuffer installed %d sequence(s) for peerC after session cap refusal", sendCount)
	}

	beforeDrops := client.receivePackHandoffDropCount.Load()
	rxPack := &ReceivePack{
		Source:           SourceId(peerC),
		SequenceId:       NewId(),
		Pack:             &protocol.Pack{},
		MessageByteCount: 16,
		Ctx:              ctx,
	}
	retained := trackPackOwnership(rxPack)
	receiveFloor := receiveBudget.floorByteCount.Load()
	owned, admitted, err := client.receiveBuffer.pack(rxPack, 100*time.Millisecond)
	if got := receiveBudget.floorByteCount.Load(); got != receiveFloor {
		t.Fatalf("receive floor after refusal = %d, want %d", got, receiveFloor)
	}
	if !owned || admitted || err != nil {
		t.Fatalf("receiveBuffer.pack for peerC at session cap: owned=%v admitted=%v err=%v", owned, admitted, err)
	}
	assertPackOwnershipReleased(t, retained)
	if client.receivePackHandoffDropCount.Load() != beforeDrops+1 {
		t.Fatalf("handoff drop count = %d, want %d", client.receivePackHandoffDropCount.Load(), beforeDrops+1)
	}
	client.receiveBuffer.mutex.Lock()
	rxCount := len(client.receiveBuffer.receiveSequences)
	client.receiveBuffer.mutex.Unlock()
	if rxCount != 0 {
		t.Fatalf("receiveBuffer installed %d sequence(s) after session cap refusal", rxCount)
	}

	// Releasing sessB frees a slot once its worker exits.
	releasedB = true
	sessB.Release()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mgr.stateLock.Lock()
		live := mgr.liveSessionCount
		mgr.stateLock.Unlock()
		if live < 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("liveSessionCount did not drop after release (still %d)", live)
		}
		runtime.Gosched()
	}

	sessC := mgr.Acquire(peerC, sequenceTlsRoleServer, false)
	if sessC == nil {
		t.Fatal("peerC session was not created after a slot freed")
	}
	sessC.Release()
}
