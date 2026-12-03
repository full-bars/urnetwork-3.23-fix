package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// delayedLoopbackExpandGenerator creates real Clients connected to in-memory
// peer Clients over a delayed channel so synctest controls every timer and
// network delay deterministically.
type delayedLoopbackExpandGenerator struct {
	testingEmptyMultiClientGenerator

	clientMode EncryptionMode
	peerMode   EncryptionMode

	mu            sync.Mutex
	delays        map[Id]time.Duration
	dests         map[Id]Id
	removedArgs   []Id
	createdClient map[Id]*Client
	peers         []*Client
}

func newDelayedLoopbackExpandGenerator(clientMode EncryptionMode, peerMode EncryptionMode) *delayedLoopbackExpandGenerator {
	return &delayedLoopbackExpandGenerator{
		clientMode:    clientMode,
		peerMode:      peerMode,
		delays:        map[Id]time.Duration{},
		dests:         map[Id]Id{},
		createdClient: map[Id]*Client{},
	}
}

func (g *delayedLoopbackExpandGenerator) setCandidate(clientId Id, destId Id, d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.delays[clientId] = d
	g.dests[clientId] = destId
}

func (g *delayedLoopbackExpandGenerator) removedCount(clientId Id) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, id := range g.removedArgs {
		if id == clientId {
			n++
		}
	}
	return n
}

func (g *delayedLoopbackExpandGenerator) client(clientId Id) *Client {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.createdClient[clientId]
}

func (g *delayedLoopbackExpandGenerator) cancelPeers() {
	g.mu.Lock()
	peers := append([]*Client(nil), g.peers...)
	g.mu.Unlock()
	for _, p := range peers {
		p.Cancel()
	}
}

func (g *delayedLoopbackExpandGenerator) NewClientSettings() *ClientSettings {
	return newExpandTestClientSettings(g.clientMode)
}

func (g *delayedLoopbackExpandGenerator) RemoveClientArgs(args *MultiClientGeneratorClientArgs) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.removedArgs = append(g.removedArgs, args.ClientId)
}

func (g *delayedLoopbackExpandGenerator) NewClient(
	ctx context.Context,
	args *MultiClientGeneratorClientArgs,
	clientSettings *ClientSettings,
) (*Client, error) {
	g.mu.Lock()
	delay := g.delays[args.ClientId]
	bClientId := g.dests[args.ClientId]
	g.mu.Unlock()

	aClientId := args.ClientId

	aSend := make(chan []byte, 64)
	bSend := make(chan []byte, 64)
	aReceive := make(chan []byte, 64)
	bReceive := make(chan []byte, 64)

	forward := func(src <-chan []byte, dst chan<- []byte, d time.Duration) {
		for {
			select {
			case <-ctx.Done():
				return
			case pkt, ok := <-src:
				if !ok {
					return
				}
				if d < 0 {
					// Drop all packets (simulates unresponsive provider).
					continue
				}
				go func(p []byte) {
					if d > 0 {
						timer := time.NewTimer(d)
						select {
						case <-ctx.Done():
							timer.Stop()
							return
						case <-timer.C:
						}
					}
					select {
					case <-ctx.Done():
					case dst <- p:
					}
				}(pkt)
			}
		}
	}

	// Delay the return path from peer to consumer so the initial ping ACK
	// (or TLS handshake flight) arrives after the configured delay.
	go forward(aSend, bReceive, 0)
	go forward(bSend, aReceive, delay)

	provideModes := map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true}

	var a, b *Client
	aOob := &grantingClientOob{
		sourceId: aClientId,
		settings: DefaultContractManagerSettings(),
		destSecretKey: func(destinationId Id) ([]byte, bool) {
			return b.ContractManager().GetProvideSecretKey(protocol.ProvideMode_Network)
		},
		destClientPublicKey: func(destinationId Id) []byte {
			return b.ClientKeyManager().PublicKey()
		},
	}
	bOob := &grantingClientOob{
		sourceId: bClientId,
		settings: DefaultContractManagerSettings(),
		destSecretKey: func(destinationId Id) ([]byte, bool) {
			return a.ContractManager().GetProvideSecretKey(protocol.ProvideMode_Network)
		},
		destClientPublicKey: func(destinationId Id) []byte {
			return a.ClientKeyManager().PublicKey()
		},
	}

	peerSettings := DefaultClientSettings()
	peerSettings.SendBufferSettings.SequenceBufferSize = 0
	peerSettings.SendBufferSettings.AckBufferSize = 0
	peerSettings.SendBufferSettings.AckTimeout = 60 * time.Second
	peerSettings.SendBufferSettings.IdleTimeout = 60 * time.Second
	peerSettings.SendBufferSettings.MinResendInterval = 500 * time.Millisecond
	peerSettings.ReceiveBufferSettings.SequenceBufferSize = 0
	peerSettings.ReceiveBufferSettings.GapTimeout = 60 * time.Second
	peerSettings.ReceiveBufferSettings.IdleTimeout = 60 * time.Second
	peerSettings.ForwardBufferSettings.SequenceBufferSize = 0
	peerSettings.ForwardBufferSettings.IdleTimeout = 60 * time.Second
	peerSettings.EncryptionSettings.Mode = g.peerMode
	peerSettings.EncryptionSettings.TlsTimeout = 60 * time.Second
	peerSettings.EncryptionSettings.EncryptionControlUseCompanion = false
	peerSettings.ContractManagerSettings.NetworkEventTimeEnableContracts = time.Time{}

	a = NewClient(ctx, aClientId, aOob, clientSettings)
	a.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{aSend})
	a.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{aReceive})
	blackholeControlId(ctx, a.RouteManager())
	a.ContractManager().SetProvideModes(provideModes)

	b = NewClient(ctx, bClientId, bOob, peerSettings)
	b.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{bSend})
	b.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{bReceive})
	blackholeControlId(ctx, b.RouteManager())
	b.ContractManager().SetProvideModes(provideModes)

	g.mu.Lock()
	g.createdClient[aClientId] = a
	g.peers = append(g.peers, b)
	g.mu.Unlock()

	return a, nil
}

func newTestExpandWindow(
	ctx context.Context,
	cancel context.CancelFunc,
	generator MultiClientGenerator,
	settings *MultiClientSettings,
	profile *PerformanceProfile,
) *multiClientWindow {
	return &multiClientWindow{
		ctx:       ctx,
		cancel:    cancel,
		log:       loggerOrDefault(settings.Log),
		generator: generator,
		clientReceivePacketCallback: func(client *multiClientChannel, source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {
		},
		clientRemoveCallback:        func(client *multiClientChannel) {},
		windowType:                  WindowTypeQuality,
		settings:                    settings,
		performanceProfile:          profile,
		clientChannelArgs:           make(chan *multiClientChannelArgs, 8),
		monitor:                     NewRemoteUserNatMultiClientMonitor(&settings.RemoteUserNatMultiClientMonitorSettings),
		contractStatusCallbacks:     NewCallbackList[*contractStatusCallbackWorker](),
		contractStatsCallbacks:      NewCallbackList[ContractStatsFunction](),
		peerIdentityChangeCallbacks: NewCallbackList[func()](),
		clients:                     map[Id]*multiClientChannel{},
		generatorMonitor:            NewMonitor(),
		resizeMonitor:               NewMonitor(),
	}
}

func newExpandTestClientSettings(mode EncryptionMode) *ClientSettings {
	s := DefaultClientSettings()
	s.SendBufferSettings.SequenceBufferSize = 0
	s.SendBufferSettings.AckBufferSize = 0
	s.SendBufferSettings.AckTimeout = 60 * time.Second
	s.SendBufferSettings.IdleTimeout = 60 * time.Second
	s.SendBufferSettings.MinResendInterval = 500 * time.Millisecond
	s.ReceiveBufferSettings.SequenceBufferSize = 0
	s.ReceiveBufferSettings.GapTimeout = 60 * time.Second
	s.ReceiveBufferSettings.IdleTimeout = 60 * time.Second
	s.ForwardBufferSettings.SequenceBufferSize = 0
	s.ForwardBufferSettings.IdleTimeout = 60 * time.Second
	s.EncryptionSettings.Mode = mode
	s.EncryptionSettings.TlsTimeout = 60 * time.Second
	s.EncryptionSettings.EncryptionControlUseCompanion = false
	s.ContractManagerSettings.NetworkEventTimeEnableContracts = time.Time{}
	return s
}

func TestExpandNonRequiredAllowsPingAfterExpandTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		gen := newDelayedLoopbackExpandGenerator(EncryptionModeOff, EncryptionModeOff)
		defer gen.cancelPeers()

		settings := DefaultMultiClientSettings()
		settings.WindowExpandTimeout = 15 * time.Second
		settings.PingWriteTimeout = 5 * time.Second
		settings.PingTimeout = 30 * time.Second
		settings.CPingTimeout = 30 * time.Second
		settings.CPingWriteTimeout = 15 * time.Second

		window := newTestExpandWindow(ctx, cancel, gen, settings, nil)

		clientId := NewId()
		destId := NewId()
		// Answers at 20s: past WindowExpandTimeout (15s), well inside PingTimeout (30s).
		gen.setCandidate(clientId, destId, 20*time.Second)

		window.clientChannelArgs <- &multiClientChannelArgs{
			MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{
				ClientId: clientId,
			},
			Destination: RequireMultiHopId(destId),
		}

		got := window.expand(DefaultWindowSizeSettings(), 0, 0, 1, 1, 1)
		if got != 1 {
			t.Fatalf("expand returned %d, want 1 (provider answered at 20s within 30s PingTimeout)", got)
		}

		window.stateLock.Lock()
		_, admitted := window.clients[clientId]
		window.stateLock.Unlock()
		if !admitted {
			t.Fatalf("client %s was not admitted into window", clientId)
		}

		cancel()
		synctest.Wait()
	})
}

func TestExpandMultipleCandidatesOneFastOneDelayed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		gen := newDelayedLoopbackExpandGenerator(EncryptionModeOff, EncryptionModeOff)
		defer gen.cancelPeers()

		settings := DefaultMultiClientSettings()
		settings.WindowExpandTimeout = 15 * time.Second
		settings.PingWriteTimeout = 5 * time.Second
		settings.PingTimeout = 30 * time.Second

		window := newTestExpandWindow(ctx, cancel, gen, settings, nil)

		fastId, fastDest := NewId(), NewId()
		slowId, slowDest := NewId(), NewId()
		gen.setCandidate(fastId, fastDest, 1*time.Second)
		gen.setCandidate(slowId, slowDest, 20*time.Second)

		window.clientChannelArgs <- &multiClientChannelArgs{
			MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{
				ClientId: fastId,
			},
			Destination: RequireMultiHopId(fastDest),
		}
		window.clientChannelArgs <- &multiClientChannelArgs{
			MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{
				ClientId: slowId,
			},
			Destination: RequireMultiHopId(slowDest),
		}

		got := window.expand(DefaultWindowSizeSettings(), 0, 0, 2, 2, 2)
		if got != 2 {
			t.Fatalf("expand returned %d, want 2 (fast at 1s and delayed at 20s)", got)
		}

		window.stateLock.Lock()
		_, fastOk := window.clients[fastId]
		_, slowOk := window.clients[slowId]
		window.stateLock.Unlock()
		if !fastOk || !slowOk {
			t.Fatalf("expected both candidates admitted, got fast=%v slow=%v", fastOk, slowOk)
		}

		cancel()
		synctest.Wait()
	})
}

func TestExpandCandidateTimeoutStillWaitsForEarlierPendingPing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		gen := newDelayedLoopbackExpandGenerator(EncryptionModeOff, EncryptionModeOff)
		defer gen.cancelPeers()

		settings := DefaultMultiClientSettings()
		settings.WindowExpandTimeout = 15 * time.Second
		settings.PingWriteTimeout = 5 * time.Second
		settings.PingTimeout = 30 * time.Second

		window := newTestExpandWindow(ctx, cancel, gen, settings, nil)

		clientId, destId := NewId(), NewId()
		gen.setCandidate(clientId, destId, 20*time.Second)

		// Only 1 candidate arrives while n=2, so the second acquisition waits
		// until WindowExpandTimeout (15s) expires.
		window.clientChannelArgs <- &multiClientChannelArgs{
			MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{
				ClientId: clientId,
			},
			Destination: RequireMultiHopId(destId),
		}

		got := window.expand(DefaultWindowSizeSettings(), 0, 0, 2, 2, 2)
		if got != 1 {
			t.Fatalf("expand returned %d, want 1 (candidate 0 must survive candidate 1 acquisition timeout)", got)
		}

		cancel()
		synctest.Wait()
	})
}

func TestExpandCleansUpTimedOutPendingPingWithoutLeak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		gen := newDelayedLoopbackExpandGenerator(EncryptionModeOff, EncryptionModeOff)
		defer gen.cancelPeers()

		settings := DefaultMultiClientSettings()
		settings.WindowExpandTimeout = 15 * time.Second
		settings.PingWriteTimeout = 5 * time.Second
		settings.PingTimeout = 30 * time.Second

		window := newTestExpandWindow(ctx, cancel, gen, settings, nil)

		clientId, destId := NewId(), NewId()
		// Drop all return packets so the ping times out.
		gen.setCandidate(clientId, destId, -1)

		window.clientChannelArgs <- &multiClientChannelArgs{
			MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{
				ClientId: clientId,
			},
			Destination: RequireMultiHopId(destId),
		}

		got := window.expand(DefaultWindowSizeSettings(), 0, 0, 1, 1, 1)
		if got != 0 {
			t.Fatalf("expand returned %d, want 0", got)
		}
		if gen.removedCount(clientId) != 1 {
			t.Fatalf("RemoveClientArgs called %d times, want 1", gen.removedCount(clientId))
		}
		c := gen.client(clientId)
		if c == nil {
			t.Fatal("expected created client")
		}
		select {
		case <-c.Done():
		default:
			t.Fatal("timed-out candidate client was not cancelled")
		}
		window.stateLock.Lock()
		nClients := len(window.clients)
		window.stateLock.Unlock()
		if nClients != 0 {
			t.Fatalf("window has %d clients, want 0", nClients)
		}

		cancel()
		synctest.Wait()
	})
}

func TestExpandRequiredProfileExtendsPassBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Generator's base ClientSettings have EncryptionModeOff; required mode
		// comes from PerformanceProfile.PostQuantumEncryption, matching production.
		gen := newDelayedLoopbackExpandGenerator(EncryptionModeOff, EncryptionModeOpportunistic)
		defer gen.cancelPeers()

		settings := DefaultMultiClientSettings()
		settings.WindowExpandTimeout = 15 * time.Second
		settings.PingWriteTimeout = 5 * time.Second
		settings.PingTimeout = 30 * time.Second
		settings.CPingWriteTimeout = 15 * time.Second
		settings.CPingTimeout = 30 * time.Second

		profile := &PerformanceProfile{
			WindowType:            WindowTypeQuality,
			PostQuantumEncryption: true,
		}
		window := newTestExpandWindow(ctx, cancel, gen, settings, profile)

		clientId, destId := NewId(), NewId()
		// Each return flight takes 10s, so the TLS 1.3 handshake + ping ACK
		// takes >20s (exceeding both WindowExpandTimeout 15s and CPingWriteTimeout 15s).
		gen.setCandidate(clientId, destId, 10*time.Second)

		window.clientChannelArgs <- &multiClientChannelArgs{
			MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{
				ClientId: clientId,
			},
			Destination: RequireMultiHopId(destId),
		}

		got := window.expand(DefaultWindowSizeSettings(), 0, 0, 1, 1, 1)
		if got != 1 {
			t.Fatalf("expand returned %d, want 1 (required profile must allow handshake + ping past 15s)", got)
		}

		window.stateLock.Lock()
		ch, ok := window.clients[clientId]
		window.stateLock.Unlock()
		if !ok || ch == nil {
			t.Fatal("required-mode candidate was not admitted")
		}
		if !ch.client.EncryptionSessionManager().RequireEncryption() {
			t.Fatal("admitted channel is not in required encryption mode")
		}
		if pqe := ch.client.EncryptionSessionManager().PQECounts(); pqe.ActivePQE < 1 {
			t.Fatalf("expected active PQE session on admitted channel, got %+v", pqe)
		}

		cancel()
		synctest.Wait()
	})
}

func TestRequiredRejectedTLSConfigLogsAndCancelsEpoch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		role        sequenceTlsRole
		clientCfg   *tls.Config
		serverCfg   *tls.Config
		wantContain string
	}{
		{
			name:        "client classical-only config rejected",
			role:        sequenceTlsRoleClient,
			clientCfg:   &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}},
			wantContain: "required post-quantum client TLS config unavailable",
		},
		{
			name:        "server nil config rejected",
			role:        sequenceTlsRoleServer,
			serverCfg:   nil,
			wantContain: "required post-quantum server TLS config unavailable",
		},
		{
			name:        "server classical-only config rejected",
			role:        sequenceTlsRoleServer,
			serverCfg:   &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}},
			wantContain: "required post-quantum server TLS config unavailable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			settings := DefaultClientSettings()
			settings.EncryptionSettings.Mode = EncryptionModeRequired
			settings.EncryptionSettings.ClientTlsConfig = tc.clientCfg
			settings.EncryptionSettings.ServerTlsConfig = tc.serverCfg
			client := NewClient(ctx, NewId(), &NoContractClientOob{}, settings)
			defer client.Cancel()

			peerId := NewId()
			session := newPeerEncryptionSession(
				ctx,
				client.EncryptionSessionManager(),
				client,
				peerId,
				tc.role,
				settings.EncryptionSettings,
				false,
			)
			session.stateLock.Lock()
			session.serverTlsConfig = tc.serverCfg
			session.buildAndStartEpochWithLock()
			e := session.epoch
			session.stateLock.Unlock()

			if e == nil {
				t.Fatal("expected epoch to be set")
			}
			select {
			case <-e.handshakeDone:
			default:
				t.Fatal("expected handshakeDone to be closed")
			}
			if e.handshakeErr == nil || e.handshakeErr.Error() != tc.wantContain {
				t.Fatalf("handshakeErr = %v, want %q", e.handshakeErr, tc.wantContain)
			}
			if e.ctx.Err() == nil {
				t.Fatal("expected rejected epoch context to be cancelled")
			}
		})
	}
}

func TestWaitForRegistrationFailureCancelAndRotation(t *testing.T) {
	t.Run("caller context cancelled while waiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			oob := &pqRegistrationOob{requests: make(chan pqRegistrationRequest, 4)}
			settings := DefaultClientSettings()
			settings.EncryptionSettings.Mode = EncryptionModeRequired
			settings.ClientKeyRegistrationRequired = true
			client := NewClient(ctx, NewId(), oob, settings)
			defer client.Cancel()

			// Receive initial registration request and hold it without acking.
			<-oob.requests

			waitCtx, waitCancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() {
				done <- client.ClientKeyManager().WaitForRegistration(waitCtx)
			}()
			synctest.Wait()
			waitCancel()
			err := <-done
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("WaitForRegistration err = %v, want context.Canceled", err)
			}

			cancel()
			synctest.Wait()
		})
	})

	t.Run("client cancelled while waiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			oob := &pqRegistrationOob{requests: make(chan pqRegistrationRequest, 4)}
			settings := DefaultClientSettings()
			settings.EncryptionSettings.Mode = EncryptionModeRequired
			settings.ClientKeyRegistrationRequired = true
			client := NewClient(ctx, NewId(), oob, settings)

			<-oob.requests

			done := make(chan error, 1)
			go func() {
				done <- client.ClientKeyManager().WaitForRegistration(context.Background())
			}()
			synctest.Wait()
			client.Cancel()
			err := <-done
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("WaitForRegistration err = %v, want context.Canceled", err)
			}

			cancel()
			synctest.Wait()
		})
	})

	t.Run("repeated failures time out caller without marking ready", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			oob := &pqRegistrationOob{requests: make(chan pqRegistrationRequest, 8)}
			settings := DefaultClientSettings()
			settings.EncryptionSettings.Mode = EncryptionModeRequired
			settings.ClientKeyRegistrationRequired = true
			client := NewClient(ctx, NewId(), oob, settings)
			defer client.Cancel()

			var failures atomic.Int32
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case req := <-oob.requests:
						failures.Add(1)
						req.ack(nil, errors.New("platform unavailable"))
					}
				}
			}()

			waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
			defer waitCancel()
			err := client.ClientKeyManager().WaitForRegistration(waitCtx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("WaitForRegistration err = %v, want context.DeadlineExceeded", err)
			}
			if failures.Load() < 2 {
				t.Fatalf("expected retries on registration failure, got %d attempts", failures.Load())
			}

			cancel()
			synctest.Wait()
		})
	})
}
