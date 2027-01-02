package urnettools

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

// topTick is how often the loop wakes to poll and to redraw the clock, the live
// rate and the DISCONNECTED countdown. It is the poll floor, so any interval
// that is a multiple of it is met exactly.
const topTick = topMinInterval

// topSignalIgnore is set while a child command owns the terminal, so a Ctrl-C
// at its prompt reaches the child instead of ending top.
var topSignalIgnore atomic.Bool

// topSignalEndsTop reports whether a signal should cancel the loop. SIGTERM
// always does. SIGINT does unless a child owns the terminal, where it is the
// child's to handle.
func topSignalEndsTop(sig os.Signal) bool {
	if sig == syscall.SIGTERM {
		return true
	}
	return !topSignalIgnore.Load()
}

// topMinFrame is the shortest time between two redraws, 20 frames a second.
const topMinFrame = 50 * time.Millisecond

// topResult is one finished fetch, tagged with the selection it was for. A
// traffic result carries the light live counters instead of a snapshot.
type topResult struct {
	isCPU bool
	// cpuLossSeq is the loss count when the cpu_window request started.
	cpuLossSeq int
	// cpuAt is when that request started.
	cpuAt     time.Time
	isLinger  bool
	linger    []topLingerReading
	lingerRev int

	gen       int
	snap      *NodeSnapshot
	cpuWindow *panelCPUWindow
	err       error
	// failure is why the provider's service is down, when systemd says.
	failure   *serviceFailure
	isTraffic bool
	traffic   *LiveTraffic
	// The runtime views of the Internals panel.
	isInternals bool
	internals   *NodeInternals
	isGroups    bool
	groups      *GoroutineGroups
	// the extender reading
	isExtender    bool
	extender      ExtenderReading
	isProxyDetail bool
	proxyDetail   map[int]ProxyCellDetail
	isProxyCells  bool
	proxyCells    []proxyCell
	isProxyScan   bool
	scanResp      controlResponse
	scanMenu      topMenuReply
	isReset       bool
	resetResp     controlResponse
	resetDone     string
	resetMenu     topMenuReply
	isOverview    bool
	provider      int
}

// topFetchOverview reads one provider and recovers source panics.
func topFetchOverview(src topSource, p Provider, gen, i int) (res topResult) {
	res = topResult{gen: gen, isOverview: true, provider: i}
	defer func() {
		if r := recover(); r != nil {
			res.snap, res.err = nil, fmt.Errorf("overview fetch panicked: %v", r)
		}
	}()
	res.snap, res.err = src.Fetch(p)
	if extSrc, ok := src.(topExtenderSource); ok {
		func() {
			defer func() {
				if recover() != nil {
					res.extender = ExtenderReading{Source: SourceUnknown}
				}
			}()
			res.extender = extSrc.FetchExtender(p)
		}()
	}
	return res
}

// runTop drives the model on a screen until the user quits, ctx is cancelled
// (SIGINT and SIGTERM cancel it), or the screen goes away. The terminal is
// given back on every way out, including a panic: a terminal left in raw mode
// on the alternate screen is the classic failure of a full-screen tool, so the
// restore does not depend on the happy path.
func runTop(ctx context.Context, scr tcellui.Screen, m *topModel, src topSource, tick time.Duration) (err error) {
	defer func() {
		r := recover()
		scr.Close()
		if r != nil {
			err = fmt.Errorf("urnet-tools top crashed: %v\n%s", r, debug.Stack())
		}
	}()

	results := make(chan topResult, 8)
	fetch := func(gen int, p Provider) {
		go func() {
			var res topResult
			res.gen = gen
			// A panic in a fetch goroutine would kill the process with the
			// terminal still in raw mode, so it is turned into an error the
			// model shows as a lost provider.
			defer func() {
				if r := recover(); r != nil {
					res.snap, res.err = nil, fmt.Errorf("snapshot fetch panicked: %v", r)
				}
				select {
				case results <- res:
				case <-ctx.Done():
				}
			}()
			fetched := fetchTopSnapshot(src, p)
			res.snap, res.err, res.failure = fetched.snap, fetched.err, fetched.failure
		}()
	}
	cpu, hasCPU := src.(panelCPUSource)
	var cpuBusy bool
	var cpuAt time.Time
	fetchCPU := func(gen int, p Provider) {
		cpuBusy = true
		cpuAt = m.now()
		lossSeq, startedAt := m.lossSeq, cpuAt
		go func() {
			res := topResult{gen: gen, isCPU: true, cpuLossSeq: lossSeq, cpuAt: startedAt}
			defer func() {
				if r := recover(); r != nil {
					res.err = fmt.Errorf("cpu fetch panicked: %v", r)
				}
				select {
				case results <- res:
				case <-ctx.Done():
				}
			}()
			res.cpuWindow, res.err = cpu.FetchCPUWindow(p)
		}()
	}
	proxyGridSrc, hasProxyGrid := src.(topProxyGridSource)
	var detailBusy bool
	fetchDetail := func(gen int, p Provider) {
		detailBusy = true
		m.proxyDetailAt = m.now()
		go func() {
			res := topResult{gen: gen, isProxyDetail: true}
			defer func() {
				if r := recover(); r != nil {
					res.err = fmt.Errorf("proxy detail fetch panicked: %v", r)
				}
				select {
				case results <- res:
				case <-ctx.Done():
				}
			}()
			res.proxyDetail, res.err = proxyGridSrc.FetchProxyCellDetail(p)
		}()
	}
	var proxyBusy bool
	fetchCells := func(gen int, p Provider) {
		proxyBusy = true
		go func() {
			res := topResult{gen: gen, isProxyCells: true}
			defer func() {
				if r := recover(); r != nil {
					res.err = fmt.Errorf("proxy cells fetch panicked: %v", r)
				}
				select {
				case results <- res:
				case <-ctx.Done():
				}
			}()
			res.proxyCells, res.err = proxyGridSrc.FetchProxyCells(p)
		}()
	}

	// The light counters are optional: a source without them (or a provider
	// that predates the command) leaves top on the snapshot's own rates.
	traffic, hasTraffic := src.(topTrafficSource)
	fetchTraffic := func(gen int, p Provider) {
		go func() {
			res := topResult{gen: gen, isTraffic: true}
			defer func() {
				if r := recover(); r != nil {
					res.traffic, res.err = nil, fmt.Errorf("traffic fetch panicked: %v", r)
				}
				select {
				case results <- res:
				case <-ctx.Done():
				}
			}()
			res.traffic, res.err = traffic.FetchTraffic(p)
		}()
	}

	// The runtime views are optional the same way.
	rtSrc, hasRuntime := src.(topInternalsSource)
	fetchInternalsFn := func(gen int, p Provider, now time.Time) {
		go func() {
			res := topResult{gen: gen, isInternals: true}
			defer func() {
				if r := recover(); r != nil {
					res.internals, res.err = nil, fmt.Errorf("internals fetch panicked: %v", r)
				}
				select {
				case results <- res:
				case <-ctx.Done():
				}
			}()
			res.internals, res.err = rtSrc.FetchInternals(p)
			if res.err == nil && res.internals != nil {
				res.internals.SigpipeRisk = sigpipeRestartRiskCached(p, now)
			}
		}()
	}
	fetchGroupsFn := func(gen int, p Provider) {
		go func() {
			res := topResult{gen: gen, isGroups: true}
			defer func() {
				if r := recover(); r != nil {
					res.groups, res.err = nil, fmt.Errorf("goroutines fetch panicked: %v", r)
				}
				select {
				case results <- res:
				case <-ctx.Done():
				}
			}()
			res.groups, res.err = rtSrc.FetchGoroutines(p)
		}()
	}

	// The overview fetches one snapshot and extender reading of every provider
	// the live screen is not showing, at the snapshot cadence.
	overviewBusy := make(map[int]int)
	fetchOverview := func(gen, i int, p Provider) {
		if previous, ok := overviewBusy[i]; ok && previous == gen {
			return
		}
		overviewBusy[i] = gen
		go func() {
			res := topFetchOverview(src, p, gen, i)
			select {
			case results <- res:
			case <-ctx.Done():
			}
		}()
	}

	// The extender box is optional the same way.
	extSrc, hasExtender := src.(topExtenderSource)
	fetchExtender := func(gen int, p Provider) {
		go func() {
			res := topResult{gen: gen, isExtender: true}
			defer func() {
				if r := recover(); r != nil {
					res.extender = ExtenderReading{Source: SourceUnknown}
				}
				select {
				case results <- res:
				case <-ctx.Done():
				}
			}()
			res.extender = extSrc.FetchExtender(p)
		}()
	}

	dispatchProxyScan := func(gen int, sockPath string, menu topMenuReply) {
		go func() {
			res := topResult{gen: gen, isProxyScan: true, scanMenu: menu}
			defer func() {
				if r := recover(); r != nil {
					res.err = fmt.Errorf("proxy scan panicked: %v", r)
				}
				select {
				case results <- res:
				case <-ctx.Done():
				}
			}()
			res.scanResp, res.err = sendTopScanRequest(sockPath)
		}()
	}

	dispatchReset := func(gen int, sockPath, cmd, done string, menu topMenuReply) {
		go func() {
			res := topResult{gen: gen, isReset: true, resetDone: done, resetMenu: menu}
			defer func() {
				if r := recover(); r != nil {
					res.err = fmt.Errorf("reset panicked: %v", r)
				}
				select {
				case results <- res:
				case <-ctx.Done():
				}
			}()
			res.resetResp, res.err = sendTopResetRequest(sockPath, controlRequest{Cmd: cmd, Value: "RESET"})
		}()
	}

	var lingerAt time.Time
	var lingerBusy bool
	fetchLinger := func() {
		lingerBusy = true
		lingerAt = m.now()
		providers := append([]Provider(nil), m.providers...)
		// The merge runs on the fetch goroutine, which must not read the
		// model's own slice while the loop may write it.
		previous := append([]topLingerReading(nil), m.linger...)
		rev := m.lingerRev
		go func() {
			res := topResult{isLinger: true, lingerRev: rev}
			defer func() {
				if recover() != nil {
					res.linger = nil
				}
				select {
				case results <- res:
				case <-ctx.Done():
				}
			}()
			res.linger = collectTopLinger(providers, previous, time.Now(), statusLingerApplicable, statusLingerCheckFn)
		}()
	}

	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	buf := tui.New(0, 0)
	defer func() {
		if m.copyOnQuit && buf.Width() > 0 && buf.Height() > 0 {
			m.copyOnExit(buf)
		}
	}()
	// The copy the c key asked for, until the drawer can send it. One still
	// waiting when top ends is sent after the drawer has stopped.
	var copyJob func() string
	defer func() {
		if copyJob != nil {
			copyJob()
		}
	}()
	// Stopped before the deferred copy and Close above, which write to the
	// terminal themselves.
	drawer := startTopDrawer(scr)
	defer drawer.stop()
	// The first frame goes out before any fetch is started, so it cannot be
	// overtaken by a result.
	if err := drawer.wait(); err != nil {
		return err
	}
	// A screen is here, so the banner may offer the fix.
	m.lingerFixable = true
	var motionTicker *time.Ticker
	var motionC <-chan time.Time
	defer func() {
		if motionTicker != nil {
			motionTicker.Stop()
		}
	}()
	var lastDraw time.Time
	dirty := true
	for {
		if hasCPU && !cpuBusy && m.cur >= 0 && m.cur < len(m.providers) && (cpuAt.IsZero() || m.now().Sub(cpuAt) >= 5*time.Second) {
			fetchCPU(m.gen, m.providers[m.cur])
		}
		if _, ok := src.(socketTopSource); ok && !lingerBusy && (lingerAt.IsZero() || m.now().Sub(lingerAt) >= 30*time.Second) {
			fetchLinger()
		}
		if hasProxyGrid && !detailBusy && m.cur >= 0 && m.cur < len(m.providers) && m.wantProxyDetail(m.now()) {
			fetchDetail(m.gen, m.providers[m.cur])
		}
		if gen, sockPath, menu, ok := m.wantProxyScan(); ok {
			dispatchProxyScan(gen, sockPath, menu)
		}
		if gen, sockPath, cmd, done, menu, ok := m.wantReset(); ok {
			dispatchReset(gen, sockPath, cmd, done, menu)
		}
		if gen, p, ok := m.wantFetch(m.now()); ok {
			fetch(gen, p)
			if hasProxyGrid && !proxyBusy {
				fetchCells(gen, p)
			}
		}
		if hasTraffic {
			if gen, p, ok := m.wantTraffic(m.now()); ok {
				fetchTraffic(gen, p)
			}
		}
		if hasExtender {
			if gen, p, ok := m.wantExtender(m.now()); ok {
				fetchExtender(gen, p)
			}
		}
		if gen, ok := m.wantOverview(m.now()); ok {
			for i, p := range m.providers {
				if i == m.cur {
					continue // the main poll keeps this one fresh
				}
				fetchOverview(gen, i, p)
			}
		}
		if hasRuntime {
			if gen, p, ok := m.wantInternals(m.now()); ok {
				fetchInternalsFn(gen, p, m.now())
			}
			if gen, p, ok := m.wantGroups(m.now()); ok {
				fetchGroupsFn(gen, p)
			}
		}
		// Draw only when something changed, and at most once per topMinFrame.
		// Every poll result, tick and mouse move wakes the loop, which at a
		// fast refresh interval is over a hundred wakeups a second. Drawing on
		// each one costs a core's worth of CPU and sends the whole changed
		// screen down the terminal link every time.
		//
		// Nothing is rendered while the drawer is busy, so a stalled terminal
		// costs no work and the next frame is a current one.
		var frameWait <-chan time.Time
		if copyJob != nil && drawer.idle {
			drawer.do(copyJob)
			copyJob = nil
		}
		if dirty && drawer.idle {
			if since := time.Since(lastDraw); lastDraw.IsZero() || since >= topMinFrame {
				buf.Resize(drawer.w, drawer.h)
				buf.Fill(buf.Rect(), ' ', tui.Style{})
				m.render(buf)
				drawer.draw(buf, m.mouse)
				lastDraw, dirty = time.Now(), false
			} else {
				frameWait = time.After(topMinFrame - since)
			}
		}

		wantMotion := m.wantMotionTick(m.now())
		if wantMotion && motionTicker == nil {
			motionTicker = time.NewTicker(150 * time.Millisecond)
			motionC = motionTicker.C
		}
		if !wantMotion && motionTicker != nil {
			motionTicker.Stop()
			motionTicker = nil
			motionC = nil
		}
		select {
		case r, open := <-drawer.ready:
			notice, err := drawer.took(r, open)
			if err != nil {
				return err
			}
			if notice != "" {
				m.setNotice(notice)
				dirty = true
			}
			// the terminal was resized while the frame was on its way
			if buf.Width() != drawer.w || buf.Height() != drawer.h {
				dirty = true
			}
		case <-motionC:
			dirty = true
		case <-ctx.Done():
			return nil
		case <-frameWait:
		case ev, ok := <-scr.Events():
			if !ok {
				return nil
			}
			// A mouse move that leaves the hover as it was changes nothing on
			// screen, so it does not ask for a redraw.
			move := ev.Kind == tcellui.EventMouse && ev.Action == tcellui.MouseMove
			before := ""
			if move {
				before = m.hoverSignature()
			}
			// A copy reads the frame the loop last drew, so the buffer stays
			// owned by this goroutine and nothing races the renderer.
			switch m.handle(ev) {
			case topQuit:
				return nil
			case topCopy:
				// taken now, from the frame the user is looking at
				copyJob = m.copyJob(buf)
			case topLingerEnable:
				// the fix takes the terminal, so no frame may be on its way to it
				if err := drawer.wait(); err != nil {
					return err
				}
				// The fix runs here, on the loop's own goroutine: it may hand
				// the terminal to a sudo prompt, so nothing else may draw. A
				// terminal that did not come back cannot take a frame or a key,
				// so top ends and the caller reports the error.
				if err := m.enableLingering(scr); err != nil {
					return err
				}
				lingerBusy, lingerAt = false, m.now()
			}
			if !move || m.hoverSignature() != before {
				dirty = true
			}
		case r := <-results:
			dirty = true
			switch {
			case r.isCPU:
				cpuBusy = false
				m.applyCPU(r.gen, r.cpuLossSeq, r.cpuWindow, r.err, r.cpuAt)
			case r.isLinger:
				lingerBusy = false
				// A check that started before a fix carries the old answer.
				m.applyLinger(r.linger, r.lingerRev)
			case r.isProxyDetail:
				detailBusy = false
				m.applyProxyCellDetail(r.gen, r.proxyDetail, r.err)
			case r.isProxyCells:
				proxyBusy = false
				m.applyProxyCells(r.gen, r.proxyCells, r.err)
			case r.isProxyScan:
				m.applyProxyScan(r.gen, r.scanResp, r.err, r.scanMenu)
			case r.isReset:
				m.applyReset(r.gen, r.resetResp, r.err, r.resetDone, r.resetMenu)
			case r.isExtender:
				m.applyExtender(r.gen, r.extender)
			case r.isOverview:
				if overviewBusy[r.provider] == r.gen {
					delete(overviewBusy, r.provider)
				}
				m.applyOverview(r.gen, r.provider, r.snap, r.err, r.extender)
			case r.isTraffic:
				m.applyTraffic(r.gen, r.traffic, r.err)
			case r.isInternals:
				m.applyInternals(r.gen, r.internals, r.err)
			case r.isGroups:
				m.applyGroups(r.gen, r.groups, r.err)
			default:
				m.apply(r.gen, r.snap, r.err)
				m.applyServiceFailure(r.gen, r.failure)
			}
		case <-ticker.C:
			dirty = true
		}
	}
}
