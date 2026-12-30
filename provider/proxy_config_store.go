package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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

// nullLoginAddresses maps the address of every server whose named auth key is
// null to the identity it falls back to (its inline login, or none). An
// identity that a healthy entry also uses is mapped to "".
func nullLoginAddresses(proxyConfig *ProxyConfig) map[string]string {
	var addresses map[string]string
	healthy := map[string]bool{}
	for proxyAddress, authKey := range proxyConfig.Servers {
		settings := internalServerSettings(proxyConfig, proxyAddress, authKey)
		if auth, named := proxyConfig.Auths[authKey]; authKey == "" || !named || auth != nil {
			healthy[settings.Key()] = true
			continue
		}
		if addresses == nil {
			addresses = map[string]string{}
		}
		addresses[settings.Address] = settings.Key()
	}
	for address, key := range addresses {
		if healthy[key] {
			addresses[address] = ""
		}
	}
	return addresses
}

// keepNullLoginProxies keeps the login a running proxy already has when its
// auth key became null. Without it the fallback has another identity, and the
// reload would stop the working proxy and start one with the wrong login. With
// no such proxy running, the fallback stays in the set.
func keepNullLoginProxies(set map[string]*connect.ProxySettings, sourceOf map[string]string, nullLogins map[string]string, running []*connect.ProxySettings) {
	if len(nullLogins) == 0 {
		return
	}
	for _, live := range running {
		if live == nil {
			continue
		}
		fallback, ok := nullLogins[live.Address]
		if _, desired := set[live.Key()]; !ok || desired {
			continue
		}
		set[live.Key()] = live
		sourceOf[live.Key()] = "internal"
		if fallback != "" {
			delete(set, fallback)
			delete(sourceOf, fallback)
		}
	}
}

// internalStateProxies are the internal proxies proxy.state tracks, by identity
// only: the state holds no password.
func internalStateProxies(proxies map[string]ProxyEntry) []*connect.ProxySettings {
	var tracked []*connect.ProxySettings
	for key, entry := range proxies {
		if entry.Source == "internal" || entry.Source == "" {
			address, user := connect.SplitProxyKey(key)
			settings := &connect.ProxySettings{Network: "tcp", Address: address}
			if user != "" {
				settings.Auth = &proxy.Auth{User: user}
			}
			tracked = append(tracked, settings)
		}
	}
	return tracked
}
