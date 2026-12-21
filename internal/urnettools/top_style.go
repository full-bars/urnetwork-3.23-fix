package urnettools

import (
	"strings"

	"github.com/urnetwork/connect/internal/tui"
)

// topStyleID names one dashboard visual style for page 1 and pages 4, 5, 6.
// The registry is a slice so additional concept styles can be added without
// changing the selection, persistence or cycling plumbing.
type topStyleID string

const (
	topStyleSplit topStyleID = "split"
	topStyleBlend topStyleID = "blend"
)

type topStyleSpec struct {
	ID          topStyleID
	Name        string
	Description string
}

var topStyles = []topStyleSpec{
	{
		ID:          topStyleSplit,
		Name:        "split",
		Description: "Classic split layout",
	},
	{
		ID:          topStyleBlend,
		Name:        "blend",
		Description: "Scoreboard layout with Stacks two-colour graphs",
	},
}

// Blend family colours (owner decisions, 2026-12-21):
// IPv4 #508CEE (blue) and IPv6 #C1F28C (leaf).
var (
	blendIPv4Color     = tui.RGB(0x50, 0x8C, 0xEE)
	blendIPv6Color     = tui.RGB(0xC1, 0xF2, 0x8C)
	blendFallbackColor = tui.RGB(0xA6, 0xB8, 0xC8)
	blendNumeralColor  = tui.RGB(0xF2, 0xF5, 0xFA)
)

// topStyleNames returns the canonical names of all registered styles.
func topStyleNames() []string {
	out := make([]string, len(topStyles))
	for i, s := range topStyles {
		out[i] = s.Name
	}
	return out
}

// topStyleByName resolves a style name (case-insensitive) to its ID.
func topStyleByName(name string) (topStyleID, bool) {
	v := strings.ToLower(strings.TrimSpace(name))
	if v == "scoreboard" {
		return topStyleBlend, true
	}
	for _, s := range topStyles {
		if strings.EqualFold(s.Name, v) || strings.EqualFold(string(s.ID), v) {
			return s.ID, true
		}
	}
	return "", false
}

// currentStyle returns the active style, defaulting to the classic split view.
func (m *topModel) currentStyle() topStyleID {
	if m.viewStyle == "" {
		return topStyleSplit
	}
	return m.viewStyle
}

// styleName returns the display name of the active style.
func (m *topModel) styleName() string {
	id := m.currentStyle()
	for _, s := range topStyles {
		if s.ID == id {
			return s.Name
		}
	}
	return string(topStyleSplit)
}

func (m *topModel) isBlendStyle() bool {
	return m.currentStyle() == topStyleBlend
}

// cycleStyle steps through the registered styles, wrapping at both ends.
func (m *topModel) cycleStyle(delta int) {
	if len(topStyles) == 0 {
		return
	}
	cur := 0
	id := m.currentStyle()
	for i, s := range topStyles {
		if s.ID == id {
			cur = i
			break
		}
	}
	next := ((cur+delta)%len(topStyles) + len(topStyles)) % len(topStyles)
	m.viewStyle = topStyles[next].ID
	m.setNotice("Style: " + topStyles[next].Name + " (" + topStyles[next].Description + ")")
}

// blendPalette returns the styles for IPv4, IPv6, nil-v6 fallback bars and
// big white rate numerals, degrading cleanly on ASCII or mono themes.
func blendPalette(th tui.Theme) (v4, v6, fallback, numeral tui.Style) {
	if th.ASCII || th.Name == "mono" {
		return th.Graph, th.Accent.With(tui.AttrBold), th.Dim, tui.Style{Attrs: tui.AttrBold}
	}
	return tui.Style{FG: blendIPv4Color},
		tui.Style{FG: blendIPv6Color},
		tui.Style{FG: blendFallbackColor},
		tui.Style{FG: blendNumeralColor, Attrs: tui.AttrBold}
}
