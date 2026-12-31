package main

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// proxy_slot_udp.go is the udp of one proxy slot: the endpoints its exit and
// its QUIC carriers take, and the slot's answer to "does this proxy carry udp".
//
// The answer is the shared check of proxy_udp_check.go: a STUN request through
// the proxy's udp relay, answered, whose exit address is the proxy's tcp exit.
// This file decides WHEN the check runs, what the slot carries meanwhile, and
// what it does when a check fails (owner decisions, 2026-12-09):
//   - the first check starts at slot start, not at the first flow and not at
//     the next sweep, spread by a small jitter so a fleet of hundreds never
//     probes at the same instant. The checks themselves stay bounded by the
//     store's own concurrency limit.
//   - until the first answer the slot is OPTIMISTIC: flows are carried, each
//     association is set up with a short bound, and only a small number of
//     unproven flows may be in flight per proxy (each holds a TCP connection on
//     the proxy). Past that cap a flow is refused at once, so a proxy that
//     stalls costs a few connections, not one per flow.
//   - a check that passes makes the slot carry udp, and the verdict is checked
//     again when it would go stale (the store's 30 minute reuse window), so a
//     relay that quietly stops carrying datagrams is demoted without a restart.
//     A check that fails opens the circuit: the slot is tcp only at once, every
//     association of the slot is closed, and the next check waits on the backoff
//     below. Nothing here ever falls back to a socket of this host.
//   - there is no permanent refusal memory. Every failure is retried: a
//     transient failure waits 10 s doubling to 30 minutes, and a refusal that
//     names the command or its address type (SOCKS5 reply 0x07 or 0x08) starts
//     near 30 minutes and doubles to a few hours, because such a proxy can still
//     gain udp later and asking again costs one TCP connection. Both waits carry
//     jitter. A restart, or a proxy settings change that relaunches the slot,
//     starts the schedule again from the short end.
//   - a passing check does not restart the failure ladder by itself. The ladder
//     goes back to the short end only after the slot has carried udp for a
//     stable stretch (ten minutes), so a proxy that reaps an association every
//     minute and passes the re-check backs off instead of retrying at 10 s
//     forever.
//   - an association that fails to set up or drops opens the circuit too: it is
//     the same evidence a failed check gives, and it arrives sooner.
//
// The mechanism is ported from upstream sn proxy_slot_udp.go (556b8a47e1); the
// probe, the exit-address policy, the ipv6 rule and the log lines stay this
// tree's (proxy_udp_check.go, proxy_udp_egress.go).

const (
	// the wait before the next check after a transient failure; it doubles
	// after each failed check, up to proxySlotUdpReprobeMaxTimeout
	proxySlotUdpReprobeTimeout = 10 * time.Second
	// the longest transient wait, so a proxy that never relays udp costs little
	proxySlotUdpReprobeMaxTimeout = 30 * time.Minute
	// a refusal that names the command or the address type may be permanent for
	// this proxy, but it can still gain udp later: it is asked again, starting
	// near half an hour and doubling to a few hours
	proxySlotUdpNotSupportedReprobeTimeout    = 30 * time.Minute
	proxySlotUdpNotSupportedReprobeMaxTimeout = 3 * time.Hour
	// the spread of the first check's start after slot launch, so a fleet of
	// hundreds does not probe at the same instant
	proxySlotUdpFirstProbeJitter = 5 * time.Second
	// how many unproven flows a proxy may carry at once, before its first check
	// answers. Each holds a TCP connection on the proxy
	proxySlotUdpOptimisticFlowCap = 4
	// the bound of an unproven flow's association setup. A proxy that stalls
	// costs this much per flow, not the full relay bound
	proxySlotUdpOptimisticSetupTimeout = 3 * time.Second
	// how long a passing verdict holds before the slot checks the proxy again.
	// It is the store's own lazy reuse window, so the slot re-checks exactly
	// when its answer would otherwise be stale: a proxy that keeps its control
	// connections up but stops relaying datagrams is demoted without a restart
	proxySlotUdpRecheckTimeout = 30 * time.Minute
	// how long a slot must carry udp before the failure ladder goes back to the
	// short end. A proxy that reaps an association and passes the re-check
	// would otherwise retry at the short step forever
	proxySlotUdpStableTimeout = 10 * time.Minute
)

// errProxySlotUdpTcpOnly is the endpoint error of a slot whose circuit is open:
// its proxy's udp check failed, or an association of the slot did.
var errProxySlotUdpTcpOnly = errors.New("the slot's proxy carries no udp now")

// errProxySlotUdpOptimisticCap is the endpoint error of a slot that is still
// optimistic and already carries its cap of unproven flows.
var errProxySlotUdpOptimisticCap = errors.New("the slot's proxy has its unproven udp flows full")

// proxySlotUdpJitter spreads a wait by up to a tenth either way, so a fleet of
// slots does not retry in lockstep. A test replaces it with the identity.
var proxySlotUdpJitter = func(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	span := d / 10
	n, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(2*span)+1))
	if err != nil {
		return d
	}
	return d - span + time.Duration(n.Int64())
}

// proxySlotUdpMode is what a slot carries.
type proxySlotUdpMode int

const (
	// no check has answered yet: flows are carried optimistically, up to the
	// cap, with a short association bound
	proxySlotUdpOptimistic proxySlotUdpMode = iota
	// udp through the proxy's relay, and tcp
	proxySlotUdpEnabled
	// the circuit is open: tcp only
	proxySlotUdpTcpOnly
)

func (self proxySlotUdpMode) String() string {
	switch self {
	case proxySlotUdpEnabled:
		return "udp"
	case proxySlotUdpTcpOnly:
		return "tcp-only"
	default:
		return "optimistic"
	}
}

// proxySlotUdpSettings is the slot's check pacing.
type proxySlotUdpSettings struct {
	// The wait before the next check after a transient failure.
	ReprobeTimeout time.Duration
	// The longest transient wait.
	ReprobeMaxTimeout time.Duration
	// The wait before the next check after a refusal that names the command or
	// the address type.
	NotSupportedReprobeTimeout time.Duration
	// The longest such wait.
	NotSupportedReprobeMaxTimeout time.Duration
	// The spread of the first check's start after slot launch.
	FirstProbeJitter time.Duration
	// How many unproven flows a slot may carry at once.
	OptimisticFlowCap int
	// The bound of an unproven flow's association setup.
	OptimisticSetupTimeout time.Duration
	// How long a passing verdict holds before the slot checks the proxy again.
	RecheckTimeout time.Duration
	// How long the slot must carry udp before the failure ladder goes back to
	// the short end.
	StableTimeout time.Duration
	// The run loop's timer. nil is time.After. A test replaces it so the waits
	// run on an injected clock, with no sleeps.
	After func(time.Duration) <-chan time.Time
	// The run loop's clock. nil is time.Now. A test replaces it with its
	// injected clock.
	Now func() time.Time
	// The spread of a wait. nil is proxySlotUdpJitter. A test replaces it with
	// the identity.
	Jitter func(time.Duration) time.Duration
}

// after is the run loop's timer, real time unless a test replaced it.
func (self *proxySlotUdpSettings) after(d time.Duration) <-chan time.Time {
	if self.After != nil {
		return self.After(d)
	}
	return time.After(d)
}

// now is the run loop's clock, real time unless a test replaced it.
func (self *proxySlotUdpSettings) now() time.Time {
	if self.Now != nil {
		return self.Now()
	}
	return time.Now()
}

// jitter spreads a wait, by proxySlotUdpJitter unless a test replaced it.
func (self *proxySlotUdpSettings) jitter(d time.Duration) time.Duration {
	if self.Jitter != nil {
		return self.Jitter(d)
	}
	return proxySlotUdpJitter(d)
}

func defaultProxySlotUdpSettings() *proxySlotUdpSettings {
	return &proxySlotUdpSettings{
		ReprobeTimeout:                proxySlotUdpReprobeTimeout,
		ReprobeMaxTimeout:             proxySlotUdpReprobeMaxTimeout,
		NotSupportedReprobeTimeout:    proxySlotUdpNotSupportedReprobeTimeout,
		NotSupportedReprobeMaxTimeout: proxySlotUdpNotSupportedReprobeMaxTimeout,
		FirstProbeJitter:              proxySlotUdpFirstProbeJitter,
		OptimisticFlowCap:             proxySlotUdpOptimisticFlowCap,
		OptimisticSetupTimeout:        proxySlotUdpOptimisticSetupTimeout,
		RecheckTimeout:                proxySlotUdpRecheckTimeout,
		StableTimeout:                 proxySlotUdpStableTimeout,
	}
}

// proxySlotUdpBackoff is the schedule between checks. Transient and
// not-supported failures keep separate ladders. Pure apart from the jitter.
type proxySlotUdpBackoff struct {
	settings     *proxySlotUdpSettings
	transient    time.Duration
	notSupported time.Duration
}

func newProxySlotUdpBackoff(settings *proxySlotUdpSettings) *proxySlotUdpBackoff {
	return &proxySlotUdpBackoff{
		settings:     settings,
		transient:    settings.ReprobeTimeout,
		notSupported: settings.NotSupportedReprobeTimeout,
	}
}

// next is the wait before the next check after a failure, advancing that
// failure's ladder to the next step.
func (self *proxySlotUdpBackoff) next(notSupported bool) time.Duration {
	var timeout time.Duration
	if notSupported {
		timeout = self.notSupported
		if timeout < self.settings.NotSupportedReprobeMaxTimeout {
			self.notSupported = min(2*timeout, self.settings.NotSupportedReprobeMaxTimeout)
		}
	} else {
		timeout = self.transient
		if timeout < self.settings.ReprobeMaxTimeout {
			self.transient = min(2*timeout, self.settings.ReprobeMaxTimeout)
		}
	}
	return self.settings.jitter(timeout)
}

// reset starts both ladders again from the short end, once a slot has carried
// udp for a stable stretch.
func (self *proxySlotUdpBackoff) reset() {
	self.transient = self.settings.ReprobeTimeout
	self.notSupported = self.settings.NotSupportedReprobeTimeout
}

// proxySlotUdp is the udp of one proxy slot. Safe for concurrent use.
type proxySlotUdp struct {
	ctx           context.Context
	cancel        context.CancelFunc
	proxySettings *connect.ProxySettings
	settings      *proxySlotUdpSettings
	store         *proxyUDPCheckStore
	// told of each change of what the slot carries, with its cause and the
	// wait before the next check (0 for none); called by the run loop alone,
	// never under a lock
	report func(mode proxySlotUdpMode, cause error, retry time.Duration)
	// an association of the slot failed or dropped, and the slot became tcp
	// only: the run loop reports it and checks again
	failures chan error
	done     chan struct{}

	stateLock sync.Mutex
	mode      proxySlotUdpMode
	// the verdict behind mode
	verdict   proxyUDPStatus
	lastCause error
	closed    bool
	// the endpoints the slot handed out and that are not closed yet
	endpoints map[*slotUdpEndpoint]bool
	// H3 endpoints require a proven verdict even when ordinary UDP is allowed.
	h3Endpoints   map[*slotUdpEndpoint]bool
	h3Selected    bool
	h3Changed     chan struct{}
	h3LastRefusal time.Time
	// the endpoints handed out while the check was unknown, which the cap counts
	unproven map[*slotUdpEndpoint]bool
}

// newProxySlotUdp is the udp of the slot of `proxySettings`. A nil store is the
// process-wide check store; a nil settings is defaultProxySlotUdpSettings.
func newProxySlotUdp(
	ctx context.Context,
	proxySettings *connect.ProxySettings,
	settings *proxySlotUdpSettings,
	store *proxyUDPCheckStore,
	report func(mode proxySlotUdpMode, cause error, retry time.Duration),
) *proxySlotUdp {
	if settings == nil {
		settings = defaultProxySlotUdpSettings()
	}
	if store == nil {
		store = globalProxyUDPCheck
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	slotUdp := &proxySlotUdp{
		ctx:           cancelCtx,
		cancel:        cancel,
		proxySettings: proxySettings,
		settings:      settings,
		store:         store,
		report:        report,
		failures:      make(chan error, 1),
		done:          make(chan struct{}),
		mode:          proxySlotUdpOptimistic,
		verdict:       proxyUDPUnknown,
		endpoints:     map[*slotUdpEndpoint]bool{},
		h3Endpoints:   map[*slotUdpEndpoint]bool{},
		unproven:      map[*slotUdpEndpoint]bool{},
	}
	// A fresh rejection the store already holds closes the slot's circuit
	// before the first flow, so no datagram goes through a known bad exit
	// while the slot waits for its jittered first check. A proxy without a
	// fresh result keeps the optimistic start. The read does not block.
	if cached, ok := store.freshResult(proxySettings.Key(), time.Now()); ok && !proxyUDPAllowsUdp(cached.Status) {
		cause := cached.Err
		if cause == nil {
			cause = errProxySlotUdpTcpOnly
		}
		verdict := cached.Status
		slotUdp.openCircuit(nil, cause, &verdict)
	}
	go connect.HandleError(slotUdp.run)
	return slotUdp
}

// currentMode is what the slot carries now, and the verdict behind it.
func (self *proxySlotUdp) currentMode() (proxySlotUdpMode, proxyUDPStatus) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.mode, self.verdict
}

func (self *proxySlotUdp) h3Allowed() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.h3AllowedLocked()
}

func (self *proxySlotUdp) h3AllowedLocked() bool {
	return self.h3Selected && !self.closed && self.ctx != nil && self.ctx.Err() == nil &&
		self.mode == proxySlotUdpEnabled && self.verdict == proxyUDPOK
}

func (self *proxySlotUdp) h3ChangeChannel() <-chan struct{} {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.h3Changed == nil {
		self.h3Changed = make(chan struct{})
	}
	return self.h3Changed
}

func (self *proxySlotUdp) notifyH3ChangeLocked() {
	if self.h3Changed != nil {
		close(self.h3Changed)
		self.h3Changed = nil
	}
}

func (self *proxySlotUdp) revokeH3Locked() []*slotUdpEndpoint {
	revoked := make([]*slotUdpEndpoint, 0, len(self.h3Endpoints))
	for endpoint := range self.h3Endpoints {
		revoked = append(revoked, endpoint)
		delete(self.endpoints, endpoint)
	}
	clear(self.h3Endpoints)
	return revoked
}

func (self *proxySlotUdp) setH3Selected(selected bool) {
	self.stateLock.Lock()
	if selected == self.h3Selected {
		self.stateLock.Unlock()
		return
	}
	self.h3Selected = selected
	self.notifyH3ChangeLocked()
	var revoked []*slotUdpEndpoint
	if !selected {
		revoked = self.revokeH3Locked()
	}
	self.stateLock.Unlock()
	for _, endpoint := range revoked {
		endpoint.Close()
	}
}

func (self *proxySlotUdp) logH3Refusal(reason string) {
	self.stateLock.Lock()
	now := time.Now()
	log := now.Sub(self.h3LastRefusal) >= time.Minute
	if log {
		self.h3LastRefusal = now
	}
	self.stateLock.Unlock()
	if log {
		tlog("[h3] proxy[%d] refused: %s\n", self.proxySettings.Index, reason)
	}
}

// openPacketConn is the slot's packet endpoint: an unconnected udp endpoint
// through the proxy's relay, else the refusal. While the check is unknown it is
// carried optimistically up to the cap; once the circuit opens it is refused.
// Nothing is dialed here; the endpoint sets its association up on first use.
func (self *proxySlotUdp) openPacketConn(ctx context.Context) (net.PacketConn, error) {
	packetConn, _, err := self.admit(ctx)
	return packetConn, err
}

// admit is openPacketConn that also returns the verdict of the same locked
// decision that refused or admitted the endpoint, so a refusal is named for
// the state that caused it and not for an earlier read.
func (self *proxySlotUdp) admit(ctx context.Context) (net.PacketConn, proxyUDPStatus, error) {
	return self.admitEndpoint(ctx, false)
}

func (self *proxySlotUdp) admitEndpoint(ctx context.Context, h3 bool) (net.PacketConn, proxyUDPStatus, error) {
	self.stateLock.Lock()
	verdict := self.verdict
	if self.closed || self.ctx.Err() != nil {
		self.stateLock.Unlock()
		return nil, verdict, errProxySlotUdpTcpOnly
	}
	if h3 && !self.h3AllowedLocked() {
		self.stateLock.Unlock()
		return nil, verdict, errProxySlotUdpTcpOnly
	}
	mode := self.mode
	setupTimeout := time.Duration(0)
	switch mode {
	case proxySlotUdpTcpOnly:
		self.stateLock.Unlock()
		return nil, verdict, errProxySlotUdpTcpOnly
	case proxySlotUdpOptimistic:
		if cap := self.settings.OptimisticFlowCap; 0 < cap && cap <= len(self.unproven) {
			self.stateLock.Unlock()
			return nil, verdict, errProxySlotUdpOptimisticCap
		}
		setupTimeout = self.settings.OptimisticSetupTimeout
	}
	var endpoint *slotUdpEndpoint
	endpoint = newSlotUdpEndpoint(ctx, self.proxySettings, setupTimeout, self.endpointFailed, func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.endpoints, endpoint)
		delete(self.unproven, endpoint)
		delete(self.h3Endpoints, endpoint)
	})
	// the slot ending ends every endpoint it handed out
	endpoint.holdUntil(self.ctx)
	self.endpoints[endpoint] = true
	if h3 {
		self.h3Endpoints[endpoint] = true
	}
	if mode == proxySlotUdpOptimistic {
		self.unproven[endpoint] = true
	}
	self.stateLock.Unlock()
	return endpoint, verdict, nil
}

// packetConnFactory is the slot's packet endpoint as the provider carrier's
// H3PacketConnFactory: one unconnected endpoint per carrier dial.
func (self *proxySlotUdp) packetConnFactory() func(context.Context) (net.PacketConn, error) {
	return func(ctx context.Context) (net.PacketConn, error) {
		endpoint, _, err := self.admitEndpoint(ctx, true)
		return endpoint, err
	}
}

// dialUdp is the slot's datagram dial: an endpoint through the proxy's relay
// connected to one destination, or the refusal. It is the PacketDial seam of
// the slot's provider dial settings.
func (self *proxySlotUdp) dialUdp(ctx context.Context, network string, addr string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	destination, err := proxiedUdpDestination(network, addr)
	if err != nil {
		return nil, err
	}
	// an ipv6 destination goes through this proxy only when its measured result
	// says the relay carries ipv6 datagrams. Nothing is probed here: the sweep
	// fills the result, and an unknown or missing one refuses at once
	if destination.IP.To4() == nil && !self.store.ipv6UDPAllowed(self.proxySettings.Key(), time.Now()) {
		proxiedUdpRefusals.note(self.proxySettings, proxiedUdpRefusalIpv6)
		return nil, errProxiedUdpIpv6Refused
	}
	packetConn, verdict, err := self.admit(ctx)
	if err != nil {
		if errors.Is(err, errProxySlotUdpOptimisticCap) {
			// a proxy with no answer yet and its cap full: refused, never queued
			return nil, err
		}
		self.noteRefusal(verdict)
		return nil, self.refusalError(verdict, err)
	}
	return &proxiedUdpConn{
		relayed:     packetConn,
		destination: destination,
		onReply: func() {
			self.store.noteFlowReply(self.proxySettings.Key(), time.Now())
		},
	}, nil
}

// refusalError names why the slot refused a flow, in the terms the refusal
// counts and the log lines use.
func (self *proxySlotUdp) refusalError(verdict proxyUDPStatus, err error) error {
	if errors.Is(err, errProxySlotUdpOptimisticCap) {
		return err
	}
	switch verdict {
	case proxyUDPNoRelay:
		return errProxiedUdpNoRelay
	case proxyUDPExitMismatch:
		return errProxiedUdpExitMismatch
	}
	return errProxySlotUdpTcpOnly
}

func (self *proxySlotUdp) noteRefusal(verdict proxyUDPStatus) {
	switch verdict {
	case proxyUDPNoRelay:
		proxiedUdpRefusals.note(self.proxySettings, proxiedUdpRefusalNoRelay)
	case proxyUDPExitMismatch:
		proxiedUdpRefusals.note(self.proxySettings, proxiedUdpRefusalExitMismatch)
	}
}

// One of the slot's associations failed to set up or dropped: the circuit
// opens at once, with every association closed, and the run loop checks again.
func (self *proxySlotUdp) endpointFailed(failed *slotUdpEndpoint, cause error) {
	// the failure is published with the opening, under the lock, so a check
	// that passes in between cannot close the circuit and leave the event
	// behind: setEnabled either runs before the opening or answers it
	self.stateLock.Lock()
	endpoints := self.openCircuitLocked(failed, cause, nil)
	if endpoints != nil {
		select {
		case self.failures <- cause:
		default:
		}
	}
	self.stateLock.Unlock()
	if endpoints == nil {
		return
	}
	proxiedUdpRefusals.note(self.proxySettings, proxiedUdpRefusalAssociation)
	for _, endpoint := range endpoints {
		endpoint.Close()
	}
}

// setTcpOnly opens the circuit, returning its endpoints to close, or nil when
// it was already open. A failure reported by an endpoint the slot no longer
// holds is stale: that association was closed by an earlier opening, so it
// says nothing about the circuit now. failed is nil for a failed check.
func (self *proxySlotUdp) setTcpOnly(failed *slotUdpEndpoint, cause error) []*slotUdpEndpoint {
	return self.openCircuit(failed, cause, nil)
}

// openCircuit is setTcpOnly that can publish the check's verdict with the
// mode, in one step, so a flow never sees tcp-only with the old verdict.
func (self *proxySlotUdp) openCircuit(failed *slotUdpEndpoint, cause error, verdict *proxyUDPStatus) []*slotUdpEndpoint {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.openCircuitLocked(failed, cause, verdict)
}

// openCircuitLocked is openCircuit for a caller that holds stateLock.
func (self *proxySlotUdp) openCircuitLocked(failed *slotUdpEndpoint, cause error, verdict *proxyUDPStatus) []*slotUdpEndpoint {
	if failed != nil && !self.endpoints[failed] {
		return nil
	}
	if verdict != nil {
		self.verdict = *verdict
	}
	if cause != nil {
		self.lastCause = cause
	}
	if self.mode == proxySlotUdpTcpOnly {
		return nil
	}
	self.mode = proxySlotUdpTcpOnly
	self.notifyH3ChangeLocked()
	endpoints := make([]*slotUdpEndpoint, 0, len(self.endpoints))
	for endpoint := range self.endpoints {
		endpoints = append(endpoints, endpoint)
	}
	clear(self.endpoints)
	clear(self.unproven)
	clear(self.h3Endpoints)
	return endpoints
}

// setEnabled publishes a passing check, reporting whether the mode changed. A
// failure recorded while the slot was optimistic is answered by this pass, so it
// is dropped: reporting it afterwards would tell the operator tcp only while the
// slot carries udp, and would spend a ladder step on a failure that is already
// history. The drain runs under the lock, so a failure that lands after this
// pass is still delivered.
func (self *proxySlotUdp) setEnabled(verdict proxyUDPStatus) bool {
	self.stateLock.Lock()
	wasH3Allowed := self.h3AllowedLocked()
	for {
		select {
		case <-self.failures:
			continue
		default:
		}
		break
	}
	self.verdict = verdict
	// every flow carried so far is proven by the check
	clear(self.unproven)
	changed := self.mode != proxySlotUdpEnabled
	self.mode = proxySlotUdpEnabled
	var revoked []*slotUdpEndpoint
	if allowed := self.h3AllowedLocked(); allowed != wasH3Allowed {
		self.notifyH3ChangeLocked()
		if !allowed {
			revoked = self.revokeH3Locked()
		}
	}
	self.stateLock.Unlock()
	for _, endpoint := range revoked {
		endpoint.Close()
	}
	return changed
}

// run checks the proxy from slot start, carries udp while a check passes, and
// checks again on the backoff after a failure.
func (self *proxySlotUdp) run() {
	defer close(self.done)
	backoff := newProxySlotUdpBackoff(self.settings)

	// applyVerdict is what a check's answer means for the slot. retry is the
	// ladder step a failure already took, for the report and the wait alike: a
	// second step here would log 10 s and wait 20 s.
	applyVerdict := func(result proxyUDPResult, retry time.Duration) {
		if proxyUDPAllowsUdp(result.Status) {
			changed := self.setEnabled(result.Status)
			if changed {
				self.notify(proxySlotUdpEnabled, nil, 0)
			}
			return
		}
		// a failed check opens the circuit, and every association it carried
		// goes with it
		// a verdict restored from the persisted state carries no error
		cause := result.Err
		if cause == nil {
			cause = errProxySlotUdpTcpOnly
		}
		verdict := result.Status
		for _, endpoint := range self.openCircuit(nil, cause, &verdict) {
			endpoint.Close()
		}
		self.notify(proxySlotUdpTcpOnly, cause, retry)
	}

	// the first check starts at slot start, spread across the fleet
	if firstProbeWait := self.settings.jitter(self.settings.FirstProbeJitter); 0 < firstProbeWait {
		if !self.sleep(firstProbeWait) {
			return
		}
	}
	// the first check may answer from the store's own window; every retry after
	// a failure asks the proxy again
	force := false
	for {
		// the check runs in this goroutine, never in a flow's
		checkCtx := self.ctx
		// a failure already waiting means the relay failed after the last
		// answer the store holds, so a cached pass must not stand
		if force || len(self.failures) > 0 {
			checkCtx = withForceCheck(self.ctx)
		}
		force = true
		result := self.store.Check(checkCtx, self.proxySettings, self.settings.now())
		if self.ctx.Err() != nil {
			return
		}
		if !proxyUDPAllowsUdp(result.Status) {
			// one ladder step per failure, for both the report and the wait
			retry := backoff.next(socks5UdpRefusalHolds(result.Err))
			applyVerdict(result, retry)
			// the circuit is open: wait out this failure's ladder step
			if !self.sleep(retry) {
				return
			}
			continue
		}
		applyVerdict(result, 0)
		// udp is carried: wait for the slot to end, an association to fail, or
		// the verdict to age out and want a fresh check
		if !self.carry(backoff) {
			return
		}
	}
}

// carry waits while the slot carries udp. It reports false when the slot ends,
// and true when the run loop should check the proxy again: the passing verdict
// aged out at the store's TTL, or an association failed and its ladder step is
// waited out.
func (self *proxySlotUdp) carry(backoff *proxySlotUdpBackoff) bool {
	// a passing verdict holds for the store's lazy reuse window. Checking again
	// when it would be stale demotes a proxy that keeps its control connections
	// up but stops relaying datagrams, instead of carrying into nothing for the
	// life of the slot
	carriedAt := self.settings.now()
	recheck := self.settings.after(self.settings.jitter(self.settings.RecheckTimeout))
	select {
	case <-self.ctx.Done():
		return false
	case <-recheck:
		// the slot carried udp until the check came due: a stable stretch
		// ends the old ladder here, so a probe that fails now or a drop soon
		// after starts from the short step
		if self.settings.StableTimeout <= self.settings.now().Sub(carriedAt) {
			backoff.reset()
		}
		return true
	case cause := <-self.failures:
		// endpointFailed opened the circuit. The ladder goes back to the short
		// end only after the slot carried udp for a stable stretch: otherwise a
		// proxy that reaps an association every minute passes the re-check and
		// retries at the short step forever
		if self.settings.StableTimeout <= self.settings.now().Sub(carriedAt) {
			backoff.reset()
		}
		timeout := backoff.next(socks5UdpRefusalHolds(cause))
		self.notify(proxySlotUdpTcpOnly, cause, timeout)
		return self.sleep(timeout)
	}
}

// sleep waits out a duration, and reports false when the slot ends first.
func (self *proxySlotUdp) sleep(timeout time.Duration) bool {
	if timeout <= 0 {
		<-self.ctx.Done()
		return false
	}
	select {
	case <-self.ctx.Done():
		return false
	case <-self.settings.after(timeout):
		return true
	}
}

func (self *proxySlotUdp) notify(mode proxySlotUdpMode, cause error, retry time.Duration) {
	if self.report != nil {
		self.report(mode, cause, retry)
	}
}

// close ends the check and every association of the slot, and refuses the
// endpoint from now on.
func (self *proxySlotUdp) close() {
	forgetH3Slot(self)
	self.cancel()
	<-self.done
	endpoints := func() []*slotUdpEndpoint {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.closed = true
		self.notifyH3ChangeLocked()
		endpoints := make([]*slotUdpEndpoint, 0, len(self.endpoints))
		for endpoint := range self.endpoints {
			endpoints = append(endpoints, endpoint)
		}
		clear(self.endpoints)
		clear(self.unproven)
		clear(self.h3Endpoints)
		return endpoints
	}()
	for _, endpoint := range endpoints {
		endpoint.Close()
	}
}

// proxyUDPAllowsUdp is whether a verdict lets a slot carry udp: a relay that
// works and exits where tcp does (ok), or one that works but whose tcp exit
// could not be learned (unknown, which is still the proxy's own address).
func proxyUDPAllowsUdp(status proxyUDPStatus) bool {
	return status == proxyUDPOK || status == proxyUDPUnknown
}

// slotUdpEndpoint is one flow's udp endpoint through the slot's proxy. Its
// socks5 association is set up on the first read or write, so opening it never
// contacts the proxy; an endpoint closed unused never reaches it. It lives on
// the owner's dial context, and its association lives exactly as long as its
// control connection.
type slotUdpEndpoint struct {
	ctx           context.Context
	proxySettings *connect.ProxySettings
	// the bound of the association's setup; 0 uses proxiedUdpRelayDialTimeout
	setupTimeout time.Duration
	// told once when the association fails to set up or drops, not when the
	// endpoint is closed on purpose; nil for none
	onFailure func(*slotUdpEndpoint, error)
	// told once when the endpoint closes, for any reason; nil for none
	onClose func()

	setupOnce  sync.Once
	packetConn net.PacketConn
	setupErr   error

	stateLock     sync.Mutex
	closed        bool
	readDeadline  time.Time
	writeDeadline time.Time

	closeOnce sync.Once
	// cancels a setup that is still dialing, so closing the endpoint ends it
	// at once; nil outside a setup
	cancelSetup context.CancelFunc
	// withdraws the close that the slot ending starts, so a closed endpoint is
	// not held by the slot's context; nil until it is set
	stopContextClose func() bool
}

func newSlotUdpEndpoint(ctx context.Context, proxySettings *connect.ProxySettings, setupTimeout time.Duration, onFailure func(*slotUdpEndpoint, error), onClose func()) *slotUdpEndpoint {
	if setupTimeout <= 0 {
		setupTimeout = proxiedUdpRelayDialTimeout
	}
	return &slotUdpEndpoint{
		ctx:           ctx,
		proxySettings: proxySettings,
		setupTimeout:  setupTimeout,
		onFailure:     onFailure,
		onClose:       onClose,
	}
}

// setup opens the association on first use and returns it, or the error it
// failed with.
func (self *slotUdpEndpoint) setup() (net.PacketConn, error) {
	self.setupOnce.Do(func() {
		self.stateLock.Lock()
		closed := self.closed
		self.stateLock.Unlock()
		if closed {
			self.setupErr = net.ErrClosed
			return
		}
		// the association's connect and handshake are bounded, as the stream
		// path bounds its proxy dials
		ctx, cancel := context.WithTimeout(self.ctx, self.setupTimeout)
		defer cancel()
		self.stateLock.Lock()
		if self.closed {
			self.stateLock.Unlock()
			self.setupErr = net.ErrClosed
			return
		}
		self.cancelSetup = cancel
		self.stateLock.Unlock()
		packetConn, err := dialSocks5UDPNotify(
			ctx,
			self.proxySettings.Network,
			self.proxySettings.Address,
			self.proxySettings.Auth,
			self.fail,
		)
		if err != nil {
			self.stateLock.Lock()
			closed := self.closed
			self.stateLock.Unlock()
			if closed {
				// the endpoint closed during the dial: not the proxy's failure
				self.setupErr = net.ErrClosed
				return
			}
			// the raw error carries the address the dialer was given, which a
			// malformed proxy entry can make the userinfo-bearing text itself
			self.setupErr = proxiedUdpRelayDialError(self.proxySettings, err)
			self.fail(self.setupErr)
			return
		}
		// the endpoint may have been closed while the association was being set
		// up: publish under the lock, and close the new association instead of
		// keeping one nothing can ever close. Its control connection, its socket
		// and its watcher would otherwise live on the proxy until it dropped them
		self.stateLock.Lock()
		if self.closed {
			self.stateLock.Unlock()
			packetConn.Close()
			self.setupErr = net.ErrClosed
			return
		}
		self.packetConn = packetConn
		// the deadlines set while the association was being set up, read under
		// the same lock so a later SetDeadline cannot be overtaken
		if !self.readDeadline.IsZero() {
			packetConn.SetReadDeadline(self.readDeadline)
		}
		if !self.writeDeadline.IsZero() {
			packetConn.SetWriteDeadline(self.writeDeadline)
		}
		self.stateLock.Unlock()
	})
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.packetConn, self.setupErr
}

// fail tells the slot the association failed or dropped, unless the endpoint
// was closed on purpose or its slot ended.
func (self *slotUdpEndpoint) fail(err error) {
	self.stateLock.Lock()
	closed := self.closed
	self.stateLock.Unlock()
	if closed || self.ctx.Err() != nil || self.onFailure == nil {
		return
	}
	self.onFailure(self, err)
}

func (self *slotUdpEndpoint) ReadFrom(p []byte) (int, net.Addr, error) {
	packetConn, err := self.setup()
	if err != nil {
		return 0, nil, err
	}
	return packetConn.ReadFrom(p)
}

func (self *slotUdpEndpoint) WriteTo(p []byte, addr net.Addr) (int, error) {
	packetConn, err := self.setup()
	if err != nil {
		return 0, err
	}
	return packetConn.WriteTo(p, addr)
}

// holdUntil closes the endpoint when ctx ends. The stop function is kept under
// the endpoint's lock, the lock Close reads it with.
func (self *slotUdpEndpoint) holdUntil(ctx context.Context) {
	stop := context.AfterFunc(ctx, func() {
		self.Close()
	})
	self.stateLock.Lock()
	if self.closed {
		self.stateLock.Unlock()
		stop()
		return
	}
	self.stopContextClose = stop
	self.stateLock.Unlock()
}

func (self *slotUdpEndpoint) Close() error {
	self.closeOnce.Do(func() {
		self.stateLock.Lock()
		self.closed = true
		packetConn := self.packetConn
		stopContextClose := self.stopContextClose
		self.stopContextClose = nil
		cancelSetup := self.cancelSetup
		self.cancelSetup = nil
		self.stateLock.Unlock()
		if stopContextClose != nil {
			stopContextClose()
		}
		if cancelSetup != nil {
			cancelSetup()
		}
		if packetConn != nil {
			packetConn.Close()
		}
		if self.onClose != nil {
			self.onClose()
		}
	})
	return nil
}

// LocalAddr is the relay socket's address, or an unspecified one before the
// association is up.
func (self *slotUdpEndpoint) LocalAddr() net.Addr {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.packetConn == nil {
		return &net.UDPAddr{}
	}
	return self.packetConn.LocalAddr()
}

func (self *slotUdpEndpoint) SetDeadline(t time.Time) error {
	if err := self.SetReadDeadline(t); err != nil {
		return err
	}
	return self.SetWriteDeadline(t)
}

func (self *slotUdpEndpoint) SetReadDeadline(t time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return net.ErrClosed
	}
	self.readDeadline = t
	if self.packetConn != nil {
		return self.packetConn.SetReadDeadline(t)
	}
	return nil
}

func (self *slotUdpEndpoint) SetWriteDeadline(t time.Time) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return net.ErrClosed
	}
	self.writeDeadline = t
	if self.packetConn != nil {
		return self.packetConn.SetWriteDeadline(t)
	}
	return nil
}

// proxySlotUdpLogCause is the part of a failure the operator log may carry.
// A raw dial error can quote the proxy address, so only the slot's own
// reasons and the SOCKS5 replies are written as they are, and every other
// error is written as its failure class. The raw error still picks the retry
// ladder.
func proxySlotUdpLogCause(cause error) string {
	var replyErr *socks5ReplyError
	switch {
	case cause == nil:
		return "unknown"
	case errors.Is(cause, errProxySlotUdpTcpOnly), errors.Is(cause, errProxySlotUdpOptimisticCap), errors.Is(cause, errSocks5NoAcceptableMethod):
		return cause.Error()
	case errors.As(cause, &replyErr):
		return replyErr.Error()
	default:
		return proxyUDPFailureClass(cause)
	}
}

// reportProxySlotUdp tells the person running the provider what a proxy slot
// carries now. The proxy's address names the slot; its credentials are never
// written.
func reportProxySlotUdp(proxySettings *connect.ProxySettings, mode proxySlotUdpMode, cause error, retry time.Duration) {
	switch mode {
	case proxySlotUdpEnabled:
		tlog("[proxy][udp] %s udp goes through the proxy (SOCKS5 UDP ASSOCIATE)\n", udpProxyIdentity(proxySettings))
	case proxySlotUdpTcpOnly:
		next := "the proxy is checked again"
		if 0 < retry {
			next = fmt.Sprintf("the proxy is checked again in %s", retry)
		}
		tlog("[proxy][udp] %s tcp only, no udp: %s (%s)\n", udpProxyIdentity(proxySettings), proxySlotUdpLogCause(cause), next)
	}
}
