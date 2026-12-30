package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/urnetwork/connect"
	"golang.org/x/net/proxy"
)

// readProxyConfigAt reads one internal proxy config. Only a missing file is an
// empty config. Any other failure is returned, because a caller that edits the
// config would otherwise write an empty one over the operator's list.
func readProxyConfigAt(proxyPath string) (*ProxyConfig, error) {
	b, err := os.ReadFile(proxyPath)
	if errors.Is(err, os.ErrNotExist) {
		return &ProxyConfig{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read the proxy config: %w", err)
	}
	return decodeProxyConfig(proxyPath, b)
}

// decodeProxyConfig also refuses what the JSON decoder accepts without an error
// but reads as an empty list: a bare null, a misspelled "servers", and a
// repeated field whose last value erases the first. Every released version
// wrote one object with "auths" and "servers", either of which can be null, and
// the container scripts write {"servers":{}}. Those all load.
func decodeProxyConfig(proxyPath string, b []byte) (*ProxyConfig, error) {
	var proxyConfig ProxyConfig
	if err := json.Unmarshal(b, &proxyConfig); err != nil {
		return nil, proxyConfigDecodeError(proxyPath, err)
	}

	decoder := json.NewDecoder(bytes.NewReader(b))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, proxyConfigDamagedError(proxyPath, ": it holds no proxy list")
	}
	seen := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, proxyConfigDecodeError(proxyPath, err)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, proxyConfigDecodeError(proxyPath, err)
		}
		// the decoder matches field names without regard to case
		name, _ := token.(string)
		field := ""
		for _, known := range []string{"auths", "servers"} {
			if strings.EqualFold(name, known) {
				field = known
			}
		}
		if field == "" {
			// The name is not printed: it can be a misplaced credential.
			proxyConfig.unknownField = true
			continue
		}
		if seen[field] {
			return nil, proxyConfigDamagedError(proxyPath, fmt.Sprintf(": it holds %q twice", field))
		}
		seen[field] = true
	}
	if proxyConfig.unknownField && len(proxyConfig.Servers) == 0 {
		return nil, proxyConfigDamagedError(proxyPath, ": it holds an unknown field and no servers")
	}
	return &proxyConfig, nil
}

func proxyConfigDamagedError(proxyPath, detail string) error {
	return fmt.Errorf("the proxy config %s is damaged%s. It was left unchanged. Repair the file or move it away, then try again", proxyPath, detail)
}

// loadProxyConfigForEdit is loadProxyConfig for a caller that saves the result.
// A field this version does not know would be lost by the save, so it refuses.
func loadProxyConfigForEdit() (*ProxyConfig, error) {
	proxyConfig, err := loadProxyConfig()
	if err != nil {
		return nil, err
	}
	if proxyConfig.unknownField {
		return nil, errors.New("the proxy config ~/.urnetwork/proxy holds a field this version does not know, and saving would delete it. Nothing was changed. Remove the field, then try again")
	}
	return proxyConfig, nil
}

// updateProxyConfig runs change on a fresh read of the internal config while
// holding the cross-process proxy lock, and saves it when change returns nil. A
// command that waits for the operator must ask first and then come here: a
// config read before the prompt would undo what another command saved since.
func updateProxyConfig(change func(*ProxyConfig) error) error {
	release, err := acquireProxyLockWithRetry()
	if err != nil {
		return fmt.Errorf("could not acquire proxy lock: %w", err)
	}
	defer release()
	proxyConfig, err := loadProxyConfigForEdit()
	if err != nil {
		return err
	}
	if err := change(proxyConfig); err != nil {
		return err
	}
	return saveProxyConfig(proxyConfig)
}

// clearProxyStores empties the saved proxies, proxy.state and the URL cache and
// source list. The proxy lock covers all three, so a health write of a running
// provider cannot bring the removed proxies back. A failure in one store does
// not stop the others, and the error names what was and was not cleared.
func clearProxyStores() error {
	release, err := acquireProxyLockWithRetry()
	if err != nil {
		return fmt.Errorf("could not acquire proxy lock: %w", err)
	}
	defer release()

	proxyConfig, err := loadProxyConfigForEdit()
	if err != nil {
		return err
	}
	clear(proxyConfig.Servers)
	if err := saveProxyConfig(proxyConfig); err != nil {
		return err
	}
	return finishProxyClear(clearProxyStateStore(), clearProxyURLStore())
}

// The writes of a reset. Tests replace them to fail one store.
var (
	writeClearedProxyState    = writeProxyState
	writeClearedProxyURLState = writeProxyURLState
)

// clearProxyStateStore resets proxy.state, so the next run starts ID assignment
// from 0.
func clearProxyStateStore() error {
	proxyStateMu.Lock()
	defer proxyStateMu.Unlock()
	state, err := readProxyState()
	if err != nil {
		return err
	}
	state.Proxies = map[string]ProxyEntry{}
	state.NextID = 0
	return writeClearedProxyState(state)
}

// clearProxyURLStore drops the cache and the sources, so fetched proxies do not
// come back after a restart.
func clearProxyURLStore() error {
	urlState, err := readProxyURLState()
	if err != nil {
		return err
	}
	urlState.Cache = map[string]ProxyURLEntry{}
	urlState.Sources = nil
	return writeClearedProxyURLState(urlState)
}

// finishProxyClear reports a reset whose saved proxies are already cleared.
func finishProxyClear(stateErr, urlErr error) error {
	cleared := []string{"the saved proxies"}
	var failures []error
	for _, store := range []struct {
		name string
		err  error
	}{{"proxy.state", stateErr}, {"proxy_url.json", urlErr}} {
		if store.err != nil {
			failures = append(failures, fmt.Errorf("%s not cleared: %w", store.name, store.err))
		} else {
			cleared = append(cleared, store.name)
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return fmt.Errorf("the reset is incomplete. Cleared: %s. Fix the error and run the command again\n%w", strings.Join(cleared, ", "), errors.Join(failures...))
}

// sourceURLForDisplay is a source URL without userinfo, query or path tokens. A
// URL that holds none of them is shown as it is.
func sourceURLForDisplay(raw string) string {
	label := urlSourceLabels([]string{raw})[0]
	for _, scheme := range []string{"https://", "http://"} {
		if strings.TrimSuffix(raw, "/") == scheme+label {
			return raw
		}
	}
	return label
}

// serverAuthRef is a server entry that names an auth key: the proxy address and
// the key name. All entries with one ref use the login of the key, so a ref
// belongs to one proxy identity.
type serverAuthRef struct {
	address string
	authKey string
}

// resolveInternalProxies returns the settings of every server in the internal
// config, and for each identity the sorted names of all auth keys that supply
// its login. A server whose key is null keeps the login in kept, which only the
// running provider still knows. Without one it falls back to the login in the
// entry, or none. The last settings of an identity win, and kept proxies come
// last. A key whose password lost to another entry is not named.
func resolveInternalProxies(proxyConfig *ProxyConfig, kept map[serverAuthRef]*connect.ProxySettings) (all []*connect.ProxySettings, authKeys map[string][]string) {
	type keyedLogin struct {
		settings *connect.ProxySettings
		authKey  string
	}
	var keyed []keyedLogin
	var running []*connect.ProxySettings
	for proxyAddress, authKey := range proxyConfig.Servers {
		settings := internalServerSettings(proxyConfig, proxyAddress, authKey)
		if settings.Address == "" {
			// The entry carries a credential in a shape no form accepts, so the
			// parser rejected it. Report the rejection without the entry: it is
			// the entry that holds the credential.
			tlog("[proxy] config entry rejected: invalid_address (expected host:port, host:port:user:pass or user:pass@host:port)\n")
			continue
		}
		auth, named := proxyConfig.Auths[authKey]
		if named && auth == nil {
			if live := kept[serverAuthRef{settings.Address, authKey}]; live != nil {
				running = append(running, live)
				keyed = append(keyed, keyedLogin{live, authKey})
				continue
			}
			named = false // the fallback login did not come from the key
		}
		all = append(all, settings)
		if named && authKey != "" {
			keyed = append(keyed, keyedLogin{settings, authKey})
		}
	}
	all = append(all, running...)

	winners := make(map[string]*connect.ProxySettings, len(all))
	for _, settings := range all {
		winners[settings.Key()] = settings
	}
	authKeys = map[string][]string{}
	for _, login := range keyed {
		if key := login.settings.Key(); sameAuth(login.settings, winners[key]) {
			authKeys[key] = append(authKeys[key], login.authKey)
		}
	}
	for key, names := range authKeys {
		slices.Sort(names)
		authKeys[key] = slices.Compact(names)
	}
	return all, authKeys
}

// keptLogins returns the settings of the proxies whose login came from a named
// auth key when the list was last applied (ProxyEntry.AuthKeys). A proxy with
// another origin is never in it, so removing its entry always stops it.
func keptLogins(entries map[string]ProxyEntry, proxies []*connect.ProxySettings) map[serverAuthRef]*connect.ProxySettings {
	kept := map[serverAuthRef]*connect.ProxySettings{}
	for _, settings := range proxies {
		if settings == nil {
			continue
		}
		for _, authKey := range entries[settings.Key()].AuthKeys {
			kept[serverAuthRef{settings.Address, authKey}] = settings
		}
	}
	return kept
}

// keptStateLogins is keptLogins for a reader outside the running pool. It has
// identities only: proxy.state holds no password.
func keptStateLogins(entries map[string]ProxyEntry) map[serverAuthRef]*connect.ProxySettings {
	var tracked []*connect.ProxySettings
	for key := range entries {
		address, user := connect.SplitProxyKey(key)
		settings := &connect.ProxySettings{Network: "tcp", Address: address}
		if user != "" {
			settings.Auth = &proxy.Auth{User: user}
		}
		tracked = append(tracked, settings)
	}
	return keptLogins(entries, tracked)
}

// recordProxyAuthKeys stores the auth key names of the applied list. It clears
// every name that no longer supplies the login, so a proxy that left the list
// cannot be kept later.
func recordProxyAuthKeys(state *ProxyState, authKeys map[string][]string) (changed bool) {
	for key, entry := range state.Proxies {
		if !slices.Equal(entry.AuthKeys, authKeys[key]) {
			entry.AuthKeys = authKeys[key]
			state.Proxies[key] = entry
			changed = true
		}
	}
	return changed
}
