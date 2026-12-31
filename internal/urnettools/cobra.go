package urnettools

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

// rootHelpTemplate is the curated, sectioned root help for urnet-tools. It
// replaces Cobra's default flat "Available Commands" list with the grouped,
// emoji-style layout the operator approved in the legacy shell tool — now
// relaying every command the Go/Cobra build exposes. Per-command help is
// unaffected (each subcommand keeps its own Cobra help page on -h/--help).
// The support footer matches the legacy tool the user liked.
const rootHelpMenu = `{{logoTitle "urnet-tools: provider-aware URnetwork manager"}}

Usage:
  urnet-tools [command]

Core Commands:
  start                   Start the provider
  stop                    Stop the provider
  restart [-y|-f]         Restart the provider (-y or -f skips confirmation)
  update                  Upgrade to the latest version
  idle-update             Wait for a traffic lull, then update in place
  hotswap                 Swap provider process with no gap (proxies rebuild ~30s)
  self-update             Update this tool binary
  status                  Show provider service status and live metrics
  top [--interval D]      Open a live full-screen provider view (also: urtop)
  diag                    Capture a diagnostic bundle (light by default; --profile, --share)
  logs [target] [N]       Show recent logs and follow (also: urlogs)
  dashboard               Print provider state, settings, proxy sources, and warnings
  history [limit]         Show the provider command audit trail
  autopilot log [limit]   Show recorded capacity decisions (OOM cap and trim)
  enforcement [history N] Show governor enforcement counts or recent events
  baseline [show|mark|compare]  Show recorded behavior and compare upgrades

Performance & Tuning:
  turbo <v4|v8|off>       Raise throughput limits for high-RAM hosts
  auto <on|off>           Detect hardware and pick a tuning profile
  eco <on|off>            Tune garbage collection for low-RAM hosts
  lowmode <on|off>        Reduce buffers for maximum RAM savings
  ramlogs <on|off>        Log to a RAM buffer with zero disk I/O
  optimize                Apply host OS and kernel network limits
  set [<k> [<v>|off]]     Show or change runtime tuning overrides
  unset <key>             Clear a runtime override back to the unit and code default
  get [key]               Show the value of a runtime override (alias: show)
  fast-auth [on|off]      Bypass the auth rate limiter without restart
  config [--json]         Show all provider settings with source and age
  profile [<name>]        Show or set the memory and GC tuning profile
  metrics [on|off|listen] Manage the Prometheus /metrics endpoint
  extender [status|events|about|on|off|setup]  Manage the extender role (helps censored clients)
  smart-dialer [on|off]   Prefer faster transports when DPI bypass is unneeded

Session & Identity:
  session save <file>     Export identity and proxy state (encrypted)
  session load <file>     Import identity and proxy state, then restart
  auth [<code>]           Authenticate against the URnetwork API (omit for interactive paste)
  sn-status [--json]      Show Subnet 25 rank, coldkey, and miner status
  choose-network          Set API and connect endpoints
  default                 Save, show, or clear a default provider target
  rename <name>           Set dashboard display name (alias: set-node-name)

Proxy Management:
  proxy add <file>        Add proxies from a text file
  proxy paste             Paste raw proxies from stdin, file, or URL
  proxy clear             Remove all configured proxies
  proxy remove            Remove proxies by address, match, or all
  proxy add-source <url>  Add a URL proxy source (fetched and cached)
  proxy remove-source <url>  Remove a URL proxy source
  proxy refresh [--force] Re-read sources and hot-reload proxies
  proxy trim <N>          Hold running proxies at N, shedding worst first
  proxy health            Show dead or degraded proxies and live events
  proxy traffic           Show live bandwidth and client session load
  proxy ids               Show client IDs for each proxy (from JWT store)
  proxy scan              Refresh UDP and IPv6 capability for online proxies
  proxy doctor            Say why proxies are missing or earn nothing
  proxy audit [action]    Manage the automated proxy quality audit
  summary                 Show proxy summary (sources, health, counts)
  proxy remove-dead       Prune dead, degraded, or failing proxies interactively
  self-heal [on|off]      Toggle proxy load gate and dead-proxy cleanup
  show-ip [on|off|status] Show public IP on dashboard label (alias: ip-detect)
  direct [on|off]         Toggle providing on the host direct IP
  usage [graph[s] <view>] Show billable vs control traffic and time-series graphs

Wallet Consent:
  wallet status           Show the network wallet consent (read-only)
  wallet challenge <ck>   Fetch the consent statement to sign (signs nothing)
  wallet set <ck>         Submit a signed consent (--coldkey_seed_file: own workstation only)
  wallet sign [ck]        Sign in the browser (Talisman). Seed never leaves the extension
  fleet wallet status     Show Top 200 auto-signing payout wallet pin and check status
  fleet wallet set        Set optional payout wallet check (reads prompt or stdin, stores salted hash)
  fleet wallet check      Test whether a payout wallet address matches the check or pin (prompt or stdin)
  fleet wallet clear      Remove the optional payout wallet check

Maintenance:
  reinstall                     Reinstall the provider binary and unit
  uninstall                     Remove the provider binary, state, and unit
  auto-update <daily|weekly|monthly|off>  Manage the auto-update schedule
  auto-start <on|off>           Toggle auto-start on login
  providers                     List all providers on this box

Info:
  version                       Print this tool version and provider versions
  help <command>                Show help for a command
  completion <shell>            Print a shell completion script (bash, zsh, fish, powershell)

Targeting (used when multiple providers exist and no saved default or sole current-user provider resolves it):
  --unit <unit>             systemd unit, e.g. urnetwork-native.service
  --user <user>             OS user, e.g. urnet
  --network <name>          JWT network name (account identity)
  --network-id <id>         JWT network id (unique identity)
  --state-dir <dir>         provider state directory
  --pid <id>                provider process ID

Batch / safety flags:
  -f, --force                 skip confirmation prompts only, never picks providers (also -y, --yes)
  -n, --dry-run               print the plan and change nothing
  --no-logo                   hide the URnetwork logo (also URNET_NO_LOGO=1)
  -h, --help                  show help and exit

Need help? Email support@fullbars.xyz, join https://discord.gg/urnetwork, or visit https://github.com/full-bars/urnetwork-3.23-fix
`

// buildRootCmd creates the root Cobra command for urnet-tools.
func buildRootCmd() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:           "urnet-tools",
		Short:         "provider-aware URnetwork manager",
		Long:          "urnet-tools: provider-aware URnetwork manager",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	rootCmd.SetOut(os.Stderr)
	rootCmd.SetErr(os.Stderr)
	// Restore the curated sectioned root menu (the operator-approved layout)
	// WITHOUT touching per-command help: the root's own Run and Help print the
	// menu; every subcommand keeps Cobra's default per-command -h/--help page.
	// Using SetHelpTemplate here would CASCADE to subcommands and break their
	// own pages, so instead the menu is bound to the root only. The menu is a
	// template because its title line carries the logo; Run and -h both render
	// it, so bare `urnet-tools` and `urnet-tools --help` cannot drift apart.
	rootCmd.Run = func(cmd *cobra.Command, args []string) {
		if err := cmd.Help(); err != nil {
			fmt.Fprint(cmd.OutOrStderr(), rootHelpMenu)
		}
	}
	// Root -h/--help renders the same curated menu. Subcommands reset their own
	// help template so they keep Cobra's per-command page (see newCobraCmd).
	rootCmd.SetHelpTemplate(rootHelpMenu)
	// Shell completion: the modern cobra completion command (bash/zsh/fish/
	// powershell) is registered, so `urnet-tools completion <shell>` works.
	rootCmd.CompletionOptions.DisableDefaultCmd = false

	// Choose which provider a command acts on. Give at most one of the target flags.
	rootCmd.PersistentFlags().String("unit", "", "target the provider of this systemd unit `name`")
	rootCmd.PersistentFlags().String("user", "", "target the provider run by this OS user `name`")
	rootCmd.PersistentFlags().String("network", "", "target the provider on this network `name`")
	rootCmd.PersistentFlags().String("network-id", "", "target the provider with this network `id`")
	rootCmd.PersistentFlags().String("state-dir", "", "target the provider using this state `dir`")
	rootCmd.PersistentFlags().String("pid", "", "target the provider with this process `id`")
	rootCmd.PersistentFlags().BoolP("force", "f", false, "skip the confirmation prompt (also -y, --yes)")
	rootCmd.PersistentFlags().BoolP("dry-run", "n", false, "print what would happen, change nothing")
	rootCmd.PersistentFlags().Bool("no-logo", false, "hide the URnetwork logo (also `URNET_NO_LOGO=1`)")
	rootCmd.PersistentFlags().SortFlags = false

	rootCmd.AddCommand(
		newProvidersCmd(),
		newStatusCmd(),
		newTopCmd(),
		newDiagCmd(),
		newSnStatusCmd(),
		newStartCmd(),
		newStopCmd(),
		newRestartCmd(),
		newUpdateCmd(),
		newIdleUpdateCmd(),
		newSelfUpdateCmd(),
		newLogsCmd(),
		newSummaryCmd(),
		newVersionCmd(),
		newDefaultCmd(),
		newSessionCmd(),
		newTurboCmd(),
		newAutoCmd(),
		newEcoCmd(),
		newLowmodeCmd(),
		newRamlogsCmd(),
		newOptimizeCmd(),
		newHotswapCmd(),
		newFastAuthCmd(),
		newSetCmd(),
		newUnsetCmd(),
		newAuthCmd(),
		newChooseNetworkCmd(),
		newWalletCmd(),
		newFleetCmd(),
		newProxyCmd(),
		newDirectCmd(),
		newExtenderCmd(),
		newUsageCmd(),
		newReinstallCmd(),
		newUninstallCmd(),
		newAutoUpdateCmd(),
		newAutoStartCmd(),
		newSelfHealCmd(),
		newRootToolCmd(),
		newDoRestartCmd(), // HIDDEN internal entry point for the updater's escalated restart
		newIPDetectCmd(),
		newRenameCmd(),
		newGetCmd(),
		newHistoryCmd(),
		newAutopilotCmd(),
		newEnforcementCmd(),
		newBaselineCmd(),
		newMetricsCmd(),
		newSmartDialerCmd(),
		newProfileCmd(),
		newDashboardCmd(),
		newConfigCmd(),
	)
	// Force every subcommand (however it was constructed) back to Cobra's
	// default per-command help page. The root's curated menu must only ever
	// show for bare `urnet-tools` / root -h; without this reset the root's
	// custom help template would cascade down to subcommand -h/--help pages.
	for _, sub := range rootCmd.Commands() {
		// Restore Cobra's default per-command help page (the framework's
		// private defaultHelpTemplate). The root's curated menu must show only
		// for bare `urnet-tools` / root -h, never for a subcommand's -h.
		sub.SetHelpTemplate(perCommandHelpTemplate)
	}

	return rootCmd
}

func newCobraCmd(use, short string, aliases []string, handler func(cmd *cobra.Command, args []string) error) *cobra.Command {
	return &cobra.Command{
		Use:                use,
		Short:              short,
		Aliases:            aliases,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return handler(cmd, args)
		},
	}
}

// completeFirstArg returns a fixed candidate list for the first positional
// argument of a command that parses its own arguments.
func completeFirstArg(candidates ...string) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return candidates, cobra.ShellCompDirectiveNoFileComp
	}
}

// proxySubcommandNames are the actions cmdProxy dispatches, in help order.
var proxySubcommandNames = []string{
	"add", "paste", "clear", "remove", "refresh", "add-source", "remove-source",
	"health", "traffic", "ids", "doctor", "scan", "remove-dead", "trim", "audit",
}

// setKeyNames returns the key column of setKeyHelps, in help order.
func setKeyNames() []string {
	names := make([]string, 0, len(setKeyHelps))
	for _, line := range setKeyHelps {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			names = append(names, fields[0])
		}
	}
	return names
}

func parseGlobal(args []string, handler func(force, dryRun bool, rest []string) error) error {
	force, dryRun, rest, err := parseGlobalFlags(args)
	if err == errHelpShown {
		return nil
	}
	if err != nil {
		return err
	}
	return handler(force, dryRun, rest)
}

func newProvidersCmd() *cobra.Command {
	return withHelpFlags(newCobraCmd("providers", "list the providers on this box", []string{"list", "ps"}, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdProviders(rest)
		})
	}),
		"List the providers on this box (systemd units and bare processes), identified\nby their network. A normal user sees only their own providers. Run as root\nwith --all to list every user's providers. If only provider containers exist,\nit points you to urnet-docker.",
		"  urnet-tools providers\n  sudo urnet-tools providers --all",
		helpFlag{name: "all", usage: "list every user's providers (needs root)"},
	)
}

func newStatusCmd() *cobra.Command {
	return withHelpFlags(newCobraCmd("status", "health and live metrics of a provider", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdStatus(rest)
		})
	}),
		"Show a provider: the service status, an update and health line, the live\nmetrics and the extender block. A queued command the provider refused at start\nshows as a warning row and is kept in pending_overrides.rejected.json. With\nseveral providers and no target, it prints one row per provider. Use --summary\nfor a one-screen overview.",
		"  urnet-tools status\n  urnet-tools status --live\n  urnet-tools status --brief && echo healthy\n  urnet-tools status --network mynetwork --json-summary",
		helpFlag{name: "brief", usage: "one line: ok, warn, bad or unreachable (exit 0 to 3)"},
		helpFlag{name: "live", short: "l", usage: "refresh until Ctrl-C"},
		helpFlag{name: "interval", value: true, usage: "refresh every `duration`, for example 5s (default 2s)"},
		helpFlag{name: "summary", usage: "one-screen overview rows instead of the full view"},
		helpFlag{name: "detail", usage: "same as the default full view"},
		helpFlag{name: "plain", usage: "plain text, no colors or box characters"},
		helpFlag{name: "json", usage: "print the raw live snapshot as JSON"},
		helpFlag{name: "json-summary", usage: "print summary as JSON (schema urnet-tools-status/1)"},
	)
}

func newTopCmd() *cobra.Command {
	return withHelpFlags(newCobraCmd("top", "live full-screen view of a provider", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdTop(rest)
		})
	}),
		`Open a live full-screen view of one provider: throughput graphs for the last
10 minutes, clients, the proxy pool, memory, descriptors and recent events. It
reads the control socket and changes nothing. Also available as "urtop". It
needs an interactive terminal, so use "status" in scripts.

Keys:
  q, Esc, Ctrl-C   quit
  Tab, Shift-Tab   switch provider
  - and +          refresh faster or slower
  w                zoom the graphs to the last 15 seconds
  g                show where the provider's goroutines are parked
  m                menu for the color theme and graph style (remembered)
  V                cycle dashboard style (split, blend)
  N X I E S        blend popups: Now, Extender, Internals, Events, Resources
  S                split style: UDP and IPv6 capability scan
  ?                help`,
		"  urnet-tools top\n  urnet-tools top --interval 500ms\n  urnet-tools top --style blend\n  urnet-tools top --network mynetwork --copy",
		helpFlag{name: "interval", value: true, usage: "refresh every `duration`, default 1s, minimum 100ms"},
		helpFlag{name: "no-mouse", usage: "turn off mouse support"},
		helpFlag{name: "copy", usage: "on quit, save the last screen as a text file"},
		helpFlag{name: "plain", usage: "with --copy, use ASCII instead of box characters"},
		helpFlag{name: "theme", value: true, usage: "color theme, saved for next time"},
		helpFlag{name: "style", value: true, usage: "dashboard style: split (default) or blend"},
	)
}

func newDiagCmd() *cobra.Command {
	return withHelpFlags(newCobraCmd("diag", "capture a diagnostic bundle from the provider", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDiag(args)
	}),
		`Capture a diagnostic bundle from the running provider into its state
directory (diag/<UTC timestamp>/) and print where it is.

The default capture is light: goroutines, the heap profile as of the last
collection, the verdict and plain text evidence. It forces no garbage
collection and takes no CPU profile, so it is cheap and finishes in
seconds.

  --profile   deep capture: also force a garbage collection before the
              heap profile and take a 30 second CPU profile. Costs real
              CPU on a large provider; ask for it on purpose.
  --share     also write one redacted archive next to the bundle
              (<timestamp>-share.tar.gz) that is safe to send to someone
              else. Secrets and this server's own addresses are replaced;
              proxy addresses stay visible.

The report includes a short vitals history for the last 24 hours (memory,
open files, load, goroutines and connections, with the time each peaked),
read from the running provider when it answers and from its vitals
segment files when it does not. The read is size-bounded and forces no
garbage collection.

If the provider does not answer its control socket, diag still collects
what it can reach itself (recent logs, host facts, saved settings) into
diag/<timestamp>-stuck/ and says what is missing. It never restarts
anything and opens no network port.

The request goes over the owner-only control socket, so run it as the
provider user or with sudo. It writes files with owner-only permissions
under <state dir>/diag/<UTC timestamp>/ and keeps the five newest bundles.
It refuses to start if the filesystem holding <state dir>/diag has less
than 512 MiB free, and only one capture runs at a time. Do not post
bundles publicly because they can contain session tokens.`,
		"  urnet-tools diag\n  urnet-tools diag --profile\n  urnet-tools diag --share",
		helpFlag{name: "profile", usage: "deep capture: forced GC and a 30 second CPU profile"},
		helpFlag{name: "share", usage: "also write one redacted archive safe to send"},
	)
}

func newSnStatusCmd() *cobra.Command {
	return withHelpFlags(newCobraCmd("sn-status", "show Subnet 25 rank, coldkey, and miner status", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdSnStatus(rest)
		})
	}),
		"Show Subnet 25 metrics for a provider: global rank, billable bandwidth,\nregistered Bittensor coldkey, Top 200 eligibility, contract clock, and payout\nshare. Pass --json (or -j) for machine-readable output. Use target flags\n(--unit, --user, --network, --network-id, or --state-dir) on multi-provider\nboxes.",
		"  urnet-tools sn-status\n  urnet-tools sn-status --json\n  urnet-tools sn-status --unit urnetwork-native.service",
		helpFlag{name: "json", short: "j", usage: "print the status as JSON"})
}

func newStartCmd() *cobra.Command {
	return withHelp(newCobraCmd("start", "start the provider's systemd unit", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdStart(rest, force, dryRun)
		})
	}),
		"Start the provider's systemd unit. With more than one provider on the box,\nchoose one with a target flag. Use --dry-run to see the plan without starting\nanything.",
		"  urnet-tools start\n  urnet-tools start --unit urnetwork-native.service\n  urnet-tools start --user urnet --dry-run")
}

func newStopCmd() *cobra.Command {
	return withHelp(newCobraCmd("stop", "stop the provider's systemd unit", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdStop(rest, force, dryRun)
		})
	}),
		"Stop the provider's systemd unit. With more than one provider on the box,\nchoose one with a target flag. Use --dry-run to see the plan without stopping\nanything.",
		"  urnet-tools stop\n  urnet-tools stop --unit urnetwork-native.service\n  urnet-tools stop --user urnet --dry-run")
}

func newRestartCmd() *cobra.Command {
	return withHelp(newCobraCmd("restart", "restart the provider's systemd unit", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdRestart(rest, force, dryRun)
		})
	}),
		"Restart the provider's systemd unit. This acts on a running provider, so it\nasks you to type \"yes\" first. Pass --force to skip the question, or\n--dry-run to see the plan without restarting.",
		"  urnet-tools restart --unit urnetwork-native.service\n  urnet-tools restart --network mynetwork --force\n  urnet-tools restart --dry-run")
}

func newUpdateCmd() *cobra.Command {
	return withHelpFlags(newCobraCmd("update", "update provider(s) to the latest release", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdUpdate(rest, force, dryRun)
		})
	}),
		"Download the latest provider release, check its sha256 digest, swap the binary\nand restart the unit. The urnet-tools binary is refreshed from the same\nrelease. With several providers and no target flag it asks which to update.\nNames in --include and --exclude are unit, user, network or network id.",
		"  urnet-tools update\n  urnet-tools update --unit urnetwork-native.service\n  urnet-tools update --all --force\n  urnet-tools update --all --exclude mynetwork\n  urnet-tools update --tag v3.23.0-fix.30.5",
		helpFlag{name: "all", usage: "update every provider on the box (no target flag)"},
		helpFlag{name: "include", value: true, usage: "update only these providers, as a comma separated `list`"},
		helpFlag{name: "exclude", value: true, usage: "skip these providers, as a comma separated `list`"},
		helpFlag{name: "tag", value: true, usage: "install this release `tag` instead of the latest"},
		helpFlag{name: "digest", value: true, usage: "expected `sha256` of the provider asset"},
		helpFlag{name: "url", value: true, usage: "download the provider asset from this `url`"},
	)
}

func newIdleUpdateCmd() *cobra.Command {
	long := `Wait for billable traffic to drop below a threshold before updating a provider.

This command polls the provider's billable relay rate. When traffic stays below
--threshold for the full --window, it runs a 5-second check and then downloads,
verifies, and installs the update.

Set --timeout to cap the wait when background traffic never stops. When the
timeout expires, the command logs a notice and runs the update.

Flags:
  --threshold <bytes/s>  Max billable rate for idle (default 5120 = 5 KiB/s)
  --window <duration>    Quiet duration required (default 5m, e.g. 300, 5m, 10m, 0 = immediate)
  --timeout <duration>   Max wait before updating (default 30m, e.g. 1800, 30m, 1h, 0 = infinite)
  --tag <version>        Pin a specific release tag (e.g. v3.23.0-fix.30.9)
  -f, --force            Skip confirmation prompts
  -n, --dry-run          Print the wait plan and target release only`

	examples := `  urnet-tools idle-update
  urnet-tools idle-update --unit urnetwork-native.service --threshold 10240 --window 10m --timeout 1h
  urnet-tools idle-update --window 0
  urnet-tools idle-update --dry-run`

	return withHelp(newCobraCmd("idle-update", "wait for a traffic lull before updating", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdIdleUpdate(rest, force, dryRun)
		})
	}), long, examples)
}

func newSelfUpdateCmd() *cobra.Command {
	return withHelp(newCobraCmd("self-update", "update this tool binary", []string{"selfupdate"}, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdSelfUpdate(rest, force, dryRun)
		})
	}),
		"Update only the urnet-tools binary itself to the latest release and verify its\nsha256 digest before replacing it. No provider process is touched or restarted.\nUse --tag to pin a version, or pass --digest and --url for an exact asset.",
		"  urnet-tools self-update\n  urnet-tools self-update --tag v3.23.0-fix.30.5\n  urnet-tools self-update --force")
}

func newLogsCmd() *cobra.Command {
	return withHelp(newCobraCmd("logs [N]", "show recent provider logs", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdLogs(rest)
		})
	}),
		"Show the last N lines of the provider's log, then follow it. N defaults to\n250. For a unit that logs to RAM (ramlogs or a low-memory profile), this reads\nthe RAM buffer instead of journald.",
		"  urnet-tools logs\n  urnet-tools logs 500\n  urnet-tools logs --unit urnetwork-native.service 200")
}

func newSummaryCmd() *cobra.Command {
	return withHelp(newCobraCmd("summary", "show proxy summary for one provider", nil, func(cmd *cobra.Command, args []string) error {
		rest, err := parseDelegationArgs(args)
		if err == errHelpShown {
			return nil
		}
		if err != nil {
			return err
		}
		return cmdSimpleDelegation("summary", rest)
	}),
		"Show an activity and performance summary for one provider. This delegates to\nthe provider binary's proxy summary command, so the provider must be running.",
		"  urnet-tools summary\n  urnet-tools summary --network mynetwork")
}

func newVersionCmd() *cobra.Command {
	// '-v'/'--version' are handled by the top-level dispatcher, not here:
	// Cobra strips '-' tokens before alias matching, so they never resolve as
	// aliases. They print the bare tool version. Plain 'version' reports the
	// provider inventory as well, and shares its implementation with the
	// dispatcher so the two entry points cannot answer differently.
	return withHelp(newCobraCmd("version", "print tool and provider versions", nil, func(cmd *cobra.Command, args []string) error {
		printToolVersionAndProviders()
		return nil
	}),
		"Print the urnet-tools build version and the running version of every\ndiscovered provider. Run it after 'update' to confirm which version is running.\nPass -v to print only the tool version.",
		"  urnet-tools version")
}

func newDefaultCmd() *cobra.Command {
	return withHelp(newCobraCmd("default", "save, show, or clear a default provider target", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDefault(args)
	}),
		"Save, show, or clear a default provider target for this box. Later commands\nwith no target flag use this default on multi-provider boxes. Pass one target\nflag (--unit, --user, --network, --network-id, or --state-dir) to 'default\nset'. The tool stores the default per user and ignores it if it becomes stale\nor ambiguous.",
		"  urnet-tools default set --network mynetwork\n  urnet-tools default show\n  urnet-tools default clear")
}

func newSessionCmd() *cobra.Command {
	// cmdSession owns its rich help (save|load <file>, --allow-different-account);
	// building raw here lets that help fire instead of Cobra's stub.
	return &cobra.Command{
		Use:                "session",
		Short:              "export or import encrypted identity and proxy state",
		Long:               "Export or import a provider's identity and proxy state as a passphrase-encrypted\nbundle. 'session save' prompts twice for a passphrase with echo off and writes\nthe file with owner-only permissions. 'session load' backs up the current\nidentity, rejects a bundle from a different account unless you pass\n--allow-different-account, and stages the new identity for restart.",
		Example:            "  urnet-tools session save ~/urnet-session.enc\n  urnet-tools session save C:\\Users\\<you>\\urnet-session.enc   # Windows (\\ or / separators)\n  urnet-tools session load ~/urnet-session.enc --unit urnetwork-native.service --force",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmdSession(args)
		},
	}
}

func newTurboCmd() *cobra.Command {
	return withHelp(newCobraCmd("turbo", "raise throughput limits for high-RAM hosts", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdTune("turbo", rest, force, dryRun)
		})
	}),
		"Show the current tuning profile, or set turbo v4 or v8 on a high-RAM host.\nPass off to clear the profile. This writes the profile through the control\nsocket (or queues it in pending_overrides.json if stopped) and restarts the\nprovider unit. Type \"yes\" to confirm, or pass -f/--force.\nTarget a specific provider with --unit, --user, --network, or --network-id.",
		"  urnet-tools turbo v8\n  urnet-tools turbo off --unit urnetwork-native.service")
}

func newAutoCmd() *cobra.Command {
	return withHelp(newCobraCmd("auto", "detect hardware and pick a tuning profile", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdTune("auto", rest, force, dryRun)
		})
	}),
		"Show the current tuning profile, or turn auto-tune on or off. When on, the\nprovider inspects host hardware and picks a profile. This writes the profile\nthrough the control socket (or queues it in pending_overrides.json if stopped)\nand restarts the provider unit. Type \"yes\" to confirm, or pass -f/--force.",
		"  urnet-tools auto on\n  urnet-tools auto off --unit urnetwork-native.service")
}

func newEcoCmd() *cobra.Command {
	return withHelp(newCobraCmd("eco", "tune garbage collection for low-RAM hosts", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdTune("eco", rest, force, dryRun)
		})
	}),
		"Show the current tuning profile, or turn eco mode on or off for low-RAM hosts.\nThis writes the profile through the control socket (or queues it in\npending_overrides.json if stopped) and restarts the provider unit. Type \"yes\"\nto confirm, or pass -f/--force.",
		"  urnet-tools eco on\n  urnet-tools eco off --user urnet")
}

func newLowmodeCmd() *cobra.Command {
	return withHelp(newCobraCmd("lowmode", "reduce buffers for maximum RAM savings", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdTune("lowmode", rest, force, dryRun)
		})
	}),
		"Show the current tuning profile, or turn low-memory mode on or off to shrink\nbuffers and save RAM. This writes the profile through the control socket (or\nqueues it in pending_overrides.json if stopped) and restarts the provider unit.\nType \"yes\" to confirm, or pass -f/--force.",
		"  urnet-tools lowmode on\n  urnet-tools lowmode off --unit urnetwork-native.service")
}

func newRamlogsCmd() *cobra.Command {
	return withHelp(newCobraCmd("ramlogs", "log to a RAM buffer with zero disk I/O", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdTune("ramlogs", rest, force, dryRun)
		})
	}),
		"Show RAM logging status, or turn it on or off. RAM logging writes provider logs\nto a RAM buffer instead of disk. This writes the ramlogs override through the\ncontrol socket (or queues it in pending_overrides.json if stopped) and restarts\nthe provider unit. Type \"yes\" to confirm, or pass -f/--force.",
		"  urnet-tools ramlogs\n  urnet-tools ramlogs on\n  urnet-tools ramlogs off --network mynetwork")
}

func newOptimizeCmd() *cobra.Command {
	return withHelp(newCobraCmd("optimize", "apply host OS and kernel network limits", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdOptimize(rest, force, dryRun)
		})
	}),
		"Apply OS and kernel network limits to this host: socket buffers, file\ndescriptor limits, ephemeral port range, and TIME_WAIT timeout on Linux, or\nnetsh and registry settings on Windows. This applies host-wide, so target flags\ndo not apply. Type \"yes\" to confirm, or pass -f/--force (or -y/--yes). On\nLinux, run it as a normal user and it re-executes under sudo to apply both the\nlive settings and the reboot-persisted file.",
		"  urnet-tools optimize\n  urnet-tools optimize --force")
}

func newHotswapCmd() *cobra.Command {
	return withHelp(newCobraCmd("hotswap", "swap provider with no service gap (proxies rebuild ~30s)", []string{"hot-swap"}, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdHotswap(rest, force, dryRun)
		})
	}),
		"Swap the running provider process in place without cycling the service unit.\nService stays up during the handover. Proxy connections rebuild over about 30\nseconds. Type \"yes\" to confirm, or pass -f/--force.",
		"  urnet-tools hotswap --unit urnetwork-native.service\n  urnet-tools hotswap --force")
}

func newFastAuthCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "fast-auth",
		Short:              "manage the auth rate limiter bypass",
		Long:               "Manage the marker file that bypasses the provider's auth rate limiter. Pass on\nto write the marker, off to remove it, or status (the default) to show the\ncurrent state. Mutating actions ask you to type \"yes\" unless you pass -f/--force.",
		Example:            "  urnet-tools fast-auth status\n  urnet-tools fast-auth on --unit urnetwork-native.service\n  urnet-tools fast-auth off --force",
		Aliases:            []string{"fastauth"},
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				fmt.Fprint(os.Stderr, logoHelp("urnet-tools fast-auth: manage the auth rate limiter bypass\n\nUsage: urnet-tools fast-auth <on|off|status> [target]\n\n  on     bypass the auth rate limiter (writes the marker)\n  off    re-enable the rate limiter\n  status show the current state (read-only)\n"))
				return nil
			}
			return parseGlobal(args, func(force, dryRun bool, rest []string) error {
				return cmdFastAuth(rest, force, dryRun)
			})
		},
	}
}

func newGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "get [key]",
		Short:              "show the current value of a runtime override",
		ValidArgsFunction:  completeFirstArg(setKeyNames()...),
		Long:               "Show the current value of one runtime override for the targeted provider. With\nno key, this lists every active override. With the provider stopped it reads the\nqueued commands and the saved settings, and labels the answer (queued) or\n(stored). This command is read-only and accepts at most one key. Use 'set <key> <value>' to change a value. Run 'set help' to\nlist available keys.",
		Example:            "  urnet-tools get gomemlimit\n  urnet-tools get --unit urnetwork-native.service\n  urnet-tools show gomemlimit",
		Aliases:            []string{"show"},
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return parseGlobal(args, func(force, dryRun bool, rest []string) error {
				return cmdGet(rest)
			})
		},
	}
}

// cmdGet implements `urnet-tools get [key] [target]` — a strictly read-only
// view of the provider's runtime overrides. It reuses the set machinery's
// read forms (no key = list, one key = value) but rejects any value form so
// a stray `get gomemlimit 1G` can never silently write.
func cmdGet(args []string) error {
	_, rest, err := parseTargetFlags(args)
	if err != nil {
		return err
	}
	if len(rest) > 1 {
		return fmt.Errorf("get is read-only: pass a single key (e.g. `urnet-tools get gomemlimit`); to change a value use `urnet-tools set <key> <value>`")
	}
	return cmdSet(args, false, false)
}

func newSetCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "set",
		Short:              "show or change a runtime tuning override",
		ValidArgsFunction:  completeFirstArg(append([]string{"help"}, setKeyNames()...)...),
		Long:               "Read or write a runtime tuning override for a provider. Most keys apply live on\nthe next tick with no restart. The profile, ramlogs, and smart-dialer keys take\neffect on the next restart. Run with no key to list active overrides, one key\nto show its value, a key and value to set it, or a key and \"off\" to clear or\ndisable it. Run 'set help' to list all keys and valid values.",
		Example:            "  urnet-tools set help\n  urnet-tools set proxy-url-refresh 5m --unit urnetwork-native.service\n  urnet-tools set cleanup-scope off",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				printSetHelp()
				return nil
			}
			return parseGlobal(args, func(force, dryRun bool, rest []string) error {
				return cmdSet(rest, force, dryRun)
			})
		},
	}
}

func newUnsetCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "unset <key>",
		Short:             "clear a runtime override back to the startup default",
		ValidArgsFunction: completeFirstArg(setKeyNames()...),
		Long: "Clear one runtime override so the provider follows its unit and code default again.\n" +
			"Use this where off is itself a value: `set tls-hello off` means Go's TLS hello,\n" +
			"`set h3 off` means H1 only, and `set oom-cap off` turns the cap off, so none of\n" +
			"them can mean \"not set\". With the provider up the clear applies live for the\n" +
			"live keys, and the profile, ramlogs and smart-dialer keys take effect after a\n" +
			"restart. With it stopped the clear is queued and applies on the next start.\n" +
			"Run 'set help' to list keys.",
		Example:            "  urnet-tools unset tls-hello\n  urnet-tools unset gomemlimit --unit urnetwork-native.service",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return parseGlobal(args, func(force, dryRun bool, rest []string) error {
				return cmdUnset(rest, force, dryRun)
			})
		},
	}
}

func newRenameCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "rename <name>",
		Short:              "set dashboard display name",
		Long:               "Set the provider display name reported to the dashboard. This runs 'set\nnode-name <name>' and applies on the next tick without a restart. Run 'rename\noff' to clear the override and revert to the hostname. Alias: set-node-name.",
		Example:            "  urnet-tools rename us-west-2\n  urnet-tools rename off\n  urnet-tools rename my-node-3 --unit urnetwork-native.service",
		Aliases:            []string{"set-node-name"},
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return parseGlobal(args, func(force, dryRun bool, rest []string) error {
				if len(rest) == 0 || (rest[0] == "off" && len(rest) > 1) {
					return fmt.Errorf("rename requires a name argument (or 'off' to clear)")
				}
				if rest[0] == "off" {
					rest = []string{"node-name", "off"}
				} else {
					rest = []string{"node-name", rest[0]}
				}
				return cmdSet(rest, force, dryRun)
			})
		},
	}
}

func newAuthCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "auth",
		Short:              "authenticate a provider",
		Long:               "Authenticate the targeted provider against the URnetwork API using the provider\nbinary's auth command. Pass an auth code, or omit it to type it at a hidden\nprompt. Pass -f to overwrite existing credentials without a prompt.",
		Example:            "  urnet-tools auth\n  urnet-tools auth ABCD1234 --unit urnetwork-native.service",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmdAuth(args)
		},
	}
}

func newChooseNetworkCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "choose-network",
		Short:              "set API and connect endpoints",
		Long:               "Set the API URL and connect URL for the targeted provider, or pass a preset\n(main or beta). Pass --reset to clear the override and revert to the main\nnetwork. This delegates to the provider binary's choose_network command.",
		Example:            "  urnet-tools choose-network https://api.example.com wss://connect.example.com\n  urnet-tools choose-network --reset --unit urnetwork-native.service",
		Aliases:            []string{"choose_network"},
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmdChooseNetwork(args)
		},
	}
}

func newProxyCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "proxy",
		Short:              "manage provider proxies",
		ValidArgsFunction:  completeFirstArg(proxySubcommandNames...),
		Long:               "Manage proxies for a provider: add from a file, paste from stdin, file, or URL,\nclear, remove, refresh, trim, audit, inspect health, traffic, or ids, or run\n'proxy doctor' to see why proxies are missing or earn nothing. Run 'proxy scan' to refresh UDP and\nIPv6 capability for online proxies.",
		Example:            "  urnet-tools proxy add ~/proxies.txt\n  urnet-tools proxy paste < proxies.txt\n  urnet-tools proxy paste --file=~/proxies.txt\n  urnet-tools proxy doctor\n  urnet-tools proxy clear",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return fmt.Errorf("proxy requires a subcommand: add <file> | paste | clear | remove | refresh | add-source <url> | remove-source <url> | health | traffic | ids | doctor | remove-dead | trim <N> | audit")
			}
			for _, a := range args {
				if a == "-h" || a == "--help" {
					return cmdProxy(args, false, false)
				}
			}
			return parseGlobal(args, func(force, dryRun bool, rest []string) error {
				return cmdProxy(rest, force, dryRun)
			})
		},
	}
}

func newReinstallCmd() *cobra.Command {
	return withHelp(newCobraCmd("reinstall", "reinstall the provider binary and unit", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdReinstall(rest, force, dryRun)
		})
	}),
		"Download the current release binary to the existing path, verify its digest,\nensure the service unit, and restart it. Type \"yes\" to confirm, or pass\n-f/--force.",
		"  urnet-tools reinstall --unit urnetwork-native.service\n  urnet-tools reinstall --force")
}

func newUninstallCmd() *cobra.Command {
	return withHelp(newCobraCmd("uninstall", "remove the provider binary, state, and unit", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdUninstall(rest, force, dryRun)
		})
	}),
		"Remove the targeted provider: stop and disable its unit, remove its auto-update\ntimers, and delete its binary and state directory. It refuses paths that do not\nmatch a real install. Type \"yes\" to confirm, or pass -f/--force.",
		"  urnet-tools uninstall --unit urnetwork-native.service\n  urnet-tools uninstall --force")
}

func newAutoUpdateCmd() *cobra.Command {
	return withHelp(newCobraCmd("auto-update", "manage the auto-update schedule", []string{"autoupdate"}, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdAutoUpdate(rest, force, dryRun)
		})
	}),
		"Set the auto-update schedule for a provider to daily, weekly, or monthly, or\nturn it off. Pass --dry-run to print the plan without making changes.",
		"  urnet-tools auto-update daily --unit urnetwork-native.service\n  urnet-tools auto-update off")
}

func newAutoStartCmd() *cobra.Command {
	return withHelp(newCobraCmd("auto-start", "toggle auto-start on login", []string{"autostart"}, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdAutoStart(rest, force, dryRun)
		})
	}),
		"Turn on or off whether the targeted provider unit starts automatically on login.\nPass --dry-run to print the plan without making changes.",
		"  urnet-tools auto-start on --unit urnetwork-native.service\n  urnet-tools auto-start off")
}

func newSelfHealCmd() *cobra.Command {
	// cmdSelfHeal has its own -h handling; building raw preserves it.
	return &cobra.Command{
		Use:                "self-heal",
		Short:              "toggle proxy load gate and cleanup",
		Long:               "Toggle or show the provider's self-heal marker file. When on, the provider runs\nits proxy load gate and dead-proxy cleanup. Pass on, off, or status (the\ndefault).",
		Example:            "  urnet-tools self-heal status\n  urnet-tools self-heal on\n  urnet-tools self-heal off",
		Aliases:            []string{"selfheal"},
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Route -h/--help here so the per-command page renders instead of
			// the top-level menu that cmdSelfHeal would print.
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return cmdSelfHeal(args)
		},
	}
}

func newIPDetectCmd() *cobra.Command {
	// cmdIPDetect has its own -h handling; building raw preserves it.
	return &cobra.Command{
		Use:   "show-ip",
		Short: "show the public IP on the dashboard label",
		Long: "Toggle or show whether the provider appends its public IP (from ip.me) to the\n" +
			"dashboard label set by 'rename'. Pass on, off, or status (the default). When\n" +
			"off, the provider reports only the node name unless URNETWORK_PUBLIC_IP is set.\n" +
			"This changes only the dashboard display label. It does not choose the address the\n" +
			"provider serves on. Use 'direct' to turn providing on the direct IP on or off.",
		Example: "  urnet-tools show-ip status\n  urnet-tools show-ip off\n  urnet-tools show-ip on",
		// ip-detect/ipdetect named the mechanism rather than the effect, and
		// read as a diagnostic that would report the IP. Kept as aliases so
		// existing scripts and runbooks keep working.
		Aliases:            []string{"ip-detect", "ipdetect"},
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return cmdIPDetect(args)
		},
	}
}

func newHistoryCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "history [limit] [--cursor <cursor>]",
		Short:              "show command audit trail",
		Long:               "Show the provider's command audit trail, newest last, with each outcome.\nThis is read-only and queries the provider over its control socket. Default\nlimit is 50 (max 100). Pass --cursor to read older pages. Alias: audit.",
		Example:            "  urnet-tools history\n  urnet-tools history 50\n  urnet-tools history 50 --cursor <cursor>",
		Aliases:            []string{"audit"},
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return cmdHistory(args)
		},
	}
}

func newMetricsCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "metrics [status|on|off|listen <ip:port|auto>]",
		Short:              "manage the Prometheus /metrics endpoint",
		Long:               "Show, enable, disable, or move the provider's Prometheus /metrics endpoint.\nPass 'listen <ip:port|auto>' to change the listen address. Changes apply to the\nrunning provider on its next tick with no restart. Pass -n/--dry-run to print\nthe plan without sending it.",
		Example:            "  urnet-tools metrics\n  urnet-tools metrics on\n  urnet-tools metrics listen 0.0.0.0:9099",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			// M4: command used to force dryRun=false unconditionally, so
			// `metrics on -n` applied the change. Route through the global
			// flag parser so -n/--dry-run (and -f) are honored.
			return parseGlobal(args, func(force, dryRun bool, rest []string) error {
				return cmdMetrics(rest, dryRun)
			})
		},
	}
}

// isTruthy returns true for any string representation that a human would
// consider "enabled": on/1/true/yes and their case variants.
func isTruthy(s string) bool {
	switch strings.ToLower(s) {
	case "on", "1", "true", "yes":
		return true
	}
	return false
}

// parseHistoryArgs extracts --cursor, target flags, and an optional
// positional limit from the raw args passed to `history`.
// It returns the limit (default 50, capped at 100), the cursor string,
// and the parsed target. Flags are parsed in the correct order so that
// `history --unit X`, `history 30 --cursor C --unit X`, etc. all work.
func parseHistoryArgs(args []string) (limit int, cursor string, t Target, err error) {
	limit = 50

	// First pass: extract --cursor before parseTargetFlags (which
	// rejects unknown --flags in strict mode).  Handle both
	// `--cursor X` and `--cursor=X` forms.
	var filtered []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if v, ok := strings.CutPrefix(a, "--cursor="); ok {
			if v == "" {
				return 0, "", t, fmt.Errorf("--cursor requires a value")
			}
			cursor = v
			continue
		}
		if a == "--cursor" {
			if i+1 >= len(args) {
				return 0, "", t, fmt.Errorf("--cursor requires a value")
			}
			cursor = args[i+1]
			i++
			continue
		}
		filtered = append(filtered, a)
	}

	// Second pass: extract target flags and the positional limit.
	t, rest, err := parseTargetFlags(filtered)
	if err != nil {
		return 0, "", t, err
	}

	if len(rest) > 0 {
		n, parseErr := strconv.Atoi(rest[0])
		if parseErr != nil || n <= 0 {
			return 0, "", t, fmt.Errorf("limit must be a positive integer (got %q)", rest[0])
		}
		if n > 100 {
			n = 100
		}
		limit = n
	}
	return limit, cursor, t, nil
}

func cmdHistory(args []string) error {
	limit, cursor, t, err := parseHistoryArgs(args)
	if err != nil {
		return err
	}

	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}

	socketPath := filepath.Join(p.StateDir, "provider.sock")
	resp, err := sendSocketRequest(socketPath, controlRequest{Cmd: "history", Limit: limit, Cursor: cursor})
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("provider returned error: %s", resp.Error)
	}

	if len(resp.Entries) == 0 {
		fmt.Println("No audit entries.")
		return nil
	}

	fmt.Printf("Last %d audit entries:\n\n", len(resp.Entries))
	for _, e := range resp.Entries {
		ts, parseErr := time.Parse(time.RFC3339, e.Timestamp)
		tsStr := e.Timestamp
		if parseErr == nil {
			tsStr = ts.Local().Format("2006-01-02 15:04:05")
		}
		if e.OK {
			fmt.Printf("[%s] OK  %s %s=%s\n", tsStr, e.Cmd, e.Key, e.Value)
		} else {
			fmt.Printf("[%s] ERR %s %s=%s  error: %s\n", tsStr, e.Cmd, e.Key, e.Value, e.Error)
		}
	}
	if resp.NextCursor != "" {
		fmt.Printf("\nMore entries available. Use 'urnet-tools history --cursor %s' for older entries.\n", resp.NextCursor)
	}
	return nil
}

// sendMetricsToggle asks the provider to set the metrics key over its
// control socket. Split out of cmdMetrics so the socket path it dials is
// reachable from a test without going through target discovery: the path
// was wrong for the whole life of this command and no test could see it.
func sendMetricsToggle(p Provider, val string) (controlResponse, error) {
	socketPath := filepath.Join(p.StateDir, "provider.sock")
	return sendSocketRequest(socketPath, controlRequest{Cmd: "set", Key: "metrics", Value: val})
}

func cmdMetrics(args []string, dryRun bool) error {
	t, rest, err := parseTargetFlags(args)
	if err != nil {
		return err
	}
	const usage = "usage: urnet-tools metrics [status|on|off|listen <ip:port|auto>]"
	action := "status"
	if len(rest) > 0 {
		action = strings.ToLower(rest[0])
	}
	var change *controlRequest
	switch action {
	case "status":
	case "on", "off":
		change = &controlRequest{Cmd: "set", Key: "metrics", Value: action}
	case "listen":
		if len(rest) < 2 {
			return fmt.Errorf("usage: urnet-tools metrics listen <ip:port|auto>")
		}
		if err := validateControlValue("metrics_listen", rest[1]); err != nil {
			return err
		}
		if strings.EqualFold(rest[1], "auto") || strings.EqualFold(rest[1], "off") {
			change = &controlRequest{Cmd: "clear", Key: "metrics_listen"}
		} else {
			change = &controlRequest{Cmd: "set", Key: "metrics_listen", Value: rest[1]}
		}
	default:
		return fmt.Errorf("%s (got %q)", usage, rest[0])
	}

	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}
	socketPath := filepath.Join(p.StateDir, "provider.sock")

	if change != nil {
		if dryRun {
			fmt.Printf("[dry-run] would send %s %s %s to %s\n", change.Cmd, change.Key, change.Value, providerLabel(p))
			return nil
		}
		var resp controlResponse
		if change.Key == "metrics" {
			resp, err = sendMetricsToggle(p, change.Value)
		} else {
			resp, err = sendSocketRequest(socketPath, *change)
		}
		if err != nil {
			return err
		}
		if !resp.OK {
			return fmt.Errorf("provider returned error: %s", resp.Error)
		}
	}

	status, err := sendSocketRequest(socketPath, controlRequest{Cmd: "status"})
	if err != nil {
		return err
	}
	if !status.OK {
		return fmt.Errorf("provider returned error: %s", status.Error)
	}
	printMetricsStatus(os.Stdout, status)
	return nil
}

// ---------------------------------------------------------------------------
// urnet-tools smart-dialer — measured-cost transport preference
// ---------------------------------------------------------------------------

func newSmartDialerCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "smart-dialer [status|on|off]",
		Short:              "toggle measured-cost transport preference",
		Long:               "Show or toggle measured-cost transport preference. When on, the provider\nprefers faster transports when DPI circumvention is unneeded. Pass status (the\ndefault), on, or off. The tool persists the setting and reports whether it\napplies now or on the next start. Honors -n/--dry-run. Alias: smart_dialer.",
		Example:            "  urnet-tools smart-dialer\n  urnet-tools smart-dialer on\n  urnet-tools smart-dialer off --unit urnetwork-native.service",
		Aliases:            []string{"smart_dialer"},
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			// Route through the global flag parser so -n/--dry-run (and -f)
			// are honored: a dry-run must report the planned change without
			// sending the set request to the provider.
			return parseGlobal(args, func(force, dryRun bool, rest []string) error {
				return cmdSmartDialer(rest, dryRun)
			})
		},
	}
}

func cmdSmartDialer(args []string, dryRun bool) error {
	t, rest, err := parseTargetFlags(args)
	if err != nil {
		return err
	}
	const usage = "usage: urnet-tools smart-dialer [status|on|off]"
	if len(rest) > 1 {
		return fmt.Errorf("%s (got %q)", usage, strings.Join(rest, " "))
	}
	action := "status"
	if len(rest) > 0 {
		action = strings.ToLower(rest[0])
	}
	var change *controlRequest
	switch action {
	case "status":
	case "on", "off":
		change = &controlRequest{Cmd: "set", Key: "smart_dialer", Value: action}
	default:
		return fmt.Errorf("%s (got %q)", usage, rest[0])
	}

	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}
	socketPath := filepath.Join(p.StateDir, "provider.sock")

	if change != nil {
		if err := validateControlValue(change.Key, change.Value); err != nil {
			return err
		}
		if dryRun {
			fmt.Printf("[dry-run] would send %s %s %s to %s\n", change.Cmd, change.Key, change.Value, providerLabel(p))
			return nil
		}
		resp, err := sendSocketRequest(socketPath, *change)
		if err != nil {
			return err
		}
		if !resp.OK {
			return fmt.Errorf("provider returned error: %s", resp.Error)
		}
		// Whether the change took effect now is the provider's answer, not a
		// second copy of the classification here: a key with a live case
		// reports needs_restart=false and the status block below then shows
		// the value that is actually in force. A restart-required key reports
		// true, and then one statement says what was persisted and when it
		// starts; the status block is skipped because it would read as though
		// the value were already running, contradicting the line above it.
		if !reportSmartDialerChange(os.Stdout, change.Value, resp) {
			return nil
		}
	}

	status, err := sendSocketRequest(socketPath, controlRequest{Cmd: "status"})
	if err != nil {
		return err
	}
	if !status.OK {
		return fmt.Errorf("provider returned error: %s", status.Error)
	}
	printSmartDialerStatus(os.Stdout, status)
	return nil
}

// reportSmartDialerChange prints the outcome of a smart-dialer on/off and
// reports whether the caller should go on to print the status block. The
// provider's needs_restart flag decides: it is the one place the key's
// classification lives, so a key that regains a live case needs no change here
// — the response reports no restart, this prints nothing, and the status block
// reports the value that is now in force.
func reportSmartDialerChange(w io.Writer, value string, resp controlResponse) (printStatus bool) {
	if !resp.NeedsRestart {
		return true
	}
	// One statement, not a restart warning followed by an active-status block
	// that says the opposite: the running provider keeps its current
	// preference until it restarts.
	fmt.Fprintf(w, "smart-dialer %s: persisted, not yet in force (takes effect at the next start)\n", value)
	return false
}

func printSmartDialerStatus(w io.Writer, resp controlResponse) {
	setting, ok := resp.Settings["smart_dialer"]
	if ok && isTruthy(setting.Value) {
		fmt.Fprintln(w, "Smart dialer: on")
		fmt.Fprintln(w, "  The provider prefers the transport that measures fastest on this network.")
		fmt.Fprintln(w, "  A transport that stops working here is avoided automatically, so this stays")
		fmt.Fprintln(w, "  safe on networks that need DPI circumvention.")
		fmt.Fprintln(w, "Turn off with: urnet-tools smart-dialer off")
		return
	}
	fmt.Fprintln(w, "Smart dialer: off")
	fmt.Fprintln(w, "  Transport preference uses the fixed baseline scoring, which costs time on")
	fmt.Fprintln(w, "  networks that do not need DPI circumvention.")
	fmt.Fprintln(w, "Turn on with: urnet-tools smart-dialer on")
}

// ---------------------------------------------------------------------------
// urnet-tools profile — show or set the memory/GC tuning profile
// ---------------------------------------------------------------------------

var profileDescriptions = map[string]string{
	"auto":     "auto-detect hardware and pick the best profile",
	"turbo-v4": "high throughput, 4-core optimized (large buffers, aggressive GC)",
	"turbo-v8": "high throughput, 8-core optimized (largest buffers)",
	"eco":      "low RAM, GC-tuned for memory-constrained systems",
	"lowmem":   "minimal buffers, shared-memory logs, maximum memory savings",
}

func newProfileCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "profile [auto|turbo-v4|turbo-v8|eco|lowmem|list]",
		Short:              "show or set the memory and GC tuning profile",
		Long:               "Show or set the provider's memory and GC tuning profile. Available profiles:\nauto (sizes the box), turbo-v4 and turbo-v8 (higher throughput on high-RAM\nhosts), eco (GC-tuned for low RAM), and lowmem (minimal buffers for max RAM\nsavings). Run with no argument to show the current profile, or pass 'list' to\nlist all profiles with descriptions. Changes take effect on the next restart.\nThe turbo, eco, and lowmode commands set the same profile and restart the unit\nfor you. Alias: profiles.",
		Example:            "  urnet-tools profile\n  urnet-tools profile auto\n  urnet-tools profile lowmem --unit urnetwork-native.service",
		Aliases:            []string{"profiles"},
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return cmdProfile(args)
		},
	}
}

func cmdProfile(args []string) error {
	t, rest, err := parseTargetFlags(args)
	if err != nil {
		return err
	}

	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}

	// No args or just target flags: show current profile
	if len(rest) == 0 {
		return showProfile(p)
	}

	// Show profiles list
	if rest[0] == "list" || rest[0] == "ls" {
		return listProfiles(p)
	}

	// Set profile
	profile := rest[0]
	valid := false
	for name := range profileDescriptions {
		if profile == name {
			valid = true
			break
		}
	}
	if !valid {
		return fmt.Errorf("unknown profile %q — valid: auto, turbo-v4, turbo-v8, eco, lowmem", profile)
	}

	// Check if provider is running — profile is a startup-time setting
	if !p.Running {
		// Queue for next start
		if err := validateControlValue("profile", profile); err != nil {
			return err
		}
		if err := queuePendingOverrideIn(p.StateHome, p.StateDir, "set", "profile", profile); err != nil {
			return fmt.Errorf("queue pending override: %w", err)
		}
		fmt.Printf("Profile set to %s for %s (queued — takes effect on next start)\n", profile, providerLabel(p))
		return nil
	}

	// Provider is running — send via socket (will need restart)
	_, needsRestart, err := applyControlOverride(p, "set", "profile", profile, false)
	if err != nil {
		return err
	}
	fmt.Printf("Profile set to %s for %s\n", profile, providerLabel(p))
	if needsRestart {
		fmt.Printf("  ⚠ profile requires a restart to take effect\n")
		fmt.Printf("    systemctl --user restart %s\n", p.Unit)
	}
	return nil
}

func showProfile(p Provider) error {
	// Query current profile from socket or pending overrides
	val, source, found, err := queryControlOverride(p, "profile")
	if err != nil {
		return err
	}
	if !found {
		val = "auto (default)"
		source = "startup"
	}

	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintf(w, "profile:	%s\n", val)
	fmt.Fprintf(w, "source:	%s\n", source)
	fmt.Fprintf(w, "running:	%v\n", p.Running)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Available profiles:")
	for name, desc := range profileDescriptions {
		marker := "  "
		if val == name {
			marker = "→ "
		}
		fmt.Fprintf(w, "  %s%-12s %s\n", marker, name, desc)
	}
	return w.Flush()
}

func listProfiles(p Provider) error {
	val, _, found, _ := queryControlOverride(p, "profile")
	if !found {
		val = "auto"
	}

	fmt.Println("Available profiles:")
	fmt.Println()
	for name, desc := range profileDescriptions {
		marker := "  "
		if val == name {
			marker = "→ "
		}
		fmt.Printf("  %s%-12s %s\n", marker, name, desc)
	}
	fmt.Println()
	fmt.Printf("Current: %s\n", val)
	return nil
}

// ---------------------------------------------------------------------------
// urnet-tools dashboard — rich TUI status panel
// ---------------------------------------------------------------------------

const (
	colorReset  = "\033[0m"
	colorBold   = "\033[1m"
	colorDim    = "\033[2m"
	colorGreen  = "\033[32m"
	colorYellow = "\033[33m"
	colorRed    = "\033[31m"
	colorCyan   = "\033[36m"
	colorWhite  = "\033[97m"
)

func newDashboardCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "dashboard",
		Short:              "print provider status summary panel",
		Long:               "Print a read-only status panel for one provider. It shows running state,\nversion, PID, network identity, JWT expiry, control socket reachability,\nactive profile, active overrides, pending restart notices, and configured\nproxy sources. Aliases: dash, panel.",
		Example:            "  urnet-tools dashboard\n  urnet-tools dashboard --unit urnetwork-native.service",
		Aliases:            []string{"dash", "panel"},
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return cmdDashboard(args)
		},
	}
}

func cmdDashboard(args []string) error {
	t, _, err := parseTargetFlags(args)
	if err != nil {
		return err
	}

	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}

	bold := colorBold
	dim := colorDim
	green := colorGreen
	yellow := colorYellow
	red := colorRed
	cyan := colorCyan
	reset := colorReset

	// Header
	fmt.Println()
	fmt.Printf("%s%s╔══════════════════════════════════════════════════════════╗%s\n", bold, cyan, reset)
	fmt.Printf("%s%s║  URNetwork Provider Dashboard                          ║%s\n", bold, cyan, reset)
	fmt.Printf("%s%s╚══════════════════════════════════════════════════════════╝%s\n", bold, cyan, reset)
	fmt.Println()

	// Status line
	state := "STOPPED"
	stateColor := red
	if p.Running {
		state = "RUNNING"
		stateColor = green
	}
	fmt.Printf("  %sState:%s   %s%s%s\n", bold, reset, stateColor, state, reset)

	// Version + uptime
	fmt.Printf("  %sVersion:%s %s\n", bold, reset, p.Version)
	if p.PID > 0 {
		fmt.Printf("  %sPID:%s     %d\n", bold, reset, p.PID)
	}

	// Network identity — a provider with no readable JWT (ghost/discovered-bare
	// record, stopped unit, empty identity) has an empty NetworkID; slice it
	// defensively instead of panicking on ""[:8].
	netID := p.NetworkID
	if len(netID) > 8 {
		netID = netID[:8] + "..."
	}
	if netID == "" {
		netID = "(none)"
	}
	fmt.Printf("  %sNetwork:%s %s (%s)\n", bold, reset, p.netLabel(), netID)

	// JWT expiry
	if !p.JWTExpires.IsZero() {
		remaining := time.Until(p.JWTExpires)
		expiryColor := green
		if remaining < 24*time.Hour {
			expiryColor = yellow
		}
		if remaining < 0 {
			expiryColor = red
		}
		fmt.Printf("  %sJWT:%s     %s%sexpires in %s%s\n", bold, reset, expiryColor, dim, remaining.Round(time.Minute), reset)
	}

	// Control socket
	socketOK := controlSocketReachable(p)
	socketColor := green
	socketText := "reachable"
	if !socketOK {
		socketColor = red
		socketText = "unreachable"
	}
	fmt.Printf("  %sSocket:%s  %s%s%s\n", bold, reset, socketColor, socketText, reset)

	// Profile
	val, _, found, _ := queryControlOverride(p, "profile")
	profileName := "auto"
	if found && val != "" {
		profileName = val
	}
	fmt.Printf("  %sProfile:%s %s%s%s\n", bold, reset, cyan, profileName, reset)

	fmt.Println()
	fmt.Printf("  %s── Active Settings ──%s\n", dim, reset)
	fmt.Println()

	// Show all active overrides
	overrides := []struct{ key, desc string }{
		{"fast_auth", "Fast Auth"},
		{"proxy_self_heal", "Proxy Self-Heal"},
		{"hot_restart", "Hot Restart"},
		{"proxy_url_max", "Max Proxies"},
		{"proxy_url_refresh", "URL Refresh"},
		{"proxy_dead_cleanup_scope", "Dead Cleanup Scope"},
		{"proxy_dead_cleanup_interval", "Dead Cleanup Interval"},
		{"node_name", "Node Name"},
		{"gomemlimit", "Go Memory Limit"},
		{"gogc", "Go GC Percent"},
		{"metrics", "Prometheus Metrics"},
	}

	for _, o := range overrides {
		val, _, found, _ := queryControlOverride(p, o.key)
		if found && val != "" {
			fmt.Printf("  %s%-24s%s %s%s%s\n", bold, o.key+":", reset, yellow, val, reset)
		}
	}

	// Pending restart indicators — query the provider's status once to
	// compare current values against what the process started with.
	var changedKeys []string
	var startupValues map[string]string
	if p.Running {
		sockPath := filepath.Join(p.StateDir, "provider.sock")
		if resp, err := sendSocketRequest(sockPath, controlRequest{Cmd: "status"}); err == nil && resp.OK {
			startupValues = resp.StartupValues
		}
		// Keys whose values are boolean-like but may be stored in different
		// representations ("on" vs "1", "true" vs "yes") across the control
		// state, pending overrides, and startup env vars.
		boolKeys := map[string]bool{"ramlogs": true}

		restartKeyList := []string{"profile", "ramlogs"}
		for _, key := range restartKeyList {
			curVal, _, found, _ := queryControlOverride(p, key)
			if !found {
				// Key was cleared (e.g. "set profile off") but the
				// running process may still hold the old value.
				if startupValues != nil && startupValues[key] != "" {
					changedKeys = append(changedKeys, key)
				}
				continue
			}
			if startupValues == nil {
				// Old provider without StartupValues — fall back
				// to legacy heuristic (warn if non-default).
				if curVal != "" && curVal != "off" && curVal != "0" {
					changedKeys = append(changedKeys, key)
				}
			} else if boolKeys[key] {
				// Boolean-like keys: normalize both sides so
				// "on" vs "1" and "off" vs "0" match correctly.
				if isTruthy(curVal) != isTruthy(startupValues[key]) {
					changedKeys = append(changedKeys, key)
				}
			} else if curVal != startupValues[key] {
				changedKeys = append(changedKeys, key)
			}
		}
	}
	if len(changedKeys) > 0 {
		fmt.Println()
		for _, key := range changedKeys {
			val, _, found, _ := queryControlOverride(p, key)
			if found && val != "" && val != "off" && val != "0" {
				fmt.Printf("  %s⚠ %s requires restart (%s)%s\n", yellow, key, val, reset)
			}
		}
	}

	fmt.Println()
	fmt.Printf("  %s── Proxy Sources ──%s\n", dim, reset)
	fmt.Println()

	// Read proxy_url.json for URL sources (must match the provider's
	// ProxyURLState object shape, not an array).
	if p.StateDir != "" {
		sources := readProxyURLSources(p.StateDir)
		if len(sources) > 0 {
			for _, src := range sources {
				fmt.Printf("  %s•%s %s\n", green, reset, src)
			}
		} else {
			fmt.Printf("  %s(no proxy sources configured)%s\n", dim, reset)
		}
	}

	fmt.Println()
	fmt.Printf("  %s── Quick Actions ──%s\n", dim, reset)
	fmt.Println()
	fmt.Printf("  urnet-tools set <key> <value>    Change a setting\n")
	fmt.Printf("  urnet-tools profile <name>       Switch tuning profile\n")
	fmt.Printf("  urnet-tools metrics [on|off|listen] Prometheus metrics status and control\n")
	fmt.Printf("  urnet-tools extender [on|off]    Extender status and control\n")
	fmt.Printf("  urnet-tools history              View command audit trail\n")
	if p.Running && len(changedKeys) > 0 {
		fmt.Printf("\n  %s⚠ Restart pending: systemctl --user restart %s%s\n", yellow, p.Unit, reset)
	}
	fmt.Println()

	return nil
}
