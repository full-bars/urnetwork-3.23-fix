package connect

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A peer is counted once, when its last session ends, and only if it was
// served and none of its sessions verified.
func TestTLSOnlyPeerCountedOncePerVisit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := NewClientWithDefaults(ctx, NewId(), NewNoContractClientOob())
	defer client.Cancel()

	for _, test := range []struct {
		name             string
		served, verified bool
		want             int64
	}{
		{"served and never verified", true, false, 1},
		{"not served", false, false, 0},
		{"verified", true, true, 0},
	} {
		settings := DefaultEncryptionSettings()
		settings.Mode = EncryptionModeOpportunistic
		manager := NewEncryptionSessionManager(ctx, client, nil, settings)
		peerId := NewId()
		first := manager.Acquire(peerId, sequenceTlsRoleServer, false)
		second := manager.Acquire(peerId, sequenceTlsRoleServer, true)
		if test.served {
			first.served.Store(true)
		}
		if test.verified {
			second.stateLock.Lock()
			second.everVerified = true
			second.stateLock.Unlock()
		}
		first.Release()
		waitForSessionCount(t, manager, 1)
		if n := manager.PQECounts().TLSOnlyLifetime; n != 0 {
			t.Fatal(test.name, "counted while the peer was still here", n)
		}
		second.Release()
		waitForSessionCount(t, manager, 0)
		counts := manager.PQECounts()
		if counts.TLSOnlyLifetime != test.want || counts.PQELifetime != 0 || counts.ClasLifetime != 0 {
			t.Fatal(test.name, counts.TLSOnlyLifetime, counts.PQELifetime, counts.ClasLifetime)
		}
	}
}

// waitForSessionCount waits for session goroutines to finish their exit.
func waitForSessionCount(t *testing.T, manager *EncryptionSessionManager, count int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		manager.stateLock.Lock()
		live := manager.liveSessionCount
		manager.stateLock.Unlock()
		if live == count {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("sessions", live, "want", count)
		}
	}
}

// The premise, end to end: a consumer with encryption off and an opportunistic
// provider. The provider counts neither post-quantum nor classical, and counts
// the peer as TLS only once it leaves.
func TestTLSOnlyConsumerWithEncryptionOff(t *testing.T) {
	resetBackendDegradedState()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	consumerId, providerId := NewId(), NewId()
	consumerSend, providerSend := make(chan []byte), make(chan []byte)
	_, providerReceive := newConditioner(ctx, consumerSend)
	_, consumerReceive := newConditioner(ctx, providerSend)

	makeSettings := func(mode EncryptionMode) *ClientSettings {
		s := DefaultClientSettings()
		s.SendBufferSettings.AckTimeout = 30 * time.Second
		s.ReceiveBufferSettings.IdleTimeout = time.Second
		// a session outlives its sequences by this long
		s.EncryptionSettings.IdleTimeout = time.Second
		s.EncryptionSettings.Mode = mode
		s.EncryptionSettings.EncryptionControlUseCompanion = false
		return s
	}
	var consumer, provider *Client
	oob := func(sourceId Id, destination **Client) *grantingClientOob {
		return &grantingClientOob{
			sourceId: sourceId,
			settings: DefaultContractManagerSettings(),
			destSecretKey: func(Id) ([]byte, bool) {
				return (*destination).ContractManager().GetProvideSecretKey(protocol.ProvideMode_Network)
			},
			destClientPublicKey: func(Id) []byte {
				return (*destination).ClientKeyManager().PublicKey()
			},
		}
	}
	consumer = NewClient(ctx, consumerId, oob(consumerId, &provider), makeSettings(EncryptionModeOff))
	defer consumer.Cancel()
	provider = NewClient(ctx, providerId, oob(providerId, &consumer), makeSettings(EncryptionModeOpportunistic))
	defer provider.Cancel()
	for _, side := range []struct {
		client        *Client
		send, receive chan []byte
	}{{consumer, consumerSend, consumerReceive}, {provider, providerSend, providerReceive}} {
		side.client.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{side.send})
		side.client.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{side.receive})
		blackholeControlId(ctx, side.client.RouteManager())
		side.client.ContractManager().SetProvideModes(map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true})
	}

	var got int64
	provider.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		countTlsOnlyFrames(frames, &got)
	})
	for i := range 3 {
		frame, err := ToFrame(&protocol.SimpleMessage{Content: fmt.Sprint(i)}, DefaultProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		consumer.Send(frame, DestinationId(providerId), func(error) {})
	}
	wait := func(what string, done func() bool) {
		for !done() {
			select {
			case <-ctx.Done():
				t.Fatal(what, provider.EncryptionSessionManager().PQECounts())
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	wait("not delivered", func() bool { return atomic.LoadInt64(&got) == 3 })
	// the provider's receive sequence idles out and releases the session
	wait("not counted", func() bool {
		return provider.EncryptionSessionManager().PQECounts().TLSOnlyLifetime == 1
	})
	counts := provider.EncryptionSessionManager().PQECounts()
	if counts.PQELifetime != 0 || counts.ClasLifetime != 0 {
		t.Fatal("counted as encrypted", counts.PQELifetime, counts.ClasLifetime)
	}
}

func countTlsOnlyFrames(frames []*protocol.Frame, count *int64) {
	for _, frame := range frames {
		if message, err := FromFrame(frame); err == nil {
			if _, ok := message.(*protocol.SimpleMessage); ok {
				atomic.AddInt64(count, 1)
			}
		}
	}
}
