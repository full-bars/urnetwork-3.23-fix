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
	buildDelays   map[Id]time.Duration
	clientErrors  map[Id]error
	dests         map[Id]Id
	removedArgs   []Id
	createdClient map[Id]*Client
	peers         []*Client

	clientSettings *ClientSettings
}

func newDelayedLoopbackExpandGenerator(clientMode EncryptionMode, peerMode EncryptionMode) *delayedLoopbackExpandGenerator {
	return &delayedLoopbackExpandGenerator{
		clientMode:     clientMode,
		peerMode:       peerMode,
		delays:         map[Id]time.Duration{},
		buildDelays:    map[Id]time.Duration{},
		clientErrors:   map[Id]error{},
		dests:          map[Id]Id{},
		createdClient:  map[Id]*Client{},
		clientSettings: newExpandTestClientSettings(clientMode),
	}
}

func (g *delayedLoopbackExpandGenerator) setCandidate(clientId Id, destId Id, d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.delays[clientId] = d
	g.dests[clientId] = destId
}

// setBuildDelay makes the construction of the candidate's client take d. In
// synctest the sleep is fake time, so the loop sees a slow NewClient.
func (g *delayedLoopbackExpandGenerator) setBuildDelay(clientId Id, d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.buildDelays[clientId] = d
}

func (g *delayedLoopbackExpandGenerator) setClientError(clientId Id, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.clientErrors[clientId] = err
}

func (g *delayedLoopbackExpandGenerator) setClientCompanion(useCompanion bool) {
	g.clientSettings.EncryptionSettings.EncryptionControlUseCompanion = useCompanion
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
	return g.clientSettings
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
	buildDelay := g.buildDelays[args.ClientId]
	clientErr := g.clientErrors[args.ClientId]
	bClientId := g.dests[args.ClientId]
	g.mu.Unlock()

	if clientErr != nil {
		return nil, clientErr
	}
	if 0 < buildDelay {
		// Construction time counts against the pass budget, like a slow
		// `ApiMultiClientGenerator.NewClient` waiting on registration.
		time.Sleep(buildDelay)
	}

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

// advanceExpandTestTime moves the synctest clock forward by d and runs every
// goroutine and timer that becomes due.
func advanceExpandTestTime(d time.Duration) {
	done := make(chan struct{})
	go func() {
		time.Sleep(d)
		close(done)
	}()
	<-done
	synctest.Wait()
}

// A default pass keeps the old wait budget: it stops at WindowExpandTimeout,
// and a ping still pending then keeps running so its late ack is admitted
// exactly as before the split budget.
func TestExpandDefaultModeStopsAtWindowExpandTimeoutAndAdmitsLateAck(t *testing.T) {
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

		start := time.Now()
		got := window.expand(DefaultWindowSizeSettings(), 0, 0, 1, 1, 1)
		if elapsed := time.Since(start); elapsed != 15*time.Second {
			t.Fatalf("expand waited %s, want the 15s WindowExpandTimeout", elapsed)
		}
		if got != 0 {
			t.Fatalf("expand returned %d at pass end, want 0 (the ack arrives at 20s)", got)
		}
		if n := gen.removedCount(clientId); n != 0 {
			t.Fatalf("default pass failed the pending ping (%d arg removals), want it left running", n)
		}

		// The late ack is still admitted after the pass returned.
		advanceExpandTestTime(6 * time.Second)

		window.stateLock.Lock()
		_, admitted := window.clients[clientId]
		window.stateLock.Unlock()
		if !admitted {
			t.Fatalf("client %s was not admitted by its late ack", clientId)
		}
		c := gen.client(clientId)
		if c == nil {
			t.Fatal("expected created client")
		}
		select {
		case <-c.Done():
			t.Fatal("late-admitted client was cancelled")
		default:
		}
		if n := gen.removedCount(clientId); n != 0 {
			t.Fatalf("late-admitted client was failed %d times", n)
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

		start := time.Now()
		got := window.expand(DefaultWindowSizeSettings(), 0, 0, 2, 2, 2)
		if elapsed := time.Since(start); elapsed != 15*time.Second {
			t.Fatalf("expand waited %s, want the 15s WindowExpandTimeout", elapsed)
		}
		if got != 1 {
			t.Fatalf("expand returned %d at pass end, want 1 (only the fast candidate answered)", got)
		}

		window.stateLock.Lock()
		_, fastOk := window.clients[fastId]
		_, slowOk := window.clients[slowId]
		window.stateLock.Unlock()
		if !fastOk || slowOk {
			t.Fatalf("at pass end expected fast=%v slow=%v, got fast=%v slow=%v", true, false, fastOk, slowOk)
		}

		// The delayed candidate is admitted by its late ack, after the pass.
		advanceExpandTestTime(6 * time.Second)
		window.stateLock.Lock()
		_, slowOk = window.clients[slowId]
		window.stateLock.Unlock()
		if !slowOk {
			t.Fatal("delayed candidate was not admitted by its late ack")
		}

		cancel()
		synctest.Wait()
	})
}

// The candidate acquisition timeout must not abort an earlier pending ping:
// the pass stops at WindowExpandTimeout, the ping keeps running, and its late
// ack is admitted afterwards.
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

		start := time.Now()
		got := window.expand(DefaultWindowSizeSettings(), 0, 0, 2, 2, 2)
		if elapsed := time.Since(start); elapsed != 15*time.Second {
			t.Fatalf("expand waited %s, want the 15s WindowExpandTimeout", elapsed)
		}
		if got != 0 {
			t.Fatalf("expand returned %d at pass end, want 0 (the ack arrives at 20s)", got)
		}
		if n := gen.removedCount(clientId); n != 0 {
			t.Fatalf("candidate acquisition timeout failed the pending ping (%d removals)", n)
		}

		advanceExpandTestTime(6 * time.Second)
		window.stateLock.Lock()
		_, admitted := window.clients[clientId]
		window.stateLock.Unlock()
		if !admitted {
			t.Fatal("pending ping of candidate 0 was not admitted by its late ack")
		}

		cancel()
		synctest.Wait()
	})
}

func TestExpandCleansUpTimedOutPendingPingWithoutLeak(t *testing.T) {
	t.Run("default mode leaves the ping to its own timer", func(t *testing.T) {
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
			// The pass must not kill the pending ping in default mode.
			if n := gen.removedCount(clientId); n != 0 {
				t.Fatalf("default pass failed the pending ping (%d removals), want it left to its own timer", n)
			}

			// The per-candidate timer reaps it within PingTimeout, so nothing leaks.
			advanceExpandTestTime(16 * time.Second)
			if n := gen.removedCount(clientId); n != 1 {
				t.Fatalf("RemoveClientArgs called %d times, want 1", n)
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
	})

	t.Run("required mode cleans the ping up when the pass ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			gen := newDelayedLoopbackExpandGenerator(EncryptionModeOff, EncryptionModeOpportunistic)
			defer gen.cancelPeers()

			settings := DefaultMultiClientSettings()
			settings.WindowExpandTimeout = 15 * time.Second
			settings.PingWriteTimeout = 5 * time.Second
			settings.PingTimeout = 30 * time.Second
			settings.CPingTimeout = 30 * time.Second
			settings.CPingWriteTimeout = 15 * time.Second

			profile := &PerformanceProfile{
				WindowType:            WindowTypeQuality,
				PostQuantumEncryption: true,
			}
			window := newTestExpandWindow(ctx, cancel, gen, settings, profile)

			clientId, destId := NewId(), NewId()
			// Drop all return packets so the handshake and ping never complete.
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
			if n := gen.removedCount(clientId); n != 1 {
				t.Fatalf("RemoveClientArgs called %d times, want 1", n)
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

// A required pass outlives WindowExpandTimeout, so a slow candidate
// construction that ends the acquisition loop must not abort the pending
// pings collected before it.
func TestExpandRequiredModeCandidateLoopTimeoutKeepsPendingPings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		gen := newDelayedLoopbackExpandGenerator(EncryptionModeOff, EncryptionModeOpportunistic)
		defer gen.cancelPeers()

		settings := DefaultMultiClientSettings()
		settings.WindowExpandTimeout = 15 * time.Second
		settings.PingWriteTimeout = 5 * time.Second
		settings.PingTimeout = 30 * time.Second
		settings.CPingTimeout = 30 * time.Second
		settings.CPingWriteTimeout = 15 * time.Second

		profile := &PerformanceProfile{
			WindowType:            WindowTypeQuality,
			PostQuantumEncryption: true,
		}
		window := newTestExpandWindow(ctx, cancel, gen, settings, profile)

		answeredId, answeredDest := NewId(), NewId()
		slowId, slowDest := NewId(), NewId()
		gen.setCandidate(answeredId, answeredDest, 20*time.Second)
		// Construction alone runs past WindowExpandTimeout; the third request
		// then hits the expired acquisition deadline.
		gen.setBuildDelay(slowId, 16*time.Second)
		gen.setCandidate(slowId, slowDest, -1)

		window.clientChannelArgs <- &multiClientChannelArgs{
			MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{
				ClientId: answeredId,
			},
			Destination: RequireMultiHopId(answeredDest),
		}
		window.clientChannelArgs <- &multiClientChannelArgs{
			MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{
				ClientId: slowId,
			},
			Destination: RequireMultiHopId(slowDest),
		}

		// n=3 with two candidates: the third acquisition finds the deadline
		// expired. The answered candidate's late ack must still be admitted.
		got := window.expand(DefaultWindowSizeSettings(), 0, 0, 3, 3, 3)
		if got != 1 {
			t.Fatalf("expand returned %d, want 1 (the answered candidate must survive the expired acquisition loop)", got)
		}
		window.stateLock.Lock()
		_, admitted := window.clients[answeredId]
		window.stateLock.Unlock()
		if !admitted {
			t.Fatal("answered candidate was not admitted")
		}

		cancel()
		synctest.Wait()
	})
}

// Every required client answers a provider's handshake over a regular
// contract, whether the mode comes from the performance profile or from the
// client settings alone. The generator's shared settings must not be changed.
func TestNewMultiClientChannelForcesRequiredCompanionOff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    EncryptionMode
		profile *PerformanceProfile
	}{
		{
			name: "profile enables required",
			mode: EncryptionModeOff,
			profile: &PerformanceProfile{
				WindowType:            WindowTypeQuality,
				PostQuantumEncryption: true,
			},
		},
		{
			name: "mode alone enables required",
			mode: EncryptionModeRequired,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			gen := newDelayedLoopbackExpandGenerator(tc.mode, EncryptionModeOpportunistic)
			defer gen.cancelPeers()
			gen.setClientCompanion(true)
			clientId, destId := NewId(), NewId()
			gen.setCandidate(clientId, destId, 0)

			settings := DefaultMultiClientSettings()
			channel, err := newMultiClientChannel(
				ctx,
				&multiClientChannelArgs{
					MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{
						ClientId: clientId,
					},
					Destination: RequireMultiHopId(destId),
				},
				gen,
				func(client *multiClientChannel, source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {
				},
				nil,
				nil,
				func(contractStatus *ContractStatus) {},
				func(contractStatsEvents []*ContractStatsEvent) {},
				func() {},
				tc.profile,
				settings,
			)
			if err != nil {
				t.Fatalf("newMultiClientChannel: %v", err)
			}
			channel.cancel()

			managerSettings := channel.client.EncryptionSessionManager().Settings()
			if managerSettings.Mode != EncryptionModeRequired {
				t.Fatalf("client mode = %d, want required", managerSettings.Mode)
			}
			if managerSettings.EncryptionControlUseCompanion {
				t.Fatal("required client kept the companion reply")
			}
			// The copy must leave the generator's shared settings alone.
			if gen.clientSettings.EncryptionSettings.Mode != tc.mode {
				t.Fatalf("generator settings mode = %d, want %d", gen.clientSettings.EncryptionSettings.Mode, tc.mode)
			}
			if !gen.clientSettings.EncryptionSettings.EncryptionControlUseCompanion {
				t.Fatal("newMultiClientChannel mutated the generator's shared encryption settings")
			}
		})
	}
}

// A candidate that cannot be built, for example because its key registration
// times out, leaves an operator-actionable log line at the window.
func TestExpandLogsCreateClientError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		gen := newDelayedLoopbackExpandGenerator(EncryptionModeRequired, EncryptionModeOpportunistic)
		defer gen.cancelPeers()

		logger := newRecordingLogger()
		settings := DefaultMultiClientSettings()
		settings.WindowExpandTimeout = 15 * time.Second
		settings.PingWriteTimeout = 5 * time.Second
		settings.PingTimeout = 30 * time.Second
		settings.Log = logger

		window := newTestExpandWindow(ctx, cancel, gen, settings, nil)

		clientId, destId := NewId(), NewId()
		gen.setCandidate(clientId, destId, 0)
		gen.setClientError(clientId, errors.New("client key registration: context deadline exceeded"))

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
		lines := logger.linesWith("expand create client error")
		if len(lines) != 1 {
			t.Fatalf("logged %d create-client error lines, want 1: %v", len(lines), logger.lines())
		}
		if n := gen.removedCount(clientId); n != 1 {
			t.Fatalf("RemoveClientArgs called %d times, want 1", n)
		}

		cancel()
		synctest.Wait()
	})
}

// The pass must read the profile under stateLock. Run with -race: without the
// lock the concurrent SetPerformanceProfile is reported as a data race.
func TestExpandReadsPerformanceProfileUnderStateLock(t *testing.T) {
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
		gen.setCandidate(clientId, destId, 0)
		// Keep the pass running while the profile is swapped.
		gen.setBuildDelay(clientId, 5*time.Second)

		profileA := &PerformanceProfile{WindowType: WindowTypeQuality}
		profileB := &PerformanceProfile{WindowType: WindowTypeQuality}

		stop := make(chan struct{})
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			for {
				select {
				case <-stop:
					return
				default:
				}
				window.SetPerformanceProfile(profileA)
				window.SetPerformanceProfile(profileB)
				time.Sleep(10 * time.Millisecond)
			}
		}()

		window.clientChannelArgs <- &multiClientChannelArgs{
			MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{
				ClientId: clientId,
			},
			Destination: RequireMultiHopId(destId),
		}
		window.expand(DefaultWindowSizeSettings(), 0, 0, 1, 1, 1)

		close(stop)
		synctest.Wait()
		<-stopped
		cancel()
		synctest.Wait()
	})
}

// A profile that turns required encryption on while a candidate is still in
// flight must not admit that candidate: it was built before the change and can
// carry plaintext.
func TestExpandDiscardsCandidateBuiltBeforeRequiredProfile(t *testing.T) {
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

		window.clientChannelArgs <- &multiClientChannelArgs{
			MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{
				ClientId: clientId,
			},
			Destination: RequireMultiHopId(destId),
		}

		if got := window.expand(DefaultWindowSizeSettings(), 0, 0, 1, 1, 1); got != 0 {
			t.Fatalf("expand returned %d at pass end, want 0", got)
		}

		// The user turns required mode on while the ping is still pending.
		window.SetPerformanceProfile(&PerformanceProfile{
			WindowType:            WindowTypeQuality,
			PostQuantumEncryption: true,
		})

		advanceExpandTestTime(6 * time.Second)

		window.stateLock.Lock()
		_, admitted := window.clients[clientId]
		window.stateLock.Unlock()
		if admitted {
			t.Fatal("candidate built before required mode was admitted into the window")
		}
		if n := gen.removedCount(clientId); n != 1 {
			t.Fatalf("RemoveClientArgs called %d times, want 1", n)
		}
		c := gen.client(clientId)
		if c == nil {
			t.Fatal("expected created client")
		}
		select {
		case <-c.Done():
		default:
			t.Fatal("stale candidate was not cancelled")
		}

		cancel()
		synctest.Wait()
	})
}

// A profile change that lands while a candidate is being admitted must not
// leave a default-mode channel live in a required window: either the admission
// sees the new profile, or the shuffle that follows the change sees the channel.
// The monitor callback is the synchronous seam inside the admission.
func TestExpandProfileChangeDuringAdmissionLeavesNoLiveDefaultChannel(t *testing.T) {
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
		gen.setCandidate(clientId, destId, time.Second)

		changed := false
		unsubscribe := window.monitor.AddMonitorEventCallback(func(_ *WindowExpandEvent, events map[Id]*ProviderEvent, _ bool) {
			event, ok := events[clientId]
			if !ok || event.State != ProviderStateAdded || changed {
				return
			}
			changed = true
			window.SetPerformanceProfile(&PerformanceProfile{
				WindowType:            WindowTypeQuality,
				PostQuantumEncryption: true,
			})
			window.shuffle()
		})
		defer unsubscribe()

		window.clientChannelArgs <- &multiClientChannelArgs{
			MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{
				ClientId: clientId,
			},
			Destination: RequireMultiHopId(destId),
		}

		window.expand(DefaultWindowSizeSettings(), 0, 0, 1, 1, 1)
		synctest.Wait()

		if !changed {
			t.Fatal("the candidate was never admitted, so the profile never changed")
		}
		for _, client := range window.unorderedClients() {
			select {
			case <-client.Done():
			default:
				t.Fatal("a default-mode channel stayed live after the window turned required")
			}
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
			logger := newRecordingLogger()
			settings.Log = logger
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
			// The operator needs the role-specific line; the error alone is not
			// visible once the epoch is dropped.
			if lines := logger.linesWith(tc.wantContain); len(lines) == 0 {
				t.Fatalf("rejected %s emitted no log line with %q: %v", tc.role, tc.wantContain, logger.lines())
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
