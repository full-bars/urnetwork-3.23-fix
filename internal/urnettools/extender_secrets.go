package urnettools

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Extender private-mode settings live in two 0600 files in the provider state
// directory, managed here and read by the provider on start and on the
// `extender_secrets_reload` / `extender_private_reload` control commands.
// Secrets never travel in argv, environment strings printed by status, or the
// provider's status/metrics JSON.
const (
	extenderSecretsFileName          = ".provider.extender.secrets"
	extenderPrivateExtendersFileName = ".provider.extender.private"
	extenderSecretsMaxBytes          = 64 * 1024
)

const (
	extenderSecretsUsage = "usage: urnet-tools extender secrets [status|set [--from-file <path>]|clear]"
	extenderPrivateUsage = "usage: urnet-tools extender private [status|set <address>|clear]"
)

// extenderSecretsInput is stdin for `extender secrets set` and
// `extender private set`; a variable so tests can feed it without a terminal.
var extenderSecretsInput io.Reader = os.Stdin

func parseExtenderSecretLines(raw string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, line := range strings.Split(raw, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func parsePrivateExtenderAddr(raw string) (netip.Addr, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = s[1 : len(s)-1]
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("invalid private extender IP address")
	}
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsUnspecified() {
		return netip.Addr{}, fmt.Errorf("invalid private extender IP address")
	}
	return addr, nil
}

// parsePrivateExtenderLines returns the configured addresses in file order.
// The secrets are validated but never printed by callers.
func parsePrivateExtenderLines(raw string) (map[netip.Addr]string, []netip.Addr, error) {
	out := map[netip.Addr]string{}
	var order []netip.Addr
	for lineNo, line := range strings.Split(raw, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		var addrPart, secretPart string
		if idx := strings.IndexAny(s, " \t"); idx >= 0 {
			addrPart, secretPart = s[:idx], strings.TrimSpace(s[idx+1:])
		} else if idx := strings.IndexByte(s, '='); idx >= 0 {
			addrPart, secretPart = s[:idx], strings.TrimSpace(s[idx+1:])
		} else {
			return nil, nil, fmt.Errorf("line %d: entry must have format '<ip> <secret>' or '<ip>=<secret>'", lineNo+1)
		}
		addr, err := parsePrivateExtenderAddr(addrPart)
		if err != nil {
			return nil, nil, fmt.Errorf("line %d: %w", lineNo+1, err)
		}
		if secretPart == "" {
			return nil, nil, fmt.Errorf("line %d: entry is missing a secret", lineNo+1)
		}
		if _, exists := out[addr]; !exists {
			order = append(order, addr)
		}
		out[addr] = secretPart
	}
	return out, order, nil
}

func readBoundedExtenderFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, extenderSecretsMaxBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > extenderSecretsMaxBytes {
		return "", fmt.Errorf("file exceeds %d byte limit", extenderSecretsMaxBytes)
	}
	return string(data), nil
}

func isExtenderSecretsArgs(args []string) bool {
	return isExtenderSubArgs(args, "secrets", "--from-file")
}

func isExtenderPrivateArgs(args []string) bool {
	return isExtenderSubArgs(args, "private", "--from-file")
}

// isExtenderSubArgs reports whether the first non-target token is sub,
// skipping the value of valueFlags when they precede it.
func isExtenderSubArgs(args []string, sub string, valueFlags ...string) bool {
	_, rest, err := parseTargetFlagsLenient(args)
	if err != nil {
		for _, a := range args {
			if strings.EqualFold(strings.TrimSpace(a), sub) {
				return true
			}
		}
		return false
	}
	isValueFlag := map[string]bool{}
	for _, flag := range valueFlags {
		isValueFlag[flag] = true
	}
	for i := 0; i < len(rest); i++ {
		tok := rest[i]
		if tok == "-n" || tok == "--dry-run" {
			continue
		}
		if strings.HasPrefix(tok, "--from-file=") {
			continue
		}
		if isValueFlag[tok] && i+1 < len(rest) {
			i++
			continue
		}
		if strings.HasPrefix(tok, "-") {
			continue
		}
		return strings.EqualFold(strings.TrimSpace(tok), sub)
	}
	return false
}

// setExtenderSecretFile writes the secrets to the provider-owned state file
// (0600, handed to the state dir's owner) and asks a running provider to
// reload. It never prints a secret value.
func setExtenderSecretFile(p Provider, secrets []string) (live bool, err error) {
	data := []byte(strings.Join(secrets, "\n") + "\n")
	if err := writeStateFileOwned(p.StateDir, extenderSecretsFileName, data, 0o600, p.StateDir); err != nil {
		return false, err
	}
	return reloadProviderExtender(p, "extender_secrets_reload")
}

func clearExtenderSecretFile(p Provider) (live bool, err error) {
	if err := os.Remove(filepath.Join(p.StateDir, extenderSecretsFileName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return reloadProviderExtender(p, "extender_secrets_reload")
}

func setPrivateExtenderFile(p Provider, entries map[netip.Addr]string, order []netip.Addr) (live bool, err error) {
	var b strings.Builder
	for _, addr := range order {
		fmt.Fprintf(&b, "%s %s\n", addr, entries[addr])
	}
	if err := writeStateFileOwned(p.StateDir, extenderPrivateExtendersFileName, []byte(b.String()), 0o600, p.StateDir); err != nil {
		return false, err
	}
	return reloadProviderExtender(p, "extender_private_reload")
}

func clearPrivateExtenderFile(p Provider) (live bool, err error) {
	if err := os.Remove(filepath.Join(p.StateDir, extenderPrivateExtendersFileName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return reloadProviderExtender(p, "extender_private_reload")
}

// reloadProviderExtender asks a running provider to re-read the files. A
// provider that is not running picks the files up on its next start.
func reloadProviderExtender(p Provider, cmd string) (live bool, err error) {
	sockPath := filepath.Join(p.StateDir, "provider.sock")
	_, statErr := os.Stat(sockPath)
	if errors.Is(statErr, os.ErrNotExist) {
		return false, nil
	}
	resp, dialErr := sendSocketRequest(sockPath, controlRequest{Cmd: cmd})
	if dialErr != nil {
		if isSocketUnavailable(dialErr) && !p.Running {
			return false, nil
		}
		return false, fmt.Errorf("control socket %s: %w", sockPath, dialErr)
	}
	if !resp.OK {
		return false, errors.New(resp.Error)
	}
	return true, nil
}

func extenderSecretsFromEnv() (count int, source string) {
	if path := strings.TrimSpace(os.Getenv("URNETWORK_EXTENDER_SECRETS_FILE")); path != "" {
		raw, err := readBoundedExtenderFile(path)
		if err != nil {
			return 0, "URNETWORK_EXTENDER_SECRETS_FILE (unreadable)"
		}
		return len(parseExtenderSecretLines(raw)), "URNETWORK_EXTENDER_SECRETS_FILE"
	}
	if raw := os.Getenv("URNETWORK_EXTENDER_SECRETS"); raw != "" {
		var out []string
		seen := map[string]struct{}{}
		for _, line := range strings.Split(raw, "\n") {
			for _, part := range strings.Split(line, ",") {
				s := strings.TrimSpace(part)
				if s == "" {
					continue
				}
				if _, dup := seen[s]; dup {
					continue
				}
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
		return len(out), "URNETWORK_EXTENDER_SECRETS"
	}
	return 0, ""
}

func cmdExtenderSecrets(args []string) error {
	fromFile := ""
	var filtered []string
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch {
		case tok == "--from-file" && i+1 < len(args):
			i++
			fromFile = args[i]
		case strings.HasPrefix(tok, "--from-file="):
			fromFile = strings.TrimPrefix(tok, "--from-file=")
		default:
			filtered = append(filtered, tok)
		}
	}
	t, rest, err := parseTargetFlags(filtered)
	if err != nil {
		return err
	}
	if len(rest) > 0 && strings.EqualFold(strings.TrimSpace(rest[0]), "secrets") {
		rest = rest[1:]
	}
	action := "status"
	if len(rest) > 0 {
		switch strings.ToLower(strings.TrimSpace(rest[0])) {
		case "status", "show":
			action = "status"
		case "set":
			action = "set"
		case "clear", "off":
			action = "clear"
		default:
			return fmt.Errorf("%s (got %q)", extenderSecretsUsage, rest[0])
		}
	}
	if action != "set" && fromFile != "" {
		return fmt.Errorf("%s (--from-file is only valid with set)", extenderSecretsUsage)
	}
	if action == "set" && len(rest) > 1 {
		return fmt.Errorf("%s (secrets are read from stdin or --from-file, never argv)", extenderSecretsUsage)
	}
	if action == "set" && len(rest) == 1 && rest[0] != "set" {
		return fmt.Errorf("%s", extenderSecretsUsage)
	}

	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}

	switch action {
	case "status":
		return printExtenderSecretsStatus(p)
	case "set":
		// elevate before reading stdin or the file, so the elevated child
		// still has the input the operator piped in
		if elevated, err := maybeElevateForCrossUser("extender", p, args, false, false); elevated {
			return err
		}
		var raw string
		if fromFile != "" {
			raw, err = readBoundedExtenderFile(fromFile)
			if err != nil {
				return fmt.Errorf("read %s: %w", fromFile, err)
			}
		} else {
			data, readErr := io.ReadAll(io.LimitReader(extenderSecretsInput, extenderSecretsMaxBytes+1))
			if readErr != nil {
				return readErr
			}
			if len(data) > extenderSecretsMaxBytes {
				return fmt.Errorf("stdin exceeds %d byte limit", extenderSecretsMaxBytes)
			}
			raw = string(data)
		}
		secrets := parseExtenderSecretLines(raw)
		if len(secrets) == 0 {
			return fmt.Errorf("no secrets supplied (pipe one secret per line on stdin or use --from-file)")
		}
		live, err := setExtenderSecretFile(p, secrets)
		if err != nil {
			return err
		}
		fmt.Printf("Extender secrets set: %d shared secret(s) saved to %s (mode 0600).\n", len(secrets), filepath.Join(p.StateDir, extenderSecretsFileName))
		printExtenderReloadResult(live)
		return nil
	case "clear":
		if elevated, err := maybeElevateForCrossUser("extender", p, args, false, false); elevated {
			return err
		}
		live, err := clearExtenderSecretFile(p)
		if err != nil {
			return err
		}
		fmt.Printf("Extender secrets cleared for %s; the default open extender applies.\n", providerLabel(p))
		printExtenderReloadResult(live)
		return nil
	}
	return nil
}

func printExtenderReloadResult(live bool) {
	if live {
		fmt.Println("The running provider was reloaded.")
	} else {
		fmt.Println("The change applies when the provider starts (no running provider answered).")
	}
}

func printExtenderSecretsStatus(p Provider) error {
	if reading, err := socketExtenderFn(p); err == nil && reading != nil && reading.Known {
		if reading.Private {
			source := reading.SecretSource
			if source == "" {
				source = "configuration"
			}
			fmt.Printf("Extender secrets: %d shared secret(s) from %s (provider)\n", reading.SecretCount, source)
			fmt.Println("Mode: private (public activation, public discovery and public gossip are skipped)")
			return nil
		}
		fmt.Println("Extender secrets: none")
		fmt.Println("Mode: open (default); anyone who knows this host's address can ask it to relay")
		return nil
	}
	statePath := filepath.Join(p.StateDir, extenderSecretsFileName)
	if raw, err := readBoundedExtenderFile(statePath); err == nil {
		count := len(parseExtenderSecretLines(raw))
		fmt.Printf("Extender secrets: %d shared secret(s) from %s\n", count, statePath)
		fmt.Println("Mode: private (public activation, public discovery and public gossip are skipped)")
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", statePath, err)
	}
	if count, source := extenderSecretsFromEnv(); source != "" {
		fmt.Printf("Extender secrets: %d shared secret(s) from %s\n", count, source)
		fmt.Println("Mode: private (public activation, public discovery and public gossip are skipped)")
		return nil
	}
	fmt.Println("Extender secrets: none")
	fmt.Println("Mode: open (default); anyone who knows this host's address can ask it to relay")
	return nil
}

func cmdExtenderPrivate(args []string) error {
	fromFile := ""
	var filtered []string
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch {
		case tok == "--from-file" && i+1 < len(args):
			i++
			fromFile = args[i]
		case strings.HasPrefix(tok, "--from-file="):
			fromFile = strings.TrimPrefix(tok, "--from-file=")
		default:
			filtered = append(filtered, tok)
		}
	}
	t, rest, err := parseTargetFlags(filtered)
	if err != nil {
		return err
	}
	if len(rest) > 0 && strings.EqualFold(strings.TrimSpace(rest[0]), "private") {
		rest = rest[1:]
	}
	action := "status"
	addrArg := ""
	if len(rest) > 0 {
		switch strings.ToLower(strings.TrimSpace(rest[0])) {
		case "status", "show":
			action = "status"
		case "set":
			action = "set"
			if len(rest) > 1 {
				addrArg = rest[1]
			}
			if len(rest) > 2 {
				return fmt.Errorf("%s (the secret is read from stdin, never argv)", extenderPrivateUsage)
			}
		case "clear", "off":
			action = "clear"
		default:
			return fmt.Errorf("%s (got %q)", extenderPrivateUsage, rest[0])
		}
	}
	if action != "set" && fromFile != "" {
		return fmt.Errorf("%s (--from-file is only valid with set)", extenderPrivateUsage)
	}
	if action == "set" && addrArg == "" && fromFile == "" {
		return fmt.Errorf("%s", extenderPrivateUsage)
	}
	if action == "set" && addrArg != "" && fromFile != "" {
		return fmt.Errorf("%s (use an address or --from-file, not both)", extenderPrivateUsage)
	}

	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}

	switch action {
	case "status":
		return printPrivateExtenderStatus(p)
	case "set":
		// elevate before reading stdin or the file, so the elevated child
		// still has the input the operator piped in
		if elevated, err := maybeElevateForCrossUser("extender", p, args, false, false); elevated {
			return err
		}
		var raw string
		var order []netip.Addr
		entries := map[netip.Addr]string{}
		if fromFile != "" {
			raw, err = readBoundedExtenderFile(fromFile)
			if err != nil {
				return fmt.Errorf("read %s: %w", fromFile, err)
			}
			entries, order, err = parsePrivateExtenderLines(raw)
			if err != nil {
				return err
			}
			if len(entries) == 0 {
				return fmt.Errorf("%s contains no private extender entries", fromFile)
			}
		} else {
			addr, addrErr := parsePrivateExtenderAddr(addrArg)
			if addrErr != nil {
				return addrErr
			}
			data, readErr := io.ReadAll(io.LimitReader(extenderSecretsInput, extenderSecretsMaxBytes+1))
			if readErr != nil {
				return readErr
			}
			if len(data) > extenderSecretsMaxBytes {
				return fmt.Errorf("stdin exceeds %d byte limit", extenderSecretsMaxBytes)
			}
			lines := parseExtenderSecretLines(string(data))
			if len(lines) != 1 {
				return fmt.Errorf("expected exactly one secret on stdin (got %d lines)", len(lines))
			}
			entries[addr] = lines[0]
			order = []netip.Addr{addr}
		}
		live, err := setPrivateExtenderFile(p, entries, order)
		if err != nil {
			return err
		}
		addrs := make([]string, 0, len(order))
		for _, addr := range order {
			addrs = append(addrs, addr.String())
		}
		fmt.Printf("Private extender override set: %s saved to %s (mode 0600).\n", strings.Join(addrs, ", "), filepath.Join(p.StateDir, extenderPrivateExtendersFileName))
		fmt.Println("The direct slot now uses only this private extender for its platform connection and JWT refresh; normal discovery resumes after `urnet-tools extender private clear`.")
		printExtenderReloadResult(live)
		return nil
	case "clear":
		if elevated, err := maybeElevateForCrossUser("extender", p, args, false, false); elevated {
			return err
		}
		live, err := clearPrivateExtenderFile(p)
		if err != nil {
			return err
		}
		fmt.Printf("Private extender override cleared for %s; normal extender discovery resumed.\n", providerLabel(p))
		printExtenderReloadResult(live)
		return nil
	}
	return nil
}

func printPrivateExtenderStatus(p Provider) error {
	if reading, err := socketExtenderFn(p); err == nil && reading != nil && reading.Known {
		if reading.PrivateExtendersError != "" {
			fmt.Printf("Private extender override: INVALID: %s\n", reading.PrivateExtendersError)
			return nil
		}
		printPrivateExtenderAddrList(reading.PrivateExtenders, reading.PrivateExtendersSource)
		return nil
	}
	statePath := filepath.Join(p.StateDir, extenderPrivateExtendersFileName)
	if raw, err := readBoundedExtenderFile(statePath); err == nil {
		entries, order, perr := parsePrivateExtenderLines(raw)
		if perr != nil {
			return fmt.Errorf("read %s: %w", statePath, perr)
		}
		printPrivateExtenderAddrs(order, entries, statePath)
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", statePath, err)
	}
	if raw := os.Getenv("URNETWORK_PRIVATE_EXTENDER_FILE"); strings.TrimSpace(raw) != "" {
		content, rerr := readBoundedExtenderFile(strings.TrimSpace(raw))
		if rerr != nil {
			return fmt.Errorf("read URNETWORK_PRIVATE_EXTENDER_FILE: %w", rerr)
		}
		entries, order, perr := parsePrivateExtenderLines(content)
		if perr != nil {
			return perr
		}
		printPrivateExtenderAddrs(order, entries, "URNETWORK_PRIVATE_EXTENDER_FILE")
		return nil
	}
	addrRaw := strings.TrimSpace(os.Getenv("URNETWORK_PRIVATE_EXTENDER_ADDRESS"))
	secretSet := strings.TrimSpace(os.Getenv("URNETWORK_PRIVATE_EXTENDER_SECRET")) != ""
	if addrRaw != "" {
		addr, err := parsePrivateExtenderAddr(addrRaw)
		if err != nil {
			return err
		}
		fmt.Printf("Private extender override: %s (secret %s from URNETWORK_PRIVATE_EXTENDER_ADDRESS/SECRET)\n", addr, map[bool]string{true: "configured", false: "MISSING"}[secretSet])
		return nil
	}
	if raw := os.Getenv("URNETWORK_PRIVATE_EXTENDERS"); raw != "" {
		var addrs []string
		for _, line := range strings.Split(raw, "\n") {
			for _, part := range strings.Split(line, ",") {
				s := strings.TrimSpace(part)
				if s == "" {
					continue
				}
				addrPart := s
				if idx := strings.IndexAny(s, " \t"); idx >= 0 {
					addrPart = s[:idx]
				} else if idx := strings.IndexByte(s, '='); idx >= 0 {
					addrPart = s[:idx]
				}
				if addr, err := parsePrivateExtenderAddr(addrPart); err == nil {
					addrs = append(addrs, addr.String()+" (secret configured)")
				}
			}
		}
		sort.Strings(addrs)
		if len(addrs) > 0 {
			fmt.Printf("Private extender override: %s (from URNETWORK_PRIVATE_EXTENDERS)\n", strings.Join(addrs, ", "))
			return nil
		}
	}
	fmt.Println("Private extender override: none (normal extender discovery)")
	return nil
}

func printPrivateExtenderAddrs(order []netip.Addr, entries map[netip.Addr]string, source string) {
	addrs := make([]string, 0, len(order))
	for _, addr := range order {
		addrs = append(addrs, addr.String())
	}
	if len(addrs) == 0 {
		fmt.Printf("Private extender override: none in %s\n", source)
		return
	}
	printPrivateExtenderAddrList(addrs, source)
}

func printPrivateExtenderAddrList(addrs []string, source string) {
	if len(addrs) == 0 {
		fmt.Println("Private extender override: none (normal extender discovery)")
		return
	}
	parts := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		parts = append(parts, addr+" (secret configured)")
	}
	fmt.Printf("Private extender override: %s (from %s)\n", strings.Join(parts, ", "), source)
}
