package urnettools

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

// The `m` menu: pick the color theme and the graph style. Changes apply at once,
// so the screen behind the menu is the preview, and are saved as they are made.

const (
	topMenuTheme = iota
	topMenuGraph
	topMenuAfterglow
	topMenuMotion
	topMenuHeatmap
	topMenuView
	topMenuScan
	topMenuResetLifetime
	topMenuResetClients
	topMenuRows
)

// applySettings adopts saved settings. The theme is left alone when the
// environment forced one (NO_COLOR, a dumb terminal): that is the user's
// explicit request and outranks a saved preference.
func (m *topModel) applySettings(s topSettings) {
	m.savedTheme = s.Theme
	if s.Theme != "" && !m.themeLocked {
		if th, ok := tui.ThemeByName(s.Theme); ok {
			m.theme = th
		}
	}
	if g, ok := tui.GraphSymbolsByName(s.Graph); ok {
		m.graph = g
	}
	if id, ok := topStyleByName(s.Style); ok {
		m.viewStyle = id
	}
	m.proxyAfterglowSeconds = s.ProxyAfterglowSeconds
	m.proxyMotion = s.ProxyMotion
	m.proxyHeatmapStyle = s.ProxyHeatmapStyle
	m.proxyHeatmapView = s.ProxyHeatmapView
	m.setHeatmapView(s.ProxyHeatmapView)
	if level, ok := topGraphWindowIndex(s.GraphWindow); ok {
		m.winLevel = level
	}
	m.layout = topLayout{SideWidth: s.LayoutSideWidth, Dividers: s.LayoutDividers}
	m.logoSetting = s.Logo
}

func (m *topModel) settings() topSettings {
	theme := m.theme.Name
	if m.themeLocked {
		theme = m.savedTheme
	}
	return topSettings{Theme: theme, Style: string(m.viewStyle), Graph: m.graph.String(), GraphWindow: topGraphWindowNames[m.winLevel], ProxyAfterglowSeconds: m.proxyAfterglowSeconds, ProxyMotion: m.proxyMotion, ProxyHeatmapStyle: m.proxyHeatmapStyle, ProxyHeatmapView: m.proxyHeatmapView, LayoutSideWidth: m.layout.SideWidth, LayoutDividers: m.layout.Dividers, Logo: m.logoSetting}
}

func (m *topModel) motionMode() string {
	if m.proxyMotion == "" {
		return "pulse"
	}
	return m.proxyMotion
}

// saveSettings writes the choice just made, so the next run starts on the same
// graph window. A failure is reported on the footer row, never a stop.
func (m *topModel) saveSettings() {
	if err := saveTopSettings(m.settingsPath, m.settings()); err != nil {
		m.setNotice("could not save: " + err.Error())
	}
}

// menuHandle applies one input event while the menu is open. It reports whether
// the menu consumed it; quit keys pass through so q and Ctrl-C always work.
func (m *topModel) menuHandle(ev tcellui.Event) (consumed bool) {
	switch ev.Kind {
	case tcellui.EventMouse:
		// The menu takes every mouse event, so a click never leaks a zoom
		// toggle or a quit from under the overlay.
		if ev.Action == tcellui.MousePress {
			m.menuClick(ev)
		}
		return true
	case tcellui.EventKey:
		if ev.Key == tcellui.KeyCtrlC {
			return false
		}
		if m.resetLifetimeConfirm {
			m.resetLifetimeConfirm = false
			m.menuNote = "reset cancelled"
			return true
		}
		switch ev.Key {
		case tcellui.KeyCtrlC:
			return false
		case tcellui.KeyEsc:
			m.menu = false
		case tcellui.KeyUp, tcellui.KeyBacktab:
			m.menuMove(-1)
		case tcellui.KeyDown, tcellui.KeyTab:
			m.menuMove(1)
		case tcellui.KeyLeft:
			m.menuCycle(-1)
		case tcellui.KeyRight, tcellui.KeyEnter:
			m.menuCycle(1)
		}
		return true
	case tcellui.EventRune:
		if m.resetLifetimeConfirm {
			m.resetLifetimeConfirm = false
			if ev.Rune == 'R' {
				if m.menuSel == topMenuResetClients {
					m.resetLifetimeClients()
				} else {
					m.resetLifetimeTraffic()
				}
			} else {
				m.menuNote = "reset cancelled"
			}
			return true
		}
		switch ev.Rune {
		case 'q', 'Q':
			return false
		case 'm':
			m.menu = false
		case 'M':
			m.mouse = !m.mouse
		case 'k', 'K':
			m.menuMove(-1)
		case 'j', 'J':
			m.menuMove(1)
		case 'h', 'H':
			m.menuCycle(-1)
		case 'l', 'L', ' ':
			m.menuCycle(1)
		}
		return true
	}
	return false
}

func (m *topModel) menuClick(ev tcellui.Event) {
	r := m.menuRect
	if ev.X < r.X || ev.X >= r.X+r.W || ev.Y < r.Y || ev.Y >= r.Y+r.H {
		m.menu = false
		m.resetLifetimeConfirm = false
		return
	}
	// The last inner line holds the key hints, which cover a row on a very
	// short terminal.
	row := ev.Y - r.Y - 1
	if ev.Button != tcellui.MouseLeft || ev.X == r.X || ev.X == r.X+r.W-1 || row < 0 || row >= topMenuRows || row >= r.H-3 {
		return
	}
	// A click only ever asks for a reset. Confirming stays on the keyboard.
	m.resetLifetimeConfirm = false
	m.menuSel = row
	step := 1
	if x := m.menuArrowX[row]; ev.X >= x && ev.X < x+2 {
		step = -1
	}
	m.menuCycle(step)
}

func (m *topModel) menuMove(d int) {
	m.menuSel = ((m.menuSel+d)%topMenuRows + topMenuRows) % topMenuRows
	m.menuNote = ""
}

// menuCycle steps the selected row one choice along its list, wrapping.
func (m *topModel) menuCycle(d int) {
	m.menuNote = ""
	switch m.menuSel {
	case topMenuTheme:
		if m.themeLocked {
			m.menuNote = "theme fixed by NO_COLOR or TERM"
			return
		}
		names := tui.ThemeNames()
		i := slices.Index(names, m.theme.Name)
		th, _ := tui.ThemeByName(names[((i+d)%len(names)+len(names))%len(names)])
		m.theme = th
	case topMenuGraph:
		n := len(tui.GraphSymbolNames)
		m.graph = tui.GraphSymbols(((int(m.graph)+d)%n + n) % n)
	case topMenuAfterglow:
		seconds := m.proxyAfterglowSeconds
		if seconds == 0 {
			seconds = defaultProxyAfterglowSeconds
		}
		m.proxyAfterglowSeconds = (seconds-1+d+60)%60 + 1
	case topMenuMotion:
		modes := []string{"off", "flash", "pulse"}
		i := slices.Index(modes, m.motionMode())
		m.proxyMotion = modes[((i+d)%len(modes)+len(modes))%len(modes)]
	case topMenuHeatmap:
		n := len(heatmapStyles)
		i := slices.Index(heatmapStyles[:], m.proxyHeatmapStyle)
		if i < 0 {
			i = 0
		}
		m.proxyHeatmapStyle = heatmapStyles[((i+d)%n+n)%n]
	case topMenuView:
		n := len(heatmapViews)
		i := slices.Index(heatmapViews[:], m.activeHeatmapView())
		if i < 0 {
			i = 0
		}
		v := heatmapViews[((i+d)%n+n)%n]
		m.proxyHeatmapView = v
		m.setHeatmapView(v)
	case topMenuScan:
		m.triggerProxyScan()
		return
	case topMenuResetLifetime:
		m.resetLifetimeConfirm = true
		m.menuNote = "Press uppercase R to reset lifetime traffic"
		return
	case topMenuResetClients:
		m.resetLifetimeConfirm = true
		m.menuNote = "Press uppercase R to reset unique clients"
		return
	}
	if err := saveTopSettings(m.settingsPath, m.settings()); err != nil {
		m.menuNote = "could not save: " + err.Error()
	}
}

// topResetTimeout bounds the wait for a reset reply. The request is not
// abandoned when it expires: a provider still applying a reset keeps going, so
// a deadline is reported as "still applying", never as a failure.
var topResetTimeout = 30 * time.Second

// sendTopResetRequest is a seam for tests. The request itself is unchanged;
// only the wait now happens off the UI goroutine.
var sendTopResetRequest = func(sockPath string, req controlRequest) (controlResponse, error) {
	return sendSocketRequestTimeout(sockPath, req, topResetTimeout)
}

func (m *topModel) resetLifetimeClients() {
	m.queueReset("reset_unique_clients", "unique clients reset", "resetting unique clients...")
}

func (m *topModel) resetLifetimeTraffic() {
	m.queueReset("reset_lifetime_traffic", "lifetime traffic reset", "resetting lifetime traffic...")
}

// queueReset hands a reset to the run loop, which sends it on its own
// goroutine. A large store can take longer than a socket timeout, and the menu
// must stay responsive while the provider applies it.
func (m *topModel) queueReset(cmd, done, pending string) {
	p := m.provider()
	if p.StateDir == "" {
		m.menuNote = "no provider selected"
		return
	}
	m.resetPending = &topResetPending{
		gen:      m.gen,
		sockPath: filepath.Join(p.StateDir, "provider.sock"),
		cmd:      cmd,
		done:     done,
		menu:     m.openMenuReply(),
	}
	m.menuNote = pending
}

// drawMenu draws the menu centered over the screen.
func (m *topModel) drawMenu(b *tui.Buffer) {
	th := m.theme
	type row struct{ label, value string }
	seconds := m.proxyAfterglowSeconds
	if seconds == 0 {
		seconds = defaultProxyAfterglowSeconds
	}
	rows := [topMenuRows]row{
		topMenuTheme:         {"Theme", m.theme.Name},
		topMenuGraph:         {"Graph style", m.graph.String()},
		topMenuAfterglow:     {"Dot fade time", strconv.Itoa(seconds) + " s"},
		topMenuMotion:        {"Dot motion", m.motionMode()},
		topMenuHeatmap:       {"Heatmap style", m.proxyHeatmapStyle.String()},
		topMenuView:          {"Heatmap view", m.activeHeatmapView().String()},
		topMenuScan:          {"Capability scan", "press Enter"},
		topMenuResetLifetime: {"Reset traffic", "confirm"},
		topMenuResetClients:  {"Reset clients", "confirm"},
	}
	// One hint under the rows says what the selected item changes, in words and
	// with its current value, so a number such as the fade time explains itself.
	hints := [topMenuRows][3]string{
		topMenuTheme:         {"The colors of the whole dashboard.", "", ""},
		topMenuGraph:         {"The symbols the graphs are drawn with.", "", ""},
		topMenuAfterglow:     {fmt.Sprintf("A bright dot fades out over %d s after", seconds), "its proxy's traffic drops.", "Steady traffic stays lit."},
		topMenuMotion:        {"Animate active proxy dots.", "Choose off, flash, or pulse.", ""},
		topMenuHeatmap:       {"How the proxy dots are laid out and drawn.", "Glow is the classic grid.", ""},
		topMenuView:          {"What the Proxies heatmap shows.", "Health, IPv6, linked maps, probe coverage.", ""},
		topMenuScan:          {"Start a UDP and IPv6 scan on the selected provider.", "The heatmap sweeps until it finishes.", ""},
		topMenuResetLifetime: {"Reset saved billed and moved totals.", "Confirm with uppercase R.", ""},
		topMenuResetClients:  {"Reset the saved client count.", "Confirm with uppercase R.", ""},
	}
	const w = 46
	h := topMenuRows + 9
	note := m.menuNote
	switch {
	case note != "":
	case m.themeLocked:
		note = "theme fixed by NO_COLOR or TERM"
	case th.ASCII && m.graph != tui.GraphTTY:
		note = "this terminal draws graphs as tty"
	}
	rect := tui.Rect{X: max((b.Width()-w)/2, 0), Y: max((b.Height()-h)/2, 0), W: min(w, b.Width()), H: min(h, b.Height())}
	m.menuRect = rect
	panel := b.Sub(rect)
	panel.Fill(panel.Rect(), ' ', tui.Style{})
	in := tui.DrawBox(panel, "Menu", th.Frame, th.Border, th.Accent, th.ASCII)

	marker, left, right := "▸ ", "◂ ", " ▸"
	if th.ASCII {
		marker, left, right = "> ", "< ", " >"
	}
	for i, r := range rows {
		style, lead := th.Dim, "  "
		if i == m.menuSel {
			style, lead = th.Accent, marker
		}
		x := in.Put(lead+r.label, 0, i, style)
		vx := max(x+1, 20)
		m.menuArrowX[i] = rect.X + 1 + vx
		in.Put(tui.Truncate(left+r.value+right, max(in.Width()-vx, 0), th.ASCII), vx, i, tui.Style{})
	}
	hint := hints[min(max(m.menuSel, 0), topMenuRows-1)]
	for i, line := range hint {
		if line != "" {
			in.Put(tui.Truncate("  "+line, in.Width(), th.ASCII), 0, topMenuRows+i, th.Dim)
		}
	}
	// The palette as the screen will use it: one word per role, in its own style.
	y := topMenuRows + 4
	x := in.Put("  ", 0, y, tui.Style{})
	for _, sw := range []struct {
		word  string
		style tui.Style
	}{{"ok", th.OK}, {"warn", th.Warn}, {"bad", th.Bad}, {"accent", th.Accent}, {"graph", th.Graph}, {"dim", th.Dim}} {
		x = in.Put(sw.word+" ", x, y, sw.style)
	}
	if note != "" {
		in.Put(tui.Truncate(" "+note, in.Width(), th.ASCII), 0, y+1, th.Warn)
	}
	keys := " ↑↓ select   ←→ change   Esc close"
	if th.ASCII {
		keys = " j/k select   h/l change   Esc close"
	}
	in.Put(tui.Truncate(keys, in.Width(), th.ASCII), 0, in.Height()-1, th.Dim)
}
