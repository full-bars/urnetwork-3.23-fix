package connect

// A no-contract peer can name an open contract on a pack. When that contract
// has no room for the pack, the contract debit refuses it. The no-contract
// rule must not then accept the pack, because the head would credit the same
// contract and find no debit.

import (
	"context"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

func newNoContractNackTestSequence(t *testing.T, transferByteCount uint64) (*ReceiveSequence, *sequenceContract, *Id) {
	t.Helper()

	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.Log = NewNoopLogger()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	t.Cleanup(func() {
		client.Cancel()
	})

	sourceId := NewId()
	client.ContractManager().AddNoContractPeer(sourceId)

	stored := &protocol.StoredContract{
		ContractId:        NewId().Bytes(),
		SourceId:          sourceId.Bytes(),
		DestinationId:     client.ClientId().Bytes(),
		TransferByteCount: transferByteCount,
	}
	storedBytes, err := proto.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	receiveContract, err := newSequenceContract(
		client.log,
		"r",
		&protocol.Contract{
			StoredContractBytes: storedBytes,
			ProvideMode:         protocol.ProvideMode_Network,
		},
		DefaultReceiveBufferSettings().MinMessageByteCount,
		1.0,
	)
	if err != nil {
		t.Fatal(err)
	}

	receiveSettings := DefaultReceiveBufferSettings()
	receiveSettings.ReceiveQueueMaxByteCount = kib(64)
	sequence := NewReceiveSequence(
		ctx,
		client,
		SourceId(sourceId),
		NewId(),
		sequenceTlsRoleServer,
		false,
		receiveSettings,
	)
	t.Cleanup(func() {
		sequence.receiveQueue.Clear()
	})
	sequence.peerAudit = NewSequencePeerAudit(client, SourceId(sourceId), receiveSettings.MaxPeerAuditDuration)
	if err := sequence.setContract(receiveContract); err != nil {
		t.Fatal(err)
	}
	contractId := receiveContract.contractId
	return sequence, receiveContract, &contractId
}

func fullContractNackPack(t *testing.T, contractId *Id, messageByteCount ByteCount) *ReceivePack {
	t.Helper()
	pack := &protocol.Pack{
		MessageId:      NewId().Bytes(),
		ContractId:     contractId.Bytes(),
		SequenceNumber: 0,
		Nack:           true,
		Frames:         []*protocol.Frame{},
	}
	return &ReceivePack{
		Pack:               pack,
		MessageByteCount:   messageByteCount,
		TransferFrameBytes: MessagePoolGet(int(messageByteCount)),
	}
}

func TestNoContractPeerNackNamingFullContractIsDroppedWithoutPanic(t *testing.T) {
	sequence, receiveContract, contractId := newNoContractNackTestSequence(t, 100)

	// The contract has no room for a 150 byte nack, and the peer is a
	// no-contract peer locally.
	receivePack := fullContractNackPack(t, contractId, 150)
	t.Cleanup(func() {
		MessagePoolReturn(receivePack.TransferFrameBytes)
	})

	var recovered any
	var received bool
	var err error
	func() {
		defer func() {
			recovered = recover()
		}()
		received, err = sequence.receiveNack(receivePack)
	}()

	if recovered != nil {
		t.Fatalf("receiveNack panicked on a no-contract peer's full-contract nack: %v", recovered)
	}
	if err != nil {
		t.Fatalf("receiveNack error = %v, want nil", err)
	}
	if received {
		t.Fatalf("receiveNack accepted a nack naming a full contract")
	}
	if receiveContract.unackedByteCount != 0 || receiveContract.ackedByteCount != 0 {
		t.Fatalf("rejected nack changed contract accounting: unacked=%d acked=%d",
			receiveContract.unackedByteCount, receiveContract.ackedByteCount)
	}
}
