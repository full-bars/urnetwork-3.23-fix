package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/urnetwork/connect"
)

const (
	// privateExtenderFileName is the state-directory file managed by
	// `urnet-tools extender private` (mode 0600). Each line is `<ip> <secret>`
	// or `<ip>=<secret>`. Kept outside provider_state.json so support bundles
	// and control-socket dumps never contain secrets.
	privateExtenderFileName = ".provider.extender.private"
	// privateExtenderFileEnv names a file holding `<ip> <secret>` or
	// `<ip>=<secret>` lines.
	privateExtenderFileEnv = "URNETWORK_PRIVATE_EXTENDER_FILE"
	// privateExtenderAddressEnv and privateExtenderSecretEnv configure a single
	// private extender by address and shared secret via environment variables.
	privateExtenderAddressEnv = "URNETWORK_PRIVATE_EXTENDER_ADDRESS"
	privateExtenderSecretEnv  = "URNETWORK_PRIVATE_EXTENDER_SECRET"
	// privateExtendersEnv configures one or more private extenders via a comma-
	// or newline-separated list of `<ip>=<secret>` or `<ip> <secret>` entries.
	privateExtendersEnv = "URNETWORK_PRIVATE_EXTENDERS"
)

// parsePrivateExtenderAddr parses an IPv4 or IPv6 address (optionally
// bracketed for IPv6) for a private extender.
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

// parsePrivateExtenderEntry parses one `<ip> <secret>` or `<ip>=<secret>`
// entry. Errors never echo the secret value.
func parsePrivateExtenderEntry(raw string) (netip.Addr, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, "", fmt.Errorf("empty private extender entry")
	}
	var addrPart, secretPart string
	if idx := strings.IndexAny(s, " \t"); idx >= 0 {
		addrPart = s[:idx]
		secretPart = strings.TrimSpace(s[idx+1:])
	} else if idx := strings.IndexByte(s, '='); idx >= 0 {
		addrPart = s[:idx]
		secretPart = strings.TrimSpace(s[idx+1:])
	} else {
		return netip.Addr{}, "", fmt.Errorf("private extender entry must have format '<ip> <secret>' or '<ip>=<secret>'")
	}
	addr, err := parsePrivateExtenderAddr(addrPart)
	if err != nil {
		return netip.Addr{}, "", err
	}
	if secretPart == "" {
		return netip.Addr{}, "", fmt.Errorf("private extender entry is missing a secret")
	}
	return addr, secretPart, nil
}

func parsePrivateExtenderLines(raw string) (map[netip.Addr]string, error) {
	out := map[netip.Addr]string{}
	for lineNo, line := range strings.Split(raw, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		addr, secret, err := parsePrivateExtenderEntry(s)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo+1, err)
		}
		out[addr] = secret
	}
	return out, nil
}

func parsePrivateExtendersEnv(raw string) (map[netip.Addr]string, error) {
	out := map[netip.Addr]string{}
	entryNo := 0
	for _, line := range strings.Split(raw, "\n") {
		for _, part := range strings.Split(line, ",") {
			s := strings.TrimSpace(part)
			if s == "" {
				continue
			}
			entryNo++
			addr, secret, err := parsePrivateExtenderEntry(s)
			if err != nil {
				return nil, fmt.Errorf("entry %d: %w", entryNo, err)
			}
			out[addr] = secret
		}
	}
	return out, nil
}

// loadPrivateExtenders resolves the client-side private extender override
// (address -> shared secret).
//
// Precedence, highest first:
//  1. State-directory file `.provider.extender.private` (`urnet-tools extender private`)
//  2. `URNETWORK_PRIVATE_EXTENDER_FILE`
//  3. `URNETWORK_PRIVATE_EXTENDER_ADDRESS` + `URNETWORK_PRIVATE_EXTENDER_SECRET`
//  4. `URNETWORK_PRIVATE_EXTENDERS`
//  5. Default: none (normal extender discovery)
//
// Errors never echo secret values.
func loadPrivateExtenders(
	environ func(string) string,
	statePath func(string) (string, error),
) (map[netip.Addr]string, string, error) {
	if environ == nil {
		environ = os.Getenv
	}
	if statePath != nil {
		if path, err := statePath(privateExtenderFileName); err == nil && path != "" {
			raw, rerr := readBoundedSecretFile(path)
			if rerr == nil {
				entries, perr := parsePrivateExtenderLines(raw)
				if perr != nil {
					return nil, "", fmt.Errorf("private extender state file: %w", perr)
				}
				if len(entries) == 0 {
					return nil, "", fmt.Errorf("private extender state file contains no entries")
				}
				return entries, "urnet-tools (state file)", nil
			}
			if !errors.Is(rerr, os.ErrNotExist) {
				return nil, "", fmt.Errorf("could not read private extender state file: %w", rerr)
			}
		}
	}
	if filePath := strings.TrimSpace(environ(privateExtenderFileEnv)); filePath != "" {
		raw, err := readBoundedSecretFile(filePath)
		if err != nil {
			return nil, "", fmt.Errorf("could not read %s: %w", privateExtenderFileEnv, err)
		}
		entries, err := parsePrivateExtenderLines(raw)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", privateExtenderFileEnv, err)
		}
		if len(entries) == 0 {
			return nil, "", fmt.Errorf("%s contains no entries", privateExtenderFileEnv)
		}
		return entries, privateExtenderFileEnv, nil
	}
	addrRaw := strings.TrimSpace(environ(privateExtenderAddressEnv))
	secretRaw := strings.TrimSpace(environ(privateExtenderSecretEnv))
	if addrRaw != "" || secretRaw != "" {
		if addrRaw == "" {
			return nil, "", fmt.Errorf("%s is set without %s", privateExtenderSecretEnv, privateExtenderAddressEnv)
		}
		if secretRaw == "" {
			return nil, "", fmt.Errorf("%s is set without %s", privateExtenderAddressEnv, privateExtenderSecretEnv)
		}
		addr, err := parsePrivateExtenderAddr(addrRaw)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", privateExtenderAddressEnv, err)
		}
		return map[netip.Addr]string{addr: secretRaw}, privateExtenderAddressEnv, nil
	}
	if raw := environ(privateExtendersEnv); raw != "" {
		entries, err := parsePrivateExtendersEnv(raw)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", privateExtendersEnv, err)
		}
		if len(entries) == 0 {
			return nil, "", fmt.Errorf("%s is set but contains no entries", privateExtendersEnv)
		}
		return entries, privateExtendersEnv, nil
	}
	return nil, "", nil
}

// privateExtenderManager tracks active provider ClientStrategy instances and
// keeps their SetCustomExtenders map in sync with the operator's private
// extender configuration.
type privateExtenderManager struct {
	mu         sync.Mutex
	environ    func(string) string
	statePath  func(string) (string, error)
	loaded     bool
	entries    map[netip.Addr]string
	source     string
	lastErr    string
	strategies map[*connect.ClientStrategy]struct{}
}

var globalPrivateExtenders = newPrivateExtenderManager(os.Getenv, providerStatePath)

func newPrivateExtenderManager(
	environ func(string) string,
	statePath func(string) (string, error),
) *privateExtenderManager {
	return &privateExtenderManager{
		environ:    environ,
		statePath:  statePath,
		strategies: map[*connect.ClientStrategy]struct{}{},
	}
}

func (m *privateExtenderManager) ensureLoadedLocked() error {
	if m.loaded {
		if m.lastErr != "" {
			return errors.New(m.lastErr)
		}
		return nil
	}
	m.loaded = true
	entries, source, err := loadPrivateExtenders(m.environ, m.statePath)
	if err != nil {
		m.lastErr = err.Error()
		importantLogf("🌉⚠️ [extender] invalid private extender configuration: %s\n", err.Error())
		return err
	}
	m.lastErr = ""
	m.entries = entries
	m.source = source
	if len(entries) > 0 {
		importantLogf("🌉 [extender] private extender override active (%d address(es) from %s)\n", len(entries), source)
	}
	return nil
}

// Active reports whether a valid private extender override is configured.
func (m *privateExtenderManager) Active() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ensureLoadedLocked() != nil {
		return false
	}
	return 0 < len(m.entries)
}

// LastError returns why the private extender configuration could not be read,
// or empty when it loaded.
func (m *privateExtenderManager) LastError() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLoadedLocked()
	return m.lastErr
}

// Attach applies the current private extender override to strategy and keeps
// it updated on live reloads until ctx ends. Strategies with
// DisableManualExtenders (such as direct-only activation strategies) ignore
// SetCustomExtenders safely. An invalid configuration returns an error so the
// caller fails closed instead of dialing without the override.
func (m *privateExtenderManager) Attach(ctx context.Context, strategy *connect.ClientStrategy) error {
	if strategy == nil {
		return nil
	}
	m.mu.Lock()
	err := m.ensureLoadedLocked()
	current := maps.Clone(m.entries)
	m.strategies[strategy] = struct{}{}
	m.mu.Unlock()
	if err != nil {
		return err
	}

	if len(current) > 0 {
		strategy.SetCustomExtenders(current)
	}
	if ctx != nil {
		context.AfterFunc(ctx, func() {
			m.mu.Lock()
			delete(m.strategies, strategy)
			m.mu.Unlock()
		})
	}
	return nil
}

// Reload re-reads the private extender configuration from disk/env and pushes
// the new map to every tracked ClientStrategy.
func (m *privateExtenderManager) Reload() error {
	m.mu.Lock()
	entries, source, err := loadPrivateExtenders(m.environ, m.statePath)
	if err != nil {
		m.lastErr = err.Error()
		m.mu.Unlock()
		return err
	}
	m.loaded = true
	m.lastErr = ""
	m.entries = entries
	m.source = source
	current := maps.Clone(entries)
	targets := make([]*connect.ClientStrategy, 0, len(m.strategies))
	for s := range m.strategies {
		targets = append(targets, s)
	}
	m.mu.Unlock()

	for _, s := range targets {
		s.SetCustomExtenders(current)
	}
	// A family-pinned platform transport cannot carry the override, so a
	// running group switches to the single legacy transport (the strategy the
	// override applies to) while the override is active.
	if group := familyGroupLive.Load(); group != nil {
		if len(current) > 0 {
			group.SetStack(connect.FamilyStackLegacy)
		} else {
			group.SetStack(initialFamilyStack())
		}
	}
	if len(current) > 0 {
		importantLogf("🌉 [extender] applied private extender override (%d address(es) from %s)\n", len(current), source)
	} else {
		importantLogf("🌉 [extender] cleared private extender override; normal discovery resumed\n")
	}
	return nil
}

// Summary returns non-secret metadata for status display: sorted IP addresses
// and the configuration source. Secrets are never returned.
func (m *privateExtenderManager) Summary() (addrs []string, source string) {
	m.mu.Lock()
	m.ensureLoadedLocked()
	source = m.source
	for addr := range m.entries {
		addrs = append(addrs, addr.String())
	}
	m.mu.Unlock()
	slices.Sort(addrs)
	return addrs, source
}

// newProviderClientStrategy constructs a ClientStrategy and attaches it to the
// process-wide private extender override manager. An invalid override is
// returned so the caller fails closed.
func newProviderClientStrategy(ctx context.Context, settings *connect.ClientStrategySettings) (*connect.ClientStrategy, error) {
	strategy := connect.NewClientStrategy(ctx, settings)
	if err := globalPrivateExtenders.Attach(ctx, strategy); err != nil {
		strategy.Close()
		return nil, err
	}
	return strategy, nil
}

// newProviderClientStrategyWithDefaults is newProviderClientStrategy with the
// default settings, for provider api callers such as the JWT refresh.
func newProviderClientStrategyWithDefaults(ctx context.Context) (*connect.ClientStrategy, error) {
	return newProviderClientStrategy(ctx, connect.DefaultClientStrategySettings())
}
