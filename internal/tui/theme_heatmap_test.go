package tui

import "testing"

func TestHeatmapPaletteDepthTrueColors(t *testing.T) {
	p := HeatmapPaletteDepth(DepthTrue)
	checks := []struct {
		name string
		got  Color
		want string
	}{
		{"UpUDPOK", p.UpUDPOK, "#87FB67"},
		{"UpUnchecked", p.UpUnchecked, "#4C9A3A"},
		{"UpNoUDP", p.UpNoUDP, "#EFF7BB"},
		{"Dead", p.Dead, "#1C232B"},
		{"Connecting", p.Connecting, "#0099FF"},
		{"Degraded", p.Degraded, "#007ACC"},
		{"Parked", p.Parked, "#4B5563"},
		{"IPv6YesUDPOK", p.IPv6YesUDPOK, "#C1F28C"},
		{"IPv6YesUnchecked", p.IPv6YesUnchecked, "#6ED96A"},
		{"IPv6YesNoUDP", p.IPv6YesNoUDP, "#F5C451"},
		{"IPv6No", p.IPv6No, "#508CEE"},
		{"IPv6Unknown", p.IPv6Unknown, "#333A44"},
	}
	for _, tc := range checks {
		want := hex(tc.want)
		if tc.got != want {
			t.Errorf("%s = %+v, want %s (%+v)", tc.name, tc.got, tc.want, want)
		}
	}
	if p.UpUDPOKRamp[0] != p.UpUDPOK {
		t.Errorf("UpUDPOKRamp[0] = %+v, want UpUDPOK %+v", p.UpUDPOKRamp[0], p.UpUDPOK)
	}
	if p.UpUncheckedRamp[0] != p.UpUnchecked {
		t.Errorf("UpUncheckedRamp[0] = %+v, want UpUnchecked %+v", p.UpUncheckedRamp[0], p.UpUnchecked)
	}
}

func TestHeatmapPaletteDepth256And16(t *testing.T) {
	p256 := HeatmapPaletteDepth(Depth256)
	want256 := []struct {
		name string
		got  Color
		idx  uint8
	}{
		{"UpUDPOK", p256.UpUDPOK, 119},
		{"UpUnchecked", p256.UpUnchecked, 71},
		{"UpNoUDP", p256.UpNoUDP, 229},
		{"Dead", p256.Dead, 235},
		{"Connecting", p256.Connecting, 33},
		{"Degraded", p256.Degraded, 32},
		{"Parked", p256.Parked, 240},
		{"IPv6YesUDPOK", p256.IPv6YesUDPOK, 156},
		{"IPv6YesUnchecked", p256.IPv6YesUnchecked, 77},
		{"IPv6YesNoUDP", p256.IPv6YesNoUDP, 221},
		{"IPv6No", p256.IPv6No, 69},
		{"IPv6Unknown", p256.IPv6Unknown, 237},
	}
	for _, tc := range want256 {
		if tc.got != Xterm(tc.idx) {
			t.Errorf("256 %s = %+v, want Xterm(%d)", tc.name, tc.got, tc.idx)
		}
	}

	p16 := HeatmapPaletteDepth(Depth16)
	want16 := []struct {
		name string
		got  Color
		idx  uint8
	}{
		{"UpUDPOK", p16.UpUDPOK, 10},
		{"UpUnchecked", p16.UpUnchecked, 2},
		{"UpNoUDP", p16.UpNoUDP, 11},
		{"Dead", p16.Dead, 8},
		{"Connecting", p16.Connecting, 12},
		{"Degraded", p16.Degraded, 6},
		{"Parked", p16.Parked, 7},
		{"IPv6YesUDPOK", p16.IPv6YesUDPOK, 10},
		{"IPv6YesUnchecked", p16.IPv6YesUnchecked, 2},
		{"IPv6YesNoUDP", p16.IPv6YesNoUDP, 11},
		{"IPv6No", p16.IPv6No, 4},
		{"IPv6Unknown", p16.IPv6Unknown, 7},
	}
	for _, tc := range want16 {
		if tc.got != Ansi(tc.idx) {
			t.Errorf("16 %s = %+v, want Ansi(%d)", tc.name, tc.got, tc.idx)
		}
	}
}

func TestHeatmapPaletteStatesDistinctAndLightnessSeparated(t *testing.T) {
	for _, depth := range []Depth{DepthTrue, Depth256, Depth16} {
		p := HeatmapPaletteDepth(depth)
		health := map[string]Color{
			"UpUDPOK":     p.UpUDPOK,
			"UpUnchecked": p.UpUnchecked,
			"UpNoUDP":     p.UpNoUDP,
			"Dead":        p.Dead,
			"Connecting":  p.Connecting,
			"Degraded":    p.Degraded,
			"Parked":      p.Parked,
		}
		seen := map[Color]string{}
		for name, c := range health {
			if prev, dup := seen[c]; dup {
				t.Errorf("depth %d: health %s and %s share color %+v", depth, prev, name, c)
			}
			seen[c] = name
		}
		ipv6 := map[string]Color{
			"IPv6YesUDPOK":     p.IPv6YesUDPOK,
			"IPv6YesUnchecked": p.IPv6YesUnchecked,
			"IPv6YesNoUDP":     p.IPv6YesNoUDP,
			"IPv6No":           p.IPv6No,
			"IPv6Unknown":      p.IPv6Unknown,
			"Dead":             p.Dead,
		}
		seen6 := map[Color]string{}
		for name, c := range ipv6 {
			if prev, dup := seen6[c]; dup {
				t.Errorf("depth %d: ipv6 %s and %s share color %+v", depth, prev, name, c)
			}
			seen6[c] = name
		}
	}

	// Dead vs live must differ strongly in lightness so it reads without hue.
	deadLum := relativeLuminance("#1C232B")
	for name, h := range map[string]string{
		"UpUDPOK":     "#87FB67",
		"UpUnchecked": "#4C9A3A",
		"UpNoUDP":     "#EFF7BB",
		"Connecting":  "#0099FF",
	} {
		if lum := relativeLuminance(h); lum <= deadLum*4 {
			t.Errorf("%s luminance %.3f is too close to dead %.3f", name, lum, deadLum)
		}
	}

	// IPv6-yes classes must stand out strongly in lightness over unknown and no,
	// so they remain legible in dark/light terminals and for colorblind viewers.
	unkLum := relativeLuminance("#333A44")
	noLum := relativeLuminance("#508CEE")
	for name, h := range map[string]string{
		"IPv6YesUDPOK":     "#C1F28C",
		"IPv6YesUnchecked": "#6ED96A",
		"IPv6YesNoUDP":     "#F5C451",
	} {
		lum := relativeLuminance(h)
		if lum <= unkLum*8 {
			t.Errorf("%s luminance %.3f is too close to IPv6Unknown %.3f", name, lum, unkLum)
		}
		if lum <= noLum*1.8 {
			t.Errorf("%s luminance %.3f is too close to IPv6No %.3f", name, lum, noLum)
		}
	}
}

func TestHeatmapPaletteFromEnv(t *testing.T) {
	pTrue := HeatmapPaletteFromEnv(func(k string) string {
		return map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"}[k]
	})
	if pTrue.UpUDPOK.Kind != ColorRGB {
		t.Errorf("truecolor env gave %+v", pTrue.UpUDPOK)
	}
	p256 := HeatmapPaletteFromEnv(func(k string) string {
		return map[string]string{"TERM": "xterm-256color"}[k]
	})
	if p256.UpUDPOK != Xterm(119) {
		t.Errorf("256 env gave %+v", p256.UpUDPOK)
	}
	p16 := HeatmapPaletteFromEnv(func(k string) string { return "" })
	if p16.UpUDPOK != Ansi(10) || p16.Dead != Ansi(8) || p16.UpNoUDP != Ansi(11) {
		t.Errorf("16 env gave up=%+v dead=%+v noudp=%+v", p16.UpUDPOK, p16.Dead, p16.UpNoUDP)
	}
}
