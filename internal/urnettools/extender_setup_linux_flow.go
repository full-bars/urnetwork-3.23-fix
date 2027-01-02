package urnettools

// The Linux side of `urnet-tools extender setup`: one summary, one question,
// one result. It is not build-tagged so that its tests run everywhere.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// linuxSetupRun carries what RunExtenderSetup resolved before the platform split.
type linuxSetupRun struct {
	opts        ExtenderSetupOptions
	out, errOut io.Writer
	checker     *PortChecker
	cfg         PlatformConfigurer
	fwMgr       *FirewallManager
	isRoot      func() bool
	lookPath    func(string) (string, error)
	discovered  []Provider
	targets     []Provider
}

// linuxSetupPlan is everything one run would change. It is built without
// changing anything.
type linuxSetupPlan struct {
	route string
	// platformCommands is planned before anything is asked, so a refusal stops
	// setup while the host is untouched.
	platformCommands []setupCommand
	needPlatform     []Provider
	removeCaps       []string // binaries that carry only the bind capability
	notes            []string // things setup leaves alone, said once
	fwStatus         FirewallStatus
	fwCommands       []setupCommand
	recovery         string
	configuredFor    string
}

func (p linuxSetupPlan) changes() bool {
	return len(p.needPlatform) > 0 || len(p.removeCaps) > 0 || len(p.fwCommands) > 0
}

// manualFirewall reports an active firewall that setup cannot change itself.
func (p linuxSetupPlan) manualFirewall() bool {
	return p.fwStatus.Active && !p.fwStatus.PortsOpen && len(p.fwCommands) == 0
}

const bindCapabilityOnly = " cap_net_bind_service=ep"

func runLinuxExtenderSetup(r linuxSetupRun) error {
	opts := r.opts

	// The sysctl route needs no question: it survives updates and keeps the
	// process readable. The other routes are reachable with --route.
	route := strings.ToLower(strings.TrimSpace(opts.Route))
	needsRoute := opts.UDP53
	for _, p := range r.targets {
		needsRoute = needsRoute || p.User != "root"
	}
	if needsRoute {
		switch route {
		case "":
			route = "sysctl"
		case "sysctl", "capability", "skip":
		default:
			return fmt.Errorf("invalid route %q (must be sysctl, capability, or skip)", route)
		}
		opts.Route = route
		if sp, ok := r.cfg.(*SystemPlatformConfigurer); ok {
			sp.Route = route
			if opts.UDP53 {
				sp.SysctlPort = 53
			}
		} else if opts.UDP53 {
			return fmt.Errorf("--udp53 requires the system sysctl configurer")
		}
		r.opts = opts
	}

	ports, err := r.checker.CheckPorts()
	if err != nil {
		return fmt.Errorf("checking port occupancy: %w", err)
	}
	// `ss -p` hides other users' sockets from an unprivileged caller, so an
	// unnamed holder is judged by the elevated run.
	holderHidden := false
	if h := ports.TCP443; h.Held && !r.checker.ownedByTarget(h, r.targets) {
		holderHidden = !r.isRoot() && h.Process == "" && h.PID == 0
		if !holderHidden {
			proc := holderName(h)
			return fmt.Errorf("port TCP 443 is held by %s; extender role cannot run without it; please stop or reconfigure %s to free TCP 443, then run setup again. Nothing was changed", proc, proc)
		}
	}

	plan, err := buildLinuxSetupPlan(r, route)
	if err != nil {
		return err
	}

	if !r.isRoot() {
		if opts.DryRun {
			printSetupSummary(r, plan)
			printSetupCommands(r, plan)
			return nil
		}
		if !plan.changes() && !holderHidden && !plan.fwStatus.Unreadable {
			return finishLinuxSetup(r, plan)
		}
		return elevateLinuxSetup(r)
	}

	if opts.DryRun {
		printSetupSummary(r, plan)
		printSetupCommands(r, plan)
		return nil
	}

	if !plan.changes() {
		return finishLinuxSetup(r, plan)
	}
	printSetupSummary(r, plan)
	if err := confirmLinuxSetup(r); err != nil {
		return err
	}
	if err := applyLinuxSetup(r, plan); err != nil {
		return err
	}
	return finishLinuxSetup(r, plan)
}

func buildLinuxSetupPlan(r linuxSetupRun, route string) (linuxSetupPlan, error) {
	plan := linuxSetupPlan{route: route}
	var descs []string
	for _, p := range r.targets {
		if route == "skip" {
			break
		}
		ok, desc, err := r.cfg.CheckRequirement(p.Binary, requirementUser(p, r.opts.UDP53))
		if err != nil {
			return plan, fmt.Errorf("checking platform requirement: %w", err)
		}
		if !ok {
			plan.needPlatform = append(plan.needPlatform, p)
		}
		descs = append(descs, desc)
	}
	plan.configuredFor = strings.Join(descs, "; ")

	for _, p := range plan.needPlatform {
		if planner, ok := r.cfg.(platformPlanner); ok {
			commands, err := planner.PlanRequirement(p.Binary, requirementUser(p, r.opts.UDP53))
			if err != nil {
				return plan, fmt.Errorf("planning platform requirement: %w", err)
			}
			plan.platformCommands = append(plan.platformCommands, commands...)
		} else {
			plan.platformCommands = append(plan.platformCommands, fallbackPlatformPlan("linux", p, route)...)
		}
	}

	if route == "sysctl" {
		planCapabilityRemoval(r, &plan)
		if len(plan.needPlatform) > 0 {
			sp, ok := r.cfg.(*SystemPlatformConfigurer)
			if !ok {
				sp = &SystemPlatformConfigurer{ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist }}
			}
			recovery, err := sp.sysctlRecovery() // snapshot before any write
			if err != nil {
				return plan, fmt.Errorf("planning sysctl recovery: %w", err)
			}
			plan.recovery = recovery
			sp.SysctlUndo = recovery
		}
	}

	plan.fwStatus = r.fwMgr.Detect()
	plan.fwCommands = r.fwMgr.Plan(plan.fwStatus)
	return plan, nil
}

func requirementUser(p Provider, udp53 bool) string {
	if udp53 && p.User == "root" {
		return "non-root"
	}
	return p.User
}

// planCapabilityRemoval finds file capabilities left by an earlier setup. Only
// the one capability this tool sets is removed: `setcap -r` drops them all.
func planCapabilityRemoval(r linuxSetupRun, plan *linuxSetupPlan) {
	sp, ok := r.cfg.(*SystemPlatformConfigurer)
	if !ok || sp.ExecCmd == nil {
		return
	}
	seen := map[string]bool{}
	for _, p := range r.targets {
		if p.Binary == "" || seen[p.Binary] {
			continue
		}
		seen[p.Binary] = true
		caps, err := sp.ExecCmd("getcap", p.Binary)
		if err != nil {
			plan.notes = append(plan.notes, fmt.Sprintf("Could not read the special permissions of %s (%v), so they are left as they are.", p.Binary, err))
			continue
		}
		if !linuxHasBindCapability(p.Binary, string(caps)) {
			continue
		}
		if strings.TrimSpace(string(caps)) != p.Binary+bindCapabilityOnly {
			plan.notes = append(plan.notes, fmt.Sprintf("%s has other file capabilities too (%s), so setup leaves all of them in place. Manage them with getcap and setcap.", p.Binary, strings.TrimSpace(strings.TrimPrefix(string(caps), p.Binary))))
			continue
		}
		plan.removeCaps = append(plan.removeCaps, p.Binary)
	}
}

func removeBindCapability(sp *SystemPlatformConfigurer, binary string) error {
	cmd := setupCommand{name: "sudo", args: []string{"setcap", "-r", binary}}.String()
	if sp.Lstat != nil {
		info, err := sp.Lstat(binary)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("refusing capability removal on non-regular binary %s; inspect it and run %s", binary, cmd)
		}
	}
	// re-read: the set may have changed since the summary was shown
	current, err := sp.ExecCmd("getcap", binary)
	if err != nil || strings.TrimSpace(string(current)) != binary+bindCapabilityOnly {
		return fmt.Errorf("file capabilities changed or cannot be read on %s; inspect with getcap -n %s before removing anything", binary, setupShellWord(binary))
	}
	if result, err := sp.ExecCmd("setcap", "-r", binary); err != nil {
		return fmt.Errorf("%s failed: %s: %w", cmd, strings.TrimSpace(string(result)), err)
	}
	return nil
}

// firewallPortList names the extender ports the planned commands open.
func firewallPortList(commands []setupCommand) string {
	var text strings.Builder
	for _, c := range commands {
		text.WriteString(c.String() + "\n")
	}
	var ports []string
	for _, p := range []struct{ rule, name string }{{"443/tcp", "tcp 443"}, {"443/udp", "udp 443"}, {"4053/udp", "udp 4053"}} {
		if strings.Contains(text.String(), p.rule) {
			ports = append(ports, p.name)
		}
	}
	return strings.Join(ports, ", ")
}

func printSetupSummary(r linuxSetupRun, plan linuxSetupPlan) {
	out := r.out
	if r.opts.DryRun {
		fmt.Fprintln(out, "Dry run: nothing will be changed.")
	}
	if !plan.changes() {
		fmt.Fprintln(out, "Extender setup has nothing to change.")
	} else {
		fmt.Fprintln(out, "Extender setup will:")
	}
	if len(plan.needPlatform) > 0 {
		switch {
		case plan.route == "capability":
			for _, p := range plan.needPlatform {
				binary := p.Binary
				if binary == "" {
					binary = "the provider program"
				}
				fmt.Fprintf(out, "  - give %s permission to use port 443. You must run setup again after every update.\n", binary)
			}
		case r.opts.UDP53:
			current := "unknown"
			if sp, ok := r.cfg.(*SystemPlatformConfigurer); ok && sp.ReadFile != nil {
				if b, err := sp.ReadFile(extenderSysctlPortStartPath); err == nil {
					current = strings.TrimSpace(string(b))
				}
			}
			fmt.Fprintf(out, "  - lower the first port that normal programs may open (net.ipv4.ip_unprivileged_port_start changes from %s to 53).\n", current)
			fmt.Fprintln(out, "    Trade-off: Any local user can bind ports 53 to 1023.")
		default:
			fmt.Fprintln(out, "  - let normal programs open port 443 and above (net.ipv4.ip_unprivileged_port_start=443).")
			fmt.Fprintln(out, "    Trade-off: other users on this computer can then open those ports too.")
		}
		if plan.recovery != "" {
			fmt.Fprintf(out, "    To undo: %s\n", plan.recovery)
		}
	}
	for _, binary := range plan.removeCaps {
		fmt.Fprintf(out, "  - remove the old special permission on %s, which is no longer needed.\n", binary)
	}
	if len(plan.fwCommands) > 0 {
		fmt.Fprintf(out, "  - open %s in the %s firewall.\n", firewallPortList(plan.fwCommands), plan.fwStatus.Kind)
		if r.opts.DryRun && !r.isRoot() {
			fmt.Fprintln(out, "    The firewall cannot be read without root, so some of these may be open already.")
		}
	}
	if r.opts.DryRun && !r.isRoot() && plan.fwStatus.Unreadable {
		fmt.Fprintln(out, "The firewall cannot be read without root, so its rules are not checked.")
	}
	for _, note := range plan.notes {
		fmt.Fprintln(out, note)
	}
}

// printSetupCommands lists the exact commands, for --dry-run only.
func printSetupCommands(r linuxSetupRun, plan linuxSetupPlan) {
	var commands []setupCommand
	seen := map[string]bool{}
	add := func(c ...setupCommand) {
		for _, one := range c {
			if !seen[one.String()] {
				seen[one.String()] = true
				commands = append(commands, one)
			}
		}
	}
	add(plan.platformCommands...)
	for _, binary := range plan.removeCaps {
		add(setupCommand{name: "setcap", args: []string{"-r", binary}})
	}
	add(plan.fwCommands...)
	if len(commands) == 0 {
		return
	}
	fmt.Fprintln(r.out, "Commands it would run:")
	for _, c := range commands {
		fmt.Fprintln(r.out, "  "+c.String())
	}
}

func elevateLinuxSetup(r linuxSetupRun) error {
	opts := r.opts
	args, err := setupBoundArgs(opts, r.discovered, r.targets)
	if err != nil {
		inventory := setupCommand{name: "sudo", args: []string{resolvedExecutablePath(), "providers", "--all"}}.String()
		return fmt.Errorf("cannot safely elevate extender setup: %w; inspect providers with: %s; then run an explicit --unit or --state-dir setup command", err, inventory)
	}
	identity := setupTargetIdentity(r.targets)
	interactive := !opts.NonInteractive && stdinIsInteractive()
	_, sudoErr := r.lookPath("sudo")
	if !interactive || sudoErr != nil {
		// no approval is added: a hand run shows the changes and asks
		opts.Argv = args
		return fmt.Errorf("nothing was changed: extender setup requires root privileges; run: %s", formatSetupSudoCommand(opts, identity))
	}
	if !opts.Yes {
		fmt.Fprintln(r.errOut, "Setup needs administrator rights, so sudo may ask for your password. You will see the changes before they are made.")
	}
	elevate := opts.ElevateFunc
	if elevate == nil {
		elevate = func(args []string) error { return elevateExtenderSetup(args, identity) }
	}
	return elevate(args)
}

// confirmLinuxSetup asks the one question. Enter means yes, except for the
// wider --udp53 change, which needs the word.
func confirmLinuxSetup(r linuxSetupRun) error {
	opts := r.opts
	if opts.Yes || (opts.Force && !opts.UDP53) {
		return nil
	}
	confirm := opts.ConfirmFunc
	if confirm == nil {
		confirm = func() (bool, error) {
			if opts.NonInteractive || !stdinIsInteractive() {
				return false, fmt.Errorf("there is no terminal to ask on")
			}
			prompt := "Continue? [Y/n] "
			if opts.UDP53 {
				prompt = "Type yes to continue: "
			}
			answer, err := confirmStdinRead(prompt)
			if err != nil {
				return false, err
			}
			answer = strings.ToLower(strings.TrimSpace(answer))
			return answer == "yes" || (!opts.UDP53 && (answer == "y" || answer == "")), nil
		}
	}
	ok, err := confirm()
	if err != nil {
		manual := setupCommand{name: resolvedExecutablePath(), args: withYes(setupManualArgs(opts), opts.UDP53)}.String()
		return fmt.Errorf("nothing was changed: %w; to apply without a question, run: %s", err, manual)
	}
	if !ok {
		return fmt.Errorf("extender setup cancelled; nothing was changed")
	}
	return nil
}

func applyLinuxSetup(r linuxSetupRun, plan linuxSetupPlan) error {
	for _, p := range plan.needPlatform {
		if _, _, err := r.cfg.ApplyRequirement(p.Binary, requirementUser(p, r.opts.UDP53)); err != nil {
			return fmt.Errorf("applying platform requirement: %w", err)
		}
		// the sysctl setting is host-wide: a second write would back up our own file
		if plan.route == "sysctl" {
			break
		}
	}
	if sp, ok := r.cfg.(*SystemPlatformConfigurer); ok {
		for _, binary := range plan.removeCaps {
			if err := removeBindCapability(sp, binary); err != nil {
				return fmt.Errorf("the port setting is applied, but %w", err)
			}
		}
	}
	if len(plan.fwCommands) > 0 {
		if _, err := r.fwMgr.Apply(plan.fwStatus); err != nil {
			return fmt.Errorf("firewall configuration failed: %w", err)
		}
	}
	return nil
}

// ownedByTarget reports whether the holder of a port is this install's
// provider. The program path decides when it can be read, so a second install
// with the same file name does not count.
func (c *PortChecker) ownedByTarget(h PortHolder, targets []Provider) bool {
	for _, p := range targets {
		if p.Running && p.PID > 0 && h.PID == p.PID {
			return true
		}
	}
	if h.PID > 0 && c.ExePath != nil {
		if exe, err := c.ExePath(h.PID); err == nil {
			// an update replaces the file under the running process
			exe = strings.TrimSuffix(exe, " (deleted)")
			for _, p := range targets {
				if p.Binary == "" {
					continue
				}
				if exe == p.Binary {
					return true
				}
				if resolved, err := filepath.EvalSymlinks(p.Binary); err == nil && exe == resolved {
					return true
				}
			}
			return false
		}
	}
	return heldByTarget(h, targets)
}

func holderName(h PortHolder) string {
	switch {
	case h.Process != "" && h.PID > 0:
		return fmt.Sprintf("%s (PID %d)", h.Process, h.PID)
	case h.Process != "":
		return h.Process
	case h.PID > 0:
		return fmt.Sprintf("PID %d", h.PID)
	}
	return "another process"
}

// finishLinuxSetup prints what works now, what does not, and one next step. It
// reads the ports again: the provider retries on a timer and may have taken one
// while setup ran.
func finishLinuxSetup(r linuxSetupRun, plan linuxSetupPlan) error {
	out := r.out
	running := false
	for _, p := range r.targets {
		running = running || p.Running
	}
	if !plan.changes() {
		if plan.route == "skip" {
			fmt.Fprintln(out, "extender: port 443 binding setup skipped")
		} else {
			fmt.Fprintf(out, "extender: already configured (%s)\n", plan.configuredFor)
		}
		for _, note := range plan.notes {
			fmt.Fprintln(out, note)
		}
	} else if plan.route == "skip" {
		fmt.Fprintln(out, "extender: port 443 binding setup skipped")
	}

	ports, err := r.checker.CheckPorts()
	if err != nil {
		return fmt.Errorf("setup was applied, but the ports cannot be checked: %w", err)
	}

	type portRow struct {
		name   string
		holder PortHolder
	}
	rows := []portRow{{"tcp 443", ports.TCP443}, {"udp 443", ports.UDP443}, {"udp 4053", ports.UDP4053}}
	if r.opts.UDP53 {
		rows = append(rows, portRow{"udp 53", ports.UDP53})
	}
	fmt.Fprintln(out, "Result:")
	var blocked []string // programs to stop, by port
	var tcpFailure error
	waiting := false
	for _, port := range rows {
		holder := port.holder
		state := ""
		var warnings strings.Builder
		if port.name == "tcp 443" && !holder.Held && plan.route != "skip" {
			state, holder, err = probeTCP443(r, &warnings)
			if err != nil {
				return err
			}
		}
		switch {
		case holder.Held && r.checker.ownedByTarget(holder, r.targets):
			state = "working, in use by your provider"
		case holder.Held && !r.isRoot() && holder.Process == "" && holder.PID == 0:
			state = "in use by a program this user cannot see"
		case holder.Held:
			name := holderName(holder)
			state = fmt.Sprintf("NOT working, used by %s", name)
			if port.name == "udp 53" {
				// often the local resolver, which must keep running
				blocked = append(blocked, fmt.Sprintf("move %s off udp 53", name))
			} else {
				blocked = append(blocked, fmt.Sprintf("stop %s or move it off %s", name, port.name))
			}
			if port.name == "tcp 443" {
				tcpFailure = fmt.Errorf("port TCP 443 is held by %s; stop or reconfigure it, then run setup again", name)
			}
		case state == "":
			waiting = true
			if running {
				state = "free, your provider has not opened it yet"
			} else {
				state = "free, the provider is not running"
			}
		default:
			waiting = true
		}
		fmt.Fprintf(out, "  %-9s %s\n", port.name, state)
		fmt.Fprint(out, warnings.String())
	}

	status := plan.fwStatus
	switch {
	case plan.manualFirewall():
		fmt.Fprintf(out, "  firewall  NOT verified, %s must be changed by hand\n", status.Kind)
	case len(plan.fwCommands) > 0:
		fmt.Fprintf(out, "  firewall  %s rules added\n", status.Kind)
	case status.PortsOpen:
		fmt.Fprintf(out, "  firewall  %s allows the extender ports\n", status.Kind)
	default:
		fmt.Fprintln(out, "  firewall  none found. If you use one, allow tcp 443, udp 443 and udp 4053")
	}

	if r.opts.UDP53 {
		fmt.Fprintln(out, "  Setup adds no firewall rule for udp 53. If you use a firewall, allow it yourself.")
	}

	capabilityAdded := plan.route == "capability" && len(plan.needPlatform) > 0
	if len(plan.removeCaps) > 0 && running {
		fmt.Fprintln(out, "The running provider keeps the old permission until its next restart. Nothing was restarted, so no clients were dropped.")
	}

	switch {
	case len(blocked) > 0:
		fmt.Fprintf(out, "Next: %s, then run setup again.\n", strings.Join(blocked, "; "))
	case plan.manualFirewall():
		fmt.Fprintln(out, "Next: allow the ports in your firewall:")
		for _, rule := range status.SuggestedRules {
			fmt.Fprintf(out, "  %s\n", rule)
		}
		if len(status.SuggestedRules) == 0 {
			fmt.Fprintf(out, "  tcp 443, udp 443 and udp 4053 (%s)\n", status.Message)
		}
	case !running:
		fmt.Fprintln(out, "Next: start the provider with: urnet-tools start")
	case capabilityAdded:
		fmt.Fprintln(out, "Next: run \"urnet-tools restart\" so the provider gets the permission. Clients disconnect for a moment.")
	case waiting:
		fmt.Fprintln(out, "Next: wait about 5 minutes, then check with: urnet-tools extender status")
	default:
		fmt.Fprintln(out, "Next: nothing. Check any time with: urnet-tools extender status")
	}
	return tcpFailure
}

// probeTCP443 tests a free port as the provider user. A port that is taken
// between the port check and the test comes back as its holder, not as an error.
func probeTCP443(r linuxSetupRun, warnings io.Writer) (state string, holder PortHolder, err error) {
	for _, p := range r.targets {
		ok, verifyErr := r.cfg.VerifyBind(p.Binary, p.User)
		if verifyErr != nil {
			if strings.Contains(verifyErr.Error(), "address already in use") {
				ports, err := r.checker.CheckPorts()
				if err == nil && ports.TCP443.Held {
					return "", ports.TCP443, nil
				}
				return "busy during the test, free now", holder, nil
			}
			return "", holder, fmt.Errorf("bind verification failed on TCP 443: %w", verifyErr)
		}
		if !ok {
			return "free, could not test it as the provider user", holder, nil
		}
		// the warning is about the file capability, which sysctl does not use
		if r.opts.Route == "capability" {
			warnUnitNoNewPrivileges(warnings, r.cfg, p)
		}
	}
	return "ready, the provider user can open it", holder, nil
}

// withYes returns args with --yes added unless they already approve the change.
// --force does not approve --udp53.
func withYes(args []string, udp53 bool) []string {
	for _, a := range args {
		if a == "--yes" || a == "-y" || (!udp53 && (a == "--force" || a == "-f")) {
			return args
		}
	}
	return append(append([]string{}, args...), "--yes")
}
