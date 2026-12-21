package urnettools

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/urnetwork/connect/internal/tui"
)

// What the `top` menu remembers between runs: the color theme and the graph
// style. It lives in one small key=value file under the user's config
// directory. Reading is forgiving (a missing, unreadable or garbled file is
// just "no settings") because a display preference must never stop top from
// starting; writing reports its error so the menu can say the choice did not
// stick.

const (
	topGraphModeSplit           = "split"
	topGraphModeTide            = "tide"
	topGraphModeOverlay         = "overlay"
	topGraphModeOverlayMirrored = "overlay-mirrored"
)

var topGraphModeNames = []string{
	topGraphModeSplit,
	topGraphModeOverlay,
	topGraphModeOverlayMirrored,
	topGraphModeTide,
}

func parseTopGraphMode(val string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(val))
	for _, name := range topGraphModeNames {
		if v == name {
			return name, true
		}
	}
	return "", false
}

type topSettings struct {
	Theme                 string       // a tui.ThemeNames entry, or "" for the environment's choice
	Graph                 string       // a tui.GraphSymbolNames entry, or "" for braille
	GraphMode             string       // a topGraphModeNames entry, or "" for split
	GraphWindow           string       // a topGraphWindowNames entry, or "" for the default level
	ProxyAfterglowSeconds int          // 0 selects the default
	ProxyMotion           string       // empty selects pulse
	ProxyHeatmapStyle     heatmapStyle // zero selects Glow
	// The operator's arrangement of the top screen, drawn by their own hand:
	// how wide the right column is and where the box dividers sit. Zero or a
	// missing value means the default for the terminal size.
	LayoutSideWidth int            // explicit right column width; 0 = auto
	LayoutDividers  map[string]int // divider name -> content row index
	// Logo is the ui.logo setting for the commands that print outside top.
	// nil means the operator never chose, and the default is on.
	Logo *bool
}

// logoOn reports whether the program may draw its logo. The default is on.
func (s topSettings) logoOn() bool { return s.Logo == nil || *s.Logo }

// parseOnOff reads the on/off spellings a settings file or an environment
// variable may hold.
func parseOnOff(value string) (on, ok bool) {
	v := strings.ToLower(strings.TrimSpace(value))
	switch v {
	case "on", "true", "1", "yes":
		return true, true
	case "off", "false", "0", "no":
		return false, true
	}
	return false, false
}

// topSettingsPath is ~/.config/urnet-tools/top.conf (or the platform's
// equivalent). Empty when there is no config directory, which turns
// persistence off.
func topSettingsPath() string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "urnet-tools", "top.conf")
}

// loadTopSettings reads the file. Unknown keys and comments are skipped, and so
// is anything that does not name a real theme or style, so a stale or hand-
// edited file cannot select something that is not there.
func loadTopSettings(path string) topSettings {
	var s topSettings
	if path == "" {
		return s
	}
	f, err := os.Open(path)
	if err != nil {
		return s
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, val = strings.TrimSpace(key), strings.Trim(strings.TrimSpace(val), `"`)
		switch {
		case key == "theme":
			if _, ok := tui.ThemeByName(val); ok {
				s.Theme = val
			}
		case key == "graph":
			if _, ok := tui.GraphSymbolsByName(val); ok {
				s.Graph = val
			}
		case key == "graph.mode":
			if mode, ok := parseTopGraphMode(val); ok {
				s.GraphMode = mode
			}
		case key == "proxy.heatmap_style":
			s.ProxyHeatmapStyle = parseHeatmapStyle(val)
		case key == "graph.window":
			if _, ok := topGraphWindowIndex(val); ok {
				s.GraphWindow = val
			}
		case key == "proxy.afterglow_seconds":
			if v, err := strconv.Atoi(val); err == nil && v >= 1 && v <= 60 {
				s.ProxyAfterglowSeconds = v
			}
		case key == "proxy.motion":
			if val == "off" || val == "flash" || val == "pulse" {
				s.ProxyMotion = val
			}
		case key == "layout.side_width":
			if v, err := strconv.Atoi(val); err == nil && v >= 0 {
				s.LayoutSideWidth = v
			}
		case strings.HasPrefix(key, "layout.divider."):
			if v, err := strconv.Atoi(val); err == nil && v > 0 {
				if s.LayoutDividers == nil {
					s.LayoutDividers = map[string]int{}
				}
				s.LayoutDividers[strings.TrimPrefix(key, "layout.divider.")] = v
			}
		case key == "ui.logo":
			if on, ok := parseOnOff(val); ok {
				s.Logo = &on
			}
		}
	}
	return s
}

// saveTopSettings writes the file through a temporary file and a rename, so a
// crash mid-write never leaves half a file behind.
func saveTopSettings(path string, s topSettings) error {
	if path == "" {
		return nil
	}
	if err := mkdirAllForOwner(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".top.conf.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	out := "# urnet-tools top: chosen in the m menu\ntheme = " + s.Theme + "\ngraph = " + s.Graph + "\n"
	if s.GraphMode != "" && s.GraphMode != topGraphModeSplit {
		out += "graph.mode = " + s.GraphMode + "\n"
	}
	out += "graph.window = " + s.GraphWindow + "\n"
	out += "proxy.heatmap_style = " + s.ProxyHeatmapStyle.String() + "\n"
	if s.ProxyMotion != "" {
		out += "proxy.motion = " + s.ProxyMotion + "\n"
	}
	if s.ProxyAfterglowSeconds > 0 {
		out += fmt.Sprintf("proxy.afterglow_seconds = %d\n", s.ProxyAfterglowSeconds)
	}
	if s.LayoutSideWidth > 0 {
		out += fmt.Sprintf("layout.side_width = %d\n", s.LayoutSideWidth)
	}
	names := make([]string, 0, len(s.LayoutDividers))
	for name := range s.LayoutDividers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		out += fmt.Sprintf("layout.divider.%s = %d\n", name, s.LayoutDividers[name])
	}
	if s.Logo != nil {
		value := "on"
		if !*s.Logo {
			value = "off"
		}
		out += "ui.logo = " + value + "\n"
	}
	_, werr := tmp.WriteString(out)
	if cerr := tmp.Chmod(0o644); werr == nil {
		werr = cerr
	}
	if werr != nil {
		tmp.Close()
		return werr
	}
	// Under sudo with HOME preserved, the config would land root-owned in the
	// invoking user's config dir, so that user's next non-sudo save cannot
	// overwrite it. When we are root, hand the temporary file to the owner of
	// its directory (usually the invoking user) while it is still an open fd,
	// before the rename, so a switcheroo to a symlink cannot redirect the
	// ownership change to some other root-owned file.
	chownConfigFdToDirOwner(tmp, filepath.Dir(path))
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	return os.Rename(tmp.Name(), path)
}
