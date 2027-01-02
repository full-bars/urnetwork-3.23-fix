package urnettools

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// setupDiscoverFn is Discover behind a seam for tests.
var setupDiscoverFn = Discover

// setupCommand is a command and its exact arguments, without shell expansion.
type setupCommand struct {
	name string
	args []string
}

func setupShellWord(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("_./:=-+", r))
	}) == -1 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func (c setupCommand) String() string {
	words := []string{setupShellWord(c.name)}
	for _, arg := range c.args {
		words = append(words, setupShellWord(arg))
	}
	return strings.Join(words, " ")
}

// executeExtenderSetupPlan prints and confirms the complete plan before running
// it. Linux setup has its own flow (extender_setup_linux_flow.go).
func executeExtenderSetupPlan(out io.Writer, plan []setupCommand, yes, dryRun bool, confirm func() (bool, error), run func(setupCommand) error) error {
	if len(plan) == 0 {
		return nil
	}
	for _, c := range plan {
		if c.name == "sysctl" && len(c.args) == 1 && c.args[0] == "net.inet.ip.portrange.reservedhigh=0" {
			fmt.Fprintln(out, "Warning: this removes privileged-port protection for all users on this host and persists it in /etc/sysctl.conf. Record the previous value first. To undo, remove the added assignment from /etc/sysctl.conf and restore the previous value with sysctl net.inet.ip.portrange.reservedhigh=<previous value>.")
			break
		}
	}
	fmt.Fprintln(out, "Commands to run:")
	for _, c := range plan {
		fmt.Fprintln(out, "  "+c.String())
	}
	if dryRun {
		return nil
	}
	if !yes {
		ok, err := confirm()
		if err != nil {
			return fmt.Errorf("confirmation required; use --yes for non-interactive setup: %w", err)
		}
		if !ok {
			return fmt.Errorf("extender setup cancelled; no commands executed")
		}
	}
	for _, c := range plan {
		if err := run(c); err != nil {
			return fmt.Errorf("%s: %w", c.String(), err)
		}
	}
	return nil
}

// ExtenderSetupOptions controls the behavior of `urnet-tools extender setup`.
type ExtenderSetupOptions struct {
	UDP53          bool
	Yes            bool
	Force          bool
	NonInteractive bool
	DryRun         bool
	Target         Target
	Stdout         io.Writer
	Stderr         io.Writer

	// Injectable dependencies for deterministic testing
	Platform    string
	PortChecker *PortChecker
	PlatformCfg PlatformConfigurer
	FirewallMgr *FirewallManager
	IsRoot      func() bool
	LookPath    func(string) (string, error)
	ConfirmFunc func() (bool, error)
	ElevateFunc func(args []string) error
	Argv        []string

	// Route is the Linux port 443 route. Empty means sysctl.
	Route string
}

// RunExtenderSetup resolves the target provider and then runs the platform's
// setup. Linux shows one summary, asks once and prints a result
// (runLinuxExtenderSetup). FreeBSD only prints commands. The other platforms
// check the ports and firewall, print the commands and ask before running them.
func RunExtenderSetup(opts ExtenderSetupOptions) error {
	out := opts.Stdout
	if out == nil {
		out = os.Stdout
	}
	errOut := opts.Stderr
	if errOut == nil {
		errOut = os.Stderr
	}

	platform := opts.Platform
	if platform == "" {
		platform = runtime.GOOS
	}
	if opts.UDP53 {
		if platform != "linux" {
			return fmt.Errorf("--udp53 is only supported by Linux sysctl setup")
		}
		if opts.Route != "" && opts.Route != "sysctl" {
			return fmt.Errorf("--udp53 requires --route=sysctl")
		}
	}
	if platform == "freebsd" {
		fmt.Fprintln(out, `FreeBSD extender setup is untested this release. No changes were made.
For a non-root provider, the following removes privileged-port protection for all users.
Run in the same root POSIX sh shell and save the previous value for undo:
  previous_reservedhigh=$(sysctl -n net.inet.ip.portrange.reservedhigh) && sysctl net.inet.ip.portrange.reservedhigh=0
Undo in the same shell:
  sysctl net.inet.ip.portrange.reservedhigh="$previous_reservedhigh"
These commands are temporary and do not change /etc/sysctl.conf. For a non-root
provider, status requires both the live value and persistence in /etc/sysctl.conf;
it can report not configured after the temporary change. If persistence is
wanted, manage and undo the assignment in that file yourself.
Manage your firewall manually: allow TCP 443 and optionally UDP 443 and UDP 4053.
UDP 53 is optional and user-managed. Applying and undoing pf or ipfw rules is
ruleset-specific; use the procedures for your existing policy.`)
		return nil
	}

	checker := opts.PortChecker
	if checker == nil {
		checker = DefaultPortChecker(platform)
	}

	platformCfg := opts.PlatformCfg
	if platformCfg == nil {
		platformCfg = NewSystemPlatformConfigurer(platform)
	}

	fwMgr := opts.FirewallMgr
	if fwMgr == nil {
		fwMgr = DefaultFirewallManager(platform)
	}

	isRootFn := opts.IsRoot
	if isRootFn == nil {
		isRootFn = isPrivileged
	}
	opts.IsRoot = isRootFn

	lookPathFn := opts.LookPath
	if lookPathFn == nil {
		lookPathFn = exec.LookPath
	}

	// Re-resolve the exact inspected set under sudo, never the original no-target
	// argv: root can discover providers the caller could not inspect.
	discovered := setupDiscoverFn()
	targets, err := setupTargets(discovered, opts.Target)
	if err != nil {
		return fmt.Errorf("resolving target provider: %w", err)
	}
	if isRootFn() && os.Getenv(urnetExtenderSetupTargetEnv) != "" {
		if got := setupTargetIdentity(targets); got != os.Getenv(urnetExtenderSetupTargetEnv) {
			return fmt.Errorf("elevated extender setup target changed after discovery; refusing to configure any provider (expected %s, resolved %s)", os.Getenv(urnetExtenderSetupTargetEnv), got)
		}
	}

	if platform == "linux" {
		return runLinuxExtenderSetup(linuxSetupRun{
			opts: opts, out: out, errOut: errOut, checker: checker, cfg: platformCfg,
			fwMgr: fwMgr, isRoot: isRootFn, lookPath: lookPathFn,
			discovered: discovered, targets: targets,
		})
	}

	fmt.Fprintln(out, "UDP 53 is optional. Manage firewall access separately.")

	// STEP 1: Check ports first (read-only)
	ports, err := checker.CheckPorts()
	if err != nil {
		return fmt.Errorf("checking port occupancy: %w", err)
	}

	// TCP 443 busy check: stop, name process, change nothing, exit non-zero. Never kill anything.
	holderHidden := false
	if ports.TCP443.Held {
		isTargetHolder := checker.ownedByTarget(ports.TCP443, targets)
		// `lsof` hides sockets owned by other users from an unprivileged
		// caller. Defer the verdict to the elevated re-run.
		holderHidden = !isRootFn() && ports.TCP443.Process == "" && ports.TCP443.PID == 0
		if holderHidden {
			fmt.Fprintf(errOut, "warn: TCP 443 is held by a process this user cannot see; re-checking after elevation\n")
		}
		if !isTargetHolder && !holderHidden {
			proc := holderName(ports.TCP443)
			return fmt.Errorf("port TCP 443 is held by %s; extender role cannot run without it; please stop or reconfigure %s to free TCP 443", proc, proc)
		}
	}

	// UDP busy: warn and continue. A running target holding its own ports is
	// the extender itself, and a holder this user cannot see may be it too.
	others := ports
	for _, h := range []*PortHolder{&others.UDP443, &others.UDP4053} {
		switch {
		case !h.Held:
		case checker.ownedByTarget(*h, targets):
			h.Held = false
		case !isRootFn() && h.Process == "" && h.PID == 0:
			fmt.Fprintf(errOut, "warn: UDP %d is held by a process this user cannot see (it may be this provider)\n", h.Port)
			h.Held = false
		}
	}
	for _, w := range others.UDPWarnings() {
		fmt.Fprintf(errOut, "warn: %s\n", w)
	}

	route := strings.ToLower(strings.TrimSpace(opts.Route))

	// STEP 2: Detect platform requirement and firewall state (read-only)
	configured := true
	var descs []string
	var needPlatformTargets []Provider
	for _, p := range targets {
		ok, desc, err := platformCfg.CheckRequirement(p.Binary, p.User)
		if err != nil {
			return fmt.Errorf("checking platform requirement: %w", err)
		}
		if !ok {
			configured = false
			needPlatformTargets = append(needPlatformTargets, p)
		}
		descs = append(descs, desc)
	}
	desc := strings.Join(descs, "; ")

	fwStatus := fwMgr.Detect()
	fwConfigured := fwStatus.PortsOpen || (!fwStatus.Active && (fwStatus.Kind == FirewallNone || fwStatus.Kind == FirewallUnknown))

	if fwStatus.Kind == FirewallUnknown && !opts.DryRun {
		fmt.Fprintf(errOut, "warn: %s\n", fwStatus.Message)
	}

	// Check if already configured on host
	if configured && fwConfigured && !holderHidden && route != "skip" {
		if !opts.DryRun {
			for _, p := range targets {
				if err := reportExtenderBind(out, platformCfg, p, ports.TCP443.Held); err != nil {
					return err
				}
			}
		}
		fmt.Fprintf(out, "extender: already configured (%s)\n", desc)
		return nil
	}

	// STEP 3: Build the exact command plan and explain which ports and why
	if route == "skip" {
		needPlatformTargets = nil
		fmt.Fprintln(out, "extender: port 443 binding setup skipped")
	}
	var plan []setupCommand
	seenCmd := map[string]bool{}
	addCmd := func(c setupCommand) {
		key := c.String()
		if !seenCmd[key] {
			seenCmd[key] = true
			plan = append(plan, c)
		}
	}
	for _, p := range needPlatformTargets {
		if planner, ok := platformCfg.(platformPlanner); ok {
			cmds, err := planner.PlanRequirement(p.Binary, p.User)
			if err != nil {
				return fmt.Errorf("planning platform requirement: %w", err)
			}
			for _, c := range cmds {
				addCmd(c)
			}
		} else {
			for _, c := range fallbackPlatformPlan(platform, p, route) {
				addCmd(c)
			}
		}
	}
	for _, c := range fwMgr.Plan(fwStatus) {
		addCmd(c)
	}

	fmt.Fprintln(out, "Extender ports: tcp 443 (required: TLS carrier), udp 443 (optional: QUIC carrier), udp 4053 (optional: DNS carrier)")

	// STEP 4: Privilege check
	if !isRootFn() {
		if len(plan) > 0 {
			_ = executeExtenderSetupPlan(out, plan, false, true, nil, func(setupCommand) error { return nil })
		}
		if opts.DryRun {
			fmt.Fprintf(out, "[dry-run] would apply platform requirement on %s\n", platform)
			fmt.Fprintf(out, "[dry-run] would configure firewall (%s)\n", fwStatus.Kind)
			return nil
		}

		if platform == "windows" {
			cmd := formatSetupPowerShellCommand(opts)
			fmt.Fprintf(errOut, "extender setup requires Administrator privileges. Re-run from an elevated PowerShell terminal (Run as administrator):\n  %s\n", cmd)
			return fmt.Errorf("extender setup requires Administrator privileges; run from an elevated terminal: %s", cmd)
		}
		args, bindErr := setupBoundArgs(opts, discovered, targets)
		if bindErr != nil {
			inventory := setupCommand{name: "sudo", args: []string{resolvedExecutablePath(), "providers", "--all"}}.String()
			return fmt.Errorf("cannot safely elevate extender setup: %w; inspect providers with: %s; then run an explicit --unit or --state-dir setup command", bindErr, inventory)
		}
		opts.Argv = args
		exactCommand := formatSetupSudoCommand(opts, setupTargetIdentity(targets))
		_, sudoErr := lookPathFn("sudo")
		sudoAvailable := sudoErr == nil

		if opts.NonInteractive || !stdinIsInteractive() || !sudoAvailable {
			fmt.Fprintf(errOut, "extender setup requires root privileges. Run:\n  %s\n", exactCommand)
			return fmt.Errorf("extender setup requires root privileges; run: %s", exactCommand)
		}

		if !opts.Yes && !opts.Force {
			fmt.Fprintf(errOut, "Extender setup requires privileged access to configure port binding and firewall rules.\n")
			ans, err := confirmStdinRead("Re-run under sudo now? [y/N] ")
			if err != nil || (strings.ToLower(strings.TrimSpace(ans)) != "y" && strings.ToLower(strings.TrimSpace(ans)) != "yes") {
				fmt.Fprintf(errOut, "Declined. You can run the setup command manually:\n  %s\n", exactCommand)
				return fmt.Errorf("declined privilege elevation; run manually: %s", exactCommand)
			}
		}

		elevateFn := opts.ElevateFunc
		if elevateFn == nil {
			elevateFn = func(args []string) error { return elevateExtenderSetup(args, setupTargetIdentity(targets)) }
		}
		return elevateFn(args)
	}

	// STEP 5: Dry-run or print-and-ask confirmation gate before mutating anything
	if opts.DryRun {
		if len(plan) > 0 {
			_ = executeExtenderSetupPlan(out, plan, false, true, nil, func(setupCommand) error { return nil })
		}
		fmt.Fprintf(out, "[dry-run] would apply platform requirement on %s\n", platform)
		fmt.Fprintf(out, "[dry-run] would configure firewall (%s)\n", fwStatus.Kind)
		return nil
	}

	if len(plan) > 0 {
		confirmFn := opts.ConfirmFunc
		if confirmFn == nil {
			confirmFn = func() (bool, error) {
				if opts.NonInteractive || !stdinIsInteractive() {
					return false, fmt.Errorf("stdin is not a terminal; pass --yes (or -y) to confirm non-interactive setup")
				}
				ans, err := confirmStdinRead("Execute these commands? [y/N]: ")
				if err != nil {
					return false, err
				}
				trimmed := strings.ToLower(strings.TrimSpace(ans))
				return trimmed == "yes" || trimmed == "y", nil
			}
		}
		if err := executeExtenderSetupPlan(out, plan, opts.Yes || opts.Force, false, confirmFn, func(setupCommand) error { return nil }); err != nil {
			return err
		}
	}

	// STEP 6: Apply platform requirement and firewall rules
	for _, p := range needPlatformTargets {
		applied, applyDesc, err := platformCfg.ApplyRequirement(p.Binary, p.User)
		if err != nil {
			return fmt.Errorf("applying platform requirement: %w", err)
		}
		if applied {
			fmt.Fprintf(out, "extender: %s\n", applyDesc)
		}
	}

	firewallUnverified := false
	fwApplied, err := fwMgr.Apply(fwStatus)
	if err != nil {
		return fmt.Errorf("firewall configuration failed: %w", err)
	} else if fwApplied {
		fmt.Fprintf(out, "extender: firewall rules added (%s)\n", fwStatus.Kind)
	} else if !fwStatus.PortsOpen && len(fwStatus.SuggestedRules) > 0 {
		fmt.Fprintf(out, "extender: no automated firewall modification for %s; add these rules manually:\n", fwStatus.Kind)
		for _, r := range fwStatus.SuggestedRules {
			fmt.Fprintf(out, "  %s\n", r)
		}
		firewallUnverified = true
	}

	// STEP 7: Verify with live bind probe when available
	for _, p := range targets {
		if err := reportExtenderBind(out, platformCfg, p, ports.TCP443.Held); err != nil {
			return err
		}
	}

	if firewallUnverified {
		fmt.Fprintf(out, "extender: setup complete, firewall NOT verified (%s); confirm inbound TCP 443, UDP 443, UDP 4053 are allowed\n", fwStatus.Kind)
		return nil
	}
	fmt.Fprintf(out, "extender: setup complete\n")
	return nil
}

func fallbackPlatformPlan(platform string, p Provider, route string) []setupCommand {
	switch platform {
	case "linux":
		if p.User == "root" || route == "skip" {
			return nil
		}
		if route == "sysctl" {
			return []setupCommand{
				{name: "sh", args: []string{"-c", "echo net.ipv4.ip_unprivileged_port_start=443 > " + extenderSysctlDropin}},
				{name: "sysctl", args: []string{"--system"}},
			}
		}
		bin := p.Binary
		if bin == "" {
			bin = "/usr/local/bin/urnetwork"
		}
		return []setupCommand{{name: "setcap", args: []string{"cap_net_bind_service=+ep", bin}}}
	case "freebsd":
		if p.User == "root" {
			return nil
		}
		return []setupCommand{{name: "sysctl", args: []string{"net.inet.ip.portrange.reservedhigh=0"}}}
	case "windows":
		return []setupCommand{
			{name: "netsh", args: []string{"advfirewall", "firewall", "add", "rule", "name=URnetwork Extender", "dir=in", "action=allow", "protocol=TCP", "localport=443"}},
			{name: "netsh", args: []string{"advfirewall", "firewall", "add", "rule", "name=URnetwork Extender UDP", "dir=in", "action=allow", "protocol=UDP", "localport=443,4053"}},
		}
	default:
		return nil
	}
}

func reportExtenderBind(out io.Writer, cfg PlatformConfigurer, p Provider, occupied bool) error {
	if occupied {
		fmt.Fprintln(out, "extender: TCP 443 bind unverified (port already held)")
		return nil
	}
	ok, err := cfg.VerifyBind(p.Binary, p.User)
	if err != nil {
		return fmt.Errorf("bind verification failed on TCP 443: %w", err)
	}
	if !ok {
		fmt.Fprintln(out, "extender: TCP 443 bind unverified (provider context unavailable)")
		return nil
	}
	fmt.Fprintln(out, "extender: verified TCP 443 listener as provider user")
	warnUnitNoNewPrivileges(out, cfg, p)
	return nil
}

// warnUnitNoNewPrivileges says so when the bind probe above cannot speak for
// the service: the probe ran outside the unit, and a unit with
// NoNewPrivileges makes the kernel ignore the file capability setup granted.
// Only a provider running as a non-root user depends on that capability.
func warnUnitNoNewPrivileges(out io.Writer, cfg PlatformConfigurer, p Provider) {
	if p.Unit == "" || p.User == "" || p.User == "root" {
		return
	}
	c, ok := cfg.(unitNoNewPrivileges)
	if !ok {
		return
	}
	if nnp, err := c.UnitNoNewPrivileges(p.Unit); err == nil && nnp {
		fmt.Fprintf(out, "warn: %s sets NoNewPrivileges, so the service will not receive the file capability that was just verified outside it; "+
			"TCP 443 may still fail to bind. Add AmbientCapabilities=CAP_NET_BIND_SERVICE to the unit (it works with NoNewPrivileges), or drop NoNewPrivileges\n", p.Unit)
	}
}

func setupManualArgs(opts ExtenderSetupOptions) []string {
	if len(opts.Argv) == 0 {
		base := []string{"extender", "setup"}
		if opts.Route != "" {
			base = append(base, "--route="+opts.Route)
		}
		return base
	}
	base := append([]string{}, opts.Argv...)
	if opts.Route != "" {
		hasRoute := false
		for _, a := range base {
			if strings.HasPrefix(a, "--route") {
				hasRoute = true
				break
			}
		}
		if !hasRoute {
			base = append(base, "--route="+opts.Route)
		}
	}
	return base
}

// formatSetupSudoCommand is the exact command to run by hand. A non-empty
// target pins the provider identity the parent resolved, exactly as the
// automatic elevation does, so root refuses a same-named provider owned by
// another user instead of configuring its binary.
func formatSetupSudoCommand(opts ExtenderSetupOptions, target string) string {
	args := setupManualArgs(opts)
	if target == "" {
		return setupCommand{name: "sudo", args: append([]string{resolvedExecutablePath()}, args...)}.String()
	}
	return setupCommand{name: "sudo", args: setupElevatedArgv(args, target, false)}.String()
}

// setupElevatedArgv is the argument list after sudo. The identity travels as an
// environment assignment run through env, which works under any sudoers
// env_reset policy. marker also sets the elevated-child flag for the
// automatic path; a hand-run root shell does not need it.
func setupElevatedArgv(args []string, target string, marker bool) []string {
	argv := []string{"--", "/usr/bin/env"}
	if marker {
		argv = append(argv, urnetElevatedEnv+"=1")
	}
	argv = append(argv, urnetExtenderSetupTargetEnv+"="+target, resolvedExecutablePath())
	return append(argv, args...)
}

func formatSetupPowerShellCommand(opts ExtenderSetupOptions) string {
	quote := func(s string) string {
		if setupShellWord(s) == s {
			return s
		}
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	words := []string{"&", quote(resolvedExecutablePath())}
	for _, arg := range setupManualArgs(opts) {
		words = append(words, quote(arg))
	}
	return strings.Join(words, " ")
}

const urnetExtenderSetupTargetEnv = "URNET_TOOLS_EXTENDER_SETUP_TARGET"

// Only stable, action-relevant fields are compared; newly readable JWT claims
// under sudo cannot make a valid target appear different.
func setupTargetIdentity(providers []Provider) string {
	type identity struct{ Unit, StateDir, User, Binary string }
	values := make([]identity, 0, len(providers))
	for _, p := range providers {
		values = append(values, identity{p.Unit, p.StateDir, p.User, p.Binary})
	}
	encoded, _ := json.Marshal(values)
	return string(encoded)
}

func setupBoundArgs(opts ExtenderSetupOptions, discovered, selected []Provider) ([]string, error) {
	if len(selected) != 1 {
		return nil, fmt.Errorf("resolved %d providers; setup accepts one exact selector per run", len(selected))
	}
	p := selected[0]
	var flag, value string
	for _, candidate := range []struct{ flag, value string }{{"--unit", p.Unit}, {"--state-dir", p.StateDir}} {
		if candidate.value == "" {
			continue
		}
		matches := 0
		for _, other := range discovered {
			if (candidate.flag == "--unit" && other.Unit == candidate.value) || (candidate.flag == "--state-dir" && other.StateDir == candidate.value) {
				matches++
			}
		}
		if matches == 1 {
			flag, value = candidate.flag, candidate.value
			break
		}
	}
	if flag == "" {
		return nil, fmt.Errorf("resolved provider has no unique --unit or --state-dir")
	}
	args := setupManualArgs(opts)
	// A user/network/default selector was already resolved here; retaining it
	// beside the bound selector would either conflict or change the selection.
	var clean []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		removed := false
		for _, targetFlag := range []string{"--unit", "--user", "--network", "--network-id", "--state-dir", "--pid"} {
			if a == targetFlag {
				i++
				removed = true
				break
			}
			if strings.HasPrefix(a, targetFlag+"=") {
				removed = true
				break
			}
		}
		if !removed {
			clean = append(clean, a)
		}
	}
	return append(clean, flag, value), nil
}

// The marker is supplied only to the sudo child; the parent process's
// environment is never changed (other commands may run concurrently).
func elevateExtenderSetup(args []string, target string) error {
	sudo, err := exec.LookPath("sudo")
	if err != nil {
		return fmt.Errorf("sudo unavailable; run: %s", setupCommand{name: "sudo", args: setupElevatedArgv(args, target, false)}.String())
	}
	cmd := exec.Command(sudo, setupElevatedArgv(args, target, true)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("elevated extender setup failed: %w", err)
	}
	return nil
}

// setupTargets lists the providers setup configures: the explicit target when
// one is set (a resolution failure is an error, never a silent fallback), else
// the sole/sole-accessible/default provider, else every discovered provider
// once per distinct binary and user, else one anonymous provider whose binary
// is looked up in the usual install locations.
func setupTargets(providers []Provider, t Target) ([]Provider, error) {
	var out []Provider
	switch {
	case t != (Target{}):
		p, _, err := selectTargetOrSoleAccessible(providers, t, false)
		if err != nil {
			return nil, err
		}
		out = []Provider{p}
	case len(providers) == 0:
		out = []Provider{{}}
	default:
		if p, _, err := selectTargetOrSoleAccessible(providers, t, false); err == nil {
			out = []Provider{p}
		} else {
			seen := map[string]bool{}
			for _, p := range providers {
				bin := p.Binary
				if bin == "" {
					bin = findProviderBinary(p)
				}
				key := bin + "\x00" + p.User
				if seen[key] {
					continue
				}
				seen[key] = true
				out = append(out, p)
			}
		}
	}
	for i := range out {
		if out[i].Binary == "" {
			out[i].Binary = findProviderBinary(out[i])
		}
	}
	return out, nil
}

func findProviderBinary(p Provider) string {
	if p.Binary != "" {
		return p.Binary
	}
	candidates := []string{
		"/usr/local/bin/urnetwork",
		"/usr/bin/urnetwork",
		"/usr/local/bin/provider",
		"/usr/bin/provider",
		"/usr/local/libexec/urnetwork-provider/bin/urnetwork",
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".local", "share", "urnetwork-provider", "bin", "urnetwork"),
			filepath.Join(home, ".local", "bin", "urnetwork"),
			filepath.Join(home, ".urnetwork", "urnetwork"),
		)
	}
	if p.User != "" && p.User != "root" {
		candidates = append(candidates,
			filepath.Join("/home", p.User, ".local", "share", "urnetwork-provider", "bin", "urnetwork"),
			filepath.Join("/home", p.User, ".local", "bin", "urnetwork"),
			filepath.Join("/home", p.User, ".urnetwork", "urnetwork"),
		)
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	for _, name := range []string{"urnetwork", "provider"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}

// heldByTarget reports whether a running target provider holds the port.
func heldByTarget(h PortHolder, targets []Provider) bool {
	for _, p := range targets {
		if !p.Running {
			continue
		}
		if p.PID > 0 && h.PID == p.PID {
			return true
		}
		if p.Binary != "" && filepath.Base(p.Binary) == h.Process {
			return true
		}
	}
	return false
}
