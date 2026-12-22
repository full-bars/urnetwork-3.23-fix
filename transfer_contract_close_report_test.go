package connect

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

type closeReportTestOob struct {
	sendControlCalls atomic.Int64
}

func (self *closeReportTestOob) SendControl(frames []*protocol.Frame, callback func(resultFrames []*protocol.Frame, err error)) {
	self.sendControlCalls.Add(1)
	if callback != nil {
		callback(nil, nil)
	}
}

func TestContractCloseReportMemoryTargetDefaults(t *testing.T) {
	prev := MemoryBudget()
	defer SetMemoryBudget(prev)

	SetMemoryBudget(0)
	unscaled := DefaultContractManagerSettings()
	if unscaled.MaxConcurrentCloseReportSyncs != 0 {
		t.Fatalf("unscaled MaxConcurrentCloseReportSyncs = %d, want 0", unscaled.MaxConcurrentCloseReportSyncs)
	}
	if unscaled.CloseReportQueueByteCount != 2*1024*1024 {
		t.Fatalf("unscaled CloseReportQueueByteCount = %d, want 2 MiB", unscaled.CloseReportQueueByteCount)
	}
	if unscaled.CloseReportHoldByteCount != 4*1024*1024 {
		t.Fatalf("unscaled CloseReportHoldByteCount = %d, want 4 MiB", unscaled.CloseReportHoldByteCount)
	}

	SetMemoryBudget(mib(64))
	atRef := DefaultContractManagerSettings()
	if atRef.MaxConcurrentCloseReportSyncs != 0 {
		t.Fatalf("64 MiB MaxConcurrentCloseReportSyncs = %d, want 0", atRef.MaxConcurrentCloseReportSyncs)
	}
	if atRef.CloseReportHoldByteCount != 2*atRef.CloseReportQueueByteCount {
		t.Fatalf("64 MiB hold = %d, want 2x queue (%d)", atRef.CloseReportHoldByteCount, atRef.CloseReportQueueByteCount)
	}

	SetMemoryBudget(mib(28))
	phone := DefaultContractManagerSettings()
	if phone.MaxConcurrentCloseReportSyncs != 8 {
		t.Fatalf("28 MiB MaxConcurrentCloseReportSyncs = %d, want 8", phone.MaxConcurrentCloseReportSyncs)
	}
	if phone.CloseReportQueueByteCount >= unscaled.CloseReportQueueByteCount {
		t.Fatalf("28 MiB CloseReportQueueByteCount = %d, want < %d", phone.CloseReportQueueByteCount, unscaled.CloseReportQueueByteCount)
	}
	if phone.CloseReportHoldByteCount != 2*phone.CloseReportQueueByteCount {
		t.Fatalf("28 MiB hold = %d, want 2x queue (%d)", phone.CloseReportHoldByteCount, phone.CloseReportQueueByteCount)
	}
}

func TestContractCloseReportsQueueNeverWaitAndHoldNewContracts(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	oob := &closeReportTestOob{}
	clientSettings := DefaultClientSettings()
	clientSettings.Log = NewNoopLogger()
	clientSettings.ContractManagerSettings.MaxConcurrentCloseReportSyncs = 2
	// Share = 2 reports (512 B), Hold = 4 reports (1024 B).
	clientSettings.ContractManagerSettings.CloseReportQueueByteCount = 2 * defaultCloseReportByteCount
	clientSettings.ContractManagerSettings.CloseReportHoldByteCount = 4 * defaultCloseReportByteCount

	client := NewClient(ctx, NewId(), oob, clientSettings)
	defer client.Close()

	cm := client.ContractManager()

	// Submit 5 close reports without any platform ACK:
	// - CloseContract must never block.
	// - At most 2 ControlSync deliveries are active; 3 wait in FIFO queue.
	// - Reports 3, 4, 5 are over-share (3 over-share reports).
	// - At 4 reports (>= hold), CreateContract is refused and counted.
	start := time.Now()
	for i := 0; i < 5; i++ {
		cm.CloseContract(NewId(), ByteCount(100+i), ByteCount(10))
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("CloseContract blocked for %v, expected non-blocking", elapsed)
	}

	cm.mutex.Lock()
	active := cm.activeCloseReportSyncCount
	queued := len(cm.queuedCloseReports)
	held := cm.closeReportHeld
	cm.mutex.Unlock()

	if active != 2 {
		t.Fatalf("activeCloseReportSyncCount = %d, want 2", active)
	}
	if queued != 3 {
		t.Fatalf("queuedCloseReports = %d, want 3", queued)
	}
	if !held {
		t.Fatalf("closeReportHeld = false, want true at 5 unretired reports (hold=4)")
	}

	stats := cm.LocalStats()
	if stats.CloseReportOverShareCount != 3 {
		t.Fatalf("CloseReportOverShareCount = %d, want 3", stats.CloseReportOverShareCount)
	}
	if stats.CloseReportOverShareByteCount != 3*defaultCloseReportByteCount {
		t.Fatalf("CloseReportOverShareByteCount = %d, want %d", stats.CloseReportOverShareByteCount, 3*defaultCloseReportByteCount)
	}

	// While held, CreateContract must not call OOB SendControl.
	key := ContractKey{Destination: TransferPath{DestinationId: NewId()}}
	cm.CreateContract(key, 0, kib(64))
	if got := oob.sendControlCalls.Load(); got != 0 {
		t.Fatalf("SendControl calls while held = %d, want 0", got)
	}
	if got := cm.LocalStats().CloseReportHoldDropCount; got != 1 {
		t.Fatalf("CloseReportHoldDropCount = %d, want 1", got)
	}

	// Simulate retiring deliveries until under hold (from 5 down to 3).
	cm.finishCloseReportDelivery(&closeReportDelivery{byteCount: defaultCloseReportByteCount, overShare: false})
	cm.finishCloseReportDelivery(&closeReportDelivery{byteCount: defaultCloseReportByteCount, overShare: false})

	cm.mutex.Lock()
	heldAfter := cm.closeReportHeld
	cm.mutex.Unlock()
	if heldAfter {
		t.Fatalf("closeReportHeld = true after retiring below hold, want false")
	}

	// Now CreateContract resumes.
	cm.CreateContract(key, 0, kib(64))
	if got := oob.sendControlCalls.Load(); got != 1 {
		t.Fatalf("SendControl calls after hold cleared = %d, want 1", got)
	}
}
