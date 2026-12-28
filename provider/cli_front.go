package main

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/term"

	"github.com/docopt/docopt-go"
)

// The friendly front of the CLI. mainUsage stays the one grammar and the
// complete reference; this layer answers a bare invocation, gives everyday
// commands friendlier names, offers one command's help by name, and turns a
// parse error into a short message instead of the whole usage text.
// Every existing invocation still parses and runs exactly as before, and
// `--help`, `-h` and `help` still print the complete reference.

// cliAliases maps a friendly command to the argv it stands for. Only the
// leading words are rewritten; the rest of argv follows unchanged.
// An alias marked alone applies only when it is the whole argv.
var cliAliases = []struct {
	words   []string
	replace []string
	alone   bool
}{
	{[]string{"start"}, []string{"provide"}, false},
	{[]string{"login"}, []string{"auth"}, false},
	{[]string{"network", "show"}, []string{"choose_network", "--show"}, false},
	{[]string{"network", "reset"}, []string{"choose_network", "--reset"}, false},
	{[]string{"network", "use"}, []string{"choose_network"}, false},
	{[]string{"network"}, []string{"choose_network", "--show"}, true},
	{[]string{"network"}, []string{"choose_network"}, false},
}

// cliUsage is the complete reference with its defaults filled in: the same
// string docopt parses and prints.
func cliUsage() string {
	return fmt.Sprintf(mainUsage(), DefaultApiUrl, DefaultConnectUrl)
}

// cliAliasCommands returns each alias's first word, so docs may name it.
func cliAliasCommands() map[string]bool {
	out := map[string]bool{}
	for _, alias := range cliAliases {
		out[alias.words[0]] = true
	}
	return out
}

// cliCommandHelp is the plain-language part of `provider help <command>`.
// The usage forms and option text come from mainUsage, so they never drift.
var cliCommandHelp = map[string]struct {
	summary  string
	alias    string
	examples []string
}{
	"auth": {
		summary: "Sign this device in to the network. Get an auth code from your URnetwork app or\naccount page; with no code on the command line you are asked to paste it.",
		alias:   "login",
		examples: []string{
			"provider login                       # paste the code when asked",
			"provider login --user_auth=you@example.com",
			"provider auth --operator=<domain>    # sign in to one operator from the list",
		},
	},
	"provide": {
		summary: "Run the provider in this terminal until it is stopped (Ctrl-C). A new device registers\nitself on the first start, and no flag is needed.",
		alias:   "start",
		examples: []string{
			"provider start                 # plain progress, logs in provider.log",
			"provider start --proxy_file=proxies.txt      # one slot per proxy",
		},
	},
	"auth-provide": {
		summary: "Sign in, then start providing: auth followed by provide in one command.",
	},
	"operators": {
		summary: "List the operators in the published operator list and whether this device\nis signed in to each.",
		examples: []string{
			"provider operators",
		},
	},
	"wallet": {
		summary: "Set the wallet your rewards are paid to: a Bittensor coldkey address (ss58,\nstarts with 5). You prove you own it by signing a challenge, either here with\nthe seed file or on another device.",
		examples: []string{
			"provider wallet challenge 5Grw...utQY      # print the text to sign elsewhere, and save it",
			"provider wallet set 5Grw...utQY --message-file=<the file it names> --signature=0x...",
			"provider wallet set 5Grw...utQY --coldkey_seed_file=$HOME/.keys/cold.seed",
		},
	},
	"wallet hotkey": {
		summary: "Set one coldkey-to-hotkey payout chain for every operator in the list,\nor show its status. Advanced: most operators use provider wallet set.",
	},
	"claim": {
		summary: "Fetch and verify the pool claim for an epoch. With --key_file it also submits it.",
		examples: []string{
			"provider claim --rpc=<rpc_url>          # verify the newest claimable epoch's claim",
		},
	},
	"claim-daemon": {
		summary: "Submit claims automatically from a durable queue.",
	},
	"claim-daemon-v2": {
		summary: "Claim each account automatically once its balance passes a threshold.",
	},
	"fleet": {
		summary: "Head-tier fleet management: manifests, registration, bindings and revocation.\nRegistration is a dry run unless --apply is given. On mainnet the writes need the\nstorage declaration that provider fleet storage prepares.\n\nA device whose network claims its Top 200 spot in the app needs none of these: it\nsigns by itself. Two commands are for it: leave and reset.",
		examples: []string{
			"provider fleet leave    # this device goes back to the pool from the next epoch",
			"provider fleet reset    # accept a changed coldkey or hotkey, or rejoin after leaving",
		},
	},
	"fleet leave": {
		summary: "Take this device out of the Top 200 fleet its network claimed in the app, from the\nnext epoch, and sign no other binding. It covers every proxy slot and every operator\nof this host. If some devices fail, run it again to finish them. Run it as the user\nthe provider runs as.",
	},
	"fleet reset": {
		summary: "Forget the coldkey and hotkey this device trusts, and that it left. It trusts the\nnext payout consent of its network that it sees. Use it after your network changed its\ncoldkey or hotkey, or to let a device that left back in.",
	},
	"fleet init": {
		summary: "Build a canonical fleet manifest locally. The manifest goes to stdout; its commitment and member count go to stderr.",
	},
	"fleet storage": {
		summary: "Prepare this machine for mainnet fleet writes: two private journal directories below\nthe state directory, and the one declaration that names them. Every\nfleet register, publish, bind and revoke takes it as --durable-volumes and\n--durable-volumes-sha256. Nothing here reads a key or touches the chain.\nEach step takes the exact file and digest the last one printed:\n\n    request  says what to prepare, from what you state about this machine\n    plan     checks that against the filesystem; the journal directories don't change\n    apply    prepares them durably; if interrupted, run the same command again",
	},
	"head-status": {
		summary: "Answer whether this node is in the head tier: the fleet seat with its UID, the\npublished commitment, and the binding window, with the one next step. Read only. A\ndevice with no fleet manifest is an ordinary pool operator and has nothing to do.\nWithout --substrate and --rpc it reads URNETWORK_SUBSTRATE and URNETWORK_RPC, then\nthe public mainnet endpoints.",
		examples: []string{
			"provider head-status --manifest=fleet.json     # public mainnet endpoints by default",
			"provider head-status --manifest=fleet.json --substrate=<url> --rpc=<url>   # through your own node",
			"provider head-status --json     # for scripts and monitoring",
		},
	},
	"proxy": {
		summary: "Add or remove SOCKS5 exits. Each exit gets its own provider slot.",
		examples: []string{
			"provider proxy add 203.0.113.7:1080:user:pass",
			"provider proxy add --proxy_file=proxies.txt",
		},
	},
	"proxy auth": {
		summary: "Add or remove a SOCKS5 user and password, for every proxy or for one proxy key.",
	},
	"direct": {
		summary: "Show, or switch, whether this provider also serves traffic from its own direct IP, in\naddition to its proxies. 'on' enables it, 'off' leaves proxies only, and no argument\nreports the current setting. A running provider picks the change up on its next reload.",
		examples: []string{
			"provider direct            # report the current setting",
			"provider direct off        # proxies only",
		},
	},
	"logs": {
		summary: "Print the last lines of the provider's RAM log (see URNETWORK_RAMLOGS), 20 by default.",
		examples: []string{
			"provider logs",
			"provider logs -n 100",
		},
	},
	"print-network-id": {
		summary: "Read a JWT file and print its network_id claim, so a deployment can wire an account's\nnetwork id without decoding the token by hand.",
		examples: []string{
			"provider print-network-id ~/.urnetwork/jwt",
		},
	},
	"sn-status": {
		summary: "Show the node's mining telemetry from the read-only dashboard: rank, tier, bandwidth\nprovided, the registered coldkey and the current epoch. The rank lines are the bandwidth\nleaderboard, not Bittensor eligibility.",
		examples: []string{
			"provider sn-status",
			"provider sn-status --json     # for scripts and monitoring",
		},
	},
	"bind-head": {
		summary: "Head-tier path from before the fleet group: bind this client to the fleet hotkey's\nseat. Prefer provider fleet bind for new work.",
	},
	"unbind-head": {
		summary: "Head-tier path from before the fleet group: end this client's binding at an epoch.\nPrefer provider fleet revoke for new work.",
	},
	"snclaim": {
		summary: "Low-level claim tool: submit, check or withdraw a pool claim from raw calldata.\nIt has its own commands and flags; run provider snclaim --help.",
	},
	"choose_network": {
		summary: "Show or switch the network this device connects to. The default is the main network.",
		alias:   "network",
		examples: []string{
			"provider network                     # show the network in effect",
			"provider network use <api_url> <connect_url>",
			"provider network reset               # back to the main network",
		},
	},
}

func cliOverview() string {
	version := RequireVersion()
	if version == "" {
		version = "development build"
	}
	return fmt.Sprintf(`provider: the URnetwork provider                    %s

Usage: provider <command> [options]

Get started
  login         Sign this device in with an auth code     (same as auth)
  start         Run the provider in this terminal         (same as provide)
  wallet        Set the wallet your rewards are paid to

Check on it
  sn-status     Show this node's mining telemetry
  direct        Show or switch direct IP providing
  logs          Print the last lines of the provider log

Manage
  operators     List operators and whether you are signed in to each
  network       Show or switch the network          (same as choose_network)
  proxy         Add or remove SOCKS5 exits

Advanced
  claim, claim-daemon, claim-daemon-v2, fleet, head-status, snclaim, auth-provide

Help
  provider help <command>      Usage, options and examples for one command
  provider help all            The complete reference: every command and option
  provider --version           Print the version

Examples
  provider login                 # paste the auth code when asked
  provider start                 # start providing in this terminal
  provider start --proxy_file=proxies.txt   # one slot per proxy

State lives in %s. Docs: docs/ in this repository.
`, version, cliDisplayStateDir())
}

func cliBareVersion() string {
	if version := RequireVersion(); version != "" {
		return version
	}
	return "(development build)"
}

// cliDisplayStateDir is the state directory as a person writes it: ~ for home.
func cliDisplayStateDir() string {
	dir, err := providerStateDir()
	if err != nil {
		return "~/.urnetwork"
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if dir == home {
			return "~"
		}
		if strings.HasPrefix(dir, home+string(os.PathSeparator)) {
			return "~" + dir[len(home):]
		}
	}
	return dir
}

// cliFront handles what the friendly front answers on its own. It returns the
// argv to parse, or done with the exit code when it already answered.
func cliFront(args []string, stdout io.Writer, stderr io.Writer) (rest []string, done bool, code int) {
	if len(args) == 0 {
		fmt.Fprint(stdout, cliOverview())
		return nil, true, 0
	}
	switch args[0] {
	case "--version":
		if len(args) == 1 {
			// the bare version, as docopt printed it
			fmt.Fprintln(stdout, cliBareVersion())
			return nil, true, 0
		}
	case "help":
		switch {
		case len(args) == 1 || args[1] == "help":
			// the complete reference, as `provider --help` has always printed
			fmt.Fprintln(stdout, cliUsage())
		case args[1] == "all" || args[1] == "advanced":
			fmt.Fprintln(stdout, cliUsage())
		default:
			target := rewriteCliAlias(args[1:])
			if commands := usageCommands(cliUsage(), "provider"); !commands[target[0]] {
				writeCliError(stderr, unknownCliCommand(args[1], commands))
				return nil, true, 1
			}
			fmt.Fprint(stdout, cliHelpFor(target))
		}
		return nil, true, 0
	}
	if strings.HasPrefix(args[0], "-") {
		// options may come before the command, as docopt has always allowed;
		// -h and --help are answered by the parser's help handler
		return args, false, 0
	}

	args = rewriteCliAlias(args)
	commands := usageCommands(cliUsage(), "provider")
	if !commands[args[0]] {
		writeCliError(stderr, unknownCliCommand(args[0], commands))
		return nil, true, 1
	}
	return args, false, 0
}

// runCliParse is the front and the parse, in the order main runs them. It
// answers a bare invocation, help, the version and a usage error itself, and
// returns done with the exit code when it did. A help flag is answered inside
// docopt's help handler, which prints the complete reference and exits.
func runCliParse(argv []string, stdout io.Writer, stderr io.Writer) (opts docopt.Opts, done bool, code int) {
	args, done, code := cliFront(argv, stdout, stderr)
	if done {
		return nil, true, code
	}
	args, degradedDuration := liftDegradedDuration(args)
	opts, err := cliParser(args, argv, stdout, stderr).ParseArgs(cliUsage(), args, RequireVersion())
	if err != nil {
		writeCliError(stderr, cliParseError(args, argv))
		return nil, true, 1
	}
	restoreDegradedDuration(opts, degradedDuration)
	return opts, false, 0
}

// cliHelpFor is the help for the command args names, ignoring options, or
// the overview when it names none.
func cliHelpFor(args []string) string {
	var words []string
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") {
			words = append(words, arg)
		}
	}
	words = rewriteCliAlias(words)
	if len(words) == 0 || !usageCommands(cliUsage(), "provider")[words[0]] {
		return cliOverview()
	}
	return cliCommandUsage(words)
}

func rewriteCliAlias(args []string) []string {
	if i := cliAliasIndex(args); 0 <= i {
		out := append([]string{}, cliAliases[i].replace...)
		return append(out, args[len(cliAliases[i].words):]...)
	}
	return args
}

// matchedCliAlias returns the alias words that start args, or nil.
func matchedCliAlias(args []string) []string {
	if i := cliAliasIndex(args); 0 <= i {
		return cliAliases[i].words
	}
	return nil
}

func cliAliasIndex(args []string) int {
	for i, alias := range cliAliases {
		if len(alias.words) <= len(args) && equalWords(alias.words, args[:len(alias.words)]) && (!alias.alone || len(args) == len(alias.words)) {
			return i
		}
	}
	return -1
}

func equalWords(a []string, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func unknownCliCommand(name string, commands map[string]bool) string {
	if strings.HasPrefix(name, "-") {
		return fmt.Sprintf("%q needs a command before it.\n  All commands: provider --help", name)
	}
	candidates := []string{}
	for command := range commands {
		candidates = append(candidates, command)
	}
	for command := range cliAliasCommands() {
		candidates = append(candidates, command)
	}
	if suggestion := closestWord(name, candidates); suggestion != "" {
		return fmt.Sprintf("Unknown command %q. Did you mean %q?\n  All commands: provider --help", name, suggestion)
	}
	return fmt.Sprintf("Unknown command %q.\n  All commands: provider --help", name)
}

// cliParseError explains why argv did not match the usage of its command, in
// place of docopt printing every usage line.
func cliParseError(args []string, typed []string) string {
	message := cliParseErrorFor(args)
	if alias := matchedCliAlias(typed); alias != nil {
		// name the command as it was typed, and what it stands for
		message = strings.ReplaceAll(message, "\"provider "+args[0], "\"provider "+strings.Join(alias, " "))
		message = strings.Replace(message, "  Help: provider "+args[0], "  Help: provider "+strings.Join(alias, " "), 1)
		message += fmt.Sprintf("\n  (provider %s is short for provider %s)", strings.Join(alias, " "), strings.Join(cliAliases[cliAliasIndex(typed)].replace, " "))
	}
	return message
}

func cliParseErrorFor(all []string) string {
	// options may come before the command; name the command itself
	args := commandArgs(all)
	known := usageOptionNames(cliUsage())
	valued := usageValueOptionNames(cliUsage())
	// the word after a bare value option is its value, even when it starts
	// with a dash, and the message must never print it (it can be a password)
	skipNext := false
	for _, arg := range all {
		if skipNext {
			skipNext = false
			continue
		}
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		name, _, hasValue := strings.Cut(arg, "=")
		if valued[name] && !hasValue {
			skipNext = true
		}
		if isVerbosityArg(name) || known[name] {
			continue
		}
		names := []string{}
		for option := range known {
			names = append(names, option)
		}
		subject := ""
		if 0 < len(args) {
			subject = fmt.Sprintf(" for %q", "provider "+args[0])
		}
		message := fmt.Sprintf("Unknown option %s%s.", name, subject)
		if suggestion := closestWord(name, names); suggestion != "" {
			message = fmt.Sprintf("Unknown option %s%s. Did you mean %s?", name, subject, suggestion)
		}
		if 0 < len(args) {
			return message + "\n  Help: provider " + args[0] + " --help"
		}
		return message + "\n  All commands: provider --help"
	}
	if len(args) == 0 {
		return "Options need a command after them.\n  All commands: provider --help"
	}
	words := commandWords(args)
	command := "provider " + strings.Join(words, " ")
	forms := commandUsageForms(cliUsage(), words)
	if len(words) < len(args) && !strings.HasPrefix(args[len(words)], "-") {
		if subcommands := commandSubcommands(forms, words); 0 < len(subcommands) {
			message := fmt.Sprintf("Unknown command %q for %q.", args[len(words)], command)
			if suggestion := closestWord(args[len(words)], subcommands); suggestion != "" {
				message = fmt.Sprintf("Unknown command %q for %q. Did you mean %q?", args[len(words)], command, suggestion)
			}
			return message + "\n  Help: " + command + " --help"
		}
	}
	// A command typed on its own whose usage line names required flags is a
	// missing-flag error, so name the flags instead of printing the shape.
	if len(forms) == 1 && onlyOptionArgs(args[len(words):]) {
		if missing := missingRequiredWords(forms[0], all); 0 < len(missing) {
			var b strings.Builder
			fmt.Fprintf(&b, "%q needs %s.\n", command, joinWords(missing))
			fmt.Fprintf(&b, "  Usage:\n")
			for _, line := range wrapCliLine("    "+firstLine(forms[0]), "            ") {
				fmt.Fprintf(&b, "%s\n", line)
			}
			fmt.Fprintf(&b, "  Run `provider --help` for every command.\n")
			return b.String()
		}
	}
	var b strings.Builder
	if len(words) == len(args) {
		fmt.Fprintf(&b, "%q needs more. It can be run as:\n", command)
	} else {
		fmt.Fprintf(&b, "Those arguments don't match %q. It can be run as:\n", command)
	}
	for _, form := range forms {
		for _, line := range wrapCliLine("    "+firstLine(form), "            ") {
			fmt.Fprintf(&b, "%s\n", line)
		}
	}
	fmt.Fprintf(&b, "  Help: %s --help", command)
	return b.String()
}

// onlyOptionArgs is true when every word is an option. A stray positional
// word means the arguments were wrong in a way the usage form explains better.
func onlyOptionArgs(words []string) bool {
	for _, word := range words {
		if !strings.HasPrefix(word, "-") {
			return false
		}
	}
	return true
}

// missingRequiredWords names the flags a usage form requires and argv does
// not carry, e.g. [--manifest --client_id]. A form that requires a positional
// argument returns nil: the argument cannot be told from the words the user
// typed, so the form itself explains it better.
func missingRequiredWords(form string, args []string) []string {
	required := requiredUsageWords(form)
	for _, word := range required {
		if strings.HasPrefix(word, "<") {
			return nil
		}
	}
	typed := map[string]bool{}
	for _, arg := range args {
		name, _, _ := strings.Cut(arg, "=")
		typed[name] = true
	}
	var missing []string
	seen := map[string]bool{}
	for _, word := range required {
		name, _, _ := strings.Cut(word, "=")
		name = strings.TrimSuffix(name, "...")
		if typed[name] || seen[name] {
			continue
		}
		seen[name] = true
		missing = append(missing, name)
	}
	return missing
}

// requiredUsageWords is the flags and arguments a usage form needs: the words
// outside every [ ] optional group.
func requiredUsageWords(form string) []string {
	var words []string
	depth := 0
	var token strings.Builder
	flush := func() {
		if token.Len() > 0 {
			words = append(words, token.String())
			token.Reset()
		}
	}
	for _, r := range form {
		switch {
		case r == '[':
			flush()
			depth++
		case r == ']':
			flush()
			if 0 < depth {
				depth--
			}
		case 0 < depth:
			// inside an optional group
		case r == ' ' || r == '\t' || r == '\n':
			flush()
		case r == '|':
			flush()
		default:
			token.WriteRune(r)
		}
	}
	flush()
	for i, word := range words {
		if strings.HasPrefix(word, "-") || strings.HasPrefix(word, "<") {
			return words[i:]
		}
	}
	return nil
}

// joinWords lists words as a person says them: "a, b and c".
func joinWords(words []string) string {
	switch len(words) {
	case 0:
		return ""
	case 1:
		return words[0]
	case 2:
		return words[0] + " and " + words[1]
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// commandArgs is argv from its first known command on.
func commandArgs(args []string) []string {
	commands := usageCommands(cliUsage(), "provider")
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if commands[arg] {
			return args[i:]
		}
	}
	return nil
}

// commandSubcommands returns the literal words that may follow words in forms.
func commandSubcommands(forms []string, words []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, form := range forms {
		fields := strings.Fields(firstLine(form))
		if len(words)+1 < len(fields) {
			next := fields[len(words)+1]
			if regexp.MustCompile(`^[a-z][a-z0-9_-]*$`).MatchString(next) && !seen[next] {
				seen[next] = true
				out = append(out, next)
			}
		}
	}
	return out
}

// cliParser parses argv against the complete reference, answering a mismatch
// with cliParseError rather than the whole usage text. A help flag keeps
// printing the complete reference, as it always has.
func cliParser(args []string, typed []string, stdout io.Writer, stderr io.Writer) *docopt.Parser {
	return &docopt.Parser{
		HelpHandler: func(err error, output string) {
			if err != nil {
				writeCliError(stderr, cliParseError(args, typed))
				os.Exit(1)
			}
			docopt.PrintHelpAndExit(err, output)
		},
	}
}

// cliCommandUsage is `provider help <command>`: a summary, the command's
// usage forms, the options those forms use and a few examples.
func cliCommandUsage(args []string) string {
	usage := cliUsage()
	words := commandWords(args)
	help := cliCommandHelp[strings.Join(words, " ")]
	if help.summary == "" && len(words) == 1 {
		help = cliCommandHelp[words[0]]
	}
	var b strings.Builder
	title := "provider " + strings.Join(words, " ")
	if help.alias != "" && len(words) == 1 {
		title += "  (also: provider " + help.alias + ")"
	}
	fmt.Fprintf(&b, "%s\n\n", title)
	if help.summary != "" {
		fmt.Fprintf(&b, "%s\n\n", help.summary)
	}
	forms := commandUsageForms(usage, words)
	fmt.Fprintf(&b, "Usage:\n")
	for _, form := range forms {
		for _, line := range strings.Split(form, "\n") {
			indent := "            "
			if strings.HasPrefix(strings.TrimSpace(line), "[") {
				indent = "            " + "    "
			}
			for _, wrapped := range wrapCliLine(line, indent) {
				fmt.Fprintf(&b, "%s\n", wrapped)
			}
		}
	}
	if options := commandOptionText(usage, forms); options != "" {
		fmt.Fprintf(&b, "\nOptions:\n%s", options)
	}
	if 0 < len(help.examples) && len(words) == 1 {
		fmt.Fprintf(&b, "\nExamples:\n")
		for _, example := range help.examples {
			fmt.Fprintf(&b, "    %s\n", example)
		}
	}
	fmt.Fprintf(&b, "\nEvery command and option: provider help all\n")
	return b.String()
}

// commandWords is the command and the subcommands of argv that the usage
// knows, e.g. [wallet hotkey set] from "wallet hotkey set 5F... --x".
func commandWords(args []string) []string {
	usage := cliUsage()
	words := []string{args[0]}
	for _, arg := range args[1:] {
		if strings.HasPrefix(arg, "-") {
			break
		}
		next := append(append([]string{}, words...), arg)
		if len(commandUsageForms(usage, next)) == 0 {
			break
		}
		words = next
	}
	return words
}

// commandUsageForms returns the usage entries (a `provider ...` line and its
// continuation lines) whose words start with words.
func commandUsageForms(usage string, words []string) []string {
	section := usageSection(usage, "Usage:")
	prefix := "provider " + strings.Join(words, " ")
	var forms []string
	var current []string
	flush := func() {
		if 0 < len(current) {
			forms = append(forms, strings.Join(current, "\n"))
		}
		current = nil
	}
	matching := false
	for _, line := range section {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "provider ") {
			flush()
			matching = trimmed == prefix || strings.HasPrefix(trimmed, prefix+" ")
			if matching {
				current = []string{"    " + trimmed}
			}
			continue
		}
		if matching && trimmed != "" {
			current = append(current, "        "+trimmed)
		}
	}
	flush()
	return forms
}

// commandOptionText returns the Options entries for the options and
// arguments that appear in forms, in the order the reference lists them.
func commandOptionText(usage string, forms []string) string {
	// "--x=<value>" names the option --x; only a bare <arg> names an argument
	used := map[string]bool{}
	for _, name := range optionPattern.FindAllString(optionValuePattern.ReplaceAllString(strings.Join(forms, " "), ""), -1) {
		used[name] = true
	}
	var b strings.Builder
	var declaration string
	var description []string
	flush := func() {
		if declaration != "" {
			writeOptionEntry(&b, declaration, strings.Join(description, " "))
		}
		declaration, description = "", nil
	}
	for _, line := range usageSection(usage, "Options:") {
		expanded := strings.ReplaceAll(line, "\t", "    ")
		trimmed := strings.TrimSpace(expanded)
		if trimmed == "" {
			continue
		}
		// a declaration starts near the margin; deeper lines continue the
		// entry above, even when they start with an option name
		indent := len(expanded) - len(strings.TrimLeft(expanded, " "))
		if indent <= 8 && (strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "<")) {
			flush()
			names, text := splitOptionLine(trimmed)
			for _, name := range optionPattern.FindAllString(optionValuePattern.ReplaceAllString(names, ""), -1) {
				if used[name] {
					declaration, description = names, []string{text}
				}
			}
			continue
		}
		if declaration != "" {
			description = append(description, trimmed)
		}
	}
	flush()
	return b.String()
}

// writeOptionEntry lays out one option: the declaration, then its description
// from optionDescriptionColumn (on the next line when the declaration is
// wider), wrapped at cliHelpWidth.
func writeOptionEntry(b *strings.Builder, declaration string, description string) {
	pad := strings.Repeat(" ", optionDescriptionColumn)
	first := "    " + declaration
	if len(first)+2 <= optionDescriptionColumn {
		first += strings.Repeat(" ", optionDescriptionColumn-len(first)) + description
	} else {
		fmt.Fprintf(b, "%s\n", first)
		first = pad + description
	}
	for _, line := range wrapCliLine(strings.TrimRight(first, " "), pad) {
		fmt.Fprintf(b, "%s\n", line)
	}
}

// optionDescriptionColumn is where option descriptions start in help.
const optionDescriptionColumn = 37

// cliHelpWidth is the widest line help prints before wrapping.
const cliHelpWidth = 100

// splitOptionLine splits a reference Options line into its declaration and
// its description (separated by two or more spaces, or a tab).
func splitOptionLine(trimmed string) (string, string) {
	declaration, description, _ := strings.Cut(trimmed, "  ")
	return strings.TrimSpace(declaration), strings.TrimSpace(description)
}

// wrapCliLine breaks line at spaces so no piece is wider than cliHelpWidth,
// starting each continuation with indent.
func wrapCliLine(line string, indent string) []string {
	var out []string
	for cliHelpWidth < len(line) {
		cut := strings.LastIndex(line[:cliHelpWidth], " ")
		if cut <= len(indent) {
			break
		}
		out = append(out, strings.TrimRight(line[:cut], " "))
		line = indent + strings.TrimLeft(line[cut:], " ")
	}
	return append(out, line)
}

var optionPattern = regexp.MustCompile(`--?[A-Za-z][A-Za-z0-9_-]*|<[a-z0-9_]+>`)

var optionValuePattern = regexp.MustCompile(`=<[^>]*>`)

func usageSection(usage string, header string) []string {
	_, body, found := strings.Cut(usage, "\n"+header+"\n")
	if !found {
		return nil
	}
	if header == "Usage:" {
		body, _, _ = strings.Cut(body, "\nOptions:\n")
	}
	return strings.Split(body, "\n")
}

func usageOptionNames(usage string) map[string]bool {
	out := map[string]bool{"-h": true, "--help": true}
	for _, name := range optionPattern.FindAllString(usage, -1) {
		if strings.HasPrefix(name, "-") {
			out[name] = true
		}
	}
	return out
}

// usageValueOptionNames is the options a usage text writes with a value
// (`--name=<value>`), so the word after one typed bare is its value.
func usageValueOptionNames(usage string) map[string]bool {
	out := map[string]bool{}
	for _, match := range regexp.MustCompile(`(--?[A-Za-z][A-Za-z0-9_-]*)=<`).FindAllStringSubmatch(usage, -1) {
		out[match[1]] = true
	}
	return out
}

func isVerbosityArg(arg string) bool {
	return regexp.MustCompile(`^-v+$`).MatchString(arg)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

// closestWord returns the candidate within two edits of word (or that word
// abbreviates), or "" when none is that close.
func closestWord(word string, candidates []string) string {
	sort.Strings(candidates)
	best, bestDistance := "", 3
	for _, candidate := range candidates {
		distance := editDistance(word, candidate)
		if 3 <= len(word) && strings.HasPrefix(candidate, word) && distance > 1 {
			distance = 1
		}
		if distance < bestDistance {
			best, bestDistance = candidate, distance
		}
	}
	return best
}

func editDistance(a string, b string) int {
	previous := make([]int, len(b)+1)
	for j := range previous {
		previous[j] = j
	}
	for i := 1; i <= len(a); i++ {
		current := make([]int, len(b)+1)
		current[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			current[j] = min(previous[j]+1, current[j-1]+1, previous[j-1]+cost)
		}
		previous = current
	}
	return previous[len(b)]
}

// writeCliError prints "✗ message" to w, the mark in red on a color terminal.
func writeCliError(w io.Writer, message string) {
	mark := "✗"
	if cliColor(w) {
		mark = "\x1b[31m✗\x1b[0m"
	}
	fmt.Fprintf(w, "%s %s\n", mark, message)
}

func cliColor(w io.Writer) bool {
	return cliIsTerminal(w) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

func cliIsTerminal(w io.Writer) bool {
	file, ok := w.(*os.File)
	return ok && term.IsTerminal(int(file.Fd()))
}

// usageCommands returns the first word after the binary name on each docopt
// usage line.
func usageCommands(usage string, binary string) map[string]bool {
	line := regexp.MustCompile(`(?m)^\s*` + binary + ` ([a-z][a-z0-9_-]*)`)
	out := map[string]bool{}
	for _, match := range line.FindAllStringSubmatch(usage, -1) {
		out[match[1]] = true
	}
	return out
}
