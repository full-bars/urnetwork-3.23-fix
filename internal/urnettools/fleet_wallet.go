package urnettools

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/fleetdevice"
)

const (
	fleetBindingDirName   = "fleet-binding"
	fleetPayoutWalletFile = "payout-wallet.json"
	// The pin lock the provider holds while it commits a pin, signature or
	// resend from the payout wallet check. Wallet set and clear take the same
	// lock in the shared wallet directory so a change cannot land under a
	// decision already made from the old check.
	fleetPinLockFile          = "pin.lock"
	fleetWalletPinLockTimeout = 30 * time.Second
)

// Test seams for fleet wallet commands.
var (
	fleetWalletStdin      io.Reader = os.Stdin
	fleetWalletStdout     io.Writer = os.Stdout
	fleetWalletStderr     io.Writer = os.Stderr
	fleetWalletIsTerminal           = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) }
	fleetWalletReadHidden           = func() ([]byte, error) { return term.ReadPassword(int(os.Stdin.Fd())) }
	discoverForFleet                = Discover
)

func newFleetCmd() *cobra.Command {
	fleetCmd := &cobra.Command{
		Use:   "fleet",
		Short: "manage Top 200 auto-signing payout wallet checks",
		Long: "Manage the optional Top 200 auto-signing payout wallet check.\n" +
			"The wallet address is never passed as a command line argument or environment\n" +
			"variable and is never stored in readable form on disk or written to logs.\n" +
			"Only a salted hash is stored (mode 0600, owned by the provider user).",
		Example: "  urnet-tools fleet wallet status\n  urnet-tools fleet wallet set\n  urnet-tools fleet wallet check\n  urnet-tools fleet wallet clear",
	}
	walletCmd := &cobra.Command{
		Use:   "wallet",
		Short: "set, check, inspect, or clear the optional payout wallet check",
		Long: "Manage the optional payout wallet check for Top 200 auto-signing.\n" +
			"The address is read from a hidden terminal prompt or stdin so it never\n" +
			"appears in process listings, shell history, or service unit files.",
	}
	walletCmd.AddCommand(
		newFleetWalletSubCmd("status", "show payout wallet pin and check status",
			"Show whether an optional payout wallet check is configured and how many\n"+
				"devices have a pinned payout wallet. Never prints any wallet address.",
			"  urnet-tools fleet wallet status\n  urnet-tools fleet wallet status --state-dir ~/.urnetwork",
			cmdFleetWalletStatus),
		newFleetWalletSubCmd("set", "set the optional payout wallet check from prompt or stdin",
			"Read a Bittensor SS58 (prefix 42) or 32-byte 0x hex payout wallet address\n"+
				"from a hidden prompt or stdin, hash it with a random per-install salt, and\n"+
				"save only the salted hash to fleet-binding/payout-wallet.json (mode 0600).",
			"  urnet-tools fleet wallet set\n  printf '%s\\n' \"$ADDR\" | urnet-tools fleet wallet set",
			cmdFleetWalletSet),
		newFleetWalletSubCmd("check", "test whether a payout wallet address matches the check or pin",
			"Read a candidate payout wallet address from a hidden prompt or stdin and\n"+
				"test it in constant time against the configured check and every pinned\n"+
				"device state. Never prints any wallet address.",
			"  urnet-tools fleet wallet check\n  printf '%s\\n' \"$ADDR\" | urnet-tools fleet wallet check",
			cmdFleetWalletCheck),
		newFleetWalletSubCmd("clear", "remove the optional payout wallet check",
			"Remove fleet-binding/payout-wallet.json so auto-signing returns to its\n"+
				"default mode (pinning the first verified network consent).",
			"  urnet-tools fleet wallet clear",
			cmdFleetWalletClear),
	)
	fleetCmd.AddCommand(walletCmd)
	return fleetCmd
}

func newFleetWalletSubCmd(use, short, long, example string, fn func(args []string) error) *cobra.Command {
	return withHelp(&cobra.Command{
		Use:                use,
		Short:              short,
		Long:               long,
		DisableFlagParsing: true,
		Args:               cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return fn(args)
		},
	}, long, example)
}

func expandFleetStateDir(dir string) string {
	if strings.HasPrefix(dir, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, dir[2:])
		}
	}
	return dir
}

// operatorParentStateDir returns <base> when stateDir has the --all-operators
// child layout <base>/.urnetwork/operators/<domain>/.urnetwork, where <base>
// is the home holding the supervisor's .urnetwork state folder. The parent of
// operators/ must itself be a .urnetwork folder, so a normal install whose
// home sits under a folder named operators is not taken for an operator child.
func operatorParentStateDir(stateDir string) (string, bool) {
	cleaned := filepath.Clean(stateDir)
	if filepath.Base(cleaned) != ".urnetwork" {
		return "", false
	}
	operatorDir := filepath.Dir(cleaned)
	operatorsDir := filepath.Dir(operatorDir)
	if filepath.Base(operatorsDir) != "operators" {
		return "", false
	}
	baseDir := filepath.Dir(operatorsDir)
	if baseDir == "" || baseDir == "." || baseDir == operatorsDir || filepath.Base(baseDir) != ".urnetwork" {
		return "", false
	}
	return baseDir, true
}

// filterFleetWalletProviders collapses --all-operators child processes into
// their supervisor's base state directory so one host-wide payout wallet check
// always targets the base directory, even when discovery finds only a child.
// Separate installs remain distinct.
func filterFleetWalletProviders(providers []Provider) []Provider {
	baseDirs := map[string]bool{}
	for _, p := range providers {
		if p.StateDir != "" {
			if _, isChild := operatorParentStateDir(p.StateDir); !isChild {
				baseDirs[filepath.Clean(p.StateDir)] = true
			}
		}
	}
	out := make([]Provider, 0, len(providers))
	for _, p := range providers {
		if p.StateDir != "" {
			if parent, ok := operatorParentStateDir(p.StateDir); ok {
				cleanedParent := filepath.Clean(parent)
				if baseDirs[cleanedParent] {
					continue
				}
				baseDirs[cleanedParent] = true
				p.StateDir = parent
				p.StateHome = filepath.Dir(parent)
			}
		}
		out = append(out, p)
	}
	return out
}

func resolveFleetWalletTarget(args []string) (stateDir string, provider *Provider, label string, err error) {
	t, rest, err := parseTargetFlagsLenient(args)
	if err != nil {
		return "", nil, "", err
	}
	if len(rest) > 0 {
		return "", nil, "", errors.New("do not pass a payout wallet address as a command line argument (it would be visible in process listings and shell history); omit it and enter it at the prompt or pipe it on stdin")
	}
	if t.StateDir != "" {
		expanded := expandFleetStateDir(t.StateDir)
		if parent, ok := operatorParentStateDir(expanded); ok {
			expanded = parent
		}
		return expanded, &Provider{StateDir: expanded, StateHome: filepath.Dir(expanded)}, expanded, nil
	}
	hasSelector := t.Unit != "" || t.User != "" || t.Network != "" || t.NetworkID != "" || t.PID != 0
	providers := filterFleetWalletProviders(discoverForFleet())
	if hasSelector || len(providers) > 0 {
		p, err := selectTarget(providers, t)
		if err != nil {
			return "", nil, "", err
		}
		dir := p.StateDir
		if dir == "" {
			if home := homeForUser(p.User); home != "" {
				dir = filepath.Join(home, ".urnetwork")
			}
		}
		if dir == "" {
			return "", nil, "", fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
		}
		if parent, ok := operatorParentStateDir(dir); ok {
			dir = parent
			p.StateDir = parent
			p.StateHome = filepath.Dir(parent)
		}
		return dir, &p, providerLabel(p), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", nil, "", errors.New("cannot determine provider state directory; pass --state-dir")
	}
	dir := filepath.Join(home, ".urnetwork")
	return dir, &Provider{StateDir: dir, StateHome: home}, dir, nil
}

func readPayoutWalletInput() ([32]byte, error) {
	var raw string
	if fleetWalletIsTerminal() {
		fmt.Fprint(fleetWalletStderr, "Enter payout wallet address (SS58 or 0x hex, input hidden): ")
		b, err := fleetWalletReadHidden()
		fmt.Fprintln(fleetWalletStderr)
		if err != nil {
			return [32]byte{}, fmt.Errorf("read payout wallet address: %w", err)
		}
		raw = string(b)
	} else {
		reader := bufio.NewReader(fleetWalletStdin)
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return [32]byte{}, fmt.Errorf("read payout wallet address from stdin: %w", err)
		}
		raw = line
	}
	return fleetdevice.ParseColdkeyAddress(raw)
}

func writePayoutWalletHash(stateDir string, p *Provider, hashed *fleetdevice.SaltedColdkeyHash) error {
	data, err := json.MarshalIndent(hashed, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	fleetDir := filepath.Join(stateDir, fleetBindingDirName)
	stateHome := filepath.Dir(stateDir)
	if p != nil && p.StateHome != "" {
		stateHome = p.StateHome
	}
	h, err := openStateDirInCreate(stateHome, fleetDir)
	if err != nil {
		return fmt.Errorf("open fleet-binding directory %s: %w", fleetDir, err)
	}
	defer h.Close()
	if p != nil && p.StateDir != "" {
		ref, err := openProviderStateDir(*p)
		if err != nil {
			return fmt.Errorf("open provider state dir %s for ownership: %w", p.StateDir, err)
		}
		defer ref.Close()
		if err := h.adoptOwnerOf(ref); err != nil {
			return fmt.Errorf("set owner on fleet-binding directory: %w", err)
		}
	}
	unlock, err := h.lockFile(fleetPinLockFile, fleetWalletPinLockTimeout)
	if err != nil {
		return fmt.Errorf("lock payout wallet check: %w", err)
	}
	defer unlock()
	if err := h.writeOwned(fleetPayoutWalletFile, data, 0o600); err != nil {
		return fmt.Errorf("write payout wallet hash: %w", err)
	}
	return nil
}

func loadPayoutWalletHashFile(stateDir string) (*fleetdevice.SaltedColdkeyHash, bool, error) {
	dir := filepath.Join(stateDir, fleetBindingDirName)
	dirHandle, err := openStateDirHandle(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, true, err
	}
	defer dirHandle.Close()
	raw, err := dirHandle.readFile(fleetPayoutWalletFile, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	h := &fleetdevice.SaltedColdkeyHash{}
	if err := json.Unmarshal(raw, h); err != nil {
		return nil, true, errors.New("payout wallet check file is unreadable")
	}
	if err := h.Validate(); err != nil {
		return nil, true, err
	}
	return h, true, nil
}

func listFleetBindingDirFiles(bindingDir string) ([]string, error) {
	entries, err := os.ReadDir(bindingDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || name == fleetPayoutWalletFile {
			continue
		}
		if _, err := connect.ParseId(strings.TrimSuffix(name, ".json")); err != nil {
			continue
		}
		paths = append(paths, filepath.Join(bindingDir, name))
	}
	return paths, nil
}

func listFleetStateFiles(stateDir string) ([]string, error) {
	paths, err := listFleetBindingDirFiles(filepath.Join(stateDir, fleetBindingDirName))
	if err != nil {
		return nil, err
	}
	opEntries, err := os.ReadDir(filepath.Join(stateDir, "operators"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, entry := range opEntries {
		if !entry.IsDir() {
			continue
		}
		opPaths, opErr := listFleetBindingDirFiles(filepath.Join(stateDir, "operators", entry.Name(), ".urnetwork", fleetBindingDirName))
		if opErr != nil {
			return nil, opErr
		}
		paths = append(paths, opPaths...)
	}
	sort.Strings(paths)
	return paths, nil
}

func cmdFleetWalletSet(args []string) error {
	stateDir, p, label, err := resolveFleetWalletTarget(args)
	if err != nil {
		return err
	}
	coldkey, err := readPayoutWalletInput()
	if err != nil {
		return err
	}
	hashed, err := fleetdevice.HashColdkey(coldkey)
	if err != nil {
		return err
	}
	if err := writePayoutWalletHash(stateDir, p, hashed); err != nil {
		return err
	}
	fmt.Fprintf(fleetWalletStdout, "payout wallet check saved as a salted hash for %s (mode 0600).\n", label)

	// Check existing pinned device states without printing any address.
	paths, _ := listFleetStateFiles(stateDir)
	matched, mismatched := 0, 0
	for _, path := range paths {
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			continue
		}
		pinned, ok, matchErr := fleetdevice.MatchDeviceStateColdkey(string(raw), coldkey)
		if matchErr != nil || !pinned {
			continue
		}
		if ok {
			matched++
		} else {
			mismatched++
		}
	}
	if mismatched > 0 {
		fmt.Fprintf(fleetWalletStdout, "warning: %d pinned device(s) do not match the configured payout wallet check and will stop signing until reset.\n", mismatched)
	} else if matched > 0 {
		fmt.Fprintf(fleetWalletStdout, "%d pinned device(s) match the configured payout wallet check.\n", matched)
	}
	return nil
}

func cmdFleetWalletCheck(args []string) error {
	stateDir, _, label, err := resolveFleetWalletTarget(args)
	if err != nil {
		return err
	}
	coldkey, err := readPayoutWalletInput()
	if err != nil {
		return err
	}
	expected, hasCheck, checkErr := loadPayoutWalletHashFile(stateDir)
	if checkErr != nil {
		return checkErr
	}
	paths, err := listFleetStateFiles(stateDir)
	if err != nil {
		return err
	}

	anyChecked := false
	allMatched := true

	if hasCheck {
		anyChecked = true
		if expected.Match(coldkey) {
			fmt.Fprintf(fleetWalletStdout, "configured payout wallet check (%s): MATCH\n", label)
		} else {
			fmt.Fprintf(fleetWalletStdout, "configured payout wallet check (%s): MISMATCH\n", label)
			allMatched = false
		}
	} else {
		fmt.Fprintf(fleetWalletStdout, "configured payout wallet check (%s): not set\n", label)
	}

	pinnedCount, matchedPins, mismatchedPins, unreadablePins := 0, 0, 0, 0
	for _, path := range paths {
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			unreadablePins++
			allMatched = false
			continue
		}
		pinned, ok, matchErr := fleetdevice.MatchDeviceStateColdkey(string(raw), coldkey)
		if matchErr != nil {
			unreadablePins++
			allMatched = false
			continue
		}
		if !pinned {
			continue
		}
		anyChecked = true
		pinnedCount++
		if ok {
			matchedPins++
		} else {
			mismatchedPins++
			allMatched = false
		}
	}
	if pinnedCount > 0 {
		fmt.Fprintf(fleetWalletStdout, "pinned device states (%s): %d matched, %d mismatched\n", label, matchedPins, mismatchedPins)
	} else {
		fmt.Fprintf(fleetWalletStdout, "pinned device states (%s): none pinned yet\n", label)
	}
	if unreadablePins > 0 {
		fmt.Fprintf(fleetWalletStdout, "unreadable device states (%s): %d\n", label, unreadablePins)
	}
	if !anyChecked {
		return errors.New("no payout wallet check is configured and no device has pinned a payout wallet yet")
	}
	if !allMatched {
		return errors.New("payout wallet address does not match")
	}
	return nil
}

func cmdFleetWalletStatus(args []string) error {
	stateDir, _, label, err := resolveFleetWalletTarget(args)
	if err != nil {
		return err
	}
	_, hasCheck, checkErr := loadPayoutWalletHashFile(stateDir)
	switch {
	case checkErr != nil:
		fmt.Fprintf(fleetWalletStdout, "payout wallet check (%s): unreadable (%v)\n", label, checkErr)
	case hasCheck:
		fmt.Fprintf(fleetWalletStdout, "payout wallet check (%s): set (salted hash)\n", label)
	default:
		fmt.Fprintf(fleetWalletStdout, "payout wallet check (%s): not set (optional; first verified network consent is pinned)\n", label)
	}
	paths, err := listFleetStateFiles(stateDir)
	if err != nil {
		return err
	}
	pinned, legacy, left, unreadable := 0, 0, 0, 0
	for _, path := range paths {
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			unreadable++
			continue
		}
		summary, inspectErr := fleetdevice.InspectDeviceState(string(raw))
		if inspectErr != nil {
			unreadable++
			continue
		}
		if summary.Pinned {
			pinned++
		}
		if summary.LegacyPlaintext {
			legacy++
		}
		if summary.Left {
			left++
		}
	}
	fmt.Fprintf(fleetWalletStdout, "pinned devices: %d of %d state file(s)", pinned, len(paths))
	if left > 0 {
		fmt.Fprintf(fleetWalletStdout, ", %d left", left)
	}
	if legacy > 0 {
		fmt.Fprintf(fleetWalletStdout, ", %d legacy plaintext pin(s) pending migration on next load", legacy)
	}
	if unreadable > 0 {
		fmt.Fprintf(fleetWalletStdout, ", %d unreadable", unreadable)
	}
	fmt.Fprintln(fleetWalletStdout)
	fmt.Fprintln(fleetWalletStdout, "commands: urnet-tools fleet wallet set | check | clear")
	return nil
}

func cmdFleetWalletClear(args []string) error {
	stateDir, p, label, err := resolveFleetWalletTarget(args)
	if err != nil {
		return err
	}
	fleetDir := filepath.Join(stateDir, fleetBindingDirName)
	stateHome := filepath.Dir(stateDir)
	if p != nil && p.StateHome != "" {
		stateHome = p.StateHome
	}
	h, err := openStateDirIn(stateHome, fleetDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(fleetWalletStdout, "payout wallet check (%s): already not set\n", label)
			return nil
		}
		return fmt.Errorf("open fleet-binding directory %s: %w", fleetDir, err)
	}
	defer h.Close()
	unlock, err := h.lockFile(fleetPinLockFile, fleetWalletPinLockTimeout)
	if err != nil {
		return fmt.Errorf("lock payout wallet check: %w", err)
	}
	defer unlock()
	if err := h.unlink(fleetPayoutWalletFile); err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintf(fleetWalletStdout, "payout wallet check (%s): already not set\n", label)
			return nil
		}
		return err
	}
	fmt.Fprintf(fleetWalletStdout, "payout wallet check removed for %s.\n", label)
	return nil
}
