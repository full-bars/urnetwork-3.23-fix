package urnettools

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// newUsageCmd builds the `urnet-tools usage` command (cards) with the
// `usage graph[s]` subcommand for time-series views. Historical views read a single
// targeted provider's persistent usage_history.jsonl (written by the provider
// each hour) — no per-proxy enumeration, so it stays fast at any fleet size.
func newUsageCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "usage",
		Short: "show aggregate traffic usage across time spans",
		Long: "Show aggregate traffic usage as summary cards (billable vs control traffic)\n" +
			"or as day, hour, or month time-series graphs. Reads the provider's persistent\n" +
			"usage_history.jsonl so lifetime totals survive restarts and updates.\n\n" +
			"  urnet-tools usage            # summary cards (default)\n" +
			"  urnet-tools usage graphs     # all three time-series\n" +
			"  urnet-tools usage graph day  # single view: day | hour | month\n" +
			"  urnet-tools usage direct [graphs|graph day|hour|month]  # direct traffic",
		Example:            "  urnet-tools usage\n  urnet-tools usage graphs --unit mynetwork-provider\n  urnet-tools usage graph month --network mynetwork",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, a := range args {
				if a == "-h" || a == "--help" {
					return cmd.Help()
				}
			}
			return cmdUsage(args)
		},
	}
}

// resolveTargetUsage resolves a single provider target and returns its state dir.
func resolveTargetUsage(args []string) (Provider, []string, error) {
	t, rest, err := parseTargetFlagsLenient(args)
	if err != nil {
		return Provider{}, nil, err
	}
	p, err := selectTarget(Discover(), t)
	if err != nil {
		return Provider{}, nil, err
	}
	return p, rest, nil
}

// cmdUsage dispatches `usage` / `usage graph[s] <view>`.
func cmdUsage(args []string) error {
	direct := false
	for i, a := range args {
		if a == "direct" {
			direct = true
			args = append(append([]string{}, args[:i]...), args[i+1:]...)
			break
		}
	}
	if len(args) == 0 {
		// Bare `usage` — cards.
		return cmdUsageCardsMode(nil, direct)
	}

	// Scan for the subcommand (graph/graphs) regardless of flag position.
	// "usage --unit X graph day" should route to graph, not cards.
	for i, a := range args {
		switch a {
		case "graphs":
			// `usage graphs` = all three views; never treat a following
			// token (e.g. --unit) as a view. Drop only the subcommand
			// token itself -- flags before AND after it (e.g.
			// `usage graphs --unit X`) must still reach target parsing.
			return cmdUsageGraphMode(usageGraphsArgs(args, i), "", direct)
		case "graph":
			// `usage graph <view>`: consume exactly one non-flag token as
			// the view; flags before/after still route to target parsing.
			targetArgs, view := usageGraphArgs(args, i)
			return cmdUsageGraphMode(targetArgs, view, direct)
		case "-h", "--help":
			return fmt.Errorf("usage: show aggregate usage (billable vs control)\n\n  urnet-tools usage\n  urnet-tools usage graphs\n  urnet-tools usage graph day|hour|month")
		}
	}

	// No subcommand found — treat all args as target flags and show cards.
	return cmdUsageCardsMode(args, direct)
}

// usageGraphsArgs computes the target-flag args for `usage graphs`: args
// with the subcommand token at index i removed. Flags before AND after the
// subcommand token (e.g. `usage graphs --unit X`) are preserved -- dropping
// everything from i onward (args[:i]) would silently discard trailing
// flags.
func usageGraphsArgs(args []string, i int) []string {
	return append(append([]string{}, args[:i]...), args[i+1:]...)
}

// usageGraphArgs computes the target-flag args and view for
// `usage graph [<view>]`: args with the subcommand token at index i removed,
// consuming the following token as the view only when it's present and not
// itself a flag. Flags before AND after the subcommand token (and the
// consumed view, if any) are preserved.
func usageGraphArgs(args []string, i int) (targetArgs []string, view string) {
	if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
		return append(append([]string{}, args[:i]...), args[i+2:]...), args[i+1]
	}
	return append(append([]string{}, args[:i]...), args[i+1:]...), ""
}

// cmdUsageCards renders the summary cards for a targeted provider.
func cmdUsageCards(targetArgs []string) error { return cmdUsageCardsMode(targetArgs, false) }

// Hourly rows include saved counters, even the first row after a restart.
// Only a live snapshot with the process-local fields can supply this card.
func sessionUsageCard(tr *SnapshotTraffic, direct bool) (usageAggregates, bool) {
	if tr == nil || tr.DirectSession == nil {
		return usageAggregates{}, false
	}
	bill, total := tr.BillableBytes, tr.TotalBytes
	if direct {
		bill, total = tr.DirectSession.Billable, tr.DirectSession.Total
	}
	// The card needs only the sums across directions.
	return usageAggregates{BillableRX: bill, TotalRX: total}, true
}

func cmdUsageCardsMode(targetArgs []string, direct bool) error {
	p, _, err := resolveTargetUsage(targetArgs)
	if err != nil {
		return err
	}
	var tr *SnapshotTraffic
	if p.Running {
		if snap, _, err := fetchSnapshotFn(p); err == nil && snap != nil {
			tr = snap.Traffic
		}
	}
	session, haveSession := sessionUsageCard(tr, direct)
	showSession := func() {
		if haveSession {
			renderUsageCard("SINCE START", session)
		} else {
			fmt.Println("Since start unavailable from this provider.")
		}
	}
	stateDir := p.StateDir
	snaps, histErr := readUsageHistory(stateDir)
	if histErr != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\n", histErr)
	}
	if len(snaps) == 0 {
		showSession()
		if direct {
			fmt.Println("No direct usage history yet. Direct tracking starts with this provider version.")
			return nil
		}
		fmt.Printf("No usage history yet for %s (state dir %s).\n", providerLabel(p), stateDir)
		fmt.Println("The provider writes an aggregate snapshot each hour; check back after it has run.")
		return nil
	}

	directSnaps := directSnapshots(snaps)
	if direct {
		if len(directSnaps) == 0 {
			showSession()
			fmt.Println("No direct usage history yet. Direct tracking starts with this provider version.")
			return nil
		}
		snaps = directSnaps
		fmt.Printf("Direct usage tracked since %s\n", snaps[0].TS.UTC().Format(time.RFC3339))
	}

	ref := snaps[len(snaps)-1]
	lifetime := usageLifetime(snaps)
	now := time.Now()
	day := usageWindow(snaps, 24*time.Hour, now)
	week := usageWindow(snaps, 7*24*time.Hour, now)
	month := usageWindow(snaps, 30*24*time.Hour, now)

	fmt.Printf("URN usage — %s (%s)\n", providerLabel(p), p.netLabel())
	fmt.Println()
	if direct {
		fmt.Println("Figures cover tracked history only.")
	}
	renderUsageCard("LIFETIME", lifetime)
	title := func(label string, span time.Duration) string {
		if direct && snaps[0].TS.After(now.Add(-span)) {
			return "SINCE " + snaps[0].TS.UTC().Format(time.RFC3339)
		}
		return label
	}
	renderUsageCard(title("LAST 30D", 30*24*time.Hour), month)
	renderUsageCard(title("LAST 7D", 7*24*time.Hour), week)
	renderUsageCard(title("LAST 24H", 24*time.Hour), day)
	showSession()
	fmt.Println()
	fmt.Printf("  Lifetime billable share: %.1f%% of %s total\n",
		pct(lifetime.Billable(), lifetime.Total()), fmtBytes(lifetime.Total()))
	for title, agg := range map[string]usageAggregates{
		"LIFETIME": lifetime, "LAST 30D": month, "LAST 7D": week, "LAST 24H": day, "SINCE START": session,
	} {
		if agg.BillableExceedsTotal() {
			fmt.Fprintf(os.Stderr, "warning: %s: billable (%s) > total (%s) — independent counters (ip.go vs net.go) disagree; control traffic floored to 0\n",
				title, fmtBytes(agg.Billable()), fmtBytes(agg.Total()))
		}
	}
	if !direct && len(directSnaps) == 0 {
		fmt.Println("  Of which direct: unavailable. Direct tracking starts with this provider version.")
	}
	if !direct && len(directSnaps) > 0 {
		d := usageLifetime(directSnaps)
		fmt.Printf("  Of which direct since %s: billable %s, total %s\n", directSnaps[0].TS.UTC().Format(time.RFC3339), fmtBytes(d.Billable()), fmtBytes(d.Total()))
	}
	fmt.Printf("  Historical cards updated through %s\n", ref.TS.UTC().Format(time.RFC3339))
	return nil
}

// renderUsageCard draws one clean summary box: billable, control %, a mini
// stacked bar (billable vs control), total, and the billable:control ratio.
func renderUsageCard(title string, a usageAggregates) {
	// Fixed content width (inside the box borders).
	const cw = 39
	fmt.Printf("┌─ %-39s┐\n", title)
	fmt.Printf("│  BILLABLE  %s │\n", padRight(fmtBytes(a.Billable()), cw-11))
	pctCtl := pct(a.Control(), a.Total())
	fmt.Printf("│  CONTROL   %s │\n", padRight(fmt.Sprintf("%s (%.1f%%)", fmtBytes(a.Control()), pctCtl), cw-11))
	fmt.Printf("│  %s │\n", ratioBar(a.Billable(), a.Control()))
	fmt.Printf("│  TOTAL     %s │\n", padRight(fmtBytes(a.Total()), cw-11))
	fmt.Printf("│  ratio     %s │\n", padRight(ratioStr(a.Billable(), a.Control()), cw-11))
	fmt.Printf("└%s┘\n", strings.Repeat("─", 41))
	fmt.Println()
}

// padRight pads s to width w with spaces.
func padRight(s string, w int) string {
	if len(s) >= w {
		return s[:w]
	}
	return s + strings.Repeat(" ", w-len(s))
}

// ratioBar renders a 30-char bar of '=' (billable) and spaces (control),
// filling the card's content width.
func ratioBar(billable, control uint64) string {
	total := billable + control
	if total == 0 {
		return strings.Repeat(" ", 38)
	}
	// Content width: the card box is 43 chars wide; the bar row is
	// `│  %s │` (3 + bar + 2), so the bar must be 38 to align with the
	// BILLABLE/CONTROL/TOTAL value columns (was 30 -> 8 cells short).
	const w = 38
	b := int(float64(billable) / float64(total) * w)
	if b > w {
		b = w
	}
	return strings.Repeat("=", b) + strings.Repeat(" ", w-b)
}

func ratioStr(billable, control uint64) string {
	if control == 0 {
		return "∞ : 1"
	}
	return fmt.Sprintf("%.1f : 1", float64(billable)/float64(control))
}

func pct(part, whole uint64) float64 {
	if whole == 0 {
		return 0
	}
	return float64(part) * 100 / float64(whole)
}

func fmtBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := float64(unit), 0
	for n := float64(b) / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/div, "KMGTPE"[exp])
}
