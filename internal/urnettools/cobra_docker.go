package urnettools

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

// buildDockerRootCmd creates the root Cobra command for urnet-docker.

// withHelp sets a per-command Long description and usage Example so the
// command's own `-h` page is genuinely useful (Cobra benefit not delivered by
// the routing-only migration).
func withHelp(cmd *cobra.Command, long, example string) *cobra.Command {
	cmd.Long = long
	if example != "" {
		cmd.Example = example
	}
	return cmd
}

// helpFlag documents one flag of a command that parses its arguments by hand.
// The flag is registered with cobra so `--help` lists it, but cobra never
// parses it: the command's own parser stays the only reader of the arguments.
// A value flag names its placeholder in backquotes inside usage, for example
// "refresh period, default `2s`".
type helpFlag struct {
	name  string
	short string
	value bool
	usage string
}

// withHelpFlags is withHelp plus a Flags section for the command's own flags.
func withHelpFlags(cmd *cobra.Command, long, example string, flags ...helpFlag) *cobra.Command {
	cmd.Flags().SortFlags = false
	for _, f := range flags {
		switch {
		case f.value:
			cmd.Flags().StringP(f.name, f.short, "", f.usage)
		default:
			cmd.Flags().BoolP(f.name, f.short, false, f.usage)
		}
	}
	return withHelp(cmd, long, example)
}

// perCommandHelpTemplate is cobra's default per-command page with a blank line
// between the description and the usage.
const perCommandHelpTemplate = `{{with (or .Long .Short)}}{{logoParagraph . | trimTrailingWhitespaces}}

{{end}}{{if or .Runnable .HasSubCommands}}{{.UsageString}}{{end}}`

// dockerRootHelpMenu is the curated root menu for urnet-docker, matching the
// tool's sectioned/emoji style. Replaces Cobra's flat list; per-command help
// pages are untouched (subcommands reset to the default template below).
const dockerRootHelpMenu = `urnet-docker: docker-container URnetwork manager

Usage:
  urnet-docker [command]

Core Commands:
  start                     Start a container
  stop                      Stop a container
  restart                   Restart a container
  update                    Update host binary or container provider in place (no recreate)
  idle-update               Wait for a traffic lull, then update in place
  status                    Show detailed status of one container
  top                       Open a live full-screen view inside a container
  sn-status                 Show Subnet 25 rank, coldkey, and miner status
  summary                   Show activity and performance summary
  logs                      Follow container logs
  exec <cmd>                Run an arbitrary command inside a container
  providers                 List all provider containers
  version                   Print this tool version

Proxy Management (inside the container):
  proxy add <file>                Add proxies from a host file
  proxy paste                     Paste raw proxies from stdin, file, or URL
  proxy clear                     Remove all configured proxies
  proxy remove                    Remove proxies by address, match, or all
  proxy refresh [--force]         Re-read sources and hot-reload proxies
  proxy trim <N>                  Hold running proxies at N, shedding worst first
  proxy add-source <url>          Add a URL proxy source
  proxy remove-source <url>       Remove a URL proxy source
  proxy scan                      Scan proxies in a container
  proxy doctor                    Say why proxies are missing or earn nothing
  proxy health                    Show dead or degraded proxies
  proxy traffic                   Show live bandwidth and client session load
  proxy summary                   Show proxy summary (sources, health, counts)
  proxy remove-dead               Prune dead, degraded, or failing proxies
  proxy audit [action]            Manage the automated proxy quality audit
  proxy exclude [<pattern>]       List, add or remove a URL-fetch exclude pattern

Config & Automation:
  auth [<code>]             Authenticate the provider inside a container (omit for interactive paste)
  choose-network            Set API and connect endpoints
  fast-auth [on|off]        Bypass the auth rate limiter without restart
  set [<k> [<v>|off]]       Show or change runtime tuning overrides
  rename <name>             Set dashboard display name inside a container
  self-heal [on|off]        Toggle proxy load gate and dead-proxy cleanup
  direct [on|off]           Toggle providing on the direct IP
  show-ip [on|off|status]   Toggle public IP on the dashboard label
  metrics [action]          Manage the Prometheus metrics endpoint
  history [limit]           Show the provider command audit trail
  config [--json]           Show all provider settings with source and age
  diag                      Capture a diagnostic bundle inside a container (light by default)
  usage [graph[s] <view>]   Show billable vs control traffic and time-series graphs
  session save|load <file>  Export or import encrypted identity and proxy state
  help <command>            Show help for a command

Targeting (used when multiple containers exist and no saved default or sole current-user container resolves it):
  --unit <container>        container name
  --network <name>          JWT network name
  --network-id <id>         JWT network id (unique identity)
  --state-dir <dir>         state directory inside the container

Batch / safety flags:
  -f, --force                 skip confirmation prompts
  -n, --dry-run               print the plan and change nothing
  -h, --help                  show help and exit

Need help? Email support@fullbars.xyz, join https://discord.gg/urnetwork, or visit https://github.com/full-bars/urnetwork-3.23-fix
`

func buildDockerRootCmd() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:           "urnet-docker",
		Short:         "docker-container URnetwork manager",
		Long:          "urnet-docker: docker-container URnetwork manager",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	rootCmd.SetOut(os.Stderr)
	rootCmd.SetErr(os.Stderr)
	rootCmd.CompletionOptions.DisableDefaultCmd = true
	// Curated root menu for bare urnet-docker / root -h; subcommands keep
	// their own per-command Cobra help page (reset below).
	rootCmd.Run = func(cmd *cobra.Command, args []string) {
		fmt.Fprint(cmd.OutOrStderr(), dockerRootHelpMenu)
	}
	rootCmd.SetHelpTemplate(dockerRootHelpMenu)

	// Choose which provider container a command acts on. Give at most one of the target flags.
	rootCmd.PersistentFlags().String("unit", "", "target this `container` (name or id)")
	rootCmd.PersistentFlags().String("network", "", "target the provider on this network `name`")
	rootCmd.PersistentFlags().String("network-id", "", "target the provider with this network `id`")
	rootCmd.PersistentFlags().String("state-dir", "", "target the provider using this state `dir` in the container")
	rootCmd.PersistentFlags().BoolP("force", "f", false, "skip the confirmation prompt")
	rootCmd.PersistentFlags().BoolP("dry-run", "n", false, "print what would happen, change nothing")
	rootCmd.PersistentFlags().SortFlags = false

	rootCmd.AddCommand(
		newDockerProvidersCmd(),
		newDockerStatusCmd(),
		newDockerTopCmd(),
		newDockerSnStatusCmd(),
		newDockerStartCmd(),
		newDockerStopCmd(),
		newDockerRestartCmd(),
		newDockerLogsCmd(),
		newDockerAuthCmd(),
		newDockerChooseNetworkCmd(),
		newDockerSummaryCmd(),
		newDockerUpdateCmd(),
		newDockerIdleUpdateCmd(),
		newDockerVersionCmd(),
		newDockerProxyCmd(),
		newDockerSelfHealCmd(),
		newDockerSetCmd(),
		newDockerRenameCmd(),
		newDockerFastAuthCmd(),
		newDockerSessionCmd(),
		newDockerExecCmd(),
		newDockerDirectCmd(),
		newDockerUsageCmd(),
		newDockerShowIPCmd(),
		newDockerHistoryCmd(),
		newDockerMetricsCmd(),
		newDockerConfigCmd(),
		newDockerDiagCmd(),
		newDockerUnsupportedCmd("reinstall", nil,
			"not supported for containers",
			"reinstall does not apply to Docker containers. Pull the new image and recreate the container, or run 'urnet-docker update --unit <container>' to update the provider binary in place."),
		newDockerUnsupportedCmd("uninstall", nil,
			"not supported for containers",
			"uninstall does not apply to Docker containers. Remove the container with 'docker rm -f <container>', or run 'install-urnet-docker.sh --uninstall' to remove the host urnet-docker binary."),
		newDockerUnsupportedCmd("auto-start", []string{"autostart"},
			"not supported for containers",
			"auto-start does not apply to Docker containers. Set a Docker restart policy such as '--restart unless-stopped' (or 'restart: unless-stopped' in Docker Compose)."),
		newDockerUnsupportedCmd("auto-update", []string{"autoupdate"},
			"not supported for containers",
			"auto-update does not apply to Docker containers. Use BUILD=nightly for automatic in-container updates, Watchtower or Compose for image updates, or run 'urnet-docker update --unit <container>'."),
		newDockerUnsupportedCmd("wallet", nil,
			"not supported for containers",
			"wallet does not run inside a container. Run 'urnet-tools wallet' on your workstation where the coldkey or browser wallet lives."),
		newDockerUnsupportedCmd("hotswap", []string{"hot-swap"},
			"not supported for containers",
			"hotswap is not supported in a single-container deployment. Use 'urnet-docker update --unit <container>' to update the provider binary in place or 'urnet-docker restart --unit <container>' to restart the container."),
		newDockerUnsupportedCmd("extender", nil,
			"not supported directly in urnet-docker",
			"extender is not supported directly in urnet-docker. Use 'urnet-docker set extender on|off --unit <container>' with the required container port mappings and NET_BIND_SERVICE capability."),
		newDockerUnsupportedCmd("ramlogs", nil,
			"configured via container environment",
			"ramlogs cannot be toggled live in a container. Set '-e RAMLOGS=true' when creating the container (or 'RAMLOGS: \"true\"' in Docker Compose) and read logs with 'urnet-docker logs --unit <container>'."),
	)
	for _, sub := range rootCmd.Commands() {
		sub.SetHelpTemplate(perCommandHelpTemplate)
	}

	return rootCmd
}

func newDockerProvidersCmd() *cobra.Command {
	return withHelp(newCobraCmd("providers", "list all provider containers", []string{"list", "ps"}, func(cmd *cobra.Command, args []string) error {
		return cmdDockerProviders(args)
	}),
		"List every provider container on this host, identified by its in-container\nJWT identity.",
		"  urnet-docker providers")
}

func newDockerStatusCmd() *cobra.Command {
	return withHelp(newCobraCmd("status [target]", "show detailed status of one container", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerStatus(args)
	}),
		"Show detailed status for one provider container: image, running state, state\ndirectory, network identity, and JWT expiry. Target it with --unit, --network,\n--network-id, --state-dir, or a bare container name.",
		"  urnet-docker status\n  urnet-docker status mynetwork-provider\n  urnet-docker status --network mynetwork")
}

func newDockerTopCmd() *cobra.Command {
	return withHelpFlags(newCobraCmd("top [target]", "open a live full-screen view of a container", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerTop(args)
	}),
		"Open a live full-screen view inside a provider container. Press - for faster\nrefresh, + for slower refresh, w to zoom graphs, g for goroutines, m for the\nsettings menu, ? for help, and q to quit. Requires an interactive terminal and\na current image.",
		"  urnet-docker top\n  urnet-docker top mynetwork-provider\n  urnet-docker top --unit mynetwork-provider",
		helpFlag{name: "interval", value: true, usage: "refresh every `duration`, default 1s, minimum 100ms"},
		helpFlag{name: "no-mouse", usage: "turn off mouse support"},
		helpFlag{name: "copy", usage: "on quit, save the last screen as a text file"},
		helpFlag{name: "plain", usage: "with --copy, use ASCII instead of box characters"},
		helpFlag{name: "theme", value: true, usage: "color theme, saved for next time"},
		helpFlag{name: "style", value: true, usage: "dashboard style: split (default) or blend"},
	)
}

func newDockerSnStatusCmd() *cobra.Command {
	return withHelpFlags(newCobraCmd("sn-status [target]", "show Subnet 25 rank, coldkey, and miner status", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerSnStatus(args)
	}),
		"Show Subnet 25 metrics inside the targeted container: global rank, billable\nbandwidth, registered Bittensor coldkey, Top 200 eligibility, contract clock,\nand payout share. Pass --json for machine-readable output.",
		"  urnet-docker sn-status\n  urnet-docker sn-status --json\n  urnet-docker sn-status --unit mynetwork-provider",
		helpFlag{name: "json", short: "j", usage: "print the status as JSON"})
}

func newDockerStartCmd() *cobra.Command {
	return withHelp(newCobraCmd("start [target]", "start a stopped container", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdDockerStart(rest, force, dryRun)
		})
	}),
		"Start a stopped provider container. Type \"yes\" to confirm, or pass -f/--force.\nPass -n/--dry-run to print the plan without starting the container.",
		"  urnet-docker start --unit mynetwork-provider\n  urnet-docker start mynetwork-provider")
}

func newDockerStopCmd() *cobra.Command {
	return withHelp(newCobraCmd("stop [target]", "stop a running container", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdDockerStop(rest, force, dryRun)
		})
	}),
		"Stop a running provider container. Type \"yes\" to confirm, or pass -f/--force.",
		"  urnet-docker stop --unit mynetwork-provider")
}

func newDockerRestartCmd() *cobra.Command {
	return withHelp(newCobraCmd("restart [target]", "restart a container", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdDockerRestart(rest, force, dryRun)
		})
	}),
		"Restart a provider container. Type \"yes\" to confirm, or pass -f/--force.",
		"  urnet-docker restart --unit mynetwork-provider")
}

func newDockerLogsCmd() *cobra.Command {
	return withHelp(newCobraCmd("logs [target] [N]", "follow container logs", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerLogs(args)
	}),
		"Follow a provider container's logs. Shows the last 250 lines by default, or N\nlines when given. When the container logs to /dev/shm (ramlogs), this streams\nthat file instead of docker logs.",
		"  urnet-docker logs --unit mynetwork-provider\n  urnet-docker logs mynetwork-provider 200")
}

func newDockerAuthCmd() *cobra.Command {
	return withHelp(newCobraCmd("auth [<code>] [target]", "authenticate provider inside a container", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerAuth(args)
	}),
		"Authenticate the provider inside the targeted container by running its\nurnet-tools auth command. Pass an auth code, or omit it to type it at a\nprompt.",
		"  urnet-docker auth --unit mynetwork-provider\n  urnet-docker auth ABCD1234 mynetwork-provider")
}

func newDockerChooseNetworkCmd() *cobra.Command {
	return withHelp(newCobraCmd("choose-network", "set API and connect endpoints in a container", []string{"choose_network"}, func(cmd *cobra.Command, args []string) error {
		return cmdDockerChooseNetwork(args)
	}),
		"Set the API and connect endpoints inside the targeted container, or pass\n--reset to revert to main. Delegates to the container's urnet-tools\nchoose-network command.",
		"  urnet-docker choose-network https://api.example.com wss://connect.example.com --unit mynetwork-provider\n  urnet-docker choose-network --reset --unit mynetwork-provider")
}

func newDockerSummaryCmd() *cobra.Command {
	return withHelp(newCobraCmd("summary [target]", "show activity and performance summary", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerSummary(args)
	}),
		"Show an activity and performance summary for the provider inside the targeted\ncontainer.",
		"  urnet-docker summary --unit mynetwork-provider")
}

func newDockerUpdateCmd() *cobra.Command {
	return withHelp(newCobraCmd("update [<container> | --unit <name>]", "update host binary or container provider in place", []string{"self-update", "selfupdate"}, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			// self-update/selfupdate are ALWAYS host-only: they must never be
			// routed at a target. Only the literal 'update' command targets a container.
			if cmd.CalledAs() != "update" {
				return cmdSelfUpdate(rest, force, dryRun)
			}
			return cmdDockerUpdate(rest, force, dryRun)
		})
	}),
		"With a container target (bare name or --unit, --network, --network-id, or\n--state-dir), update that container's provider binary in place without\nrecreating the container. The container must be running. With no target, update\nthe host urnet-docker binary (where --tag, --digest, and --url apply to the\nhost binary).",
		"  urnet-docker update\n  urnet-docker update mynetwork-provider\n  urnet-docker update --unit mynetwork-provider\n  urnet-docker update --unit=mynetwork-provider")
}

func newDockerIdleUpdateCmd() *cobra.Command {
	long := `Wait for billable traffic in a container to drop before updating in place.

This command polls the container's billable relay rate without recreating the
container. When traffic stays below --threshold for the full --window, it runs
a short check and swaps the provider binary inside the running container.

Set --timeout to cap the wait when background traffic never stops. When the
timeout expires, the command logs a notice and runs the update.

Flags:
  --threshold <bytes/s>  Max billable rate for idle (default 5120 = 5 KiB/s)
  --window <duration>    Quiet duration required (default 5m, e.g. 300, 5m, 10m, 0 = immediate)
  --timeout <duration>   Max wait before updating (default 30m, e.g. 1800, 30m, 1h, 0 = infinite)
  --tag <version>        Pin a specific release tag
  -f, --force            Skip confirmation prompts
  -n, --dry-run          Print the plan and wait parameters only`

	examples := `  urnet-docker idle-update
  urnet-docker idle-update mynetwork-provider --threshold 15360 --window 5m --timeout 45m
  urnet-docker idle-update --unit urfix-1 --timeout 1h
  urnet-docker idle-update --unit urfix-1 --dry-run`

	return withHelp(newCobraCmd("idle-update [<container> | --unit <name>]", "wait for a traffic lull before updating in place", nil, func(cmd *cobra.Command, args []string) error {
		return parseGlobal(args, func(force, dryRun bool, rest []string) error {
			return cmdDockerIdleUpdate(rest, force, dryRun)
		})
	}), long, examples)
}

func newDockerVersionCmd() *cobra.Command {
	return withHelp(newCobraCmd("version", "print tool version", nil, func(cmd *cobra.Command, args []string) error {
		fmt.Println(ToolVersion)
		return nil
	}), "Print the urnet-docker build version and exit.", "  urnet-docker version")
}

// dockerProxySub builds one `proxy <sub>` cobra command. It forwards its
// own args plus the subcommand name to the shared proxy dispatcher
// (cmdDockerProxy), which owns target resolution + the in-container exec.
// DisableFlagParsing keeps intact the flags that belong to the container
// command; -h/--help inside the subcommand render that subcommand's help.
func dockerProxySub(sub, use, short, long, example string) *cobra.Command {
	return &cobra.Command{
		Use:                use,
		Short:              short,
		Long:               long,
		Example:            example,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return cmdDockerProxy(append([]string{sub}, args...))
		},
	}
}

func newDockerProxyCmd() *cobra.Command {
	proxy := &cobra.Command{
		Use:                "proxy COMMAND [target]",
		Short:              "manage proxies inside a container",
		Long:               "Manage proxies for a provider container: add from a host file or URL source,\nremove, trim, audit, and inspect health or traffic.",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || hasHelpFlag(args) || (len(args) == 1 && args[0] == "help") {
				return cmd.Help() // bare `proxy` / `proxy -h` / `proxy help`: show the proxy subcommand list
			}
			return cmdDockerProxy(args) // unknown subcommand -> dispatcher reports it
		},
	}
	proxy.AddCommand(
		dockerProxySub("add", "add <file> [target]", "add proxies from a host file to a container", "Copy a host proxy file (host:port or host:port:user:pass per line) into the\ntargeted container and add its proxies to the provider.",
			"  urnet-docker proxy add ~/proxies.txt\n"+
				"  urnet-docker proxy add C:\\Users\\<you>\\proxies.txt   # Windows (\\ or / separators)\n"+
				"  urnet-docker proxy add ~/proxies.txt --unit mynetwork-provider"),
		dockerProxySub("paste", "paste [flags] [target]", "paste raw proxies from stdin, file, or URL", "Add raw proxies to the provider inside the targeted container using proxy paste.",
			"  urnet-docker proxy paste --unit mynetwork-provider\n"+
				"  cat proxies.txt | urnet-docker proxy paste --unit mynetwork-provider\n"+
				"  urnet-docker proxy paste --file=~/proxies.txt --unit mynetwork-provider"),
		dockerProxySub("clear", "clear [target] [--force]", "remove all configured proxies", "Remove all configured proxies from the targeted container's provider. Extra\nflags such as --force pass through for non-interactive runs.",
			"  urnet-docker proxy clear --unit mynetwork-provider\n"+
				"  urnet-docker proxy clear --unit mynetwork-provider --force"),
		dockerProxySub("remove", "remove [target] <proxy...> [--all]", "remove specific proxies or all proxies", "Remove proxies from the targeted container's provider by address, or remove\nall proxies with --all.",
			"  urnet-docker proxy remove 1.2.3.4:5555 --unit mynetwork-provider\n"+
				"  urnet-docker proxy remove --all --unit mynetwork-provider"),
		dockerProxySub("add-source", "add-source <url> [target]", "add a URL proxy source", "Add a URL proxy source to the provider inside the targeted container.", "  urnet-docker proxy add-source https://example.com/proxies.txt --unit mynetwork-provider"),
		dockerProxySub("remove-source", "remove-source <url> [target]", "remove a URL proxy source", "Remove a URL proxy source from the provider inside the targeted container.", "  urnet-docker proxy remove-source https://example.com/proxies.txt --unit mynetwork-provider"),
		dockerProxySub("refresh", "refresh [target]", "hot-reload proxy sources", "Re-fetch URL proxy sources and hot-reload proxies in the targeted container.",
			"  urnet-docker proxy refresh --unit mynetwork-provider"),
		dockerProxySub("remove-dead", "remove-dead [target]", "prune dead or degraded proxies", "Remove dead and degraded proxies from the provider in the targeted container.", "  urnet-docker proxy remove-dead --unit mynetwork-provider"),
		dockerProxySub("scan", "scan [flags] [target]", "scan proxies", "Scan proxies inside the targeted container.", "  urnet-docker proxy scan --unit mynetwork-provider"),
		dockerProxySub("health", "health [target]", "show proxy health and live event log", "Show proxy health and stream the live health event log for the targeted\ncontainer.", "  urnet-docker proxy health --unit mynetwork-provider"),
		dockerProxySub("traffic", "traffic [target]", "show live bandwidth and client load", "Show live bandwidth and client session load for the targeted container.", "  urnet-docker proxy traffic --unit mynetwork-provider"),
		dockerProxySub("doctor", "doctor [target] [--json] [--dry-run] [--test-all]", "say why proxies are missing or earn nothing", "Say in plain words why proxies are missing or earn nothing, and what to do next: the verdict first, then warnings, billable traffic, what the platform says about idle proxies, and local details. Changes nothing in the provider. Held proxies (held by a cap or by the client limit) are tested through the proxy: TCP connect, SOCKS5 handshake and auth, DNS through the proxy and three small HTTP GETs with timing. 20 or fewer are all tested; more than that is a random sample across sources of 10 percent, at least 20 and at most 50, and --test-all tests every held proxy. The report says which step failed and the data added per tested proxy (about 3 KB). Exit code 0 means no warnings, 2 means warnings (the pool is below its target, an enforced memory cap is standing, proxies are held or shed, a cap file is corrupt, or a local problem was found), and 1 means the state could not be read. --json lists every proxy, shows saved platform answers and the held-proxy test results. --dry-run asks the platform nothing, tests no held proxy and saves nothing.", "  urnet-docker proxy doctor --unit mynetwork-provider\n  urnet-docker proxy doctor --json --unit mynetwork-provider\n  urnet-docker proxy doctor --test-all --unit mynetwork-provider"),
		dockerProxySub("summary", "summary [target]", "show proxy activity and performance summary", "Show a per-proxy activity and performance summary for the targeted container.", "  urnet-docker proxy summary --unit mynetwork-provider"),
		dockerProxySub("trim", "trim <N|off> [target]", "hold running proxies at N, shedding worst first", "Hold running proxies at N inside the targeted container, shedding the worst\ngrades (F to A) first. Pass \"off\" to clear the cap.",
			"  urnet-docker proxy trim 50 --unit mynetwork-provider\n"+
				"  urnet-docker proxy trim off --unit mynetwork-provider"),
		dockerProxySub("audit", "audit [action] [target]", "manage automated proxy quality audit", "Manage the automated proxy quality audit inside the targeted container. Evaluates\nproxies every 5m and parks failing ones when hot-restart is on. Pass status,\non, off, or release.",
			"  urnet-docker proxy audit status --unit mynetwork-provider\n"+
				"  urnet-docker proxy audit on --unit mynetwork-provider\n"+
				"  urnet-docker proxy audit off --unit mynetwork-provider\n"+
				"  urnet-docker proxy audit release 1.2.3.4:1080 --unit mynetwork-provider\n"+
				"  urnet-docker proxy audit release --all --unit mynetwork-provider"),
		dockerProxySub("exclude", "exclude [<pattern>] [target]", "list, add or remove a URL-fetch exclude pattern", "Manage the URL-fetch exclude patterns inside the targeted container. With no\npattern, list them. With a pattern, add it, and with --remove, delete it.\nFuture URL fetches skip matching hosts. Proxies that already run stay until you\nremove them with 'proxy remove --match'.", "  urnet-docker proxy exclude 1.2.3.4 --unit mynetwork-provider\n"+
			"  urnet-docker proxy exclude 1.2.3.4 --remove --unit mynetwork-provider\n"+
			"  urnet-docker proxy exclude --unit mynetwork-provider"),
	)
	return proxy
}

func newDockerSelfHealCmd() *cobra.Command {
	return withHelp(newCobraCmd("self-heal", "toggle proxy load gate and cleanup", []string{"selfheal"}, func(cmd *cobra.Command, args []string) error {
		return cmdDockerSelfHeal(args)
	}),
		"Toggle or show the self-heal marker inside the targeted container. Delegates to\nthe container's urnet-tools self-heal on|off|status.",
		"  urnet-docker self-heal status --unit mynetwork-provider\n  urnet-docker self-heal on --unit mynetwork-provider")
}

func newDockerSetCmd() *cobra.Command {
	return withHelp(newCobraCmd("set", "show or change runtime tuning overrides", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerSet(args)
	}),
		"Read or write a runtime tuning override in the container's provider state.\nDelegates to the container's urnet-tools set. Run with no key to list, one key\nto show a value, a key and value to set it, or a key and \"off\" to turn it off or clear it. Run 'set help' to list the keys.",
		"  urnet-docker set proxy-url-refresh 5m --unit mynetwork-provider\n  urnet-docker set cleanup-scope off --unit mynetwork-provider")
}

func newDockerRenameCmd() *cobra.Command {
	return withHelp(newCobraCmd("rename", "set dashboard display name in a container", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerRename(args)
	}),
		"Set the provider display name reported to the dashboard for the targeted\ncontainer. Delegates to the container's urnet-tools rename.",
		"  urnet-docker rename us-west-2 --unit mynetwork-provider\n  urnet-docker rename off --unit mynetwork-provider")
}

func newDockerFastAuthCmd() *cobra.Command {
	return withHelp(newCobraCmd("fast-auth", "manage the auth rate limiter bypass", []string{"fastauth"}, func(cmd *cobra.Command, args []string) error {
		return cmdDockerFastAuth(args)
	}),
		"Manage the auth rate limiter bypass marker inside the targeted container.\nDelegates to the container's urnet-tools fast-auth on|off|status.",
		"  urnet-docker fast-auth status --unit mynetwork-provider\n  urnet-docker fast-auth on --unit mynetwork-provider")
}

func newDockerSessionCmd() *cobra.Command {
	return withHelp(newCobraCmd("session", "export or import encrypted identity and proxy state", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerSession(args)
	}),
		"Export or import the provider's identity and proxy state inside the targeted\ncontainer as an encrypted bundle. Delegates to urnet-tools session inside the\ncontainer. 'session save' prompts for a passphrase inside the container's\ninteractive session and writes the bundle inside the container filesystem, so\ncopy it out with docker cp if needed. 'session load' backs up current state\nfirst and reads a bundle that already exists inside the container.",
		"  urnet-docker session save /tmp/urnet-session.enc --unit mynetwork-provider\n  urnet-docker session load /tmp/urnet-session.enc --unit mynetwork-provider")
}

func newDockerExecCmd() *cobra.Command {
	// MUST NOT use newCobraCmd: its broad hasHelpFlag intercepts '--help' AFTER
	// the '--' separator, which belongs to the container command being run
	// splitExecArgs decides
	// what is help; delegate straight through.
	return &cobra.Command{
		Use:                "exec [target] [--] <cmd...>",
		Short:              "run an arbitrary command inside a container",
		Long:               "Run an arbitrary command inside the targeted container. Put target flags\n(--unit, --network, --network-id, or --state-dir) before the command. Use \"--\"\nto separate urnet-docker flags from the container command's flags.",
		Example:            "  urnet-docker exec --unit mynetwork-provider -- urnet-tools proxy add --proxy_file=/tmp/proxies.txt\n  urnet-docker exec mynetwork-provider -- ls /root/.urnetwork",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Pre-separator help is urnet-docker's own; render exec's help.
			if _, _, err := splitExecArgs(args); err == errHelpShown {
				return cmd.Help()
			}
			return cmdDockerExec(args)
		},
	}
}

func newDockerDirectCmd() *cobra.Command {
	return withHelp(newCobraCmd("direct", "toggle providing on the direct IP", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerDirect(args)
	}),
		"Turn providing on the container's direct IP address on or off, or show the\ncurrent status. By default, the provider uses both the direct IP and configured\nproxies. Run 'direct off' to use only proxies from --proxy_file or --proxy_url.\nChanges apply live on a running provider. Delegates to 'urnet-tools direct\n[on|off|status]' inside the container.",
		"  urnet-docker direct --unit mynetwork-provider\n  urnet-docker direct status --unit mynetwork-provider\n  urnet-docker direct off --unit mynetwork-provider\n  urnet-docker direct on --unit mynetwork-provider")
}

func newDockerUsageCmd() *cobra.Command {
	return withHelp(newCobraCmd("usage", "show aggregate traffic usage across time spans", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerUsage(args)
	}),
		"Show aggregate traffic usage inside the targeted container as summary cards\n(billable vs control traffic) or as day, hour, or month time-series graphs.\nReads persistent usage history so lifetime totals survive restarts and updates.\nDelegates to 'urnet-tools usage' inside the container.",
		"  urnet-docker usage --unit mynetwork-provider\n  urnet-docker usage graphs --unit mynetwork-provider\n  urnet-docker usage graph day --unit mynetwork-provider\n  urnet-docker usage graph month --unit mynetwork-provider")
}

func newDockerShowIPCmd() *cobra.Command {
	return withHelp(newCobraCmd("show-ip", "toggle public IP on the dashboard label", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerDelegate("show-ip", args)
	}),
		"Show or toggle whether the provider reports its public IP on the dashboard\nlabel inside the targeted container. Delegates to 'urnet-tools show-ip' inside\nthe container.",
		"  urnet-docker show-ip status --unit mynetwork-provider\n  urnet-docker show-ip on --unit mynetwork-provider\n  urnet-docker show-ip off --unit mynetwork-provider")
}

func newDockerHistoryCmd() *cobra.Command {
	return withHelp(newCobraCmd("history", "show the provider command audit trail", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerDelegate("history", args)
	}),
		"Show recent provider command history inside the targeted container. Delegates\nto 'urnet-tools history' inside the container.",
		"  urnet-docker history --unit mynetwork-provider\n  urnet-docker history 50 --unit mynetwork-provider")
}

func newDockerMetricsCmd() *cobra.Command {
	return withHelp(newCobraCmd("metrics", "manage the Prometheus metrics endpoint", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerDelegate("metrics", args)
	}),
		"Inspect or configure the Prometheus metrics endpoint inside the targeted\ncontainer. Delegates to 'urnet-tools metrics' inside the container.",
		"  urnet-docker metrics status --unit mynetwork-provider\n  urnet-docker metrics on --unit mynetwork-provider\n  urnet-docker metrics listen 0.0.0.0:9100 --unit mynetwork-provider")
}

func newDockerConfigCmd() *cobra.Command {
	return withHelp(newCobraCmd("config", "show all provider settings with source and age", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerDelegate("config", args)
	}),
		"Show all provider settings with their source and age from the control socket\ninside the targeted container. Pass --json (or -j) for raw JSON output.\nDelegates to 'urnet-tools config' inside the container.",
		"  urnet-docker config --unit mynetwork-provider\n  urnet-docker config --json --unit mynetwork-provider")
}

func newDockerDiagCmd() *cobra.Command {
	return withHelpFlags(newCobraCmd("diag", "capture a diagnostic bundle inside a container", nil, func(cmd *cobra.Command, args []string) error {
		return cmdDockerDelegate("diag", args)
	}),
		"Ask the running provider inside the targeted container to write a diagnostic\nbundle (light by default; --profile adds a forced GC and a 30 second CPU\nprofile; --share also writes one redacted archive that is safe to send)\ninto its state\ndirectory. Delegates to 'urnet-tools diag' inside the container.",
		"  urnet-docker diag --unit mynetwork-provider\n  urnet-docker diag --profile --share --unit mynetwork-provider",
		helpFlag{name: "profile", usage: "deep capture: forced GC and a 30 second CPU profile"},
		helpFlag{name: "share", usage: "also write one redacted archive safe to send"},
	)
}

func newDockerUnsupportedCmd(name string, aliases []string, short, message string) *cobra.Command {
	return &cobra.Command{
		Use:                name,
		Aliases:            aliases,
		Short:              short,
		Long:               message,
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return errors.New(message)
		},
	}
}
