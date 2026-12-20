package urnettools

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"
)

// ToolVersion is the build-stamped tool version, wired from main.Version by
// cmd/urnet-tools and cmd/urnet-docker at startup. Default "dev" for
// un-stamped builds. Printed by the version command.
var ToolVersion = "dev"

func Run(args []string) error {
	// A nil slice must stay nil-free: SetArgs(nil) makes Cobra fall back to
	// os.Args[1:], so Run(nil) would execute the caller's real argv.
	if args == nil {
		args = []string{}
	}
	// --no-logo is global: taken out before any command's own parser runs.
	args = stripLogoFlag(args)
	// Match on args[0] regardless of trailing args, as the old dispatcher did:
	// `-v junk` still prints the version.
	if len(args) >= 1 {
		switch args[0] {
		case "-v", "--version":
			printToolVersion()
			return nil
		case "version":
			printToolVersionAndProviders()
			return nil
		}
	}
	rootCmd := buildRootCmd()
	rootCmd.SetArgs(args)
	return rootCmd.Execute()
}

// parseGlobalFlags extracts -f/--force and -n/--dry-run, returning the
// remaining args. These must be parsed before subcommand-specific flags so
// the confirm gate works uniformly.
func parseGlobalFlags(args []string) (force, dryRun bool, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-f", "--force", "-y", "--yes":
			force = true
		case "-n", "--dry-run":
			dryRun = true
		case "--no-logo":
			logoOffByFlag = true
		case "-h", "--help":
			usage()
			return false, false, nil, errHelpShown
		default:
			rest = append(rest, args[i])
		}
	}
	return force, dryRun, rest, nil
}

// cmdSimpleDelegation handles the pass-through commands (summary):
// resolve the targeted provider, then delegate the exact subcommand to that
// provider's binary.
func cmdSimpleDelegation(sub string, args []string) error {
	t, rest, err := parseTargetFlagsLenient(args)
	if err != nil {
		return err
	}
	providers := Discover()
	p, narrowed, err := selectTargetOrSoleAccessible(providers, t, false)
	if err != nil {
		return err
	}
	// Managing another user's provider requires root; re-exec under sudo.
	// summary is read-only (no confirm gate), so force/dryRun are irrelevant.
	if elevated, err := maybeElevateForCrossUser(sub, p, args, false, false); elevated {
		return err
	}
	if narrowed {
		printNarrowedNote(len(providers), p, sub)
	}
	// The provider nests summary under the proxy branch: run `provider proxy
	// summary`, never a flat top-level name (gauntlet finding BUG-5). Build the
	// nested argv; everything else stays flat.
	cmdArgs := append([]string{"proxy", sub}, rest...)
	return providerSubcommand(p, cmdArgs...)
}

// parseDelegationArgs guards -h/--help for the pass-through commands
// (summary, report) BEFORE any targeting runs: those commands
// delegate to the provider binary, so without this guard `--help` would be
// forwarded and the operation would actually run (the help-never-executes
// Returns errHelpShown when help was
// printed; the caller must NOT proceed.
func parseDelegationArgs(args []string) ([]string, error) {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			usage()
			return nil, errHelpShown
		}
	}
	return args, nil
}

// errHelpShown is a sentinel: help was printed, not an error condition.
var errHelpShown = fmt.Errorf("help shown")

// usage prints the subcommand summary. It is deliberately self-contained:
// an operator should be able to figure out targeting + force rules from
// this alone, without the README/wiki.
func usage() {
	fmt.Fprintf(os.Stderr, `urnet-tools — provider-aware URnetwork manager

Usage: urnet-tools <command> [flags]

Core Commands:
  providers                       🌐  list all providers on this box (all users, JWT identity)
  status [target]                 📊  detailed status of one provider
  start/stop/restart [target]     ▶   control the provider's systemd unit
  update [target]                 ⬆   update provider(s) to latest (--tag to pin)
  self-update                     ⬆   update this tool binary itself
  logs [target] [N]               📜  show recent provider logs (N lines, default 250)
  summary [target]                📃  fleet-style summary for one provider
  version                         ℹ️   print this tool's version

Session & defaults:
  default set|show|clear          🎯  persist a default provider target for this box
  session save <file>             💾  export identity + proxy state (encrypted)
  session load <file>             📥  import identity + proxy state, then restart

Performance & Tuning (single target):
  turbo <v4|v8|off> [target]      🚀  RAISE throughput limits for RAM-rich boxes
  auto <on|off> [target]          🧠  AUTO-TUNE detect hardware and pick best profile
  eco <on|off> [target]           🌿  ECO MODE GC-tuned for low-RAM systems
  lowmode <on|off> [target]       🧊  LOW-MEMORY reduced buffers for max RAM savings
  ramlogs <on|off> [target]       📝  RAM LOGS zero disk I/O logging
  optimize [target]               ⚡   apply golden-fleet OS/kernel limits
  fast-auth <on|off|status>       ⚡   manage the auth rate limiter (marker file)
  set <key> [<value>|off]         🔧  runtime tuning override, read live (no restart)

Proxy Management [target]:
  auth [<code>]                   🔑  authenticate (omit for interactive paste)
  choose-network <api> <connect>  🌐  set API/connect endpoints (--reset reverts)
  proxy add <file>                🌐  bulk add proxies from a text file
  proxy clear|remove              🗑   remove all configured proxies
  proxy refresh                   🔄  re-read configs and hot-reload proxies
  proxy add-source <url>          ➕   add a URL proxy source
  proxy remove-source <url>       ➖   remove a URL proxy source
  proxy health                    ❤   show dead/degraded proxies + live event log
  proxy traffic                   📈  real-time bandwidth + client session load
  proxy remove-dead               💀  interactively prune dead/degraded/failing
  proxy trim <N>                  ✂   hold running proxies at N, shed worst first (F -> A)

Wallet Consent [target]:
  wallet status                   🪪  show the network wallet consent (read-only)
  wallet challenge <coldkey>      🪪  fetch the consent statement to sign (signs nothing)
  wallet set <coldkey>            🪪  submit a signed consent (--coldkey_seed_file: own workstation only)
  wallet sign <coldkey>           🪪  sign with the browser helper; the seed never leaves the extension

Maintenance [target]:
  reinstall                       🔧  reinstall provider
  uninstall                       🗑   uninstall provider
  auto-update <daily|weekly|monthly|off>  ⏰  manage auto-update schedule
  auto-start <on|off>             ▶   toggle auto-start on login

Providers are identified three ways (use any; the = form works too,
e.g. --user=urnet is the same as --user urnet):
  --unit <name>          systemd unit, e.g. urnetwork-native.service
  --user <user>          OS user, e.g. urnet
  --network <name>       JWT network name (account identity), e.g. mynetwork
  --network-id <id>      JWT network id - TRUE unique identity; use when two providers
                         share the same network name (e.g. mainnet + beta copies)

Targeting rules:
  - one provider on box: no flag needed, it is used automatically
  - multiple providers: MUST pick one (--unit/--user/--network), else REFUSED
  - same network name on two providers: add --network-id or --unit to break the tie
  - batch: --include a,b / --exclude a,b / --all (everything)
  - see 'providers' first to learn each provider's unit/user/network

Force (machines/scripts):
  -f, --force            skip confirm prompts ONLY - never picks providers
  -y, --yes              alias for --force
  -n, --dry-run          print the plan, change nothing (safe anywhere)
  -h, --help             show help (never executes anything)
`)
}

// parseTargetFlagsLenient is like parseTargetFlags but does NOT reject
// unknown --flags: it only extracts the known targeting flags and leaves
// everything else (including provider-binary flags like --force) in rest
// for pass-through. Used by delegation commands (summary/report),
// proxy refresh/remove-dead) where trailing args belong to the provider
// binary, not this tool.
func parseTargetFlagsLenient(args []string) (Target, []string, error) {
	return parseTargetFlagsInner(args, false)
}

// parseTargetFlags extracts targeting flags from args and returns the
// remaining positional args. Unknown -x flags are left in place (subcommands
// may define their own).
//
// Unknown --flags are REJECTED — a typo like --netwrok
// or --dryrun must not be silently absorbed, because on a single-provider
// box the command would then proceed as a real action with no notice.
func parseTargetFlags(args []string) (Target, []string, error) {
	return parseTargetFlagsInner(args, true)
}

// parseTargetFlagsInner implements both variants. When strict is true,
// unknown --flags are rejected; otherwise they are preserved in rest.
func parseTargetFlagsInner(args []string, strict bool) (Target, []string, error) {
	var t Target
	var rest []string
	// Conflicting targeting flags are an error: matchProvider applies the
	// FIRST set field and silently ignores the rest, so `--unit x --user y`
	// would act on unit x while pretending to scope by user. Only one selector may be set; a same-field repeat just
	// overwrites.
	setField := func(flag, value string, field *string) error {
		if value == "" {
			return fmt.Errorf("%s requires a value", flag)
		}
		if *field != "" {
			// Same field, different value — last one wins (harmless).
			*field = value
			return nil
		}
		if t.Unit != "" || t.User != "" || t.Network != "" || t.NetworkID != "" || t.StateDir != "" || t.PID > 0 {
			return fmt.Errorf("%s=%s conflicts with already-set target selector; specify exactly one of --unit/--user/--network/--network-id/--state-dir/--pid", flag, value)
		}
		*field = value
		return nil
	}
	// Pre-pass: accept both "--user value" and "--user=value". The equals
	// form is standard Unix convention and was historically rejected here,
	// which made the target flags unusable on multi-provider boxes for
	// subcommands that rejected unknown --flags (e.g. update builds its own
	// flag loop on the leftover args). Expand "=" into the space form so the
	// switch below handles both identically. Done in a dedicated expansion
	// pass over a copy to avoid mutating the slice while iterating it.
	expanded := make([]string, 0, len(args))
	for _, a := range args {
		matched := false
		for _, f := range []string{"--unit", "--user", "--network", "--network-id", "--state-dir", "--pid"} {
			if v, ok := strings.CutPrefix(a, f+"="); ok {
				if v == "" {
					return t, nil, fmt.Errorf("%s requires a value", f)
				}
				expanded = append(expanded, f, v)
				matched = true
				break
			}
		}
		if !matched {
			expanded = append(expanded, a)
		}
	}
	args = expanded
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--unit":
			if i+1 >= len(args) {
				return t, nil, fmt.Errorf("--unit requires a value")
			}
			if err := setField("--unit", args[i+1], &t.Unit); err != nil {
				return t, nil, err
			}
			i++
		case "--user":
			if i+1 >= len(args) {
				return t, nil, fmt.Errorf("--user requires a value")
			}
			if err := setField("--user", args[i+1], &t.User); err != nil {
				return t, nil, err
			}
			i++
		case "--network":
			if i+1 >= len(args) {
				return t, nil, fmt.Errorf("--network requires a value")
			}
			if err := setField("--network", args[i+1], &t.Network); err != nil {
				return t, nil, err
			}
			i++
		case "--network-id":
			if i+1 >= len(args) {
				return t, nil, fmt.Errorf("--network-id requires a value")
			}
			if err := setField("--network-id", args[i+1], &t.NetworkID); err != nil {
				return t, nil, err
			}
			i++
		case "--state-dir":
			if i+1 >= len(args) {
				return t, nil, fmt.Errorf("--state-dir requires a value")
			}
			if err := setField("--state-dir", args[i+1], &t.StateDir); err != nil {
				return t, nil, err
			}
			i++
		case "--pid":
			if i+1 >= len(args) {
				return t, nil, fmt.Errorf("--pid requires a value")
			}
			pid, err := strconv.Atoi(args[i+1])
			if err != nil || pid <= 0 {
				return t, nil, fmt.Errorf("--pid requires a positive integer (got %q)", args[i+1])
			}
			if t.Unit != "" || t.User != "" || t.Network != "" || t.NetworkID != "" || t.StateDir != "" || t.PID > 0 {
				return t, nil, fmt.Errorf("--pid=%d conflicts with already-set target selector; specify exactly one of --unit/--user/--network/--network-id/--state-dir/--pid", pid)
			}
			t.PID = pid
			i++
		default:
			// Reject unknown flags instead of silently dropping them — a
			// typo like --netwrok or --dryrun would otherwise be absorbed
			// and the command proceeds as if un-targeted.
			if strict && strings.HasPrefix(args[i], "--") {
				return t, nil, fmt.Errorf("unknown flag %q", args[i])
			}
			rest = append(rest, args[i])
		}
	}
	return t, rest, nil
}

// cmdProviders lists every provider on the box as a table. When no systemd
// providers exist but docker provider containers do, it says so and points
// at urnet-docker (which has its own providers listing).
func cmdProviders(args []string) error {
	// Scope: by default an unprivileged caller sees only the providers owned
	// by the current OS user (the one-provider-per-user contract — other
	// users' providers exist but are not this operator's business). --all shows
	// every provider on the box, marking identities the caller can't read.
	all := false
	rest := args[:0:0]
	for _, a := range args {
		switch a {
		case "--all":
			all = true
		default:
			rest = append(rest, a)
		}
	}
	if len(rest) > 0 {
		return fmt.Errorf("providers: unexpected arguments: %v", rest)
	}
	providers := Discover()
	if !all && !isPrivileged() {
		cur := currentUserName()
		var mine []Provider
		for _, p := range providers {
			if p.User == cur {
				mine = append(mine, p)
			}
		}
		providers = mine
	}
	if len(providers) == 0 {
		if all || isPrivileged() {
			docker := DiscoverDocker()
			if len(docker) == 0 {
				if all {
					fmt.Println("no providers found on this box")
				} else {
					// Unprivileged user with no provider: don't imply the box is
					// empty — other users may have providers we scoped out.
					fmt.Printf("no providers found for user %s (run 'providers --all' as root to see every user's)\n", currentUserName())
				}
				return nil
			}
			fmt.Println("no systemd providers found on this box; running in docker (use urnet-docker):")
			for _, p := range docker {
				fmt.Printf("  %s  net=%s\n", p.Unit, p.netLabel())
			}
			return nil
		}
		fmt.Printf("no providers found for user %s (run 'urnet-tools providers --all' as root to see every user's)\n", currentUserName())
		return nil
	}
	if !all && !isPrivileged() {
		fmt.Printf("providers for user %s (%d):\n", currentUserName(), len(providers))
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "PID	USER	UNIT	NETWORK	NET-ID	STATE-DIR	BIN	VER")
	for _, p := range providers {
		pid := "-"
		if p.PID > 0 {
			pid = fmt.Sprintf("%d", p.PID)
		}
		ver := p.Version
		if ver == "" {
			ver = "-"
		}
		netID := shortID(p.NetworkID)
		network := p.Network
		if p.IdentityRestricted {
			// Blank-but-valid-looking fields masqueraded as real data on
			// LA1 (6c): say the identity is unreadable instead.
			network = "(unreadable: permission denied)"
			netID = "-"
		}
		fmt.Fprintf(w, "%s	%s	%s	%s	%s	%s	%s	%s\n",
			pid, p.User, p.Unit, network, netID, p.StateDir, p.Binary, ver)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, n := range providerOperationalNotes(providers) {
		fmt.Println(n)
	}
	return nil
}

// providerOperationalNotes returns human-readable warnings for running
// providers whose deployment makes them hard to operate: no systemd unit
// (manual/disowned launch), output discarded to /dev/null (no log stream
// exists anywhere), or an unreachable control socket (possibly not really a
// provider). The notes surface the difference between "a provider I can
// fully manage" and "a process that merely looks like one".
func providerOperationalNotes(providers []Provider) []string {
	var notes []string
	for _, p := range providers {
		if !p.Running {
			continue
		}
		if p.Unit == "" {
			notes = append(notes, fmt.Sprintf("* %s (pid %d) runs outside systemd — stop/logs use process signals; manage it under a unit for full lifecycle control", providerLabel(p), p.PID))
			if stdoutDiscarded(p.PID) {
				notes = append(notes, fmt.Sprintf("* %s discards its output (/dev/null) — there is no log stream to show; restart it under a unit or with a RAMLOGS profile to capture logs", providerLabel(p)))
			}
		}
		if !controlSocketReachable(p) {
			notes = append(notes, fmt.Sprintf("* %s control socket unreachable — the process may not be a provider, or it is still starting up", providerLabel(p)))
		}
	}
	return notes
}

// stdoutDiscarded reports whether a running process's stdout points at
// /dev/null (the classic `&>/dev/null & disown` launch has no log stream at
// all, so operators should be told rather than left staring at journalctl).
func stdoutDiscarded(pid int) bool {
	if pid <= 0 {
		return false
	}
	dest, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/1", pid))
	if err != nil {
		return false
	}
	return dest == "/dev/null" || strings.HasPrefix(dest, "/dev/null ")
}

// shortID renders a UUID-ish id as its first 8 chars for table display.
func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8] + "…"
}

// discoverStatusFn and fetchSnapshotFn are seams so cmdStatus is testable
// without live providers or sockets.
var (
	discoverStatusFn = Discover
	fetchSnapshotFn  = fetchSnapshotRaw
)

// cmdStatus shows detailed info for one provider (targeted). With several
// providers on the box and no target it prints one compact row per provider
// instead. --json prints the raw live snapshot. The default output is the
// one-screen summary; --detail restores the classic deep view, --plain drops
// color and escape sequences, and --brief gives a one-line script-friendly
// exit-code return.
func cmdStatus(args []string) error {
	// These are this command's own flags; strip them before the strict target
	// parser sees them. The original args still go to the sudo re-exec so the
	// elevated child honours them too.
	jsonMode := false
	jsonSummaryMode := false
	plainMode := false
	briefMode := false
	detailMode := false
	summaryMode := false
	liveMode := false
	interval := 2 * time.Second
	var targetArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--plain":
			plainMode = true
		case a == "--json":
			jsonMode = true
		case a == "--json-summary":
			jsonSummaryMode = true
		case a == "--brief" || a == "-brief":
			briefMode = true
		case a == "--detail" || a == "--full":
			detailMode = true
		case a == "--summary":
			summaryMode = true
		case a == "--live" || a == "-live" || a == "-l":
			liveMode = true
		case a == "--interval" || a == "-interval":
			if i+1 >= len(args) {
				return fmt.Errorf("%s requires a duration argument", a)
			}
			i++
			d, err := time.ParseDuration(args[i])
			if err != nil {
				secs, ferr := strconv.ParseFloat(args[i], 64)
				if ferr != nil {
					return fmt.Errorf("--interval %q is not a duration (try 2s or 5s)", args[i])
				}
				d = time.Duration(secs * float64(time.Second))
			}
			if d < 100*time.Millisecond {
				return fmt.Errorf("--interval must be at least 100ms")
			}
			interval = d
		case strings.HasPrefix(a, "--interval=") || strings.HasPrefix(a, "-interval="):
			val := a[strings.Index(a, "=")+1:]
			d, err := time.ParseDuration(val)
			if err != nil {
				secs, ferr := strconv.ParseFloat(val, 64)
				if ferr != nil {
					return fmt.Errorf("--interval %q is not a duration (try 2s or 5s)", val)
				}
				d = time.Duration(secs * float64(time.Second))
			}
			if d < 100*time.Millisecond {
				return fmt.Errorf("--interval must be at least 100ms")
			}
			interval = d
		default:
			targetArgs = append(targetArgs, a)
		}
	}
	t, extra, err := parseTargetFlags(targetArgs)
	if err != nil {
		return err
	}
	if len(extra) > 0 {
		return errUnexpectedPositional("status", extra)
	}
	providers := discoverStatusFn()
	p, narrowed, err := selectTargetOrSoleAccessible(providers, t, false)
	if err != nil {
		// Several providers and no target used to be refused with an
		// inventory. Plain status now summarizes them instead; the JSON modes
		// still need one provider to be named.
		if !jsonMode && !jsonSummaryMode && !briefMode && !detailMode && !liveMode && !hasExplicitTarget(t) && len(providers) > 1 {
			printProviderSummary(providers, plainMode)
			return nil
		}
		return err
	}
	// Managing another user's provider requires root; re-exec under sudo.
	// status is read-only (no confirm gate), so force/dryRun are irrelevant.
	if elevated, err := maybeElevateForCrossUser("status", p, args, false, false); elevated {
		return err
	}
	if jsonMode {
		return printSnapshotJSON(p)
	}
	if jsonSummaryMode {
		return printStatusJSON(p)
	}
	if briefMode {
		d := collectStatusData(p)
		fmt.Println(statusBriefLine(d))
		return briefExit(d.ExitCode)
	}
	if narrowed {
		printNarrowedNote(len(providers), p, "status")
	}
	if detailMode || (!liveMode && !summaryMode) {
		// The default view: the platform status (systemctl on Linux), then the
		// update and health verdict, the live metrics and the extender block.
		printStatusLogo(logoMode{Plain: plainMode})
		printSigpipeRestartWarning(p)
		if plainMode {
			if err := renderStatusTable(p); err != nil {
				return err
			}
		} else if err := renderStatusBase(p); err != nil {
			return err
		}
		printStatusVerdict(p, plainMode)
		printRejectedOverridesWarning(p)
		printLiveBlock(p, plainMode)
		printExtenderBlock(p)
		return nil
	}
	if liveMode {
		return runStatusLiveFn(p, interval, plainMode)
	}
	// Default: the one-screen summary.
	return renderStatusSummary(p, plainMode)
}

// errUnexpectedPositional rejects a bare argument. A command that picks its
// provider with flags would otherwise ignore the argument and act on a default
// provider, which hides a typo.
func errUnexpectedPositional(cmd string, extra []string) error {
	return fmt.Errorf("%s takes no positional arguments, got %q. Name the provider with --unit, --user, --network, --network-id, --state-dir or --pid", cmd, strings.Join(extra, " "))
}

// printSigpipeRestartWarning prints a warning line when the effective unit would leave a SIGPIPE death dead.
func printSigpipeRestartWarning(p Provider) {
	if runtime.GOOS != "linux" || p.Unit == "" || p.Supervisor == "openrc" {
		return
	}
	state, err := showSigpipeState(p, runSigpipeSystemctl)
	if err != nil || !state.risk() {
		return
	}
	if sigpipeContains(state.prevent) {
		fmt.Fprintf(os.Stderr, "warning: %s: RestartPreventExitStatus contains SIGPIPE and prevents a restart; review the operator override (%s).\n", p.Unit, state)
		return
	}
	fmt.Fprintf(os.Stderr, "warning: %s: its unit can leave a SIGPIPE death dead (%s). Run `urnet-tools update` to reconcile the restart drop-in, then restart the provider with `systemctl --user restart %s` (user unit) or `sudo systemctl restart %s` (system unit).\n", p.Unit, state, p.Unit, p.Unit)
}

// renderStatusBase is the pre-existing status output, unchanged: the styled
// panel on Windows and macOS, `systemctl status <unit>`, and the table when
// no unit can be resolved (bare process).
func renderStatusBase(p Provider) error {
	// Windows and macOS get the styled panel.
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		renderStatusPanel(p)
		return nil
	}
	// OpenRC host: show the supervisor's view only when the resolved target
	// IS the service's supervised process (or no process was resolved); the
	// table below carries the live control-socket view either way.
	if openrcActive() && openrcServiceInstalled() && p.Unit == "" && (p.PID == 0 || providerSupervisedByOpenRCFn(p)) {
		_ = renderOpenRCStatus()
	} else if err := renderSystemctlStatus(p); err == nil {
		if text := tlsHelloStatusText(p); text != "" {
			fmt.Printf("tls hello: %s\n", text)
		}
		return nil
	} else if p.Unit != "" {
		// Weird: unit set but systemctl failed; surface it.
		fmt.Fprintf(os.Stderr, "warning: systemctl status failed, falling back: %v\n", err)
	}
	return renderStatusTable(p)
}

func renderStatusTable(p Provider) error {
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintf(w, "user:\t%s\n", p.User)
	fmt.Fprintf(w, "unit:\t%s\n", p.Unit)
	fmt.Fprintf(w, "binary:\t%s\n", p.Binary)
	fmt.Fprintf(w, "version:\t%s\n", p.Version)
	fmt.Fprintf(w, "state-dir:\t%s\n", p.StateDir)
	fmt.Fprintf(w, "pid:\t%d\n", p.PID)
	fmt.Fprintf(w, "running:\t%v\n", p.Running)
	fmt.Fprintf(w, "network:\t%s\n", p.netLabel())
	fmt.Fprintf(w, "network-id:\t%s\n", p.NetworkID)
	exp := "n/a"
	if !p.JWTExpires.IsZero() {
		exp = p.JWTExpires.Format(time.RFC3339)
	}
	fmt.Fprintf(w, "jwt-expires:	%s\n", exp)
	// The control socket is this feature's live control plane; report whether
	// the provider's is actually bound (a stopped/startup-failed provider has a
	// pid but no reachable socket).
	fmt.Fprintf(w, "control-socket:	%v\n", controlSocketReachable(p))
	if text := tlsHelloStatusText(p); text != "" {
		fmt.Fprintf(w, "tls-hello:	%s\n", text)
	}
	return w.Flush()
}

// The hello new connections present, read live from the running provider, as
// the one text every status view shows. Empty for a stopped provider or one that
// predates the field.
func tlsHelloStatusText(p Provider) string {
	if !p.Running {
		return ""
	}
	internals, err := fetchInternals(p)
	if err != nil || internals.TlsHello == nil {
		return ""
	}
	return fmt.Sprintf("%s (the Chrome profile follows Chrome %d)", internals.TlsHello.Hello, internals.TlsHello.ChromeVersion)
}

// renderStatusPanel prints a compact status summary with a header bar,
// a divider, and an optional proxies section. Used on Windows and macOS;
// Linux keeps its original table output.
func renderStatusPanel(p Provider) {
	state, badge := "STOPPED", "O"
	color := ""
	if p.Running {
		state, badge = "RUNNING", "@"
		color = "\x1b[32m"
	}

	exp := "n/a"
	if !p.JWTExpires.IsZero() {
		exp = p.JWTExpires.Format(time.RFC3339)
	}
	pidTxt := "-"
	if p.PID != 0 {
		pidTxt = strconv.Itoa(p.PID)
	}
	type row struct{ k, v string }
	rows := []row{
		{"user", orDash(p.User)},
		{"unit", orDash(p.Unit)},
		{"binary", orDash(p.Binary)},
		{"version", orDash(p.Version)},
		{"state dir", orDash(p.StateDir)},
		{"pid", pidTxt},
		{"network", orDash(p.netLabel())},
		{"network id", orDash(p.NetworkID)},
		{"jwt expires", exp},
	}
	// The hello new connections present, read live from the running provider.
	// A stopped provider, or one that predates the field, adds no row.
	if text := tlsHelloStatusText(p); text != "" {
		rows = append(rows, row{"tls hello", text})
	}

	keyW := 0
	for _, r := range rows {
		if len(r.k) > keyW {
			keyW = len(r.k)
		}
	}
	const maxValW = 60
	valW := 0
	for _, r := range rows {
		w := len(r.v)
		if w > maxValW {
			w = maxValW
		}
		if w > valW {
			valW = w
		}
	}
	if valW < 12 {
		valW = 12
	}

	// Header bar: title + status on the right.
	title := orDash(p.netLabel())
	if title == "-" {
		title = orDash(p.User)
	}
	if color != "" {
		state = color + state + "\x1b[0m"
	}
	fmt.Printf("PROVIDER STATUS   %s", title)
	fmt.Printf(" %s %s\n", badge, state)
	divW := keyW + 2 + valW
	if divW < 70 {
		divW = 70
	}
	fmt.Printf("  %s\n", strings.Repeat("-", divW))

	// Rows.
	for _, r := range rows {
		fmt.Printf("  %-*s %s\n", keyW+1, r.k+":", clamp(r.v, maxValW))
	}

	// Proxies section.
	printProxyStatus(p)
}

// printProxyStatus prints the provider's proxy summary: total/up from the
// proxy_health.state snapshot, and configured URL/file sources. It degrades
// to "n/a"/"none" if no proxy state or sources exist.
func printProxyStatus(p Provider) {
	fmt.Printf("  %s\n", strings.Repeat("-", 70))

	keyW := len("file sources:")
	// Proxy health state: proxy_health.state in the state dir.
	up, total, haveHealth := readProxyHealth(p.StateDir)
	if haveHealth {
		b := "DOWN"
		if up > 0 {
			b = "UP"
		}
		fmt.Printf("  %-*s %d up / %d total   [%s]\n", keyW+1, "PROXIES:", up, total, b)
		if httpCount := readProxyHTTPCount(p.StateDir); httpCount > 0 {
			fmt.Printf("  %-*s %d (http proxy (needs socks5), parked)\n", keyW+1, "HTTP proxies:", httpCount)
		}
	} else {
		fmt.Printf("  %-*s n/a  (no proxy health state)\n", keyW+1, "PROXIES:")
	}

	// URL sources from proxy_url.json (sources list).
	urlSrc := readProxyURLSources(p.StateDir)
	if len(urlSrc) > 0 {
		fmt.Printf("  %-*s %s\n", keyW+1, "URL sources:", strings.Join(urlSrc, ", "))
	} else {
		fmt.Printf("  %-*s none\n", keyW+1, "URL sources:")
	}

	// File source: the --proxy_file path from proxy.state / the provider's
	// config, if discoverable.
	fileSrc := readProxyFileSource(p)
	if fileSrc != "" {
		fmt.Printf("  %-*s %s\n", keyW+1, "file sources:", fileSrc)
	} else {
		fmt.Printf("  %-*s none\n", keyW+1, "file sources:")
	}
}

// clamp truncates s to at most max runes, appending "..." if truncated.
func clamp(s string, max int) string {
	if max < 3 {
		panic("clamp: max < 3")
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max-3]) + "..."
}

// readProxyHealth reads the proxy_health.state snapshot and returns
// (up, total, ok). A missing/unparseable file yields ok=false.
func readProxyHealth(stateDir string) (up, total int, ok bool) {
	b, err := os.ReadFile(filepath.Join(stateDir, "proxy_health.state"))
	if err != nil {
		return 0, 0, false
	}
	// Best-effort parse: count lines that indicate a healthy vs total proxy.
	// The exact shape is provider-binary controlled; degrade gracefully.
	lines := strings.Split(string(b), "\n")
	for _, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			continue // skip trailing/blank lines so total is not inflated
		}
		total++
		low := strings.ToLower(ln)
		// A line counts as up if it contains a status token (up/ok/healthy)
		// on a word boundary, to avoid "upstream"/"oklahoma" false positives.
		if statusLineUp(low) {
			up++
		}
	}
	if total == 0 {
		return 0, 0, false
	}
	return up, total, true
}

// readProxyHTTPCount counts lines in proxy_health.state that report an HTTP
// proxy failure reason.
func readProxyHTTPCount(stateDir string) int {
	b, err := os.ReadFile(filepath.Join(stateDir, "proxy_health.state"))
	if err != nil {
		return 0
	}
	count := 0
	for _, ln := range strings.Split(string(b), "\n") {
		if strings.Contains(strings.ToLower(ln), "http proxy (needs socks5)") {
			count++
		}
	}
	return count
}

// readProxyURLSources returns the configured URL proxy sources from
// proxy_url.json (the "sources" field).
// statusLineUp reports whether a lowercased proxy-health line indicates a
// live proxy, matching status tokens on word boundaries only.
var statusUpRe = regexp.MustCompile(`\b(?:up|ok|healthy)\b`)

// statusLineUp reports whether a lowercased proxy-health line indicates a
// live proxy, matching status tokens on whole-word boundaries only (so
// "upstream" or "oklahoma" are not treated as up/ok).
func statusLineUp(low string) bool {
	return statusUpRe.MatchString(low)
}

func readProxyURLSources(stateDir string) []string {
	b, err := os.ReadFile(filepath.Join(stateDir, "proxy_url.json"))
	if err != nil {
		return nil
	}
	var st struct {
		Sources []string `json:"sources"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return nil
	}
	if len(st.Sources) == 0 {
		return nil
	}
	return st.Sources
}

// readProxyFileSource returns the proxy file path if the provider uses one
// (from proxy.state "source"), else "".
func readProxyFileSource(p Provider) string {
	b, err := os.ReadFile(filepath.Join(p.StateDir, "proxy.state"))
	if err != nil {
		return ""
	}
	var st struct {
		Source string `json:"source"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return ""
	}
	if st.Source == "" {
		return ""
	}
	return st.Source
}

// stdinReader is the ONE buffered reader over stdin, shared by every
// interactive prompt (confirm gates, update confirm, the provider picker).
// Each prompt MUST read from this single reader: a second bufio.Reader over
// the same fd would lose whatever the first already buffered, so piped
// input (`echo y | urnet-tools update --all`) hangs on the second prompt
var stdinReader = bufio.NewReader(os.Stdin)

// stdinIsInteractiveOverride, when non-nil, replaces the terminal check.
// Tests that feed stdin via a substituted reader (strings.Reader, pipe) set
// this to true so the shared-reader behavior is testable without a real TTY.
// Unsynchronized package global: tests that touch it MUST NOT call
// t.Parallel() (none do today — keep it that way).
var stdinIsInteractiveOverride func() bool

// stdinIsInteractive reports whether stdin is a terminal. Every confirm
// prompt MUST gate on this BEFORE reading: a ReadString on an open-but-silent
// pipe (cron, CI, MCP exec, a shell that left stdin open) blocks forever — it
// never sees EOF, so the err != nil path never fires. Non-interactive runs
// must use -f/--force (or --yes); refusing with a clear message beats hanging
// (gauntlet finding BUG-14: self-update blocked on read(0) for minutes).
// Uses term.IsTerminal (ioctl-based) rather than ModeCharDevice, which
// misclassifies /dev/zero and other char devices as terminals.
func stdinIsInteractive() bool {
	if stdinIsInteractiveOverride != nil {
		return stdinIsInteractiveOverride()
	}
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// confirmStdinRead performs one confirmation line read, refusing cleanly on
// non-interactive stdin instead of blocking. Shared by every prompt.
func confirmStdinRead(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	if !stdinIsInteractive() {
		return "", fmt.Errorf("stdin is not a terminal; use -f/--force (or -y/--yes) to skip the prompt")
	}
	line, err := stdinReader.ReadString('\n')
	if err != nil {
		return "", err
	}
	return line, nil
}

// confirmGateMulti is the batch variant of confirmGate: it lists every
// provider in the chosen set before the yes/no prompt.
//
// The listing is printed UNCONDITIONALLY (to stderr, so it doesn't pollute
// piped stdout) — even with -f/--force, which only bypasses the interactive
// prompt. Scripted/cron runs are the primary -f users and the most likely to
// be replayed unattended; a printed "about to touch: X, Y" line in the log
// is the audit trail for the incident class.
func confirmGateMulti(op string, targets []Provider, force, dryRun bool) (bool, error) {
	fmt.Fprintf(os.Stderr, "[urnet-tools] %s:\n", op)
	for _, p := range targets {
		ver := p.Version
		if ver == "" && p.Binary != "" {
			ver = providerVersionFromBuildinfo(p.Binary)
			if ver == "" {
				ver = providerVersionFromStamp(p.Binary)
			}
		}
		fmt.Fprintf(os.Stderr, "  %s (user=%s, network=%s, state=%s, current=%s)\n", providerLabel(p), p.User, p.netLabel(), p.StateDir, orDash(ver))
	}
	if dryRun {
		fmt.Fprintf(os.Stderr, "[dry-run] no changes made\n")
		return false, nil // caller must not act
	}
	if force {
		return true, nil
	}
	line, err := confirmStdinRead("Type 'yes' to continue: ")
	if err != nil {
		return false, fmt.Errorf("read confirmation: %w", err)
	}
	if strings.TrimSpace(line) != "yes" {
		return false, fmt.Errorf("aborted (confirmation did not match)")
	}
	return true, nil
}

// confirmGate implements the dry-run + confirm gate for destructive ops.
// With dryRun it prints the effect and returns a sentinel "skip" so callers
// can proceed without acting. With force it proceeds silently. Otherwise it
// prompts on the terminal and requires an explicit "yes".
//
// Like confirmGateMulti, the target is always printed (stderr) even under
// -f — the listing is the audit trail, only the prompt is gated.
func confirmGate(op string, target Provider, force, dryRun bool) (bool, error) {
	// Always print the target to stderr (audit trail), even under -f.
	fmt.Fprintf(os.Stderr, "[urnet-tools] %s: %s (user=%s, network=%s, state=%s)\n",
		op, providerLabel(target), target.User, target.Network, target.StateDir)
	if dryRun {
		fmt.Fprintf(os.Stderr, "[dry-run] no changes made\n")
		return false, nil // caller must not act
	}
	if force {
		return true, nil
	}
	line, err := confirmStdinRead("Type 'yes' to continue: ")
	if err != nil {
		return false, fmt.Errorf("read confirmation: %w", err)
	}
	if strings.TrimSpace(line) != "yes" {
		return false, fmt.Errorf("aborted (confirmation did not match)")
	}
	return true, nil
}

// renderSystemctlStatus is overridden on Linux to reproduce the old
// `systemctl status <unit>` view. On non-Linux (where systemctl does not
// apply) it returns an error so cmdStatus falls through to the table/panel.
var renderSystemctlStatus = func(p Provider) error {
	return fmt.Errorf("systemctl status not available on %s", runtime.GOOS)
}

// printToolVersionAndProviders implements `urnet-tools version`: the tool's own
// build, then every discovered provider and the version it is actually running.
//
// It is the command the upgrade instructions tell operators to verify with,
// because it answers "what is running on this box" rather than "what is this
// binary". `-v` answers the latter and stays a single bare line.
//
// It lives in one function because there are two entry points, the dispatcher
// above and the Cobra command, and they used to disagree: the Cobra one printed
// the bare version with no inventory. It was unreachable, since the dispatcher
// returns first, so the divergence was invisible until the intercept moved.
func printToolVersionAndProviders() {
	fmt.Printf("urnet-tools %s\n", ToolVersion)
	providers := Discover()
	if len(providers) == 0 {
		fmt.Println("  no providers discovered")
		return
	}
	for _, p := range providers {
		status := "running"
		if !p.Running {
			status = "stopped"
		}
		stale := ""
		if p.BinaryDeleted {
			stale = " (disk binary stale — restart needed)"
		}
		version := p.Version
		if version == "" && !p.Running {
			version = "(no binary)"
		}
		fmt.Printf("  %s: %s (%s, pid %d)%s\n",
			providerLabel(p), version, status, p.PID, stale)
	}
}

// briefExitError wraps an exit code so main.go can exit with the correct
// code without changing the Run() signature. The documented contract is 0
// healthy, 1 warning, 2 broken, 3 unreachable.
type briefExitError int

// briefExit turns the summary's exit code into the error main.go honours. A
// healthy status is no error, so nothing is printed to stderr.
func briefExit(code int) error {
	if code == 0 {
		return nil
	}
	return briefExitError(code)
}

func (e briefExitError) Error() string { return "" }
func (e briefExitError) ExitCode() int { return int(e) }

// StatusBriefExit is the interface main.go uses to honour --brief's exit code
// without special-casing every command. Not every error carries one: a
// usage error still exits 1.
type StatusBriefExit interface {
	error
	ExitCode() int
}

// printStatusVerdict prints the update line and a one-line verdict between the
// platform status and the live block. The verdict word follows the exit code.
func printStatusVerdict(p Provider, plain bool) {
	d := collectStatusData(p)
	opts := statusLiveOptsFn()
	color := opts.Color && !plain
	main, hint := statusUpdateParts(d.Provider.Version, d.Update)
	fmt.Println()
	fmt.Println(main)
	if hint != "" {
		fmt.Printf("  %s\n", hint)
	}
	line := statusBriefLine(d)
	if color {
		code := map[int]string{0: "32", 1: "33", 2: "31", 3: "90"}[d.ExitCode]
		line = "\x1b[1;" + code + "m" + line + "\x1b[0m"
	}
	fmt.Println("health: " + line)
	// The one-screen summary carries a Linger row. The default view prints the
	// same fact as a warning line, because it is the view most people run.
	if statusLingerApplicable(p) {
		for _, row := range d.Rows {
			if row.Name == "Linger" {
				fmt.Println(lingerOffWarning(p.User))
			}
		}
	}
}
