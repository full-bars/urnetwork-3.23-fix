package urnettools

import (
	"math"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

const proxyFlashDuration = 350 * time.Millisecond

// proxyMotionLevel is a signed brightness offset. The rate and amplitude
// increase with traffic, while each proxy keeps a stable phase.
func proxyMotionLevel(index int, state, bucket uint8, at time.Time) float64 {
	if state != connect.ProxyCellUp || bucket == 0 {
		return 0
	}
	bucket = min(bucket, 7)
	grade := float64(bucket-1) / 6
	rate := 0.5 + 1.5*grade
	depth := 0.04 + 0.16*grade
	// Multiplicative hashing spreads adjacent indices around the cycle.
	phase := float64(uint32(index)*2654435761) / float64(uint64(1)<<32)
	seconds := float64(at.Unix()%120) + float64(at.Nanosecond())/1e9
	return depth * math.Sin(2*math.Pi*(rate*seconds+phase))
}

// proxyFlashEligible checks the transition and per-proxy cooldown. A missing
// prior sample is not a transition.
func proxyFlashEligible(previous, current proxyCell, lastFlash, now time.Time, havePrevious bool) bool {
	if !havePrevious || previous.state != connect.ProxyCellUp || current.state != connect.ProxyCellUp {
		return false
	}
	if current.bucket == 0 || !(previous.bucket == 0 || int(current.bucket)-int(previous.bucket) >= 3) {
		return false
	}
	return lastFlash.IsZero() || now.Sub(lastFlash) >= 2*time.Second
}

// proxyFlashFrameAllowed suppresses all flashes when more than a quarter of
// the visible up cells would flash in the same frame.
func proxyFlashFrameAllowed(flashes, visibleUp int) bool {
	return flashes > 0 && visibleUp > 0 && flashes <= visibleUp/4
}

func proxyFlashActive(at, now time.Time) bool {
	age := now.Sub(at)
	return !at.IsZero() && age >= 0 && age < proxyFlashDuration
}

// proxyMotionChangeAllowed bounds changes to a rendered cell, including
// changes caused by flash expiration and redraws outside the motion timer.
func proxyMotionChangeAllowed(lastChange, now time.Time) bool {
	return lastChange.IsZero() || now.Sub(lastChange) >= (time.Second+2)/3
}

func proxyMotionAdjustRGB(c tui.Color, level float64) tui.Color {
	if c.Kind != tui.ColorRGB || level == 0 {
		return c
	}
	r, g, b := c.Components()
	scale := func(v uint8) uint8 {
		f := float64(v)
		if level > 0 {
			f += (255 - f) * level
		} else {
			f *= 1 + level
		}
		if f < 0 {
			return 0
		}
		if f > 255 {
			return 255
		}
		return uint8(math.Round(f))
	}
	return tui.RGB(scale(r), scale(g), scale(b))
}

func (m *topModel) proxyCellFlashing(index int, state uint8, now time.Time) bool {
	if state != connect.ProxyCellUp {
		return false
	}
	return proxyFlashActive(m.proxyFlashes[index], now)
}

// wantMotionTick reports whether the shared 150 ms redraw ticker should run.
func (m *topModel) wantMotionTick(now time.Time) bool {
	if m.sonarVisible {
		return true
	}
	if !m.heatmapVisible || m.proxyHeatmapLinked {
		return false
	}
	mode := m.motionMode()
	if mode == "off" {
		return false
	}
	for _, c := range m.proxyCells {
		if c.state != connect.ProxyCellUp {
			continue
		}
		if mode == "pulse" && m.proxyGlowBucket(c, now) > 0 {
			return true
		}
		if m.proxyCellFlashing(c.index, c.state, now) {
			return true
		}
	}
	return false
}

func (m *topModel) applyProxyMotionStyle(base tui.Style, index int, state, bucket uint8, flashing bool, now time.Time) tui.Style {
	mode := m.motionMode()
	if mode == "off" || state != connect.ProxyCellUp {
		return base
	}
	asciiOrMono := m.theme.ASCII || m.theme.Name == "mono" || base.FG.Kind == tui.ColorDefault
	if flashing {
		st := base
		st.Attrs &^= tui.AttrDim
		if asciiOrMono {
			st.Attrs |= tui.AttrReverse | tui.AttrBold
			return st
		}
		switch st.FG.Kind {
		case tui.ColorRGB:
			st.FG = tui.RGB(255, 255, 255)
		case tui.Color256:
			st.FG = tui.Xterm(231)
		case tui.Color16:
			st.FG = tui.Ansi(15)
		}
		st.Attrs |= tui.AttrBold
		return st
	}
	if mode != "pulse" {
		return base
	}
	level := proxyMotionLevel(index, state, bucket, now)
	if level == 0 {
		return base
	}
	st := base
	if asciiOrMono {
		if level >= 0.02 {
			st.Attrs = (st.Attrs &^ tui.AttrDim) | tui.AttrBold
		} else if level <= -0.02 {
			st.Attrs = (st.Attrs &^ tui.AttrBold) | tui.AttrDim
		}
		return st
	}
	if st.FG.Kind == tui.ColorRGB && m.theme.Name != "colorblind" {
		st.FG = proxyMotionAdjustRGB(st.FG, level)
		return st
	}
	if level >= 0.02 {
		st.Attrs = (st.Attrs &^ tui.AttrDim) | tui.AttrBold
	} else if level <= -0.02 {
		st.Attrs = (st.Attrs &^ tui.AttrBold) | tui.AttrDim
	}
	return st
}
