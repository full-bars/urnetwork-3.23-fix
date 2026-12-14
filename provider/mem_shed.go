package main

// mem_shed.go is the memory shed: when the live heap stays above the memory
// limit AND the host is short of memory, it lowers a running-proxy cap in small
// steps until the heap fits, then lets the pool regrow slowly. It is one more
// automatic cap source next to the OOM cap and the thrash cap, so the launch path
// and the reload trim honour it through effectiveTrimCapSource and the operator's
// own trim cap still applies.
//
// The default mode is shadow: the tick logs what it would do and persists nothing
// that changes the pool. `urnet-tools set mem-shed on` makes it act.
//
// The rules (each one is a constant below):
//   - Two signals. The live heap fraction (live heap plus stacks over the limit)
//     must be at or above 1.0 AND the host must show pressure (free memory under
//     the headroom threshold, or memory PSI). One signal alone is not enough:
//     an operator may set a low limit on a healthy box.
//   - It must hold for memShedSustain before the first step.
//   - Each step parks at most memShedStepFrac of the running proxies, sized to
//     reach memShedTargetFrac of the limit at the measured cost per proxy, and
//     steps are memShedStepEvery apart. After a step, if the heap fell by less
//     than memShedMinProgress of what that many proxies should free, the memory is
//     somewhere else and the shed stops for memShedBlock.
//   - A cap never goes below memShedFloor, and a day never sheds more than
//     memShedBudgetFrac of the level it started from.
//   - The cap expires after memShedHold from the last step. When the heap is under
//     memShedCalmFrac and the host is calm for memShedCalmFor, the cap rises by
//     memShedRegrowFrac of the start level each memShedCalmFor, up to memShedCeilFrac
//     of it. It stays at that ceiling until it expires, so the pool does not grow
//     back to the size that caused the pressure.
//   - A thrash escalation in progress freezes the shed (the thrash ladder acts).
//
// What it does not do: CPU is never a trigger, and it is not a CPU relief.

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	memShedKey = "mem_shed"

	// trimCapMemShed names the memory shed as the binding source in logs and the
	// action ledger (mirrors trimCapOOM and trimCapThrash).
	trimCapMemShed = "memshed"

	memShedFileName = "mem_shed.json"

	memShedSustain     = 10 * time.Minute
	memShedStepEvery   = 5 * time.Minute
	memShedStepFrac    = 0.05
	memShedFloor       = 50
	memShedBudgetFrac  = 0.30
	memShedHold        = 24 * time.Hour
	memShedCalmFrac    = 0.75
	memShedCalmFor     = 30 * time.Minute
	memShedRegrowFrac  = 0.02
	memShedCeilFrac    = 0.9
	memShedMinProgress = 0.30
	memShedBlock       = time.Hour
	memShedPSIAvg60    = 10.0 // memory PSI "some" avg60 percent that counts as host pressure
)

type memShedModeKind int

const (
	memShedOff memShedModeKind = iota
	memShedShadow
	memShedOn
)

func (m memShedModeKind) String() string {
	switch m {
	case memShedOff:
		return "off"
	case memShedOn:
		return "on"
	}
	return "shadow"
}

func parseMemShedMode(v string) (memShedModeKind, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off":
		return memShedOff, true
	case "shadow":
		return memShedShadow, true
	case "on":
		return memShedOn, true
	}
	return memShedShadow, false
}

// memShedMode is the live mode: the control setting, shadow when unset or
// invalid.
func memShedMode() memShedModeKind {
	v, ok := globalControlState.get(memShedKey)
	if !ok {
		return memShedShadow
	}
	m, _ := parseMemShedMode(v)
	return m
}

// memShedStep is one shed step in the budget window.
type memShedStep struct {
	At    time.Time `json:"at"`
	Count int       `json:"count"`
}

// memShedState is the persisted shed memory. In shadow mode the same state is
// kept as a virtual cap so the log shows the whole ladder, but the cap is never
// read by the launch or reload paths.
type memShedState struct {
	Cap        int       `json:"cap"`         // running-proxy cap, 0 = none
	StartLevel int       `json:"start_level"` // running proxies when the first step began
	ExpiresAt  time.Time `json:"expires_at"`
	Steps      []memShedStep

	OverSince    time.Time `json:"over_since"`
	CalmSince    time.Time `json:"calm_since"`
	LastStep     time.Time `json:"last_step"`
	LastRegrow   time.Time `json:"last_regrow"`
	BlockedUntil time.Time `json:"blocked_until"`
	// The reading before the last step, to measure what the step freed.
	LastStepCount   int     `json:"last_step_count"`
	LastStepFrac    float64 `json:"last_step_frac"`
	LastStepRunning int     `json:"last_step_running"`
	Shadow          bool    `json:"shadow,omitempty"`
}

type memShedInput struct {
	Now        time.Time
	LiveFrac   float64 // live heap plus stacks over the limit
	HostSignal bool    // free memory under the headroom threshold, or memory PSI
	Running    int     // running non-direct proxies now
	Frozen     bool    // a thrash escalation is in progress
	Acting     bool    // mode on: the cap really lowers the pool
}

type memShedAction struct {
	Kind   string // none, shed, regrow, clear, expire, blocked, floor, budget
	Cap    int    // the cap after the action
	Step   int    // proxies parked by a shed
	Reason string
}

// memShedDecide advances the state by one tick and says what to do. It reads no
// clock, no file and no global, so the rules can be tested with fixed inputs.
func memShedDecide(st *memShedState, in memShedInput) memShedAction {
	now := in.Now
	if in.Acting && st.Shadow {
		*st = memShedState{}
	}
	if st.Cap > 0 && !st.ExpiresAt.IsZero() && !now.Before(st.ExpiresAt) {
		*st = memShedState{}
		return memShedAction{Kind: "expire", Reason: "the cap reached its 24 hour hold"}
	}
	over := in.LiveFrac >= 1.0 && in.HostSignal
	if over {
		if st.OverSince.IsZero() {
			st.OverSince = now
		}
	} else {
		st.OverSince = time.Time{}
		st.LastStepCount = 0
	}
	calm := in.LiveFrac < memShedCalmFrac && !in.HostSignal
	if calm {
		if st.CalmSince.IsZero() {
			st.CalmSince = now
		}
	} else {
		st.CalmSince = time.Time{}
	}
	if in.Frozen {
		return memShedAction{Kind: "none", Cap: st.Cap, Reason: "frozen by a thrash escalation"}
	}

	if over && now.Sub(st.OverSince) >= memShedSustain &&
		(st.LastStep.IsZero() || now.Sub(st.LastStep) >= memShedStepEvery) {
		if now.Before(st.BlockedUntil) {
			return memShedAction{Kind: "none", Cap: st.Cap, Reason: "blocked after a step that freed too little"}
		}
		level := in.Running
		if st.Cap > 0 && st.Cap < level {
			level = st.Cap // shadow mode: continue the virtual ladder
		}
		// Did the last step free what it should have? Only a real step can.
		if in.Acting && st.LastStepCount > 0 && st.LastStepRunning > 0 {
			perProxy := st.LastStepFrac / float64(st.LastStepRunning)
			expected := float64(st.LastStepCount) * perProxy
			if expected > 0 && st.LastStepFrac-in.LiveFrac < memShedMinProgress*expected {
				st.BlockedUntil = now.Add(memShedBlock)
				st.LastStepCount = 0 // measure afresh after the block
				return memShedAction{Kind: "blocked", Cap: st.Cap,
					Reason: "the last step freed less than 30 percent of the expected memory, so the memory is elsewhere"}
			}
		}
		if level <= 0 {
			return memShedAction{Kind: "none"}
		}
		// The trigger is a heap fraction of 1.0 and the target is memShedTargetFrac,
		// so reaching the target takes more than memShedStepFrac of the pool at any
		// trigger. The step is the ceiling, and the next steps follow as long as the
		// heap stays over.
		step := int(math.Ceil(memShedStepFrac * float64(level)))
		if step < 1 {
			step = 1
		}
		if st.Cap == 0 {
			st.StartLevel = level
		}
		floor := memShedFloor
		if level-step < floor {
			return memShedAction{Kind: "floor", Cap: st.Cap, Reason: "the cap would go below the floor of 50 proxies"}
		}
		var shed int
		kept := st.Steps[:0]
		for _, s := range st.Steps {
			if now.Sub(s.At) < 24*time.Hour {
				kept = append(kept, s)
				shed += s.Count
			}
		}
		st.Steps = kept
		if float64(shed+step) > memShedBudgetFrac*float64(st.StartLevel) {
			return memShedAction{Kind: "budget", Cap: st.Cap, Reason: "a day of shedding reached 30 percent of the starting pool"}
		}
		st.Cap = level - step
		st.Shadow = !in.Acting
		st.ExpiresAt = now.Add(memShedHold)
		st.LastStep = now
		st.LastStepCount, st.LastStepFrac, st.LastStepRunning = step, in.LiveFrac, level
		st.Steps = append(st.Steps, memShedStep{At: now, Count: step})
		return memShedAction{Kind: "shed", Cap: st.Cap, Step: step}
	}

	if st.Cap > 0 && calm && now.Sub(st.CalmSince) >= memShedCalmFor &&
		(st.LastRegrow.IsZero() || now.Sub(st.LastRegrow) >= memShedCalmFor) {
		st.LastRegrow = now
		ceiling := int(memShedCeilFrac * float64(st.StartLevel))
		if st.Cap >= ceiling {
			return memShedAction{Kind: "none", Cap: st.Cap, Reason: "at the regrowth ceiling"}
		}
		st.Cap = min(st.Cap+int(math.Ceil(memShedRegrowFrac*float64(st.StartLevel))), ceiling)
		return memShedAction{Kind: "regrow", Cap: st.Cap}
	}
	return memShedAction{Kind: "none", Cap: st.Cap}
}

var (
	memShedMu     sync.Mutex
	memShedLive   memShedState
	memShedLoaded bool
)

func memShedPath() (string, error) {
	dir, err := oomCapDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, memShedFileName), nil
}

func memShedLoadLocked() {
	if memShedLoaded {
		return
	}
	memShedLoaded = true
	if p, err := memShedPath(); err == nil {
		oomReadJSON(p, &memShedLive)
	}
}

func memShedSaveLocked() {
	p, err := memShedPath()
	if err != nil {
		return
	}
	if memShedLive.Cap == 0 && memShedLive.StartLevel == 0 {
		_ = os.Remove(p)
		return
	}
	_ = oomWriteJSON(p, &memShedLive)
}

// activeMemShedCap is the standing cap for the launch and reload paths: only in
// mode on, and only until it expires. Shadow mode never returns one.
func activeMemShedCap(now time.Time) (int, bool) {
	if memShedMode() != memShedOn {
		return 0, false
	}
	memShedMu.Lock()
	defer memShedMu.Unlock()
	memShedLoadLocked()
	if memShedLive.Shadow {
		memShedLive = memShedState{}
		memShedSaveLocked()
		return 0, false
	}
	if memShedLive.Cap <= 0 || (!memShedLive.ExpiresAt.IsZero() && !now.Before(memShedLive.ExpiresAt)) {
		return 0, false
	}
	return memShedLive.Cap, true
}

// memShedTick runs from the pressure monitor's 30 second tick.
func memShedTick(now time.Time, running int, hostSignal bool) {
	mode := memShedMode()
	if mode == memShedOff {
		return
	}
	frozen := thrashEscalationRecent(now, memShedStepEvery)
	memShedMu.Lock()
	memShedLoadLocked()
	if mode == memShedOn && memShedLive.Shadow {
		memShedLive = memShedState{}
		memShedSaveLocked()
	}
	prevLastStepCount := memShedLive.LastStepCount
	act := memShedDecide(&memShedLive, memShedInput{
		Now: now, LiveFrac: heapFracFn(), HostSignal: hostSignal, Running: running,
		Frozen: frozen, Acting: mode == memShedOn,
	})
	if act.Kind != "none" || (prevLastStepCount > 0 && memShedLive.LastStepCount == 0) {
		memShedSaveLocked()
	}
	memShedMu.Unlock()
	if act.Kind == "none" {
		return
	}
	tag := ""
	if mode == memShedShadow {
		tag = " (shadow, nothing parked)"
	}
	switch act.Kind {
	case "shed":
		importantLogf("[proxy][memshed] shed%s: cap %d (parking %d of %d running), heap at the limit with the host short of memory\n", tag, act.Cap, act.Step, running)
	case "regrow":
		importantLogf("[proxy][memshed] regrow%s: cap %d, heap and host are calm\n", tag, act.Cap)
	default:
		importantLogf("[proxy][memshed] %s%s: %s\n", act.Kind, tag, act.Reason)
	}
	if mode == memShedOn && (act.Kind == "shed" || act.Kind == "regrow" || act.Kind == "clear" || act.Kind == "expire") {
		triggerProxyReload()
	}
}
