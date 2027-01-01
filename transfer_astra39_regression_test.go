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
		// the degraded window ends a second from now, while the first retry
		// wait runs, so the sequence probes as soon as it is allowed to
		backendFailures.Store(&backendFailureState{
			count: backendDegradedFailThreshold,
			stamp: time.Now().Add(-(backendDegradedWindow - time.Second)).UnixNano(),
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultClientSettingsNoNetworkEvents()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.SendBufferSettings.CreateContractRetryInterval = time.Second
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
		<-time.After(2 * time.Second)
		synctest.Wait()
		select {
		case <-oob.calls:
		case <-done:
			t.Fatal("sequence timed out without probing recovered backend")
		default:
			t.Fatal("no request after the backend recovered")
		}
		seq.Cancel()
		<-done
	})
}

// While the backend is degraded the retry interval is capped at the base
// interval before the wait is jittered: a high draw waits longer than the
// base interval instead of every sequence collapsing onto the base instant.
func TestAstra39DegradedRetryWaitStaysRandomized(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetBackendDegraded()
		defer resetBackendDegraded()
		backendFailures.Store(&backendFailureState{count: backendDegradedFailThreshold, stamp: time.Now().UnixNano()})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultClientSettingsNoNetworkEvents()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.SendBufferSettings.CreateContractRetryInterval = time.Second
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
		// the first wait was drawn while degraded; recovery is checked at its
		// end, so clearing the backend now does not shorten the wait
		resetBackendDegraded()
		<-time.After(time.Second)
		synctest.Wait()
		select {
		case <-oob.calls:
			t.Fatal("degraded wait collapsed onto the base interval without its jitter")
		default:
		}
		<-time.After(250 * time.Millisecond)
		synctest.Wait()
		select {
		case <-oob.calls:
		case <-done:
			t.Fatal("sequence timed out after the degraded wait")
		default:
			t.Fatal("no request after the jittered degraded wait")
		}
		seq.Cancel()
		<-done
	})
}

// The rollover path waits on a pending contract; while the backend is
// degraded that wait is capped at the base recovery interval, not the 30 s
// degraded interval.
func TestAstra39DegradedRolloverUsesRecoveryInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetBackendDegraded()
		defer resetBackendDegraded()
		backendFailures.Store(&backendFailureState{count: backendDegradedFailThreshold, stamp: time.Now().UnixNano()})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultClientSettingsNoNetworkEvents()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.SendBufferSettings.CreateContractTimeout = time.Minute
		settings.SendBufferSettings.CreateContractRetryInterval = time.Second
		settings.SendBufferSettings.CreateContractRetryJitter = 0
		settings.SendBufferSettings.AckTimeout = time.Hour
		oob := &recoveryProbeOob{calls: make(chan struct{}, 1)}
		client := NewClient(ctx, NewId(), oob, settings)
		defer client.Cancel()
		buffer := NewSendBuffer(ctx, client, settings.SendBufferSettings)
		seq := NewSendSequence(ctx, client, buffer, DestinationId(NewId()), MultiHopId{}, false, true, sequenceTlsRoleClient, false, settings.SendBufferSettings)
		defer seq.Cancel()
		seq.flightController = nil
		rolloverBegan := make(chan struct{}, 1)
		seq.sendBufferSettings.contractWaitStartedForTest = func() { rolloverBegan <- struct{}{} }
		contract := newH1Contract(0, 200)
		contract.effectiveTransferByteCount = 200
		seq.sendContract = contract
		seq.openSendContracts[contract.contractId] = contract
		done := make(chan struct{})
		go func() { defer close(done); seq.Run() }()
		seq.packs <- &SendPack{Ctx: context.Background(), Frame: &protocol.Frame{}, MessageByteCount: 100, AckCallback: func(error) {}}
		synctest.Wait()
		select {
		case <-rolloverBegan:
		default:
			t.Fatal("rollover never began")
		}
		// the rollover's first wait was drawn while degraded; clearing the
		// backend now leaves that wait as it was
		resetBackendDegraded()
		<-time.After(time.Second)
		synctest.Wait()
		select {
		case <-oob.calls:
		default:
			t.Fatal("rollover waited the degraded interval instead of the base recovery interval")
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
		// the callback channel, not the contract: the sequence writes the contract
		// later, and nothing would order that write after a read here
		if len(callbacks) != 0 {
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
