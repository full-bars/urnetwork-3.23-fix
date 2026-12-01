package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
)

// The scan runs checks through the same store as the background sweep. These
// context values let it borrow a larger socket pool and force a measurement
// without changing the stored TTLs or IPv6 intervals the sweep relies on.

type proxyScanSlotsKey struct{}
type proxyForceCheckKey struct{}

func withScanSlots(ctx context.Context, slots chan struct{}) context.Context {
	return context.WithValue(ctx, proxyScanSlotsKey{}, slots)
}

func scanSlotsFromContext(ctx context.Context) chan struct{} {
	slots, _ := ctx.Value(proxyScanSlotsKey{}).(chan struct{})
	return slots
}

func withForceCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, proxyForceCheckKey{}, true)
}

func forceCheckFromContext(ctx context.Context) bool {
	force, _ := ctx.Value(proxyForceCheckKey{}).(bool)
	return force
}

// proxyScanStages names the halves of the scan an invocation runs. Each switch
// from the control socket gates its own half, and a resumed generation carries
// only the stages an identity is still missing.
type proxyScanStages struct {
	UDP  bool
	IPv6 bool
}

type proxyScanStagesKey struct{}
type proxyScanIncompleteKey struct{}

func markScanIncomplete(ctx context.Context) {
	if incomplete, ok := ctx.Value(proxyScanIncompleteKey{}).(*bool); ok {
		*incomplete = true
	}
}

func withScanStages(ctx context.Context, stages proxyScanStages) context.Context {
	return context.WithValue(ctx, proxyScanStagesKey{}, stages)
}

// scanStagesFromContext reports the stages of the scan that runs this check. The
// bool is false for a check the background sweep or a flow starts, which runs
// the stages its own paths decide.
func scanStagesFromContext(ctx context.Context) (proxyScanStages, bool) {
	stages, ok := ctx.Value(proxyScanStagesKey{}).(proxyScanStages)
	return stages, ok
}

// slotsForCheck returns the scan's own pool when the check came from a scan.
// The global pool stays in charge of every other check.
func (self *proxyUDPCheckStore) slotsForCheck(ctx context.Context) chan struct{} {
	if slots := scanSlotsFromContext(ctx); slots != nil {
		return slots
	}
	return self.slots
}

const (
	proxyScanWorkers      = 16
	proxyScanMinWall      = 15 * time.Minute
	proxyScanMaxWall      = 6 * time.Hour
	proxyScanPauseStep    = 30 * time.Second
	proxyScanPauseLimit   = 10 * time.Minute
	proxyDirectProbeLimit = 4 * udpCheckOverallLimit
)

// SnapshotProxyScan is the operator-visible state of a one-shot scan.
type SnapshotProxyScan struct {
	Running bool      `json:"running"`
	Started time.Time `json:"started,omitempty"`
	Checked int       `json:"checked"`
	Total   int       `json:"total"`
	Reason  string    `json:"reason,omitempty"`
}

type proxyScanCandidate struct {
	udpProbeCandidate
	settings *connect.ProxySettings
	// stages is what this identity still needs in this generation.
	stages proxyScanStages
}

type scanDeadlineTimer interface {
	Stop() bool
	Reset(time.Duration) bool
}

type proxyScanConfig struct {
	Workers     int
	InitialWall time.Duration
	MaxWall     time.Duration
	Pressure    func() float64
	PauseStep   time.Duration
	PauseLimit  time.Duration
	Wait        func(context.Context, time.Duration) error
	Check       func(context.Context, *connect.ProxySettings, time.Time) proxyUDPResult
	OnProgress  func(checked int)
	Now         func() time.Time
	AfterFunc   func(time.Duration, func()) scanDeadlineTimer
}

// scanEntryState is the part of an entry that candidate selection reads. The
// store copies it under its lock, so the scan never reads a field while a
// check publishes a new value into the same entry.
type scanEntryState struct {
	udpAt  time.Time
	ipv6At time.Time
}

// scanCandidates selects the identities that still need a stage, and which
// stages each one needs. A stage that finished in this generation is dropped, so
// a resumed scan measures only what the last invocation did not finish. Flow
// replies update at without finishing a stage, so only the stage stamps count.
func scanCandidates(now time.Time, start time.Time, stages proxyScanStages, online []*connect.ProxySettings, lookup func(string) (scanEntryState, bool)) []proxyScanCandidate {
	seen := make(map[string]bool, len(online))
	out := make([]proxyScanCandidate, 0, len(online))
	for _, settings := range online {
		if settings == nil {
			continue
		}
		key := settings.Key()
		if seen[key] {
			continue
		}
		seen[key] = true
		needed := stages
		if state, ok := lookup(key); ok {
			if !state.udpAt.IsZero() && !state.udpAt.Before(start) && (now.IsZero() || !state.udpAt.After(now)) {
				needed.UDP = false
			}
			if !state.ipv6At.IsZero() && !state.ipv6At.Before(start) && (now.IsZero() || !state.ipv6At.After(now)) {
				needed.IPv6 = false
			}
		}
		if !needed.UDP && !needed.IPv6 {
			continue
		}
		out = append(out, proxyScanCandidate{udpProbeCandidate: udpProbeCandidate{key: key, online: true}, settings: settings, stages: needed})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

func clampDuration(d, low, high time.Duration) time.Duration {
	if d < low {
		return low
	}
	if d > high {
		return high
	}
	return d
}

func scanInitialDeadline(remaining, workers int) time.Duration {
	if workers <= 0 {
		workers = 1
	}
	d := time.Duration(remaining/workers) * 2 * udpCheckOverallLimit
	return clampDuration(d, proxyScanMinWall, proxyScanMaxWall)
}

func scanMedianDuration(samples []time.Duration) time.Duration {
	if len(samples) == 0 {
		return udpCheckOverallLimit
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	return samples[len(samples)/2]
}

func scanRemainingDeadline(elapsed time.Duration, remaining, workers int, median time.Duration) time.Duration {
	if workers <= 0 {
		workers = 1
	}
	estimate := elapsed + time.Duration(remaining/workers)*2*median
	if estimate < elapsed+5*time.Minute {
		estimate = elapsed + 5*time.Minute
	}
	return clampDuration(estimate, elapsed+5*time.Minute, proxyScanMaxWall)
}

type proxyScanCompletion struct {
	duration   time.Duration
	incomplete bool
}

// runProxyScanWith is the scan engine. The injected hooks keep its deadline and
// pressure behavior testable without real proxies or provider state.
func runProxyScanWith(ctx context.Context, candidates []proxyScanCandidate, now time.Time, cfg proxyScanConfig) SnapshotProxyScan {
	status := SnapshotProxyScan{Running: true, Started: now.Round(0), Total: len(candidates)}
	if ctx.Err() != nil {
		status.Running = false
		if errors.Is(ctx.Err(), context.Canceled) {
			status.Reason = "cancelled"
		} else {
			status.Reason = "deadline"
		}
		return status
	}
	workers := cfg.Workers
	if workers <= 0 {
		workers = 1
	}
	maxWall := proxyScanMaxWall
	if cfg.MaxWall > 0 && cfg.MaxWall < maxWall {
		maxWall = cfg.MaxWall
	}
	wall := cfg.InitialWall
	if wall <= 0 {
		wall = scanInitialDeadline(len(candidates), workers)
	}
	if wall > maxWall {
		wall = maxWall
	}
	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	check := cfg.Check
	if check == nil {
		check = func(context.Context, *connect.ProxySettings, time.Time) proxyUDPResult {
			return proxyUDPResult{Status: proxyUDPUnknown}
		}
	}
	pressure := cfg.Pressure
	if pressure == nil {
		pressure = func() float64 { return 0 }
	}
	pauseStep := cfg.PauseStep
	if pauseStep <= 0 {
		pauseStep = proxyScanPauseStep
	}
	pauseLimit := cfg.PauseLimit
	if pauseLimit <= 0 {
		pauseLimit = proxyScanPauseLimit
	}
	wait := cfg.Wait
	if wait == nil {
		wait = func(ctx context.Context, d time.Duration) error {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-timer.C:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	afterFunc := cfg.AfterFunc
	if afterFunc == nil {
		afterFunc = func(d time.Duration, f func()) scanDeadlineTimer {
			return time.AfterFunc(d, f)
		}
	}

	jobs := make(chan proxyScanCandidate)
	done := make(chan proxyScanCompletion, len(candidates))
	var wg sync.WaitGroup
	var panicked atomic.Bool
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A probe panic in a worker would otherwise bring down the
			// whole provider. Cancel the scan and let the caller finish
			// with the generation still incomplete.
			defer func() {
				if recovered := recover(); recovered != nil {
					panicked.Store(true)
					tlog("🔍 [proxy][scan] recovered from check panic: %v\n", recovered)
					cancel()
				}
			}()
			for candidate := range jobs {
				if scanCtx.Err() != nil {
					return
				}
				// The check stamps its result with the time it receives, and a
				// candidate can wait a long time for a worker. Passing the scan
				// start would grant the cached TCP exit extra reuse and backdate
				// the result.
				started := nowFn()
				incomplete := false
				checkCtx := context.WithValue(withScanStages(scanCtx, candidate.stages), proxyScanIncompleteKey{}, &incomplete)
				check(checkCtx, candidate.settings, started)
				if scanCtx.Err() != nil {
					return
				}
				done <- proxyScanCompletion{duration: nowFn().Sub(started), incomplete: incomplete}
			}
		}()
	}

	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() { cancel(); close(jobs); wg.Wait() })
	}
	defer shutdown()

	reasonForStop := func() string {
		if errors.Is(ctx.Err(), context.Canceled) {
			return "cancelled"
		}
		return "deadline"
	}
	next, checked := 0, 0
	incomplete := false
	durations := make([]time.Duration, 0, len(candidates))
	runStart := nowFn()
	timer := afterFunc(wall, cancel)
	defer timer.Stop()
	var pauseStarted time.Time
	var pauseCh chan error
	var pauseCancel context.CancelFunc
	stopPause := func() {
		if pauseCancel != nil {
			pauseCancel()
			pauseCancel = nil
		}
		pauseCh = nil
	}
	defer stopPause()
loop:
	for next < len(candidates) || checked < len(candidates) {
		paused := next < len(candidates) && pressure() >= udpProbeSkipPressure
		if paused {
			if pauseStarted.IsZero() {
				pauseStarted = nowFn()
			}
			if nowFn().Sub(pauseStarted) >= pauseLimit {
				status.Reason = "deferred"
				break loop
			}
			if pauseCh == nil {
				waitCtx, cancelWait := context.WithCancel(scanCtx)
				pauseCancel = cancelWait
				ch := make(chan error, 1)
				pauseCh = ch
				go func() {
					defer func() {
						if recovered := recover(); recovered != nil {
							panicked.Store(true)
							tlog("🔍 [proxy][scan] recovered from pause panic: %v\n", recovered)
							ch <- errors.New("scan pause panicked")
							cancel()
						}
					}()
					ch <- wait(waitCtx, pauseStep)
				}()
			}
		} else {
			pauseStarted = time.Time{}
			stopPause()
		}
		var send chan proxyScanCandidate
		var nextCandidate proxyScanCandidate
		if !paused && next < len(candidates) {
			send = jobs
			nextCandidate = candidates[next]
		}
		select {
		case send <- nextCandidate:
			next++
		case err := <-pauseCh:
			stopPause()
			if err != nil {
				status.Reason = reasonForStop()
				break loop
			}
		case completion := <-done:
			checked++
			incomplete = incomplete || completion.incomplete
			durations = append(durations, completion.duration)
			if cfg.OnProgress != nil {
				cfg.OnProgress(checked)
			}
			if checked%100 == 0 && checked < len(candidates) {
				elapsed := nowFn().Sub(runStart)
				remaining := scanRemainingDeadline(elapsed, len(candidates)-checked, workers, scanMedianDuration(durations))
				if maxWall > 0 && remaining > maxWall {
					remaining = maxWall
				}
				delay := remaining - elapsed
				if delay <= 0 {
					cancel()
				} else if timer.Stop() {
					timer.Reset(delay)
				}
			}
		case <-scanCtx.Done():
			status.Reason = reasonForStop()
			break loop
		}
	}

	shutdown()
	close(done)
	for completion := range done {
		checked++
		incomplete = incomplete || completion.incomplete
		durations = append(durations, completion.duration)
		if cfg.OnProgress != nil {
			cfg.OnProgress(checked)
		}
	}
	status.Checked = checked
	status.Running = false
	if panicked.Load() {
		status.Reason = "panic"
	} else if status.Reason == "" {
		if checked >= len(candidates) && !incomplete {
			status.Reason = "complete"
		} else {
			status.Reason = "partial"
		}
	}
	return status
}

type proxyScanRunner struct {
	mu      sync.Mutex
	running bool
	status  SnapshotProxyScan
	cancel  context.CancelFunc
	done    chan struct{}
}

var (
	globalProxyScanRunner = &proxyScanRunner{}
	scanOnlineSettingsFn  = scanOnlineSettings
	scanCheckFn           = func(ctx context.Context, settings *connect.ProxySettings, now time.Time) proxyUDPResult {
		return globalProxyUDPCheck.Check(ctx, settings, now)
	}
	probeDirectFn        = probeDirectCapability
	directProbeDialLimit = udpCheckOverallLimit
	proxyScanBudget      = proxyScanMaxWall
	proxyDirectLimit     = proxyDirectProbeLimit
	// nativeUDPDialFn resolves and connects the STUN socket. It takes the probe
	// context so a stalled name lookup ends with the probe.
	nativeUDPDialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, addr)
	}
	nativeTCPExitDialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, addr)
	}
	nativeIPv6DialFn = func(ctx context.Context, addr string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "tcp6", addr)
	}
)

func (self *proxyScanRunner) claim(cancel context.CancelFunc, done chan struct{}) bool {
	self.mu.Lock()
	defer self.mu.Unlock()
	if self.running {
		return false
	}
	self.running = true
	self.status = SnapshotProxyScan{Running: true}
	self.cancel = cancel
	self.done = done
	return true
}

func (self *proxyScanRunner) setStatus(status SnapshotProxyScan) {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.status = status
	self.status.Running = self.running
}

func (self *proxyScanRunner) setChecked(checked int) {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.status.Checked = checked
}

func (self *proxyScanRunner) finish(status SnapshotProxyScan) {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.status = status
	self.status.Running = false
	self.running = false
	self.cancel = nil
	if self.done != nil {
		close(self.done)
		self.done = nil
	}
}

func (self *proxyScanRunner) wait() {
	self.mu.Lock()
	done := self.done
	self.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (self *proxyScanRunner) stopAndWait() {
	self.mu.Lock()
	cancel := self.cancel
	done := self.done
	if cancel != nil {
		cancel()
	}
	self.mu.Unlock()
	if done != nil {
		<-done
	}
}

// proxyScanState is a copy safe for the snapshot and the control socket.
func proxyScanState() SnapshotProxyScan {
	globalProxyScanRunner.mu.Lock()
	defer globalProxyScanRunner.mu.Unlock()
	status := globalProxyScanRunner.status
	status.Running = globalProxyScanRunner.running
	return status
}

// proxyScanControlCooldown keeps a local client from starting back-to-back
// scans and holding the scan slots down. It applies only to control-socket
// requests; callers of startProxyScan use their own scheduling. The clock is
// a seam so tests can advance time without sleeping.
var (
	proxyScanControlCooldown = time.Minute
	proxyScanControlNow      = time.Now
	proxyScanControlMu       sync.Mutex
	lastProxyScanControlAt   time.Time
)

// startProxyScanFromControl is the control-socket entry point: it enforces the
// cooldown and runs the scan under the provider's lifetime context.
func startProxyScanFromControl(state *controlState) (bool, string) {
	if proxyScanState().Running {
		return false, "running"
	}
	now := proxyScanControlNow()
	proxyScanControlMu.Lock()
	if !lastProxyScanControlAt.IsZero() {
		remaining := proxyScanControlCooldown - now.Sub(lastProxyScanControlAt)
		if remaining > 0 {
			proxyScanControlMu.Unlock()
			return false, fmt.Sprintf("proxy scan cooldown, retry in %s", max(time.Second, remaining.Round(time.Second)))
		}
	}
	lastProxyScanControlAt = now
	proxyScanControlMu.Unlock()

	ctx := context.Background()
	if state != nil {
		if lifetime := state.lifetimeContext(); lifetime != nil {
			ctx = lifetime
		}
	}
	started, reason := startProxyScan(ctx)
	if !started && (reason == "disabled" || reason == "running") {
		// No discovery ran for these outcomes.
		proxyScanControlMu.Lock()
		if lastProxyScanControlAt.Equal(now) {
			lastProxyScanControlAt = time.Time{}
		}
		proxyScanControlMu.Unlock()
	}
	return started, reason
}

// scanOnlineSettings collects the trusted paid/file and URL identities that
// are online. Ownership and credentials follow the same rules as the sweep.
// Discovery failures are returned separately so a failed read never marks the
// scan generation complete.
func scanOnlineSettings(now time.Time, start time.Time) ([]*connect.ProxySettings, error) {
	state, err := func() (*ProxyState, error) {
		proxyStateMu.Lock()
		defer proxyStateMu.Unlock()
		return readProxyState()
	}()
	if err != nil {
		return nil, err
	}
	paid, trusted := udpPaidDesiredSet(state)
	if !trusted {
		return nil, errors.New("proxy source unavailable")
	}
	url, urlErr := func() (*ProxyURLState, error) {
		release, err := acquireProxyLock()
		if err != nil {
			return nil, err
		}
		defer release()
		return readProxyURLState()
	}()
	if urlErr != nil {
		return nil, urlErr
	}
	// Snapshot the online set after both potentially blocking reads succeed so
	// a stalled single-flight discovery does not hand callers an outdated set.
	_, _, _, _, _, online, _ := connect.ProxyHealthSnapshotWithIdentities(trimHeldSnapshot())
	byKey := make(map[string]*connect.ProxySettings, len(online))
	for _, key := range online {
		settings := paid[key]
		if settings == nil || settings.Network == "" {
			continue
		}
		copyOf := *settings
		if entry, ok := state.Proxies[key]; ok {
			copyOf.Index = entry.ID
		}
		byKey[key] = &copyOf
	}
	for _, settings := range urlUDPProbeSettings(online, paid, url) {
		copyOf := *settings
		if entry, ok := state.Proxies[copyOf.Key()]; ok {
			copyOf.Index = entry.ID
		}
		if _, exists := byKey[copyOf.Key()]; !exists {
			byKey[copyOf.Key()] = &copyOf
		}
	}
	out := make([]*connect.ProxySettings, 0, len(byKey))
	for _, settings := range byKey {
		out = append(out, settings)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key() < out[j].Key() })
	return out, nil
}

// proxyScanDiscoveryLimit bounds the proxy read a request does before it is
// answered. The client gives the whole request five seconds, so a read that
// stalls must end the request instead of letting the scan start after the
// operator was told it failed.
var proxyScanDiscoveryLimit = 3 * time.Second

type scanDiscoveryCall struct {
	done     chan struct{}
	settings []*connect.ProxySettings
	err      error
}

var (
	scanDiscoveryMu     sync.Mutex
	scanDiscoveryActive *scanDiscoveryCall
)

// scanOnlineSettingsWithin runs discovery and gives up after limit. A read that
// outlives it leaves the request failed and starts no scan. Repeated calls
// while a read is still in flight share that single in-flight read instead of
// queuing additional goroutines behind proxy state locks.
func scanOnlineSettingsWithin(ctx context.Context, now time.Time, start time.Time, limit time.Duration) ([]*connect.ProxySettings, error) {
	scanDiscoveryMu.Lock()
	call := scanDiscoveryActive
	if call == nil {
		call = &scanDiscoveryCall{done: make(chan struct{})}
		scanDiscoveryActive = call
		// read the seam once: the goroutine may outlive the request, and a test that
		// swaps the seam afterwards must not race with it
		discover := scanOnlineSettingsFn
		go func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					call.err = fmt.Errorf("proxy discovery panicked: %v", recovered)
				}
				scanDiscoveryMu.Lock()
				if scanDiscoveryActive == call {
					scanDiscoveryActive = nil
				}
				scanDiscoveryMu.Unlock()
				close(call.done)
			}()
			call.settings, call.err = discover(now, start)
		}()
	}
	scanDiscoveryMu.Unlock()

	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-call.done:
		return call.settings, call.err
	case <-timer.C:
		return nil, errors.New("proxy discovery timed out")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// startProxyScan starts discovery and the bounded scan. It never persists a switch
// and returns immediately after launching the bounded scan goroutine.
func startProxyScan(parent context.Context) (bool, string) {
	runner := globalProxyScanRunner
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	if !runner.claim(cancel, make(chan struct{})) {
		cancel()
		return false, "running"
	}
	stages := proxyScanStages{UDP: udpProbeEnabled(globalControlState), IPv6: proxyIPv6ProbeEnabled(globalControlState)}
	if !stages.UDP && !stages.IPv6 {
		cancel()
		runner.finish(SnapshotProxyScan{Reason: "disabled"})
		return false, "disabled"
	}
	now := time.Now()
	start, _ := globalProxyUDPCheck.scanGeneration(now)
	settings, err := scanOnlineSettingsWithin(ctx, now, start, proxyScanDiscoveryLimit)
	if err != nil {
		cancel()
		runner.finish(SnapshotProxyScan{Started: start, Reason: "error"})
		return false, err.Error()
	}
	if err := ctx.Err(); err != nil {
		cancel()
		runner.finish(SnapshotProxyScan{Started: start, Reason: "error"})
		return false, err.Error()
	}
	candidates := scanCandidates(now, start, stages, settings, globalProxyUDPCheck.scanEntryFor)
	runner.mu.Lock()
	if err := ctx.Err(); err != nil {
		runner.mu.Unlock()
		cancel()
		runner.finish(SnapshotProxyScan{Started: start, Reason: "error"})
		return false, err.Error()
	}
	runner.status = SnapshotProxyScan{Running: true, Started: start, Total: len(candidates)}
	tlog("🔍 [proxy][scan] started: %d proxies, %d workers\n", len(candidates), proxyScanWorkers)

	go func() {
		defer cancel()
		// A panic in the direct probe or in the engine itself must not take
		// down the provider. Finish the runner with a visible reason and
		// leave the generation partial so the next scan can resume it.
		defer func() {
			if recovered := recover(); recovered != nil {
				tlog("🔍 [proxy][scan] recovered from scan panic: %v\n%s\n", recovered, debug.Stack())
				runner.mu.Lock()
				status := runner.status
				runner.mu.Unlock()
				status.Reason = "panic"
				runner.finish(status)
			}
		}()
		budget := proxyScanBudget
		directLimit := proxyDirectLimit
		budgetCtx, budgetCancel := context.WithDeadline(ctx, now.Add(budget))
		defer budgetCancel()
		proxyMaxWall := budget
		if budget > directLimit {
			proxyMaxWall = budget - directLimit
		}
		slots := make(chan struct{}, proxyScanWorkers)
		scanCtx := withScanStages(withForceCheck(withIPv6Sweep(withScanSlots(budgetCtx, slots))), stages)
		cfg := proxyScanConfig{
			Workers:    proxyScanWorkers,
			MaxWall:    proxyMaxWall,
			Pressure:   currentPressure,
			Check:      scanCheckFn,
			OnProgress: runner.setChecked,
		}
		status := runProxyScanWith(scanCtx, candidates, start, cfg)
		var directOutcome directStageOutcome
		directCtx, directCancel := context.WithTimeout(withDirectStageOutcome(withScanStages(budgetCtx, stages), &directOutcome), directLimit)
		directUDP, directIPv6 := probeDirectFn(directCtx)
		directErr := directCtx.Err()
		directCancel()
		// A probe the scan's own deadline or shutdown cut short may have finished
		// only one stage or neither. Keep the stored record for any stage that was
		// disabled or interrupted (even with partial evidence), while still saving
		// a completed stage that legitimately found no answer.
		directParentInterrupted := budgetCtx.Err() != nil || directErr != nil
		udpInterrupted := directParentInterrupted
		ipv6Interrupted := directParentInterrupted
		var saveUDP, saveIPv6 bool
		if directOutcome.tracked {
			udpInterrupted = directOutcome.udpInterrupted
			ipv6Interrupted = directOutcome.ipv6Interrupted
			saveUDP = stages.UDP && !udpInterrupted
			saveIPv6 = stages.IPv6 && !ipv6Interrupted
		} else {
			saveUDP = stages.UDP && (!udpInterrupted || directUDPMeasured(directUDP))
			saveIPv6 = stages.IPv6 && (!ipv6Interrupted || directIPv6Measured(directIPv6))
		}
		directInterrupted := directParentInterrupted || udpInterrupted || ipv6Interrupted
		if saveUDP || saveIPv6 {
			directAt := time.Now()
			if !saveUDP || !saveIPv6 {
				if udpSaved, ipv6Saved, ok := globalProxyUDPCheck.directResult(); ok {
					if !saveUDP {
						directUDP = proxyUDPResult{Status: udpSaved.Status, TCPExit: udpSaved.TCPExit, UDPExit: udpSaved.UDPExit}
						if !udpSaved.CheckedAt.IsZero() {
							directAt = udpSaved.CheckedAt
						}
					}
					if !saveIPv6 {
						directIPv6 = ipv6Saved
					}
				}
			}
			globalProxyUDPCheck.recordDirect(directUDP, directIPv6, directAt)
		}
		if status.Reason == "complete" && directInterrupted {
			if errors.Is(ctx.Err(), context.Canceled) {
				status.Reason = "cancelled"
			} else {
				status.Reason = "deadline"
			}
		}
		if status.Reason == "complete" {
			globalProxyUDPCheck.markScanComplete()
		}
		tlog("🔍 [proxy][scan] %s: %d/%d checked in %s\n",
			status.Reason, status.Checked, status.Total, fmtDuration(time.Since(now)))
		runner.finish(status)
	}()
	runner.mu.Unlock()
	return true, "started"
}

func fmtDuration(d time.Duration) string {
	return d.Round(time.Second).String()
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// nativeUDPExit asks the configured STUN servers where this box's own UDP
// socket exits. It reuses the proxy check's request format and reply parser.
func nativeUDPExit(ctx context.Context) (string, error) {
	ctxDeadline, hasCtxDeadline := ctx.Deadline()
	for _, server := range udpCheckStunServers {
		// DialContext resolves the name under the probe deadline. A resolver that
		// stalls cannot keep the scan running past its budget.
		conn, err := nativeUDPDialFn(ctx, "udp4", server)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			continue
		}
		stopCancel := context.AfterFunc(ctx, func() {
			_ = conn.Close()
		})
		cleanup := func() {
			stopCancel()
			_ = conn.Close()
		}
		for attempt := 0; attempt < udpCheckStunAttempts; attempt++ {
			if ctx.Err() != nil {
				cleanup()
				return "", ctx.Err()
			}
			request, transaction := newStunBindingRequest()
			if _, err := conn.Write(request); err != nil {
				if ctx.Err() != nil {
					cleanup()
					return "", ctx.Err()
				}
				break
			}
			readDeadline := time.Now().Add(udpCheckReplyTimeout)
			stageBound := false
			if hasCtxDeadline && !ctxDeadline.After(readDeadline) {
				readDeadline = ctxDeadline
				stageBound = true
			}
			conn.SetReadDeadline(readDeadline)
			buffer := make([]byte, 2048)
			n, err := conn.Read(buffer)
			if err == nil {
				if ip, ok := parseStunMappedAddress(buffer[:n], transaction); ok {
					cleanup()
					return ip.String(), nil
				}
			} else if ctx.Err() != nil {
				cleanup()
				return "", ctx.Err()
			} else if stageBound && isTimeoutError(err) {
				cleanup()
				return "", context.DeadlineExceeded
			}
		}
		cleanup()
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return "", errors.New("no STUN server answered the native UDP check")
}

// nativeTCPExit asks a plain-HTTP address service where this box's own TCP
// socket exits. No proxy dialer is involved.
func nativeTCPExit(ctx context.Context, network string, server udpCheckTcpExitServer) (string, error) {
	if network == "" {
		network = "tcp"
	}
	dialCtx, cancel := context.WithTimeout(ctx, directProbeDialLimit)
	defer cancel()
	ctxDeadline, hasCtxDeadline := ctx.Deadline()
	dialDeadline, hasDialDeadline := dialCtx.Deadline()
	stageBound := hasCtxDeadline && (!hasDialDeadline || !dialDeadline.Before(ctxDeadline))
	classifyErr := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if stageBound && isTimeoutError(err) {
			return context.DeadlineExceeded
		}
		if !stageBound && errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("native TCP exit timed out: %w", os.ErrDeadlineExceeded)
		}
		return err
	}
	conn, err := nativeTCPExitDialFn(dialCtx, network, server.address)
	if err != nil {
		return "", classifyErr(err)
	}
	defer conn.Close()
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopCancel()
	if hasDialDeadline {
		conn.SetDeadline(dialDeadline)
	}
	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.0\r\nHost: %s\r\nConnection: close\r\n\r\n", server.host); err != nil {
		return "", classifyErr(err)
	}
	body, err := io.ReadAll(io.LimitReader(conn, tcpExitReplyMaxBytes+4096))
	if err != nil {
		return "", classifyErr(err)
	}
	text := string(body)
	if i := strings.Index(text, "\r\n\r\n"); i >= 0 {
		text = text[i+4:]
	}
	ip := net.ParseIP(strings.TrimSpace(strings.TrimSuffix(text, "\n")))
	if ip == nil {
		return "", errors.New("the address service did not return an IP")
	}
	return ip.String(), nil
}

func nativeIPv6Capability(ctx context.Context) proxyIPv6Result {
	now := time.Now()
	for _, target := range proxyIPv6Targets {
		if ctx.Err() != nil {
			break
		}
		ip := net.ParseIP(target)
		if ip == nil || ip.To4() != nil {
			continue
		}
		dialCtx, cancel := context.WithTimeout(ctx, directProbeDialLimit)
		conn, err := nativeIPv6DialFn(dialCtx, net.JoinHostPort(ip.String(), "443"))
		cancel()
		if err != nil {
			continue
		}
		conn.Close()
		exit, exitErr := nativeIPv6Exit(ctx)
		if exitErr != nil {
			// reachability is established, so the record stands without an exit
			return proxyIPv6Result{}.measured(now, proxyIPv6Yes, "unknown", "", "")
		}
		return proxyIPv6Result{}.measured(now, proxyIPv6Yes, "unknown", exit, "")
	}
	return proxyIPv6Result{}.measured(now, proxyIPv6Unknown, "", "", "")
}

// nativeIPv6Exit asks an IPv6-only address service where this box's own IPv6
// socket exits. The tcp6 network keeps the exchange on IPv6 even if the name
// also published an A record, and an answer that is not an IPv6 address is
// discarded rather than recorded as an IPv6 exit.
func nativeIPv6Exit(ctx context.Context) (string, error) {
	exit, err := nativeTCPExit(ctx, "tcp6", udpCheckTcpExitServer{
		address: net.JoinHostPort(proxyIPv6ExitHost, "80"),
		host:    proxyIPv6ExitHost,
	})
	if err != nil {
		return "", err
	}
	ip := net.ParseIP(exit)
	if ip == nil || ip.To4() != nil {
		return "", errors.New("the address service returned no IPv6 address")
	}
	return exit, nil
}

type directStageOutcome struct {
	tracked         bool
	udpInterrupted  bool
	ipv6Interrupted bool
}

type directStageOutcomeKey struct{}

func withDirectStageOutcome(ctx context.Context, outcome *directStageOutcome) context.Context {
	return context.WithValue(ctx, directStageOutcomeKey{}, outcome)
}

func directStageOutcomeFromContext(ctx context.Context) *directStageOutcome {
	outcome, _ := ctx.Value(directStageOutcomeKey{}).(*directStageOutcome)
	return outcome
}

// directStageContext gives the next direct stage an equal share of the
// remaining overall direct budget when more than one stage is still to run, so
// a stalled first stage cannot starve the second. A lone remaining stage gets
// the full remaining budget.
func directStageContext(ctx context.Context, remainingStages int) (context.Context, context.CancelFunc) {
	if remainingStages <= 1 {
		return ctx, func() {}
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return ctx, func() {}
	}
	share := remaining / time.Duration(remainingStages)
	if share <= 0 {
		share = 1
	}
	return context.WithTimeout(ctx, share)
}

func probeDirectUDP(ctx context.Context) (proxyUDPResult, bool) {
	udpExit, err := nativeUDPExit(ctx)
	if err != nil {
		interrupted := ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
		return proxyUDPResult{Status: proxyUDPUnknown, Err: err}, interrupted
	}
	var tcpExit string
	var tcpErr error
	for _, server := range udpCheckTcpExitServers {
		if ctx.Err() != nil {
			return proxyUDPResult{Status: proxyUDPUnknown, UDPExit: udpExit, Err: ctx.Err()}, true
		}
		found, exitErr := nativeTCPExit(ctx, "tcp4", server)
		if exitErr == nil {
			tcpExit = found
			break
		}
		tcpErr = exitErr
		if ctx.Err() != nil || errors.Is(exitErr, context.Canceled) || errors.Is(exitErr, context.DeadlineExceeded) {
			return proxyUDPResult{Status: proxyUDPUnknown, UDPExit: udpExit, Err: exitErr}, true
		}
	}
	if tcpExit == "" {
		return proxyUDPResult{Status: proxyUDPUnknown, UDPExit: udpExit, Err: tcpErr}, false
	}
	status := proxyUDPOK
	udpIP, tcpIP := net.ParseIP(udpExit), net.ParseIP(tcpExit)
	if udpIP == nil || tcpIP == nil || !udpIP.Equal(tcpIP) {
		status = proxyUDPExitMismatch
	}
	return proxyUDPResult{Status: status, TCPExit: tcpExit, UDPExit: udpExit}, false
}

// probeDirectCapability checks the box's own egress with the same evidence as
// a proxy check: a UDP STUN answer and a TCP exit address that must match. A
// scan runs only the stages its switches enable, so a stage it left out is not
// measured and the caller keeps the stored result for it.
func probeDirectCapability(ctx context.Context) (proxyUDPResult, proxyIPv6Result) {
	stages, scan := scanStagesFromContext(ctx)
	udpStage := !scan || stages.UDP
	ipv6Stage := !scan || stages.IPv6
	outcome := directStageOutcomeFromContext(ctx)
	if outcome != nil {
		outcome.tracked = true
	}
	remaining := 0
	if udpStage {
		remaining++
	}
	if ipv6Stage {
		remaining++
	}
	udp := proxyUDPResult{Status: proxyUDPUnknown}
	if udpStage {
		stageCtx, cancel := directStageContext(ctx, remaining)
		var udpInterrupted bool
		udp, udpInterrupted = probeDirectUDP(stageCtx)
		if outcome != nil && (stageCtx.Err() != nil || udpInterrupted) {
			outcome.udpInterrupted = true
		}
		cancel()
		remaining--
	}
	var ipv6 proxyIPv6Result
	if ipv6Stage {
		stageCtx, cancel := directStageContext(ctx, remaining)
		ipv6 = nativeIPv6Stage(stageCtx, true)
		if outcome != nil && stageCtx.Err() != nil {
			outcome.ipv6Interrupted = true
		}
		cancel()
	}
	return udp, ipv6
}

func directUDPMeasured(udp proxyUDPResult) bool {
	return udp.Status != proxyUDPUnknown || udp.UDPExit != "" || udp.TCPExit != ""
}

func directIPv6Measured(ipv6 proxyIPv6Result) bool {
	return ipv6.Status == proxyIPv6Yes || ipv6.Status == proxyIPv6No
}

// directProbeMeasured reports whether the direct probe established anything
// about the box's own egress. A probe cut short by the scan's cancellation
// returns an unknown UDP result and an unknown IPv6 result with no evidence.
func directProbeMeasured(udp proxyUDPResult, ipv6 proxyIPv6Result) bool {
	return directIPv6Measured(ipv6) || directUDPMeasured(udp)
}

// nativeIPv6Stage measures the native IPv6 capability unless the scan left that
// stage out.
func nativeIPv6Stage(ctx context.Context, wanted bool) proxyIPv6Result {
	if !wanted {
		return proxyIPv6Result{}
	}
	return nativeIPv6Capability(ctx)
}
