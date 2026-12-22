package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
)

type recordedPingBatch struct {
	slotKey string
	jwt     string
	pings   []*connect.ExtenderPingReport
}

type probeTestHarness struct {
	t           *testing.T
	manager     *extenderManager
	rootPub     ed25519.PublicKey
	rootPriv    ed25519.PrivateKey
	targetKeys  map[string]ed25519.PrivateKey // hex(pub) -> priv
	targetPubs  map[string]ed25519.PublicKey  // hex(pub) -> pub
	mu          sync.Mutex
	batches     []recordedPingBatch
	batchCh     chan recordedPingBatch
	probeHook   func(ctx context.Context, cfg *connect.ExtenderConfig, attestor *connect.ExtenderProbeAttestor)
	proxyProbes int
}

func newProbeTestHarness(t *testing.T, ctx context.Context, targetIps ...string) *probeTestHarness {
	t.Helper()
	withTempHome(t)

	rootPub, rootPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	h := &probeTestHarness{
		t:          t,
		manager:    newExtenderManager(),
		rootPub:    rootPub,
		rootPriv:   rootPriv,
		targetKeys: map[string]ed25519.PrivateKey{},
		targetPubs: map[string]ed25519.PublicKey{},
		batchCh:    make(chan recordedPingBatch, 128),
	}
	h.manager.environ = func(string) string { return "off" }
	h.manager.directEnabled = func() bool { return false }
	h.manager.SetApiUrl("https://api.example.com")
	h.manager.ctx = ctx

	dir := h.manager.ensureDirectoryLocked()
	dir.SetRootKeys(connect.NewExtenderRootKeySet(rootPub))
	now := time.Now()
	for _, ip := range targetIps {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pubHex := hex.EncodeToString(pub)
		h.targetKeys[pubHex] = priv
		h.targetPubs[pubHex] = pub
		rec := signTestVouchRecord(t, rootPriv, pub, ip, now)
		if _, err := dir.ApplyRecord(rec, connect.ExtenderSourceFeed); err != nil {
			t.Fatal(err)
		}
	}

	h.manager.probes.configureNetworkClient = func(settings *connect.ExtenderNetworkClientSettings) {
		settings.Log = connect.NewNoopLogger()
		settings.ExtenderDnsName = ""
		settings.Subscribe = false
		settings.PassAfter = func(time.Duration) <-chan time.Time {
			return nil
		}
		settings.Hello = func(ctx context.Context) (*connect.ExtenderHelloResult, error) {
			return &connect.ExtenderHelloResult{
				RootPublicKeyHexes: []string{hex.EncodeToString(rootPub)},
			}, nil
		}
		settings.Hint = func(ctx context.Context) (*connect.ExtenderHintResult, error) {
			return &connect.ExtenderHintResult{}, nil
		}
		settings.ResolveDns = func(ctx context.Context, name string) ([]netip.Addr, error) {
			return nil, nil
		}
		settings.IpVersionSupported = func(ipVersion int) bool {
			return ipVersion == 4
		}
		settings.ProbeCountPerExtender = 1
		settings.ProbeWindowCount = max(len(targetIps), 1)
		settings.AttestorProbeInterval = 5 * time.Millisecond
		settings.AttestorWindowTimeout = 10 * time.Millisecond
		settings.ProbeAfter = func(wait time.Duration) <-chan time.Time {
			if wait <= 50*time.Millisecond {
				ch := make(chan time.Time, 1)
				ch <- time.Now()
				return ch
			}
			return nil
		}
		settings.ProbeLatency = h.fakeProbeLatency(false)
	}
	h.manager.probes.configureProbeAttestation = func(inputs *extenderProbeSlotInputs, settings *connect.ExtenderProbeAttestationSettings) {
		settings.ProbeInterval = 5 * time.Millisecond
		settings.WindowTimeout = 10 * time.Millisecond
		settings.ProbeCountPerExtender = 1
		settings.IpVersionSupported = func(ipVersion int) bool {
			return ipVersion == 4
		}
		settings.After = func(wait time.Duration) <-chan time.Time {
			if wait <= 50*time.Millisecond {
				ch := make(chan time.Time, 1)
				ch <- time.Now()
				return ch
			}
			return nil
		}
		settings.ProbeLatency = h.fakeProbeLatency(true)
	}
	h.manager.probes.configurePingReporter = func(inputs *extenderProbeSlotInputs, settings *connect.ExtenderPingReporterSettings) {
		settings.MaxBatchCount = 1
		settings.FlushTimeout = 5 * time.Millisecond
		settings.Post = func(ctx context.Context, args *connect.ExtenderPingReportArgs) (*connect.ExtenderPingReportResult, error) {
			batch := recordedPingBatch{
				slotKey: inputs.slotKey,
				jwt:     inputs.byJwt(),
				pings:   args.Pings,
			}
			h.mu.Lock()
			h.batches = append(h.batches, batch)
			h.mu.Unlock()
			select {
			case h.batchCh <- batch:
			default:
			}
			return &connect.ExtenderPingReportResult{Accepted: len(args.Pings)}, nil
		}
	}

	return h
}

func (h *probeTestHarness) fakeProbeLatency(isProxied bool) func(context.Context, *connect.ExtenderConfig, *connect.ExtenderProbeAttestor) (*connect.ExtenderLatencyProbe, error) {
	return func(ctx context.Context, cfg *connect.ExtenderConfig, attestor *connect.ExtenderProbeAttestor) (*connect.ExtenderLatencyProbe, error) {
		if h.probeHook != nil {
			h.probeHook(ctx, cfg, attestor)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if isProxied {
			h.mu.Lock()
			h.proxyProbes++
			h.mu.Unlock()
		}
		rtt := 15 * time.Millisecond
		probe := &connect.ExtenderLatencyProbe{
			Rtt: rtt,
		}
		if attestor == nil || attestor.Kind() != connect.ExtenderPingerKindProvider {
			return probe, nil
		}
		nonce, err := connect.NewExtenderProbeNonce()
		if err != nil {
			return nil, err
		}
		att := &protocol.ExtenderProbeAttestation{
			ProbeClientId:     attestor.ClientId.Bytes(),
			ExtenderPublicKey: cfg.PublicKey,
			ProbeNonce:        nonce,
			RttMs:             15,
			TimestampMs:       uint64(time.Now().UnixMilli()),
		}
		if err := connect.SignExtenderProbeAttestation(attestor, att); err != nil {
			return nil, err
		}
		priv := h.targetKeys[hex.EncodeToString(cfg.PublicKey)]
		cosig, err := connect.SignExtenderProbeVerdict(func(data []byte) []byte {
			return ed25519.Sign(priv, data)
		}, att)
		if err != nil {
			return nil, err
		}
		probe.Attested = true
		probe.Attestation = att
		probe.Outcome = connect.ExtenderPingCosigned
		probe.Verdict = &protocol.ExtenderProbeVerdict{
			Accepted:    true,
			Reason:      connect.ExtenderProbeVerdictReasonOk,
			Cosignature: cosig,
		}
		return probe, nil
	}
}

func (h *probeTestHarness) waitUntil(timeout time.Duration, pred func([]recordedPingBatch) bool) []recordedPingBatch {
	h.t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		h.mu.Lock()
		snap := append([]recordedPingBatch(nil), h.batches...)
		h.mu.Unlock()
		if pred(snap) {
			return snap
		}
		select {
		case <-h.batchCh:
		case <-deadline.C:
			h.t.Fatalf("timed out waiting for expected ping reports (got %d batches)", len(snap))
			return nil
		}
	}
}

func (h *probeTestHarness) verifyReport(report *connect.ExtenderPingReport, expectedPub ed25519.PublicKey) {
	h.t.Helper()
	att, err := report.Proto()
	if err != nil {
		h.t.Fatalf("report.Proto(): %v", err)
	}
	if !connect.VerifyExtenderProbeAttestation(expectedPub, att) {
		h.t.Fatalf("attestation signature for %s failed verification", report.PingerClientId)
	}
	verdict, err := report.VerdictProto()
	if err != nil {
		h.t.Fatalf("report.VerdictProto(): %v", err)
	}
	targetPub := h.targetPubs[report.TargetExtenderPublicKeyHex]
	if !connect.VerifyExtenderProbeVerdict(targetPub, att, verdict) {
		h.t.Fatalf("cosignature from target %s failed verification", report.TargetExtenderPublicKeyHex)
	}
}

func newTestProviderIdentity(t *testing.T, ctx context.Context, slotKey string, direct bool, jwt string) (*extenderProbeSlotInputs, ed25519.PublicKey, *jwtHolder) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientId := connect.NewId()
	holder := newJwtHolder(jwt)
	stratSettings := connect.DefaultClientStrategySettings()
	if !direct {
		stratSettings.ProxySettings = &connect.ProxySettings{
			Network: "tcp",
			Address: "127.0.0.1:1080",
			Index:   1,
		}
	}
	strategy := connect.NewClientStrategy(ctx, stratSettings)
	t.Cleanup(strategy.Close)
	return &extenderProbeSlotInputs{
		ctx:            ctx,
		slotKey:        slotKey,
		direct:         direct,
		clientId:       clientId,
		sign:           func(data []byte) []byte { return ed25519.Sign(priv, data) },
		apiUrl:         "https://api.example.com",
		byJwt:          holder.Get,
		clientStrategy: strategy,
	}, pub, holder
}

func TestExtenderProviderProbeTwoIdentitiesAuthenticatedReports(t *testing.T) {
	t.Run("two_direct_identities", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		h := newProbeTestHarness(t, ctx, "192.0.2.10", "192.0.2.11")
		defer func() {
			h.manager.probes.Close()
			h.manager.closeDirectory()
		}()

		in1, pub1, _ := newTestProviderIdentity(t, ctx, "direct-a", true, "jwt-direct-a")
		in2, pub2, _ := newTestProviderIdentity(t, ctx, "direct-b", true, "jwt-direct-b")

		detach1 := h.manager.AttachProviderProbe(in1)
		defer detach1()
		detach2 := h.manager.AttachProviderProbe(in2)
		defer detach2()

		batches := h.waitUntil(5*time.Second, func(bs []recordedPingBatch) bool {
			seen := map[string]map[string]bool{}
			for _, b := range bs {
				for _, p := range b.pings {
					if seen[p.PingerClientId] == nil {
						seen[p.PingerClientId] = map[string]bool{}
					}
					seen[p.PingerClientId][p.TargetExtenderPublicKeyHex] = true
				}
			}
			return len(seen[in1.clientId.String()]) == 2 && len(seen[in2.clientId.String()]) == 2
		})

		pubById := map[string]ed25519.PublicKey{
			in1.clientId.String(): pub1,
			in2.clientId.String(): pub2,
		}
		jwtById := map[string]string{
			in1.clientId.String(): "jwt-direct-a",
			in2.clientId.String(): "jwt-direct-b",
		}
		for _, b := range batches {
			for _, p := range b.pings {
				h.verifyReport(p, pubById[p.PingerClientId])
				if b.jwt != jwtById[p.PingerClientId] {
					t.Fatalf("report for %s posted with jwt %q, want %q", p.PingerClientId, b.jwt, jwtById[p.PingerClientId])
				}
			}
		}
	})

	t.Run("direct_and_proxied_identities_separate_paths", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		h := newProbeTestHarness(t, ctx, "192.0.2.20", "192.0.2.21")
		defer func() {
			h.manager.probes.Close()
			h.manager.closeDirectory()
		}()

		directIn, directPub, _ := newTestProviderIdentity(t, ctx, "direct", true, "jwt-direct")
		proxyIn, proxyPub, _ := newTestProviderIdentity(t, ctx, "proxy-1", false, "jwt-proxy-1")

		detachDirect := h.manager.AttachProviderProbe(directIn)
		defer detachDirect()
		detachProxy := h.manager.AttachProviderProbe(proxyIn)
		defer detachProxy()

		// Direct ExtenderNetworkClient must hold ONLY the direct attestor; the
		// proxied provider attests through its own runner, never the direct path.
		nc := h.manager.probes.NetworkClient()
		if nc == nil {
			t.Fatal("expected ExtenderNetworkClient to be created")
		}
		if attestors := nc.ProbeAttestors(); len(attestors) != 1 || attestors[0].ClientId != directIn.clientId {
			t.Fatalf("direct network client attestors = %v, want only direct client %s", attestors, directIn.clientId)
		}

		batches := h.waitUntil(5*time.Second, func(bs []recordedPingBatch) bool {
			seen := map[string]map[string]bool{}
			for _, b := range bs {
				for _, p := range b.pings {
					if seen[p.PingerClientId] == nil {
						seen[p.PingerClientId] = map[string]bool{}
					}
					seen[p.PingerClientId][p.TargetExtenderPublicKeyHex] = true
				}
			}
			return len(seen[directIn.clientId.String()]) == 2 && len(seen[proxyIn.clientId.String()]) == 2
		})

		pubById := map[string]ed25519.PublicKey{
			directIn.clientId.String(): directPub,
			proxyIn.clientId.String():  proxyPub,
		}
		jwtById := map[string]string{
			directIn.clientId.String(): "jwt-direct",
			proxyIn.clientId.String():  "jwt-proxy-1",
		}
		for _, b := range batches {
			for _, p := range b.pings {
				h.verifyReport(p, pubById[p.PingerClientId])
				if b.jwt != jwtById[p.PingerClientId] {
					t.Fatalf("report for %s posted with jwt %q, want %q", p.PingerClientId, b.jwt, jwtById[p.PingerClientId])
				}
			}
		}
		h.mu.Lock()
		proxyProbes := h.proxyProbes
		h.mu.Unlock()
		if proxyProbes == 0 {
			t.Fatal("expected proxied slot to probe through its own runner")
		}
	})
}

func TestExtenderProviderProbeStopOneMidPass(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newProbeTestHarness(t, ctx, "192.0.2.30", "192.0.2.31")
	defer func() {
		h.manager.probes.Close()
		h.manager.closeDirectory()
	}()

	slot1Ctx, slot1Cancel := context.WithCancel(ctx)
	defer slot1Cancel()
	in1, _, _ := newTestProviderIdentity(t, slot1Ctx, "direct-1", true, "jwt-1")
	in2, pub2, _ := newTestProviderIdentity(t, ctx, "direct-2", true, "jwt-2")

	inFirstProbe := make(chan struct{})
	releaseFirstProbe := make(chan struct{})
	var firstOnce sync.Once
	h.probeHook = func(_ context.Context, _ *connect.ExtenderConfig, attestor *connect.ExtenderProbeAttestor) {
		if attestor != nil && attestor.ClientId == in1.clientId {
			firstOnce.Do(func() {
				close(inFirstProbe)
				<-releaseFirstProbe
			})
		}
	}

	detach1 := h.manager.AttachProviderProbe(in1)
	detach2 := h.manager.AttachProviderProbe(in2)
	defer detach2()

	select {
	case <-inFirstProbe:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first identity to enter probe pass")
	}

	// Stop the first identity mid-pass while its probe is in flight.
	slot1Cancel()
	detach1()
	close(releaseFirstProbe)

	// The second identity must remain installed and complete reports for both targets.
	batches := h.waitUntil(5*time.Second, func(bs []recordedPingBatch) bool {
		seen := map[string]bool{}
		for _, b := range bs {
			for _, p := range b.pings {
				if p.PingerClientId == in2.clientId.String() {
					seen[p.TargetExtenderPublicKeyHex] = true
				}
			}
		}
		return len(seen) == 2
	})

	for _, b := range batches {
		for _, p := range b.pings {
			if p.PingerClientId == in2.clientId.String() {
				h.verifyReport(p, pub2)
			}
		}
	}
	if got := h.manager.probes.NetworkClient().ProbeAttestors(); len(got) != 1 || got[0].ClientId != in2.clientId {
		t.Fatalf("remaining attestors = %v, want only %s", got, in2.clientId)
	}
	if h.manager.probes.SlotCount() != 1 {
		t.Fatalf("SlotCount() = %d, want 1", h.manager.probes.SlotCount())
	}
}

func TestExtenderProviderProbeSlotReplacementClearsAndReattaches(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newProbeTestHarness(t, ctx, "192.0.2.40")
	defer func() {
		h.manager.probes.Close()
		h.manager.closeDirectory()
	}()

	slotACtx, slotACancel := context.WithCancel(ctx)
	defer slotACancel()
	inA, pubA, _ := newTestProviderIdentity(t, slotACtx, "direct", true, "jwt-A")
	detachA := h.manager.AttachProviderProbe(inA)

	h.waitUntil(5*time.Second, func(bs []recordedPingBatch) bool {
		for _, b := range bs {
			for _, p := range b.pings {
				if p.PingerClientId == inA.clientId.String() {
					h.verifyReport(p, pubA)
					return true
				}
			}
		}
		return false
	})

	ncBefore := h.manager.probes.NetworkClient()

	// Replace the same slotKey with a new identity before the old slot detaches.
	inB, pubB, jwtHolderB := newTestProviderIdentity(t, ctx, "direct", true, "jwt-B-v1")
	jwtHolderB.Set("jwt-B-v2")
	detachB := h.manager.AttachProviderProbe(inB)
	defer detachB()

	// Late detach/cancel of the replaced slot A must NOT affect slot B.
	slotACancel()
	detachA()

	ncAfter := h.manager.probes.NetworkClient()
	if ncAfter != ncBefore {
		t.Fatal("slot replacement created a duplicate ExtenderNetworkClient")
	}
	if h.manager.probes.SlotCount() != 1 {
		t.Fatalf("SlotCount() = %d, want 1", h.manager.probes.SlotCount())
	}
	if attestors := ncAfter.ProbeAttestors(); len(attestors) != 1 || attestors[0].ClientId != inB.clientId {
		t.Fatalf("ProbeAttestors() = %v, want only replaced identity %s", attestors, inB.clientId)
	}

	batches := h.waitUntil(5*time.Second, func(bs []recordedPingBatch) bool {
		for _, b := range bs {
			for _, p := range b.pings {
				if p.PingerClientId == inB.clientId.String() {
					return true
				}
			}
		}
		return false
	})

	verifiedB := false
	for _, b := range batches {
		for _, p := range b.pings {
			if p.PingerClientId == inB.clientId.String() {
				h.verifyReport(p, pubB)
				if b.jwt != "jwt-B-v2" {
					t.Fatalf("replaced slot posted with jwt %q, want renewed %q", b.jwt, "jwt-B-v2")
				}
				verifiedB = true
			}
		}
	}
	if !verifiedB {
		t.Fatal("expected authenticated report from replaced identity B")
	}
}

func TestExtenderProviderProbeCloseCleansUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	h := newProbeTestHarness(t, ctx, "192.0.2.50")
	var wg sync.WaitGroup
	h.manager.Start(ctx, &wg)

	directIn, _, _ := newTestProviderIdentity(t, ctx, "direct", true, "jwt-direct")
	proxyIn, _, _ := newTestProviderIdentity(t, ctx, "proxy-1", false, "jwt-proxy-1")
	h.manager.AttachProviderProbe(directIn)
	h.manager.AttachProviderProbe(proxyIn)

	if h.manager.probes.NetworkClient() == nil {
		t.Fatal("expected NetworkClient to be running")
	}
	if h.manager.probes.SlotCount() != 2 {
		t.Fatalf("SlotCount() = %d, want 2", h.manager.probes.SlotCount())
	}

	// Stopping the extender serving role does not stop provider probe attestation.
	h.manager.stop("extender turned off")
	if h.manager.probes.NetworkClient() == nil || h.manager.probes.SlotCount() != 2 {
		t.Fatal("stopping the extender serving role must not tear down provider probes")
	}

	// Process shutdown closes network client, proxied runners, reporters, and directory.
	cancel()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for extenderManager shutdown to join probes and directory")
	}

	if h.manager.probes.NetworkClient() != nil {
		t.Fatal("NetworkClient not cleared on close")
	}
	if h.manager.probes.SlotCount() != 0 {
		t.Fatalf("SlotCount() = %d after close, want 0", h.manager.probes.SlotCount())
	}
	h.manager.mu.Lock()
	dir := h.manager.directory
	h.manager.mu.Unlock()
	if dir != nil {
		t.Fatal("shared directory not cleared on close")
	}

	// Late attach after close is a clean no-op.
	lateCtx, lateCancel := context.WithCancel(context.Background())
	defer lateCancel()
	lateIn, _, _ := newTestProviderIdentity(t, lateCtx, "late", true, "jwt-late")
	h.manager.AttachProviderProbe(lateIn)
	if h.manager.probes.NetworkClient() != nil || h.manager.probes.SlotCount() != 0 {
		t.Fatal("late attach after close must be a no-op")
	}
}
