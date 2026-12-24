package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A send sequence on a drained route, so the only acknowledgements are the
// ones a test feeds it.
type windowRig struct {
	seq    *SendSequence
	client *Client
}

func startWindowRig(t *testing.T, configure func(settings *SendBufferSettings)) *windowRig {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	clientSettings := DefaultClientSettings()
	clientSettings.EncryptionSettings.Mode = EncryptionModeOff
	clientSettings.ControlPingTimeout = 0
	clientSettings.Log = NewNoopLogger()
	if configure != nil {
		configure(clientSettings.SendBufferSettings)
	}
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), clientSettings)
	t.Cleanup(client.Close)

	peerId := NewId()
	client.ContractManager().AddNoContractPeer(peerId)

	route := make(chan []byte, 4096)
	transport := newDataGatewayTransport()
	blackholeControlId(ctx, client.RouteManager())
	client.RouteManager().UpdateTransport(transport, []Route{route})
	t.Cleanup(func() { client.RouteManager().RemoveTransport(transport) })
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case frame := <-route:
				MessagePoolReturn(frame)
			}
		}
	}()

	sendBuffer := NewSendBuffer(ctx, client, clientSettings.SendBufferSettings)
	seq := NewSendSequence(ctx, client, sendBuffer, DestinationId(peerId), MultiHopId{},
		false, false, sequenceTlsRoleClient, false, clientSettings.SendBufferSettings)

	exited := make(chan struct{})
	go func() {
		defer close(exited)
		seq.Run()
	}()
	t.Cleanup(func() {
		seq.cancel()
		<-exited
	})
	return &windowRig{seq: seq, client: client}
}

// send queues one message of byteCount and reports whether the sequence took
// it. It never blocks.
func (self *windowRig) send(byteCount int) bool {
	sendPack := &SendPack{
		TransferOptions: DefaultTransferOpts(),
		Frame: &protocol.Frame{
			MessageType:  protocol.MessageType_TestSimpleMessage,
			MessageBytes: MessagePoolGet(byteCount),
		},
		MessageByteCount: ByteCount(byteCount),
		AckCallback:      func(error) {},
	}
	select {
	case self.seq.packs <- sendPack:
		return true
	default:
		MessagePoolReturn(sendPack.Frame.MessageBytes)
		return false
	}
}

// ackFirst acknowledges the oldest queued item, advertising window when it is
// not negative.
func (self *windowRig) ackFirst(window int64) {
	self.ack(self.seq.resendQueue.PeekFirst(), window, false)
}

func (self *windowRig) ack(item *sendItem, window int64, selective bool) {
	ack := &protocol.Ack{
		SequenceId: self.seq.sequenceId.Bytes(),
		Selective:  selective,
		MessageId:  item.messageId.Bytes(),
		Tag:        &protocol.Tag{SendTime: uint64(item.sendTime.UnixMilli())},
	}
	if 0 <= window {
		advertised := uint64(window)
		ack.ReceiveWindowByteCount = &advertised
	}
	self.seq.acks <- ack
}

func TestWindowStatsCountBlockedTimeAndSamples(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := TransferWindowStatsNow()
		rig := startWindowRig(t, func(settings *SendBufferSettings) {
			settings.ResendQueueMaxByteCount = kib(8)
			settings.SequenceBufferSize = 64
			settings.MinResendInterval = time.Hour
			settings.RttMinResendInterval = time.Hour
			settings.MaxResendInterval = time.Hour
			settings.AckTimeout = time.Hour
		})
		for range 32 {
			rig.send(2000)
		}
		synctest.Wait()

		time.Sleep(10 * time.Second)
		rig.ackFirst(int64(mib(2)))
		synctest.Wait()
		time.Sleep(2 * time.Second)
		rig.ackFirst(int64(mib(2)))
		synctest.Wait()

		after := TransferWindowStatsNow()
		blocked := after.BlockedOwn - before.BlockedOwn
		if blocked < 10*time.Second || 13*time.Second < blocked {
			t.Fatalf("time blocked on own window = %s, want about 12s", blocked)
		}
		if after.BlockedCount == before.BlockedCount {
			t.Fatal("no block was counted")
		}
		if d := histogramDelta(before.PeerWindow, after.PeerWindow, float64(mib(2)+kib(512))); d < 1 {
			t.Fatalf("no sample of the 2 MiB advertisement (delta %d)", d)
		}
		if after.MinRtt.Count() == before.MinRtt.Count() {
			t.Fatal("no minimum round trip sample")
		}
	})
}

func TestWindowStatsCountPeerThatNeverAdvertises(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := TransferWindowStatsNow()
		rig := startWindowRig(t, func(settings *SendBufferSettings) {
			settings.SequenceBufferSize = 8
		})
		rig.send(100)
		synctest.Wait()
		rig.send(100)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		rig.send(100)
		synctest.Wait()

		after := TransferWindowStatsNow()
		if after.PeerWindowUnknown == before.PeerWindowUnknown {
			t.Fatal("a peer with no advertisement was not counted")
		}
		if after.PeerWindow.Count() != before.PeerWindow.Count() {
			t.Fatal("a peer with no advertisement entered the histogram")
		}
	})
}

// samples in the bucket whose upper bound is bound
func histogramDelta(before TransferHistogram, after TransferHistogram, bound float64) int64 {
	for i, b := range after.Bounds {
		if b == bound {
			return after.Counts[i] - before.Counts[i]
		}
	}
	return -1
}
