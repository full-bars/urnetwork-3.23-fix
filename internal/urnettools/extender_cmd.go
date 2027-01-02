package urnettools

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const extenderUsage = "usage: urnet-tools extender [status|events|about|on|off|enable|disable|setup|secrets|private]"
const extenderSetupUsage = "usage: urnet-tools extender setup [-y|--yes] [-f|--force] [-n|--dry-run] [--route=sysctl|capability|skip] [--udp53] [target]"
const extenderEventsUsage = "usage: urnet-tools extender events [--since <duration>] [--kind peer,reject,state,dial,cap,publish] [--json] [target]"

// normalizeExtenderAction accepts enable and disable as plain names for on and
// off. The second result is false for anything else.
func normalizeExtenderAction(action string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "status":
		return "status", true
	case "on", "enable":
		return "on", true
	case "off", "disable":
		return "off", true
	}
	return "", false
}

func isExtenderSetupArgs(args []string) bool {
	_, rest, err := parseTargetFlagsLenient(args)
	if err != nil {
		for _, a := range args {
			if strings.EqualFold(strings.TrimSpace(a), "setup") {
				return true
			}
		}
		return false
	}
	for _, a := range rest {
		switch a {
		case "-f", "--force", "-y", "--yes", "-n", "--dry-run", "--udp53":
			continue
		default:
			return strings.EqualFold(strings.TrimSpace(a), "setup")
		}
	}
	return false
}

// parseExtenderSetupArgs parses flags specific to `urnet-tools extender setup`.
func parseExtenderSetupArgs(args []string) (yes, dryRun bool, route string, target Target, err error) {
	var filtered []string
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch {
		case tok == "-y" || tok == "--yes" || tok == "-f" || tok == "--force":
			yes = true
		case tok == "-n" || tok == "--dry-run":
			dryRun = true
		case tok == "--route" && i+1 < len(args):
			i++
			route = strings.ToLower(strings.TrimSpace(args[i]))
			if route != "sysctl" && route != "capability" && route != "skip" {
				return false, false, "", Target{}, fmt.Errorf("%s (invalid route %q; must be sysctl, capability, or skip)", extenderSetupUsage, route)
			}
		case strings.HasPrefix(tok, "--route="):
			route = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(tok, "--route=")))
			if route != "sysctl" && route != "capability" && route != "skip" {
				return false, false, "", Target{}, fmt.Errorf("%s (invalid route %q; must be sysctl, capability, or skip)", extenderSetupUsage, route)
			}
		default:
			filtered = append(filtered, tok)
		}
	}
	target, rest, err := parseTargetFlags(filtered)
	if err != nil {
		return false, false, "", Target{}, err
	}
	seenSetup := false
	for _, tok := range rest {
		if !seenSetup && strings.EqualFold(strings.TrimSpace(tok), "setup") {
			seenSetup = true
			continue
		}
		return false, false, "", Target{}, fmt.Errorf("%s (unexpected %q)", extenderSetupUsage, tok)
	}
	if !seenSetup {
		return false, false, "", Target{}, fmt.Errorf("%s", extenderSetupUsage)
	}
	return yes, dryRun, route, target, nil
}

var runExtenderSetupFn = RunExtenderSetup

func cmdExtenderSetup(args []string) error {
	var filtered []string
	udp53, explicitYes := false, false
	for _, arg := range args {
		if arg == "--udp53" {
			udp53 = true
			continue
		}
		if arg == "--yes" || arg == "-y" {
			explicitYes = true
		}
		filtered = append(filtered, arg)
	}
	yes, dryRun, route, target, err := parseExtenderSetupArgs(filtered)
	if err != nil {
		return err
	}
	if udp53 {
		yes = explicitYes
	}
	argv := append([]string{"extender"}, args...)
	return runExtenderSetupFn(ExtenderSetupOptions{
		UDP53:  udp53,
		Yes:    yes,
		Force:  yes,
		DryRun: dryRun,
		Route:  route,
		Target: target,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Argv:   argv,
	})
}

func newExtenderCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "extender [status|events|about|on|off|enable|disable|setup|secrets|private]",
		Short:             "show, toggle, or set up the extender role",
		ValidArgsFunction: completeFirstArg("status", "events", "about", "on", "off", "enable", "disable", "setup", "secrets", "private"),
		Long: "Manage the extender role, which relays censored clients over TCP 443\n" +
			"(required), UDP 443, and UDP 4053. It is on by default and earns no payout.\n\n" +
			"Subcommands:\n" +
			"  status            show active ports, router port mapping, IPv4/IPv6 state, peers,\n" +
			"                    and issues\n" +
			"  events            read gossip flight recorder (--since, --kind, --json)\n" +
			"  about             explain ports, firewall, IPv6, Docker, and persistence\n" +
			"                    (works with the provider stopped)\n" +
			"  setup             let the provider use its ports and open the host firewall:\n" +
			"                    shows what will change and asks once (-y or -f asks nothing)\n" +
			"                    (also -n/--dry-run, --route=sysctl|capability|skip, --udp53)\n" +
			"  on | enable       turn the extender on (applies live, persists across restarts)\n" +
			"  off | disable     turn the extender off (applies live, persists across restarts)\n" +
			"  secrets [status|set|clear]\n" +
			"                    make this extender private with one or more shared secrets\n" +
			"                    (read from stdin or --from-file, never argv); clears to open\n" +
			"  private [status|set <address>|clear]\n" +
			"                    make the provider use a private extender by address and\n" +
			"                    shared secret (secret read from stdin); clears to discovery\n\n" +
			"UDP 53 is optional and its firewall rule is user-managed. On Linux, --udp53\n" +
			"with the sysctl route lets all local users bind ports 53 to 1023. FreeBSD setup\n" +
			"is untested and prints manual steps only. In Docker this command is unavailable:\n" +
			"read `docker logs <container> | grep 🌉` and set URNETWORK_EXTENDER=off to\n" +
			"disable it. Honors -n/--dry-run.",
		Example:            "  urnet-tools extender\n  urnet-tools extender status\n  urnet-tools extender events --since 1h --kind peer,reject,state,dial\n  urnet-tools extender about\n  urnet-tools extender setup\n  urnet-tools extender setup --yes\n  urnet-tools extender disable\n  urnet-tools extender enable",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			if isExtenderSetupArgs(args) {
				return cmdExtenderSetup(args)
			}
			if isExtenderEventsArgs(args) {
				return cmdExtenderEvents(args)
			}
			if isExtenderSecretsArgs(args) {
				return cmdExtenderSecrets(args)
			}
			if isExtenderPrivateArgs(args) {
				return cmdExtenderPrivate(args)
			}
			return parseGlobal(args, func(force, dryRun bool, rest []string) error {
				if force {
					return fmt.Errorf("%s (only 'extender setup' accepts -y/--yes or -f/--force)", extenderUsage)
				}
				return cmdExtender(rest, dryRun)
			})
		},
	}
}

func cmdExtender(args []string, dryRun bool) error {
	t, rest, err := parseTargetFlags(args)
	if err != nil {
		return err
	}
	if len(rest) == 1 {
		switch strings.ToLower(strings.TrimSpace(rest[0])) {
		case "about", "help", "explain":
			// static text: works with the provider stopped
			fmt.Print(extenderAboutText)
			fmt.Fprintln(os.Stdout, udp53ThresholdStatus(portRoutePlatformFn(), portRouteReadFileFn))
			return nil
		}
	}
	action := "status"
	if len(rest) > 0 {
		var ok bool
		if action, ok = normalizeExtenderAction(rest[0]); !ok {
			return fmt.Errorf("%s (got %q)", extenderUsage, strings.Join(rest, " "))
		}
	}
	if len(rest) > 1 {
		return fmt.Errorf("%s (got %q)", extenderUsage, strings.Join(rest, " "))
	}
	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}

	if !dryRun {
		if elevated, err := maybeElevateForCrossUser("extender", p, args, false, dryRun); elevated {
			return err
		}
	}

	if action != "status" {
		// `off` is a real persisted value, never a clear: the default is on
		// (see treatsOffAsClear).
		if err := applySetOverride(p, "extender", action, dryRun); err != nil {
			return err
		}
		if dryRun {
			return nil
		}
		// the provider starts or stops the role asynchronously
		time.Sleep(1500 * time.Millisecond)
		return finishExtenderChange(os.Stdout, p, action)
	}
	return printExtenderStatus(p)
}

// finishExtenderChange follows a change with the live status. With no provider
// running the change was queued, which is a success: it says so and does not
// ask for a status that cannot exist. A provider that is up but does not answer
// is a real problem and still returns its error.
func finishExtenderChange(out io.Writer, p Provider, action string) error {
	reading, err := socketExtenderFn(p)
	if errors.Is(err, errExtenderProviderNotRunning) {
		fmt.Fprintf(out, "\nThe provider is not running, so the change is saved and applies when the provider starts (extender %s).\n", action)
		return nil
	}
	if err != nil {
		fmt.Fprintf(out, "\nExtender: unavailable: %v\n", err)
		return err
	}
	if reading.BindRoute == "" {
		reading.BindRoute = detectBindRoute(p.Binary, p.User)
	}
	formatExtenderBlock(out, *reading, time.Now())
	return nil
}

// printExtenderStatus prints the block, and returns an error when the provider
// could not answer so scripts see a non-zero exit.
func printExtenderStatus(p Provider) error {
	reading, err := socketExtenderFn(p)
	if err != nil {
		fmt.Fprintf(os.Stdout, "\nExtender: unavailable: %v\n", err)
		fmt.Fprintln(os.Stdout, udp53ThresholdStatus(portRoutePlatformFn(), portRouteReadFileFn))
		return err
	}
	if reading.BindRoute == "" {
		reading.BindRoute = detectBindRoute(p.Binary, p.User)
	}
	formatExtenderBlock(os.Stdout, *reading, time.Now())
	fmt.Fprintln(os.Stdout, udp53ThresholdStatus(portRoutePlatformFn(), portRouteReadFileFn))
	return nil
}

// extenderAboutText is what `urnet-tools extender about` prints. It is plain
// text, needs no provider, and should be kept in step with docs/Extender.md.
const extenderAboutText = `The extender helps clients in censored networks reach URnetwork.
This host accepts their connections and relays them to the platform, so
they can bootstrap when the platform's own addresses are blocked.
It earns nothing; it is a public service, like a Tor bridge.

It is ON by default. Nothing to configure. To change it:
  urnet-tools extender off      turn it off, and keep it off across restarts
  urnet-tools extender on       turn it back on
  urnet-tools extender status   what it is doing right now
  urnet-tools extender setup    let the provider use its ports and open the firewall

PORTS
  tcp 443   REQUIRED. The platform proves this host is an extender by
            connecting back on tcp 443. If something else holds the port
            (a web server such as caddy or nginx), the host cannot be newly
            listed and gets no clients once an earlier listing expires. The
            log says when it retries, and names what holds the port when the
            host will tell it.
            A non-root provider also needs permission to use a port below
            1024: run urnet-tools extender setup.
  udp 443   optional. QUIC carrier.
  udp 4053  optional. DNS carrier.
  udp 53    optional. On Linux, setup --route=sysctl --udp53 can permit any
            local user to bind ports 53 to 1023 after confirmation. UDP 53
            firewall access is user-managed. If a resolver holds the port,
            the extender keeps using 4053. URNETWORK_EXTENDER_DNS53=off skips it.
  Each carrier can be switched on or off individually with:
    urnet-tools set extender-tcp443|extender-udp443|extender-udp4053|extender-udp53 on|off
  or URNETWORK_EXTENDER_TCP443, URNETWORK_EXTENDER_UDP443,
  URNETWORK_EXTENDER_UDP4053 and URNETWORK_EXTENDER_UDP53 (all on by default).
  A disabled carrier is not listened on and not advertised. Disabling tcp 443
  stops the platform from verifying or listing this host; disabling all four
  leaves the role idle with no ports open.
  Without tcp 443 the extender opens none of the other ports: the platform
  could not list this host anew, so nothing could use them. (A listing the
  platform made earlier stays valid until it expires.) It retries tcp 443
  every few minutes and opens the rest once it gets it. A udp port that was
  busy is retried the same way. A hot-swap can race
  the old process releasing the bind; the retry can delay extender recovery.
  Behind a router the provider also asks it (PCP, NAT-PMP or UPnP IGD) to
  forward tcp 443, udp 443 and udp 4053 for the bound carriers. On by
  default; URNETWORK_PORT_MAPPING=0 or provider provide --no-port-mapping
  turns it off. 'extender status' shows a Port mapping row.

HOW IT BECOMES ACTIVE
  The provider asks the platform to list this host, once for IPv4 and once
  for IPv6. The platform connects back to check it. A listing has an expiry
  and is renewed. Refusals are paced (the next try time is logged and
  survives a restart). IPv6 only works if this host has a public IPv6 address.
  After a restart a listing that is still valid shows as active at once, and
  the provider refreshes it within about 30 minutes.

FIREWALL
  Opening a port in the provider does not open it on the host. Run
  'urnet-tools extender setup' to see what would change (port permission and host
  firewall) and apply it after one confirmation. Add -n to see the commands.
  FreeBSD extender setup is untested this release and prints manual commands
  only; it does not elevate or change the host.
  If you prefer to configure the host firewall manually, allow tcp 443
  (required) and optionally udp 443 and udp 4053:
    ufw:       sudo ufw allow 443/tcp   (and 443/udp, 4053/udp)
    firewalld: sudo firewall-cmd --permanent --add-port=443/tcp --add-port=443/udp
               --add-port=4053/udp && sudo firewall-cmd --reload
    iptables:  sudo iptables -I INPUT -p tcp --dport 443 -j ACCEPT   (also udp
               443 and 4053; ip6tables for IPv6; save the rules to keep them)
    nftables:  sudo nft add rule inet filter input tcp dport 443 accept
               (adjust the table and chain names to your ruleset)
  A router, or a cloud provider's own firewall (Oracle security list or
  network security group, GCP VPC firewall rule, AWS security group, Azure
  network security group) blocks inbound ports by default and needs the same
  ports allowed too.
  If the log says "left out = dns:4053 ... no answer" or "quic:443 ... no
  answer", those udp ports did not answer from outside; tcp is enough.

IPV6
  IPv6 activates separately and needs a public IPv6 address AND a working
  route out. Check: ip -6 route show default, and curl -6 https://api.bringyour.com/hello
  A host with an address but no route times out after about a minute.

DOCKER
  Use --network host, or publish -p 443:443 -p 443:443/udp and
  -p 4053:4053/udp. The latter does not publish UDP 53; add -p 53:53/udp
  only if you want it and the host port is free. Manage firewall rules yourself.
  For Compose IPv6, enable IPv6 on its network and configure routing and port
  publishing; changing only Docker's default bridge does not configure a
  Compose-created network. Verify reachability from outside.
  Keep /root/.urnetwork on a persistent volume. Read the state with
  docker logs <container> | grep 🌉 and disable with -e URNETWORK_EXTENDER=off.
  Known limitation: the Docker RAM log follower may replay retained lines after
  the log is trimmed.

WHAT IT EXPOSES
  The DNS ports also answer ordinary DNS questions from anyone, resolved
  over DoH and heavily rate limited, so a prober gets a realistic answer.
  If you do not want that, firewall udp 4053 and 53, or turn the role off.

WHERE TO LOOK
  urnet-tools extender status    ports, IPv4 and IPv6, connections now, requests served
  urnet-tools extender setup     let the provider use its ports and open the firewall
  urnet-tools top                the same, live
  urnet-tools logs               every extender line starts with the bridge emoji
  The health line [health][extender] repeats the summary every few minutes.
  More: docs/Extender.md
`
