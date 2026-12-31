package main

import (
	"net/url"
	"strings"

	"github.com/urnetwork/connect"
)

// The dns_servers key names the operator's own DNS servers, as a comma
// separated list of https DoH urls and ip addresses. dns_backup turns the
// backup DoH servers on or off. Both apply live.

func applyDnsServers(value string) error {
	servers, err := connect.ParseDnsServers(value)
	if err != nil {
		return err
	}
	connect.SetUserDnsServers(servers)
	// counts only: a DoH url can carry an account id in its path
	if !servers.Empty() {
		tlog("⚙️ [control] applied dns_servers: %d DoH url(s), %d plain DNS address(es)\n", len(servers.DohUrls), len(servers.PlainIpv4)+len(servers.PlainIpv6))
	}
	warnIgnoredDnsServers(servers)
	return nil
}

func dnsServersValue(state *controlState) string {
	if v, ok := state.get("dns_servers"); ok {
		return v
	}
	return "off"
}

func dnsBackupEnabledValue(value string) bool {
	return !strings.EqualFold(strings.TrimSpace(value), "off")
}

func dnsBackupValue(state *controlState) string {
	if state != nil {
		if v, ok := state.get("dns_backup"); ok && strings.EqualFold(strings.TrimSpace(v), "off") {
			return "off"
		}
	}
	return "on"
}

// controlLogValue is a control value as the log, the command audit and the diag
// bundle show it. A DoH url can carry an account id in its path, so only its
// host is kept. urnet-tools has the same rule in diagSettingValue.
func controlLogValue(key string, value string) string {
	// the country is the operator's location, and the log goes into diag bundles
	if key == connectionRegionKey && !strings.EqualFold(value, "off") {
		return "(set)"
	}
	if key != "dns_servers" {
		return value
	}
	entries := strings.Split(value, ",")
	for i, entry := range entries {
		entry = strings.TrimSpace(entry)
		if u, err := url.Parse(entry); err == nil && u.Scheme != "" && u.Host != "" {
			entry = u.Scheme + "://" + u.Host + "/..."
		} else if strings.ContainsAny(entry, "/?#@") {
			entry = "(not a DNS server)"
		}
		entries[i] = entry
	}
	return strings.Join(entries, ",")
}
