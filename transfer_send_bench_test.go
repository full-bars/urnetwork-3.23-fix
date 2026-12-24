package connect

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/connect/protocol"
)

// One sender and one receiver joined by in-memory routes: the cost of a message
// through the send sequence, the receive sequence and its acknowledgement.
func BenchmarkSendAckedMessage(b *testing.B) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	newClient := func() *Client {
		settings := DefaultClientSettings()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.ControlPingTimeout = 0
		settings.Log = NewNoopLogger()
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		blackholeControlId(ctx, client.RouteManager())
		return client
	}
	sender := newClient()
	defer sender.Close()
	receiver := newClient()
	defer receiver.Close()
	sender.ContractManager().AddNoContractPeer(receiver.ClientId())
	receiver.ContractManager().AddNoContractPeer(sender.ClientId())

	forward := make(Route, 64)
	backward := make(Route, 64)
	sender.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{forward})
	sender.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{backward})
	receiver.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{backward})
	receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{forward})

	var acked atomic.Int64
	done := make(chan struct{})
	ackCallback := func(err error) {
		if acked.Add(1) == int64(b.N) {
			close(done)
		}
	}
	destination := DestinationId(receiver.ClientId())

	b.SetBytes(1400)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		message := MessagePoolGet(1400)
		frame := &protocol.Frame{
			MessageType:  protocol.MessageType_TestSimpleMessage,
			MessageBytes: message,
		}
		if !sender.SendWithTimeout(frame, destination, ackCallback, -1) {
			b.Fatal("send refused")
		}
	}
	<-done
}
