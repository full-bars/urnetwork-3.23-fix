package urnettools

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

// The wallet group wraps the provider binary's own wallet subcommands
// (`provider wallet status|challenge|set|sign`) the same way auth/choose-network
// wrap theirs; sign runs the provider's own browser signing page. The consent is one
// signature covering every provider client of the network, current and
// future; a fleet node needs nothing. Signing material (a coldkey seed file)
// never belongs on a fleet node: `wallet set --coldkey_seed_file` prints a loud
// warning to stderr when it sees one and then carries on. It never asks and
// never refuses, with or without a terminal: a seed on a node is the
// operator's risk to take, and the tool's job is to make it unmissable. The
// flag that used to gate this is gone and nothing replaces it.

// seams for tests
var (
	discoverProvidersForWallet           = Discover
	discoverDockerForWallet              = DiscoverDocker
	walletProviderSubcommand             = providerSubcommand
	walletWarnWriter           io.Writer = os.Stderr
)

// fleetProviderEnvNames are the provider runtime environment markers that
// identify a fleet member even when discovery finds nothing (for example
// inside the provider's own unit context).
var fleetProviderEnvNames = []string{
	"URNETWORK_PROFILE",
	"URNETWORK_RAMLOGS",
	"URNETWORK_HEALTH_INTERVAL",
	"URNETWORK_HOT_RESTART",
	"URNETWORK_SKIP_AUDIT",
	"URNETWORK_AUTH_CODE",
}

// onFleetNode reports whether this box looks like a fleet member rather than
// the operator's own workstation: a systemd-managed provider is installed, a
// docker provider runs, or the provider runtime environment is present.
func onFleetNode() bool {
	for _, p := range discoverProvidersForWallet() {
		switch p.Unit {
		case "", "manual", "state-dir":
		default:
			return true
		}
	}
	if len(discoverDockerForWallet()) > 0 {
		return true
	}
	for _, name := range fleetProviderEnvNames {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}

// walletSeedFileForm reports whether args carry the provider's seed-file
// flag, which is the form that reads a coldkey seed from disk.
func walletSeedFileForm(args []string) bool {
	for _, a := range args {
		if a == "--coldkey_seed_file" || strings.HasPrefix(a, "--coldkey_seed_file=") {
			return true
		}
	}
	return false
}

// walletRemovedWorkstationFlag is an argument this tool used to accept. It is
// rejected by name so an old script gets a sentence instead of a provider
// parse error, and so nobody thinks it still bypasses anything.
const walletRemovedWorkstationFlag = "--i-am-on-my-own-workstation"

func rejectRemovedWorkstationFlag(args []string) error {
	for _, a := range args {
		if a == walletRemovedWorkstationFlag || strings.HasPrefix(a, walletRemovedWorkstationFlag+"=") {
			return fmt.Errorf("%s is gone: nothing gates the seed-file form any more, so there is nothing to bypass (on a box that looks like a fleet node it prints a warning and carries on)", walletRemovedWorkstationFlag)
		}
	}
	return nil
}

// extractWalletToolFlags removes the tool-side flags (-f/--force) from args,
// returning the value and the rest.
func extractWalletToolFlags(args []string) (force bool, rest []string) {
	for _, a := range args {
		switch {
		case a == "-f" || a == "--force":
			force = true
		default:
			rest = append(rest, a)
		}
	}
	return
}

// warnSeedSigningOnFleetNode prints a loud warning to stderr when signing
// material is about to be used on what looks like a fleet node. It never asks
// and never refuses: the command proceeds with or without a terminal, and no
// flag silences the warning. stderr keeps stdout clean for machine-readable
// output.
func warnSeedSigningOnFleetNode(what string) {
	if !onFleetNode() {
		return
	}
	fmt.Fprintf(walletWarnWriter, `
!!! WARNING: COLDKEY SEED ON A FLEET NODE !!!
This box looks like a fleet member (a provider service, a docker provider or
the provider environment is present), and %s is about to read
a coldkey seed from a file on it.
Anything that can read that file can sign as your coldkey and move its funds.
A fleet node needs no seed. Delete the file when this command finishes.
Carrying on: this is your risk to take, so the command is not blocked.

`, what)
}

func newWalletCmd() *cobra.Command {
	walletCmd := &cobra.Command{
		Use:   "wallet",
		Short: "manage network wallet consent",
		Long: "Manage the network wallet consent (the coldkey that release settlement pays).\n" +
			"One signature covers every provider client on your network, current and future.\n" +
			"Run signing commands on your own workstation.\n\n" +
			"Subcommands:\n" +
			"  status      show stored consent apart from any legacy login-proof wallet\n" +
			"  challenge   fetch the exact consent statement to sign (signs nothing)\n" +
			"  set         submit a signature, or sign with a local coldkey seed file\n" +
			"  sign        sign in a browser wallet extension (seed stays in extension)",
		Example: "  urnet-tools wallet status\n  urnet-tools wallet challenge 5CvF...ss58\n  urnet-tools wallet sign 5CvF...ss58",
	}
	walletCmd.AddCommand(
		newWalletSubCmd(
			"status",
			"show the network wallet consent",
			"Show the network wallet consent stored for this provider's network: the consent\ncoldkey, its epoch interval, and whether it is active, upcoming, or ended. A\nlegacy login-proof wallet is listed separately because settlement does not pay\nit. This command is read-only and delegates to the provider binary.",
			"  urnet-tools wallet status\n  urnet-tools wallet status --unit urnetwork-native.service",
			cmdWalletStatus,
		),
		newWalletSubCmd(
			"challenge <coldkey_ss58>",
			"fetch the consent statement to sign",
			"Fetch a fresh, verified consent statement for a coldkey from the platform. This\nsigns nothing and changes nothing. It prints the exact message to sign and its\nepoch interval (default: next epoch through the full span). Pass\n--wallet-from-epoch and --wallet-through-epoch to set an explicit interval. A\nmistaken interval cannot be undone.",
			"  urnet-tools wallet challenge 5CvF...ss58\n  urnet-tools wallet challenge 5CvF...ss58 --wallet-from-epoch 51 --wallet-through-epoch 65585",
			cmdWalletChallenge,
		),
		newWalletSubCmd(
			"set <coldkey_ss58>",
			"submit a signed consent (or legacy set)",
			"Submit a signed network wallet consent for a coldkey. Pass the message from\n'wallet challenge' and its signature (--message and --signature), or sign with\n--coldkey_seed_file on your OWN WORKSTATION only, never a fleet node. On a\nfleet node, the seed file form prints a loud warning to stderr and continues.\nIt never asks and never refuses, with or without a terminal, and the warning\ncannot be silenced. Without a proof, this sends the legacy unsigned request,\nwhich the platform may reject under its signed wallet rules. Each later consent\nmust start at a later epoch than the previous one.",
			"  urnet-tools wallet sign 5CvF...ss58\n  urnet-tools wallet set 5CvF...ss58 --message=<text> --signature=0x<128 hex>\n  urnet-tools wallet set 5CvF...ss58 --coldkey_seed_file=~/coldkey",
			cmdWalletSet,
		),
		newWalletSubCmd(
			"sign [coldkey_ss58]",
			"sign the consent in the browser",
			"Serve one local page on 127.0.0.1 (15 minutes, with visible countdowns,\nextendable from the page) where a wallet extension (Talisman, SubWallet,\nPolkadot{.js}, Nova, or any Polkadot signRaw extension) signs the consent\nstatement, then submit and verify the platform receipt. The result is shown on\nthe page and in the terminal. Omit the address to pick an account on the page.\nThe seed phrase never leaves the extension, so it runs anywhere a browser can\nreach, including a box that also runs a provider. Requires a browser with the\nextension on this machine and no extra tools.",
			"  urnet-tools wallet sign 5CvF...ss58\n  urnet-tools wallet sign\n  urnet-tools wallet sign 5CvF...ss58 --no-open",
			cmdWalletSign,
		),
	)
	return walletCmd
}

func newWalletSubCmd(use, short, long, example string, handler func([]string) error) *cobra.Command {
	return &cobra.Command{
		Use:                use,
		Short:              short,
		Long:               long,
		Example:            example,
		DisableFlagParsing: true,
		RunE: func(_ *cobra.Command, args []string) error {
			return handler(args)
		},
	}
}

// walletTarget resolves the targeted provider for a wallet subcommand.
func walletTarget(args []string) (Provider, []string, error) {
	t, rest, err := parseTargetFlagsLenient(args)
	if err != nil {
		return Provider{}, nil, err
	}
	p, err := selectTarget(discoverProvidersForWallet(), t)
	if err != nil {
		return Provider{}, nil, err
	}
	return p, rest, nil
}

func cmdWalletStatus(args []string) error {
	if hasHelpFlag(args) {
		fmt.Fprint(os.Stderr, `urnet-tools wallet status: show the network wallet consent

Usage: urnet-tools wallet status [target]

Show the network wallet consent stored for this provider's network: the consent
coldkey, its epoch interval, and whether it is in effect. A legacy login-proof
wallet is listed separately because settlement does not pay it. This command is
read-only and delegates to 'provider wallet status'. Run 'providers' to see
each provider's --unit, --user, and --network.
`)
		return nil
	}
	dryRun, args := stripDryRunFlag(args)
	p, rest, err := walletTarget(args)
	if err != nil {
		return err
	}
	if dryRun {
		fmt.Printf("[dry-run] would delegate 'provider wallet status' on %s\n", providerLabel(p))
		return nil
	}
	return walletProviderSubcommand(p, append([]string{"wallet", "status"}, rest...)...)
}

func cmdWalletChallenge(args []string) error {
	if hasHelpFlag(args) {
		fmt.Fprint(os.Stderr, `urnet-tools wallet challenge: fetch the consent statement to sign

Usage: urnet-tools wallet challenge <coldkey_ss58> [--wallet-from-epoch N --wallet-through-epoch N] [target]

Fetch a fresh, verified consent statement for the coldkey. This signs nothing
and changes nothing. It prints the exact message and epoch interval for
'urnet-tools wallet sign' or any raw-message wallet. Provider flags pass
through. Run 'providers' to see each provider's --unit, --user, and --network.
`)
		return nil
	}
	dryRun, args := stripDryRunFlag(args)
	p, rest, err := walletTarget(args)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return fmt.Errorf("wallet challenge requires a coldkey ss58 address: urnet-tools wallet challenge <coldkey_ss58>")
	}
	if dryRun {
		fmt.Printf("[dry-run] would delegate 'provider wallet challenge' on %s\n", providerLabel(p))
		return nil
	}
	return walletProviderSubcommand(p, append([]string{"wallet", "challenge"}, rest...)...)
}

func cmdWalletSet(args []string) error {
	if hasHelpFlag(args) {
		fmt.Fprint(os.Stderr, `urnet-tools wallet set: submit a signed network wallet consent

Usage: urnet-tools wallet set <coldkey_ss58> [--message=<text> --signature=0x<hex> | --coldkey_seed_file=<path>] [--wallet-from-epoch N --wallet-through-epoch N] [target]

Submit the consent for the coldkey. Prefer 'urnet-tools wallet sign' so the
seed phrase stays in your browser extension. Use --coldkey_seed_file on your
own workstation only, never a fleet node. On a fleet node, the tool prints a
loud warning to stderr and continues. It never asks and never refuses, with or
without a terminal, and the warning cannot be silenced. Without a proof, this
sends the legacy unsigned request, which the platform may reject under its
signed wallet rules. Provider flags pass through.
`)
		return nil
	}
	dryRun, args := stripDryRunFlag(args)
	if err := rejectRemovedWorkstationFlag(args); err != nil {
		return err
	}
	force, args := extractWalletToolFlags(args)
	p, rest, err := walletTarget(args)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return fmt.Errorf("wallet set requires a coldkey ss58 address: urnet-tools wallet set <coldkey_ss58> [--message --signature | --coldkey_seed_file]")
	}
	if walletSeedFileForm(rest) {
		warnSeedSigningOnFleetNode("urnet-tools wallet set --coldkey_seed_file")
		// The warning replaces the typed "yes": this form must run without a
		// terminal. The target line and --dry-run still apply.
		force = true
	}
	ok, err := confirmGate("set the network wallet consent on "+providerLabel(p), p, force, dryRun)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	return walletProviderSubcommand(p, append([]string{"wallet", "set"}, rest...)...)
}

func cmdWalletSign(args []string) error {
	if hasHelpFlag(args) {
		fmt.Fprint(os.Stderr, `urnet-tools wallet sign: sign the consent in the browser

Usage: urnet-tools wallet sign [coldkey_ss58] [--wallet-from-epoch N --wallet-through-epoch N] [--port N] [--no-open] [target]

Run 'provider wallet sign' to serve one local page on 127.0.0.1 (15 minutes,
with visible countdowns, extendable from the page) where a wallet extension
(Talisman, SubWallet, Polkadot{.js}, Nova, or any Polkadot signRaw extension)
signs the consent statement. Omit the address to choose the account on the page.
The tool verifies the platform receipt and shows the result on the page and in
the terminal. The seed phrase never leaves the extension, so this runs anywhere
a browser can reach, including a box that also runs a provider. Requires a
browser with the extension on this machine and no extra tools.
`)
		return nil
	}
	dryRun, args := stripDryRunFlag(args)
	if err := rejectRemovedWorkstationFlag(args); err != nil {
		return err
	}
	force, args := extractWalletToolFlags(args)
	// The browser form never touches the seed: the extension signs and the
	// seed stays where it lives, so there is nothing here to guard.
	p, rest, err := walletTarget(args)
	if err != nil {
		return err
	}
	ok, err := confirmGate("sign the network wallet consent in the browser with "+providerLabel(p), p, force, dryRun)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	return walletProviderSubcommand(p, append([]string{"wallet", "sign"}, rest...)...)
}
