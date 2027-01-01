package connect

import (
	"context"
	"github.com/urnetwork/connect/protocol"
	"testing"
	"testing/synctest"
	"time"
)

type recoveryProbeOob struct{ calls chan struct{} }

func (o *recoveryProbeOob) SendControl(_ []*protocol.Frame, callback OobResultFunction) {
	select {
	case o.calls <- struct{}{}:
	default:
	}
	callback(nil, nil)
}

func TestAstra39ContractRetriesAfterRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetBackendDegraded()
		defer resetBackendDegraded()
		backendFailures.Store(&backendFailureState{count: backendDegradedFailThreshold, stamp: time.Now().Add(-92 * time.Second).UnixNano()})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultClientSettingsNoNetworkEvents()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.SendBufferSettings.CreateContractRetryInterval = 30 * time.Second
		settings.SendBufferSettings.CreateContractRetryJitter = 0.5
		settings.SendBufferSettings.contractRetryDrawForTest = func(n int64) int64 { return n - 1 }
		oob := &recoveryProbeOob{calls: make(chan struct{}, 1)}
		client := NewClient(ctx, NewId(), oob, settings)
		defer client.Cancel()
		buffer := NewSendBuffer(ctx, client, settings.SendBufferSettings)
		seq := NewSendSequence(ctx, client, buffer, DestinationId(NewId()), MultiHopId{}, false, true, sequenceTlsRoleClient, false, settings.SendBufferSettings)
		defer seq.Cancel()
		done := make(chan struct{})
		go func() { defer close(done); seq.updateContract(512) }()
		synctest.Wait()
		<-time.After(30 * time.Second)
		synctest.Wait()
		select {
		case <-oob.calls:
		case <-done:
			t.Fatal("sequence timed out without probing recovered backend")
		default:
			t.Fatal("no request by the base interval after recovery")
		}
		seq.Cancel()
		<-done
	})
}

func TestAstra39RolloverAppliesPendingAckBeforeExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, seq := newH1TestSequence(t)
		defer seq.client.Cancel()
		seq.client.ContractManager().settings.NetworkEventTimeEnableContracts = time.Time{}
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
		seq.packs <- &SendPack{Ctx: context.Background(), Frame: &protocol.Frame{}, MessageByteCount: 100, AckCallback: func(error) {}}
		synctest.Wait()
		select {
		case <-waitStarted:
		default:
			t.Fatal("rollover never began")
		}
		if ok, err := seq.Ack(&protocol.Ack{SequenceId: seq.sequenceId[:], MessageId: first.messageId[:]}, -1); !ok || err != nil {
			t.Fatalf("ack: %v %v", ok, err)
		}
		synctest.Wait()
		if contract.ackedByteCount != 0 {
			t.Fatal("ack was applied before the contract wait ended")
		}
		select {
		case <-done:
			t.Fatal("sequence exited before ack")
		default:
		}
		<-time.After(3 * time.Second)
		<-done
		if reason != sendExitNoContract {
			t.Fatalf("exit reason %v, want no contract", reason)
		}
		if contract.ackedByteCount != 100 || contract.unackedByteCount != 0 {
			t.Fatalf("settlement = acked %d unacked %d", contract.ackedByteCount, contract.unackedByteCount)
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
