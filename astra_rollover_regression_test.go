package connect

import (
	"context"
	"github.com/urnetwork/connect/protocol"
	"testing"
	"testing/synctest"
	"time"
)

func TestAstraExitQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, seq := newH1TestSequence(t)
		defer seq.client.Cancel()
		seq.client.ContractManager().settings.NetworkEventTimeEnableContracts = time.Time{}
		// a copy: other sequences of the running client read the shared settings
		settings := *seq.sendBufferSettings
		seq.sendBufferSettings = &settings
		seq.sendBufferSettings.CreateContractTimeout = 2 * time.Second
		seq.sendBufferSettings.CreateContractRetryInterval = time.Second
		seq.sendBufferSettings.CreateContractRetryJitter = 0
		seq.sendBufferSettings.AckTimeout = time.Hour
		seq.flightController = nil
		waitStarted := make(chan struct{}, 1)
		seq.sendBufferSettings.contractWaitStartedForTest = func() { waitStarted <- struct{}{} }
		var reason int
		seq.sendBufferSettings.SendSequenceExitRecorderForTest = func(_ *SendSequence, got int) { reason = got }
		contract := newH1Contract(0, 200)
		contract.effectiveTransferByteCount = 200
		seq.sendContract = contract
		seq.openSendContracts[contract.contractId] = contract
		callbacks := make(chan error, 2)
		var first *sendItem
		for n := range 2 {
			id := contract.contractId
			item := &sendItem{transferItem: transferItem{messageId: NewId(), sequenceNumber: uint64(n + 1), messageByteCount: 100},
				contractId: &id, sendTime: time.Now(), resendTime: time.Now().Add(time.Hour), sendCount: 1,
				transferFrameBytes: []byte("pending"), ackCallback: func(err error) { callbacks <- err }}
			if n == 0 {
				first = item
			}
			seq.sendItems = append(seq.sendItems, item)
			seq.resendQueue.Add(item)
		}
		done := make(chan struct{})
		go func() { defer close(done); seq.Run() }()
		seq.packs <- &SendPack{Ctx: context.Background(), Frame: &protocol.Frame{}, MessageByteCount: 100, AckCallback: func(error) {
			for _, selective := range []bool{true, false} {
				ok, err := seq.Ack(&protocol.Ack{SequenceId: seq.sequenceId[:], MessageId: first.messageId[:], Selective: selective}, 0)
				if !ok || err != nil {
					t.Errorf("admission failed %v %v", ok, err)
				}
			}
		}}
		<-time.After(3 * time.Second)
		<-done
		if reason != sendExitNoContract {
			t.Fatalf("exit reason %v, want no contract", reason)
		}
		if contract.ackedByteCount != 100 || contract.unackedByteCount != 0 {
			t.Fatalf("queued=%d settlement = acked %d unacked %d", len(seq.acks), contract.ackedByteCount, contract.unackedByteCount)
		}
		var success, failure int
		for range 2 {
			if <-callbacks == nil {
				success++
			} else {
				failure++
			}
		}
		if success != 1 || failure != 1 {
			t.Fatalf("callbacks success %d failure %d", success, failure)
		}
	})
}

func TestAstraQueuedAckDrain(t *testing.T) {
	_, seq := newH1TestSequence(t)
	defer seq.client.Cancel()
	contract := newH1Contract(0, 200)
	seq.sendContract = contract
	seq.openSendContracts[contract.contractId] = contract
	callbacks := make(chan error, 2)
	var first *sendItem
	for n := range 2 {
		id := contract.contractId
		item := &sendItem{transferItem: transferItem{messageId: NewId(), sequenceNumber: uint64(n + 1), messageByteCount: 100}, contractId: &id, sendTime: time.Now(), resendTime: time.Now().Add(time.Hour), sendCount: 1, transferFrameBytes: []byte("pending"), ackCallback: func(err error) { callbacks <- err }}
		if n == 0 {
			first = item
		}
		seq.sendItems = append(seq.sendItems, item)
		seq.resendQueue.Add(item)
	}
	for _, selective := range []bool{true, false} {
		seq.acks <- &protocol.Ack{SequenceId: seq.sequenceId[:], MessageId: first.messageId[:], Selective: selective}
	}
	seq.cancel()
	window := newSequenceAckWindow()
	seq.drainAcceptedAcks(window)
	seq.applyAckWindow(window)
	if len(seq.acks) != 0 || contract.ackedByteCount != 100 || contract.unackedByteCount != 100 {
		t.Fatalf("queued=%d acked=%d unacked=%d", len(seq.acks), contract.ackedByteCount, contract.unackedByteCount)
	}
	if err := <-callbacks; err != nil {
		t.Fatalf("confirmed item: %v", err)
	}
	remaining := seq.resendQueue.Clear()
	if len(remaining) != 1 {
		t.Fatalf("remaining items = %d, want 1", len(remaining))
	}
	contract.unack(remaining[0].messageByteCount)
	if contract.unackedByteCount != 0 {
		t.Fatalf("unacked=%d", contract.unackedByteCount)
	}
}
