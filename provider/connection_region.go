package main

import (
	"errors"
	"os"
	"strings"

	"github.com/urnetwork/connect"
)

// The connection_region key is the country the operator says this machine
// connects from (`urnet-tools set connection-region <code>`). It is stored only
// on this machine and is never sent. With a region, the platform's names are
// looked up over DNS over HTTPS only, the region's servers first. There is no
// plain DNS fallback. It does not hide
// the provider: the local network still sees the platform's address, and the
// name in the TLS handshake unless ECH is used.
const connectionRegionKey = "connection_region"

func connectionRegionValue(state *controlState) string {
	if v, ok := state.get(connectionRegionKey); ok {
		if strings.TrimSpace(v) == "" {
			return "unknown"
		}
		return v
	}
	return "off"
}

// A candidate cannot inherit a grant until the parent releases control.
// Use the same conservative policy on any unreadable snapshot or queue.
func restrictConnectionPolicy() {
	globalConnectionRecovery.SetEnabled(false)
	connect.RequireEncryptedPlatformDNS()
}

// The retiring parent may keep serving existing traffic during drain.
// Finish accepted mutations before giving up the socket. A handler that
// was still reading its command cannot acknowledge a later write.
func (s *controlState) setHandoff(retiring bool) {
	release := s.holdMutations()
	defer release()
	s.handoff = retiring
	applyConnectionPolicy(s, retiring)
}

func applyConnectionPolicy(state *controlState, restricted bool) {
	if restricted {
		restrictConnectionPolicy()
		return
	}
	if err := applyConnectionRegion(connectionRegionValue(state)); err != nil {
		restrictConnectionPolicy()
		tlog("[control] Cannot read region. Using encrypted DNS only and disabling recovery.\n")
		return
	}
	applyConnectionRecovery(connectionRecoveryValue(state))
}

func checkedConnectionState() (*controlState, error) {
	state, err := loadControlState()
	if err != nil {
		return nil, err
	}
	if err := replayPendingKey(state, connectionRegionKey); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := replayPendingKey(state, connectionRecoveryKey); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if _, err := connect.ParseIngressCountryCode(connectionRegionValue(state)); err != nil {
		return nil, err
	}
	return state, nil
}

func standaloneRegion() string {
	state, err := checkedConnectionState()
	if err != nil {
		return "unknown"
	}
	code, _ := connect.ParseIngressCountryCode(connectionRegionValue(state))
	return code
}

// The log does not name the country: the log goes into diag bundles.
func applyConnectionRegion(value string) error {
	previous := connect.IngressCountryCode()
	if err := connect.SetIngressCountryCode(value); err != nil {
		connect.RequireEncryptedPlatformDNS()
		return err
	}
	switch current := connect.IngressCountryCode(); {
	case current != "":
		tlog("⚙️ [control] applied connection_region: set. Platform names now use DNS over HTTPS only, with no plain DNS. This does not hide the provider.\n")
		warnIgnoredDnsServers(connect.UserDnsServers())
	case previous != "":
		tlog("⚙️ [control] applied connection_region: off\n")
	}
	return nil
}

// warnIgnoredDnsServers says which of the operator's own servers a region does
// not use. It gives counts only, because an entry can carry an account id.
func warnIgnoredDnsServers(servers connect.DnsServers) {
	if connect.IngressCountryCode() == "" {
		return
	}
	if plain, named := connect.IgnoredRegionDnsServers(servers); 0 < plain+named {
		tlog("⚠️ [control] dns_servers: with a connection region set, %d plain DNS address(es) and %d DoH url(s) with a host name are ignored for platform names. Use a DoH url with an IP address, such as https://<ip>/dns-query\n", plain, named)
	}
}
