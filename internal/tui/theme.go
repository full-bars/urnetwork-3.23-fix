package tui

import (
	"os"
	"strings"
)

// BorderSet is the set of runes a Box draws its frame with.
type BorderSet struct {
	H, V, TL, TR, BL, BR rune
}

var (
	// BorderSingle is the plain box-drawing frame.
	BorderSingle = BorderSet{H: '─', V: '│', TL: '┌', TR: '┐', BL: '└', BR: '┘'}
	// BorderRounded softens the corners.
	BorderRounded = BorderSet{H: '─', V: '│', TL: '╭', TR: '╮', BL: '╰', BR: '╯'}
	// BorderASCII is the fallback for terminals that cannot draw box glyphs.
	BorderASCII = BorderSet{H: '-', V: '|', TL: '+', TR: '+', BL: '+', BR: '+'}
)

// GraphSeriesColors holds the colors for one throughput graph series on a dark
// background: a history gradient that fades to the left, a brighter live tail,
// a warm accent for peak markers and labels, and a quiet zero line.
type GraphSeriesColors struct {
	HistoryDim Style
	HistoryMid Style
	History    Style
	Live       Style
	Peak       Style
	Zero       Style
}

// Theme maps the semantic roles the screen speaks in (this is fine, this is
// worth a look, this is broken) onto concrete styles, so widgets and screens
// never name a color. Swapping the Theme is the whole of NO_COLOR and dumb
// terminal support.
type Theme struct {
	Name   string
	OK     Style
	Warn   Style
	Bad    Style
	Dim    Style
	Accent Style
	Graph  Style
	Border Style
	// Frame is the border rune set for boxes.
	Frame BorderSet
	// ASCII selects the ASCII fallbacks in the widgets that have them
	// (sparklines, bars, graphs, table ellipsis), for terminals that cannot
	// draw block or braille glyphs.
	ASCII bool
	// IconOK, IconWarn and IconBad are the symbols painted beside state, so
	// no theme is read by color alone: a row that says ok, warn or bad always
	// differs by its symbol too. Zero means the theme has no symbol and the
	// caller falls back to its own.
	IconOK, IconWarn, IconBad rune
	// SeriesBytesFG, SeriesPacketsFG, SeriesV6FG and SeriesH1FG are the
	// graph curve colors: green for byte traffic, pink for packets, blue for
	// IPv6 and H1+. Zero means the theme has no fixed palette and callers fall
	// back to their own colors.
	SeriesBytesFG, SeriesPacketsFG, SeriesV6FG, SeriesH1FG Color
	// BillableGraph and TotalGraph hold the dark-background trace palettes for
	// the Overview Billable and Total traffic graphs.
	BillableGraph GraphSeriesColors
	TotalGraph    GraphSeriesColors
}

// DefaultTheme uses the 16 base colors for UI chrome, which every color
// terminal maps to the user's own palette, and bright truecolor graph series
// (cyan Total and green Billable) degraded to the terminal's advertised depth.
func DefaultTheme() Theme {
	return DefaultThemeDepth(DepthFromEnv(os.Getenv))
}

// DefaultThemeDepth returns the default theme with graph series colors
// adapted to depth.
func DefaultThemeDepth(depth Depth) Theme {
	return Theme{
		Name:          "default",
		OK:            Style{FG: Ansi(2)},
		Warn:          Style{FG: Ansi(3)},
		Bad:           Style{FG: Ansi(1)}.With(AttrBold),
		Dim:           Style{FG: Ansi(8)},
		Accent:        Style{FG: Ansi(6)}.With(AttrBold),
		Graph:         Style{FG: Ansi(10)},
		Border:        Style{FG: Ansi(8)},
		Frame:         BorderRounded,
		IconOK:        '•',
		IconWarn:      '!',
		IconBad:       '✗',
		BillableGraph: hexGraphSeriesDepth("#246B3A", "#2EA854", "#4ADE80", "#9BF6B8", "#FBBF24", "#475569", depth),
		TotalGraph:    hexGraphSeriesDepth("#155E75", "#0891B2", "#22D3EE", "#A5F3FC", "#FB923C", "#475569", depth),
	}
}

// MonoTheme carries no color and no attributes, and draws with ASCII only.
// It is for NO_COLOR and TERM=dumb, where even bold may be dropped or echoed.
func MonoTheme() Theme {
	return Theme{Name: "mono", Frame: BorderASCII, ASCII: true, IconOK: 'i', IconWarn: '!', IconBad: 'x'}
}

// ThemeFromEnv picks the theme for the environment: mono when NO_COLOR is set
// to anything non-empty (per no-color.org) or TERM is dumb or unset, otherwise
// the default adapted to the terminal's color depth.
func ThemeFromEnv(getenv func(string) string) Theme {
	if getenv("NO_COLOR") != "" {
		return MonoTheme()
	}
	if term := getenv("TERM"); term == "" || term == "dumb" {
		return MonoTheme()
	}
	return DefaultThemeDepth(DepthFromEnv(getenv))
}

// Level picks OK, Warn or Bad for a load fraction against two thresholds.
func (self Theme) Level(frac, warnAt, badAt float64) Style {
	switch {
	case frac >= badAt:
		return self.Bad
	case frac >= warnAt:
		return self.Warn
	}
	return self.OK
}

// hex parses "#rrggbb" into a truecolor. It is only fed the literals below, so
// a malformed one is a programming error and panics at start-up, in the test.
func hex(s string) Color {
	if len(s) != 7 || s[0] != '#' {
		panic("tui: bad color literal " + s)
	}
	var v uint32
	for _, c := range s[1:] {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= uint32(c - '0')
		case c >= 'a' && c <= 'f':
			v |= uint32(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= uint32(c-'A') + 10
		default:
			panic("tui: bad color literal " + s)
		}
	}
	return Color{Kind: ColorRGB, Value: v}
}

// paletteTheme builds a truecolor theme from one color per role. The terminal
// backend downgrades to 256 or 16 colors where truecolor is not available.
func paletteTheme(name, ok, warn, bad, dim, accent, graph, border string) Theme {
	return Theme{
		Name:     name,
		OK:       Style{FG: hex(ok)},
		Warn:     Style{FG: hex(warn)},
		Bad:      Style{FG: hex(bad)}.With(AttrBold),
		Dim:      Style{FG: hex(dim)},
		Accent:   Style{FG: hex(accent)}.With(AttrBold),
		Graph:    Style{FG: hex(graph)},
		Border:   Style{FG: hex(border)},
		Frame:    BorderRounded,
		IconOK:   '•',
		IconWarn: '!',
		IconBad:  '✗',
	}
}

func hexGraphSeries(dim, mid, recent, live, peak, zero string) GraphSeriesColors {
	return hexGraphSeriesDepth(dim, mid, recent, live, peak, zero, DepthTrue)
}

func hexGraphSeriesDepth(dim, mid, recent, live, peak, zero string, depth Depth) GraphSeriesColors {
	c := func(s string) Color { return ColorForDepth(hex(s), depth) }
	return GraphSeriesColors{
		HistoryDim: Style{FG: c(dim)},
		HistoryMid: Style{FG: c(mid)},
		History:    Style{FG: c(recent)},
		Live:       Style{FG: c(live)}.With(AttrBold),
		Peak:       Style{FG: c(peak)}.With(AttrBold),
		Zero:       Style{FG: c(zero)},
	}
}

// ColorForDepth degrades a truecolor ColorRGB to the nearest xterm-256 or
// ANSI-16 color when depth is Depth256 or Depth16. Non-RGB colors pass through.
func ColorForDepth(c Color, depth Depth) Color {
	if c.Kind != ColorRGB || depth == DepthTrue {
		return c
	}
	r, g, b := c.Components()
	if depth == Depth16 {
		return Ansi(nearestAnsi16(r, g, b))
	}
	return Xterm(nearestXterm256(r, g, b))
}

var xtermCubeLevels = [6]uint8{0, 95, 135, 175, 215, 255}

func nearestXterm256(r, g, b uint8) uint8 {
	bestIdx := uint8(16)
	bestDist := int(^uint(0) >> 1)
	for ri, rv := range xtermCubeLevels {
		for gi, gv := range xtermCubeLevels {
			for bi, bv := range xtermCubeLevels {
				dr := int(r) - int(rv)
				dg := int(g) - int(gv)
				db := int(b) - int(bv)
				d := dr*dr + dg*dg + db*db
				if d < bestDist {
					bestDist = d
					bestIdx = uint8(16 + 36*ri + 6*gi + bi)
				}
			}
		}
	}
	for i := 0; i < 24; i++ {
		v := 8 + 10*i
		dr := int(r) - v
		dg := int(g) - v
		db := int(b) - v
		d := dr*dr + dg*dg + db*db
		if d < bestDist {
			bestDist = d
			bestIdx = uint8(232 + i)
		}
	}
	return bestIdx
}

var ansi16RGB = [16][3]uint8{
	{0, 0, 0},
	{128, 0, 0},
	{0, 128, 0},
	{128, 128, 0},
	{0, 0, 128},
	{128, 0, 128},
	{0, 128, 128},
	{192, 192, 192},
	{128, 128, 128},
	{255, 0, 0},
	{0, 255, 0},
	{255, 255, 0},
	{0, 0, 255},
	{255, 0, 255},
	{0, 255, 255},
	{255, 255, 255},
}

func nearestAnsi16(r, g, b uint8) uint8 {
	bestIdx := uint8(7)
	bestDist := int(^uint(0) >> 1)
	for i := 1; i < len(ansi16RGB); i++ { // skip black (0) so foreground stays visible
		dr := int(r) - int(ansi16RGB[i][0])
		dg := int(g) - int(ansi16RGB[i][1])
		db := int(b) - int(ansi16RGB[i][2])
		d := dr*dr + dg*dg + db*db
		if d < bestDist {
			bestDist = d
			bestIdx = uint8(i)
		}
	}
	return bestIdx
}

// themeBuilders are the built-in themes in menu order. default, neon, amber,
// ice, high-contrast and colorblind lead the list, followed by classic dark
// palettes, with mono last.
var themeBuilders = []struct {
	name  string
	build func(Depth) Theme
}{
	{"default", DefaultThemeDepth},
	{"neon", NeonThemeDepth},
	{"amber", func(depth Depth) Theme {
		t := paletteTheme("amber", "#5eead4", "#fbbf24", "#f87171", "#948979", "#f59e0b", "#5eead4", "#6b5e4e")
		t.BillableGraph = hexGraphSeriesDepth("#1e635d", "#2d9a90", "#5eead4", "#a7f3d0", "#fde047", "#4f463b", depth)
		t.TotalGraph = hexGraphSeriesDepth("#854d0e", "#c27803", "#f59e0b", "#fde68a", "#fb7185", "#4f463b", depth)
		return t
	}},
	{"ice", func(depth Depth) Theme {
		t := paletteTheme("ice", "#7dd3fc", "#fb923c", "#f87171", "#7c8ea6", "#38bdf8", "#7dd3fc", "#475a73")
		t.BillableGraph = hexGraphSeriesDepth("#2b5c82", "#4e8ec2", "#7dd3fc", "#e0f2fe", "#fb923c", "#3e4e63", depth)
		t.TotalGraph = hexGraphSeriesDepth("#1d4b7a", "#2b6cb0", "#4a90e2", "#93c5fd", "#f97316", "#3e4e63", depth)
		return t
	}},
	{"high-contrast", func(depth Depth) Theme {
		return Theme{
			Name:          "high-contrast",
			OK:            Style{FG: Ansi(10)},
			Warn:          Style{FG: Ansi(11)},
			Bad:           Style{FG: Ansi(9)}.With(AttrBold),
			Dim:           Style{FG: Ansi(7)},
			Accent:        Style{FG: Ansi(14)}.With(AttrBold),
			Graph:         Style{FG: Ansi(10)},
			Border:        Style{FG: Ansi(15)},
			Frame:         BorderSingle,
			IconOK:        '•',
			IconWarn:      '!',
			IconBad:       '✗',
			BillableGraph: hexGraphSeriesDepth("#2d7a3e", "#3cb856", "#5cff7a", "#c4ffcf", "#ffee58", "#64748b", depth),
			TotalGraph:    hexGraphSeriesDepth("#1b6b82", "#22a8c9", "#4deeff", "#c4faff", "#ffab40", "#64748b", depth),
		}
	}},
	// colorblind uses the Okabe-Ito palette: blue, orange and yellow, never red
	// against green, so roles and graph series stay apart for red-green color
	// blindness. State icons carry the meaning too.
	{"colorblind", func(depth Depth) Theme {
		return Theme{
			Name:          "colorblind",
			OK:            Style{FG: hex("#0072b2")},                // blue
			Warn:          Style{FG: hex("#e69f00")},                // orange
			Bad:           Style{FG: hex("#f0e442")}.With(AttrBold), // yellow
			Dim:           Style{FG: hex("#999999")},
			Accent:        Style{FG: hex("#56b4e9")}.With(AttrBold), // sky blue
			Graph:         Style{FG: hex("#56b4e9")},
			Border:        Style{FG: hex("#999999")},
			Frame:         BorderRounded,
			IconOK:        '•',
			IconWarn:      '!',
			IconBad:       '✗',
			BillableGraph: hexGraphSeriesDepth("#285a7a", "#3e88b5", "#56b4e9", "#a6dcfa", "#f0e442", "#555555", depth),
			TotalGraph:    hexGraphSeriesDepth("#825500", "#b87a00", "#e69f00", "#ffd166", "#ff8c42", "#555555", depth),
		}
	}},
	{"nord", func(depth Depth) Theme {
		t := paletteTheme("nord", "#a3be8c", "#ebcb8b", "#bf616a", "#616e88", "#88c0d0", "#a3be8c", "#4c566a")
		t.BillableGraph = hexGraphSeriesDepth("#4e6e58", "#759e78", "#a3be8c", "#cde6b8", "#ebcb8b", "#4c566a", depth)
		t.TotalGraph = hexGraphSeriesDepth("#436475", "#6396ad", "#88c0d0", "#bce6f2", "#e09172", "#4c566a", depth)
		return t
	}},
	{"gruvbox", func(depth Depth) Theme {
		t := paletteTheme("gruvbox", "#b8bb26", "#fabd2f", "#fb4934", "#928374", "#8ec07c", "#b8bb26", "#665c54")
		t.BillableGraph = hexGraphSeriesDepth("#64691e", "#8f9424", "#b8bb26", "#e0e368", "#fabd2f", "#5a524c", depth)
		t.TotalGraph = hexGraphSeriesDepth("#4a6e54", "#6b9c74", "#8ec07c", "#c0e8b2", "#fe8019", "#5a524c", depth)
		return t
	}},
	{"dracula", func(depth Depth) Theme {
		t := paletteTheme("dracula", "#50fa7b", "#f1fa8c", "#ff5555", "#6272a4", "#bd93f9", "#50fa7b", "#44475a")
		t.BillableGraph = hexGraphSeriesDepth("#28703c", "#3cb85b", "#50fa7b", "#99ffb4", "#ffb86c", "#4d526b", depth)
		t.TotalGraph = hexGraphSeriesDepth("#3a6e7d", "#62adc2", "#8be9fd", "#c4f6ff", "#f1fa8c", "#4d526b", depth)
		return t
	}},
	{"solarized-dark", func(depth Depth) Theme {
		t := paletteTheme("solarized-dark", "#859900", "#b58900", "#dc322f", "#586e75", "#2aa198", "#859900", "#586e75")
		t.BillableGraph = hexGraphSeriesDepth("#566608", "#758a05", "#9ab312", "#c7e04a", "#f28b50", "#3a5661", depth)
		t.TotalGraph = hexGraphSeriesDepth("#1c6660", "#228c84", "#2ec4b6", "#7be8de", "#f5c242", "#3a5661", depth)
		return t
	}},
	{"tokyo-night", func(depth Depth) Theme {
		t := paletteTheme("tokyo-night", "#9ece6a", "#e0af68", "#f7768e", "#565f89", "#7dcfff", "#9ece6a", "#414868")
		t.BillableGraph = hexGraphSeriesDepth("#4e6b38", "#759c52", "#9ece6a", "#cbf0a3", "#e0af68", "#485175", depth)
		t.TotalGraph = hexGraphSeriesDepth("#3b647d", "#5c99bd", "#7dcfff", "#bce8ff", "#ff9e64", "#485175", depth)
		return t
	}},
	{"mono", func(Depth) Theme { return MonoTheme() }},
}

// Depth is the color depth of the terminal.
type Depth int

const (
	// DepthTrue is 24-bit color.
	DepthTrue Depth = iota
	// Depth256 is the xterm 256 color palette.
	Depth256
	// Depth16 is the base ANSI palette.
	Depth16
)

// neonRole is one color of the neon theme at every depth: the truecolor value
// the theme is designed in, the xterm 256 entry nearest to it (a cube or gray
// cell) and the base ANSI index nearest to it. The 256 entry is spelled out so
// a 256 color terminal shows the intended hue rather than whatever automatic
// downsampling picks for it.
type neonRole struct {
	hex  string
	x256 uint8
	a16  uint8
}

// neonPalette is the URnetwork brand palette per role on the near black
// background the theme is designed for: green #87FB67, pale lime #EFF7BB,
// coral #FF6F7A, blue #007ACC and #0099FF, and two grays for dim text and
// borders. The green carries traffic, the coral packets, and the blues IPv6
// and H1+.
var neonPalette = struct {
	ok, warn, bad, dim, accent, graph, border neonRole
	bytes, packets, v6, h1                    neonRole
}{
	ok:      neonRole{"#87FB67", 119, 10},
	warn:    neonRole{"#EFF7BB", 229, 11},
	bad:     neonRole{"#FF6F7A", 204, 9},
	dim:     neonRole{"#8B949E", 246, 8},
	accent:  neonRole{"#0099FF", 33, 14},
	graph:   neonRole{"#87FB67", 119, 10},
	border:  neonRole{"#7D8A9E", 103, 8},
	bytes:   neonRole{"#87FB67", 119, 10},
	packets: neonRole{"#FF6F7A", 204, 13},
	v6:      neonRole{"#007ACC", 32, 6},
	h1:      neonRole{"#0099FF", 33, 14},
}

func (r neonRole) color(depth Depth) Color {
	switch depth {
	case Depth256:
		return Xterm(r.x256)
	case Depth16:
		return Ansi(r.a16)
	}
	return hex(r.hex)
}

var neonGraphPalette = struct {
	billDim, billMid, bill, billLive, billPeak neonRole
	totDim, totMid, tot, totLive, totPeak      neonRole
	zero                                       neonRole
}{
	billDim:  neonRole{"#0E6B78", 24, 6},
	billMid:  neonRole{"#00A8C6", 38, 6},
	bill:     neonRole{"#00E5FF", 45, 14},
	billLive: neonRole{"#99F6FF", 159, 14},
	billPeak: neonRole{"#FFD166", 221, 11},
	totDim:   neonRole{"#8A1C5E", 89, 5},
	totMid:   neonRole{"#C92A8A", 162, 5},
	tot:      neonRole{"#FF4DC4", 206, 13},
	totLive:  neonRole{"#FFA3E0", 218, 13},
	totPeak:  neonRole{"#FFE066", 221, 11},
	zero:     neonRole{"#3B4450", 238, 8},
}

// NeonTheme returns the URnetwork Neon theme at truecolor depth.
func NeonTheme() Theme { return NeonThemeDepth(DepthTrue) }

// NeonThemeDepth returns the neon theme in the best depth the terminal can
// show, so the accents stay the intended hue on a 256 or 16 color terminal
// instead of being left to automatic downsampling.
func NeonThemeDepth(depth Depth) Theme {
	p := neonPalette
	gp := neonGraphPalette
	return Theme{
		Name:            "neon",
		OK:              Style{FG: p.ok.color(depth)},
		Warn:            Style{FG: p.warn.color(depth)},
		Bad:             Style{FG: p.bad.color(depth)}.With(AttrBold),
		Dim:             Style{FG: p.dim.color(depth)},
		Accent:          Style{FG: p.accent.color(depth)}.With(AttrBold),
		Graph:           Style{FG: p.graph.color(depth)},
		Border:          Style{FG: p.border.color(depth)},
		Frame:           BorderRounded,
		IconOK:          '•',
		IconWarn:        '!',
		IconBad:         '✗',
		SeriesBytesFG:   p.bytes.color(depth),
		SeriesPacketsFG: p.packets.color(depth),
		SeriesV6FG:      p.v6.color(depth),
		SeriesH1FG:      p.h1.color(depth),
		BillableGraph: GraphSeriesColors{
			HistoryDim: Style{FG: gp.billDim.color(depth)},
			HistoryMid: Style{FG: gp.billMid.color(depth)},
			History:    Style{FG: gp.bill.color(depth)},
			Live:       Style{FG: gp.billLive.color(depth)}.With(AttrBold),
			Peak:       Style{FG: gp.billPeak.color(depth)}.With(AttrBold),
			Zero:       Style{FG: gp.zero.color(depth)},
		},
		TotalGraph: GraphSeriesColors{
			HistoryDim: Style{FG: gp.totDim.color(depth)},
			HistoryMid: Style{FG: gp.totMid.color(depth)},
			History:    Style{FG: gp.tot.color(depth)},
			Live:       Style{FG: gp.totLive.color(depth)}.With(AttrBold),
			Peak:       Style{FG: gp.totPeak.color(depth)}.With(AttrBold),
			Zero:       Style{FG: gp.zero.color(depth)},
		},
	}
}

// NeonThemeFromEnv returns the neon theme in the depth the terminal reports.
func NeonThemeFromEnv(getenv func(string) string) Theme {
	return NeonThemeDepth(DepthFromEnv(getenv))
}

// HeatmapPalette holds the Palette A ("lit on dark") colors for the Proxies
// heatmap's health and IPv6 layers at one terminal color depth. Live proxies
// carry the bright accents while dead proxies recede into dark slate, so live
// and dead stay distinct by lightness as well as hue.
type HeatmapPalette struct {
	UpUDPOK          Color
	UpUnchecked      Color
	UpNoUDP          Color
	Dead             Color
	Connecting       Color
	Degraded         Color
	Parked           Color
	UpUDPOKRamp      [8]Color
	UpUncheckedRamp  [8]Color
	IPv6YesUDPOK     Color
	IPv6YesUnchecked Color
	IPv6YesNoUDP     Color
	IPv6No           Color
	IPv6Unknown      Color
}

var heatmapPaletteRoles = struct {
	upUDPOK          neonRole
	upUnchecked      neonRole
	upNoUDP          neonRole
	dead             neonRole
	connecting       neonRole
	degraded         neonRole
	parked           neonRole
	upUDPOKRamp      [8]neonRole
	upUncheckedRamp  [8]neonRole
	ipv6YesUDPOK     neonRole
	ipv6YesUnchecked neonRole
	ipv6YesNoUDP     neonRole
	ipv6No           neonRole
	ipv6Unknown      neonRole
}{
	upUDPOK:     neonRole{"#87FB67", 119, 10},
	upUnchecked: neonRole{"#4C9A3A", 71, 2},
	upNoUDP:     neonRole{"#EFF7BB", 229, 11},
	dead:        neonRole{"#1C232B", 235, 8},
	connecting:  neonRole{"#0099FF", 33, 12},
	degraded:    neonRole{"#007ACC", 32, 6},
	parked:      neonRole{"#4B5563", 240, 7},
	upUDPOKRamp: [8]neonRole{
		{"#87FB67", 119, 10},
		{"#8DFB6F", 119, 10},
		{"#94FC78", 119, 10},
		{"#9BFC81", 120, 10},
		{"#A3FD8B", 120, 10},
		{"#ABFD95", 156, 10},
		{"#B4FE9F", 156, 10},
		{"#BDFEA9", 157, 10},
	},
	upUncheckedRamp: [8]neonRole{
		{"#4C9A3A", 71, 2},
		{"#52A23F", 71, 2},
		{"#58AA44", 71, 2},
		{"#5FB24A", 77, 2},
		{"#66BA50", 77, 2},
		{"#6DC356", 113, 2},
		{"#74CB5C", 113, 2},
		{"#7CD363", 114, 2},
	},
	ipv6YesUDPOK:     neonRole{"#0099FF", 33, 12},
	ipv6YesUnchecked: neonRole{"#2F6F9F", 25, 4},
	ipv6YesNoUDP:     neonRole{"#EFF7BB", 229, 11},
	ipv6No:           neonRole{"#5B6674", 242, 7},
	ipv6Unknown:      neonRole{"#16324D", 17, 6},
}

// HeatmapPaletteDepth returns the Palette A heatmap colors for depth.
func HeatmapPaletteDepth(depth Depth) HeatmapPalette {
	r := heatmapPaletteRoles
	p := HeatmapPalette{
		UpUDPOK:          r.upUDPOK.color(depth),
		UpUnchecked:      r.upUnchecked.color(depth),
		UpNoUDP:          r.upNoUDP.color(depth),
		Dead:             r.dead.color(depth),
		Connecting:       r.connecting.color(depth),
		Degraded:         r.degraded.color(depth),
		Parked:           r.parked.color(depth),
		IPv6YesUDPOK:     r.ipv6YesUDPOK.color(depth),
		IPv6YesUnchecked: r.ipv6YesUnchecked.color(depth),
		IPv6YesNoUDP:     r.ipv6YesNoUDP.color(depth),
		IPv6No:           r.ipv6No.color(depth),
		IPv6Unknown:      r.ipv6Unknown.color(depth),
	}
	for i := range r.upUDPOKRamp {
		p.UpUDPOKRamp[i] = r.upUDPOKRamp[i].color(depth)
		p.UpUncheckedRamp[i] = r.upUncheckedRamp[i].color(depth)
	}
	return p
}

// HeatmapPaletteFromEnv returns the Palette A heatmap colors for the depth the
// terminal reports in the environment.
func HeatmapPaletteFromEnv(getenv func(string) string) HeatmapPalette {
	return HeatmapPaletteDepth(DepthFromEnv(getenv))
}

// DepthFromEnv reads the depth a terminal advertises: COLORTERM truecolor or
// 24bit means truecolor, a TERM naming direct, truecolor, 24bit or 256 colors
// says the same, an empty TERM means mono, and any other TERM is assumed to
// have the 256 color palette that the base terminals ship with.
func DepthFromEnv(getenv func(string) string) Depth {
	if v := strings.ToLower(getenv("COLORTERM")); v == "truecolor" || v == "24bit" {
		return DepthTrue
	}
	term := strings.ToLower(getenv("TERM"))
	switch {
	case strings.Contains(term, "direct"), strings.Contains(term, "truecolor"), strings.Contains(term, "24bit"):
		return DepthTrue
	case strings.Contains(term, "256"):
		return Depth256
	case term == "":
		return Depth16
	}
	return Depth256
}

// ThemeNames lists the built-in themes in the order the menu cycles them.
func ThemeNames() []string {
	out := make([]string, len(themeBuilders))
	for i, t := range themeBuilders {
		out[i] = t.name
	}
	return out
}

// ThemeByName returns the built-in theme called name at the terminal's
// advertised color depth; ok is false for an unknown name.
func ThemeByName(name string) (Theme, bool) {
	return ThemeByNameDepth(name, DepthFromEnv(os.Getenv))
}

// ThemeByNameDepth returns the built-in theme called name with graph series
// colors adapted to depth; ok is false for an unknown name.
func ThemeByNameDepth(name string, depth Depth) (Theme, bool) {
	for _, t := range themeBuilders {
		if t.name == name {
			return t.build(depth), true
		}
	}
	return Theme{}, false
}
