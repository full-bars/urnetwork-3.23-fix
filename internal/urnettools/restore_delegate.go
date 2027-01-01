package urnettools

import (
	"fmt"
	"github.com/urnetwork/connect"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// This file restores urnet-tools commands that the Go rewrite STRIPPED from
// the legacy shell tool (Provider_Install_Linux.sh + urnet-tools.ps1):
//
//	auth            authenticate a provider (delegates to the provider binary)
//	choose-network  switch API/connect URLs (delegates to the provider binary)
//	fast-auth       toggle the auth-rate-limiter bypass marker
//	set             read/write/clear runtime tunings in ~/.urnetwork
//
// auth and choose-network delegate to the targeted provider binary via
// providerSubcommand (the same pattern proxy/summary use). They
// must NOT run parseGlobalFlags first, because the provider binary's own -f
// (force-overwrite the JWT) has to reach the provider rather than being
// consumed by the tool. fast-auth and set are file operations in the
// provider's state dir (~/.urnetwork), matching the files the provider reads
// at runtime.

// stripDryRunFlag extracts -n/--dry-run from args. Used by the delegation
// commands (auth/choose-network) that must honour dry-run rather than forward
// it to a provider binary that rejects it.
func stripDryRunFlag(args []string) (bool, []string) {
	dry := false
	var rest []string
	for _, a := range args {
		if a == "-n" || a == "--dry-run" {
			dry = true
			continue
		}
		rest = append(rest, a)
	}
	return dry, rest
}

// cmdAuth restores `urnet-tools auth [<auth-code>] [target]`. It delegates
// to the targeted provider binary's `auth` subcommand, streaming output and
// error to this process. The provider already prompts to overwrite an
// existing JWT unless -f is given (provider/main.go auth()), so user flags
// including the provider's own -f are passed through untouched rather than
// the tool forcing an overwrite.
func cmdAuth(args []string) error {
	if hasHelpFlag(args) {
		fmt.Fprint(os.Stderr, logoHelp(`urnet-tools auth: authenticate a provider

Usage: urnet-tools auth [<auth-code>] [target]

Authenticate the targeted provider against the URnetwork API. Omit the auth
code to type it at a hidden prompt. Pass -f to overwrite existing credentials
without a confirmation prompt.

Provider flags pass through (for example --api_url=...). Run 'providers' to
see each provider's --unit, --user, and --network.
`))
		return nil
	}
	dryRun, args := stripDryRunFlag(args)
	t, rest, err := parseTargetFlagsLenient(args)
	if err != nil {
		return err
	}
	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	// Audience trail without an extra prompt (auth is a consequential write).
	_, _ = confirmGate("authenticate "+providerLabel(p), p, true, dryRun)
	if dryRun {
		fmt.Printf("[dry-run] would delegate 'provider auth' on %s\n", providerLabel(p))
		return nil
	}
	return providerSubcommand(p, append([]string{"auth"}, rest...)...)
}

// cmdChooseNetwork restores `urnet-tools choose-network [target]` with either
// two positional URLs or --reset. It delegates to the provider binary's
// `choose_network` subcommand, which saves the API/connect URLs as the chosen
// network (or, with --reset, clears the saved network and reverts to the main
// network).
func cmdChooseNetwork(args []string) error {
	if hasHelpFlag(args) {
		fmt.Fprint(os.Stderr, logoHelp(`urnet-tools choose-network: set the network the provider connects to

Usage: urnet-tools choose-network <api_url> <connect_url> [target]
       urnet-tools choose-network main|beta [target]
       urnet-tools choose-network --reset [target]

Save an API URL (http/https) and connect URL (ws/wss) as the provider's chosen
network. Pass main or beta to select a built-in network preset. Pass --reset to
clear the saved network and revert to main. Delegates to the provider binary.
`))
		return nil
	}
	dryRun, args := stripDryRunFlag(args)
	t, rest, err := parseTargetFlagsLenient(args)
	if err != nil {
		return err
	}
	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	// Audience trail without an extra prompt (repointing the network is
	// consequential).
	_, _ = confirmGate("choose network "+providerLabel(p), p, true, dryRun)
	if dryRun {
		fmt.Printf("[dry-run] would delegate 'provider choose_network' on %s\n", providerLabel(p))
		return nil
	}
	return providerSubcommand(p, append([]string{"choose_network"}, rest...)...)
}

// cmdFastAuth restores `urnet-tools fast-auth on|off|status [target]`: it
// manages the ~/.urnetwork/fast_auth marker file that bypasses the provider's
// auth rate limiter. Existence of the marker is the on/off state (the
// provider treats any presence of the file as unlocked), matching the legacy
// shell do_fast_auth. Honours --dry-run and the confirm/force gate.
func cmdFastAuth(args []string, force, dryRun bool) error {
	// Parse the full arg list for target flags FIRST, then take the action
	// token from what remains. This matches cmdSet and means a target flag
	// placed before the action (e.g. `fast-auth --unit myunit on`) is handled
	// instead of the action silently dropping and the command erroring
	// misleadingly.
	t, rest, err := parseTargetFlags(args)
	if err != nil {
		return err
	}
	sub := ""
	if len(rest) > 0 {
		sub = rest[0]
		rest = rest[1:]
	}
	if len(rest) > 0 {
		return fmt.Errorf("fast-auth takes on|off|status only (got %v)", rest)
	}
	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	// Cross-user elevation for mutating forms (on/off); status is read-only
	// and needs no elevation.
	if (sub == "on" || sub == "off") && !dryRun {
		if elevated, err := maybeElevateForCrossUser("fast-auth", p, args, force, dryRun); elevated {
			return err
		}
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}
	switch sub {
	case "on", "off":
		// Mirrors the audit-trail + confirm convention used by report set/off and
		// the tune commands: even -f prints the target line to stderr; without
		// -f the operator must type an explicit yes.
		ok, err := confirmGate("fast-auth "+sub+" "+providerLabel(p), p, force, dryRun)
		if err != nil {
			return err
		}
		if !ok {
			return nil // dry-run or declined: confirmGate printed the audit line
		}
		return setFastAuthMarker(p, sub == "on", dryRun)
	case "", "status":
		val, _, found, _ := queryControlOverride(p, "fast_auth")
		if found && strings.EqualFold(val, "on") {
			fmt.Printf("fast-auth: on for %s (rate limiter bypassed)\n", providerLabel(p))
		} else {
			fmt.Printf("fast-auth: off for %s (rate limiter active) — use 'fast-auth on' to bypass\n", providerLabel(p))
		}
	default:
		// Unknown action is rejected, never silently treated as status: a typo
		// must not enable the bypass.
		return fmt.Errorf("fast-auth action must be on, off, or status (got %q)", sub)
	}
	return nil
}

// validateSetValue rejects values the provider would silently discard (it keeps
// the startup default for an unparseable/out-of-range value), so the command
// never reports an effect that provably cannot take place.
func validateSetValue(key, value string) error {
	switch key {
	case "proxy-url-refresh", "cleanup-interval":
		d, err := time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("%s: invalid duration %q (use e.g. 30s, 5m, 1h)", key, value)
		}
		min := 10 * time.Second
		if key == "cleanup-interval" {
			min = time.Minute
		}
		if d < min {
			return fmt.Errorf("%s: %s is below the minimum %s", key, value, min)
		}
	case "proxy-url-max":
		if n, err := strconv.Atoi(value); err != nil || n < 0 {
			return fmt.Errorf("%s: must be a non-negative integer (got %q)", key, value)
		}
	case "cleanup-scope":
		switch value {
		case "none", "url", "all":
		default:
			return fmt.Errorf("%s: must be none, url, or all (got %q)", key, value)
		}
	}
	return nil
}

// setKeyFiles maps a user-facing `set` key to the filename the provider reads
// in its state dir. Mirrors the legacy _set_key_to_file table.
var setKeyFiles = map[string]string{
	"node-name":             "node_name",
	"proxy-url-max":         "proxy_url_max",
	"mem-shed":              "mem_shed",
	"metrics-proxy-series":  "metrics_proxy_series",
	"metrics-cache-seconds": "metrics_cache_seconds",
	"proxy-url-refresh":     "proxy_url_refresh",
	"cleanup-scope":         "proxy_dead_cleanup_scope",
	"cleanup-interval":      "proxy_dead_cleanup_interval",
	"fast-auth":             "fast_auth",
}

// setKeyHelps describes each key for `set help` / usage.
var setKeyHelps = []string{
	"  node-name           <string>      dashboard node name (default: hostname)",
	"  fast-auth           on|off        bypass the auth rate limiter",
	"  self-heal           on|off        enable proxy load gate and dead-proxy cleanup",
	"  proxy-url-max       <int>         max proxies from URL feeds (default: 500)",
	"  proxy-url-refresh   <duration>    URL proxy refresh interval (default: 1h, min: 10s)",
	"  cleanup-scope       none|url|all  dead proxy cleanup scope (default: url)",
	"  cleanup-interval    <duration>    dead proxy cleanup interval (default: 6h, min: 1m)",
	"  hot-restart         on|off        preserve client JWTs across restarts",
	"  oom-cap             on|off|shadow OOM-aware start cap: shadow logs what it would do (default), on enforces, off disables and forgets the standing cap",
	"  mem-shed            on|off|shadow memory shed: lowers the running-proxy cap when the heap and the host are both short of memory (default: shadow, logs what it would do). on enforces, off disables",
	"  metrics-proxy-series <int>|all   per-proxy metric series for the top earners only (default: 200). all exports every proxy",
	"  metrics-cache-seconds <seconds>  reuse one rendered /metrics scrape for this long (default: 15, 0 turns the cache off, max: 3600)",
	"  smart-dialer        on|off        prefer faster transports when DPI bypass is unneeded. Needs a restart because the probe loop starts per identity",
	"  gomemlimit          <bytes>       Go runtime memory limit (e.g. 256MiB, 1GiB)",
	"  gogc                <int>|off|disabled  GC target percent (default: 100). off clears. disabled turns GC off entirely (unbounded heap)",
	"  profile             <profile>     tuning profile: auto, eco, lowmem, turbo-v4, turbo-v8",
	"  ramlogs             on|off        log to an in-memory buffer (needs restart)",
	"  metrics             on|off        enable the Prometheus /metrics endpoint",
	"  metrics-listen      auto|<ip:port>  /metrics listen address (default: auto). auto binds loopback and every Tailscale IPv4 (0.0.0.0 in a container). An explicit address is used as-is. off clears back to auto. Live: rebinds a running listener",
	"  h3                  off|direct|on|auto|N|max  H3, H3 over DNS and the DNS pump are fallbacks behind H1. direct: direct slot only. on: also run plain H3 beside H1 on that slot. N: add up to N ranked proxies. all: fill the memory-based ceiling (0 to 64 proxy slots). auto: grow and shed the ranked set with memory pressure. Proxy H3 requires a SOCKS5 UDP relay with verdict ok and DNS over HTTPS through the same proxy. off: H1 only. Clearing restores URNETWORK_H3 and the startup default",
	"  log-level           quiet|normal  quiet hides per-request and per-contract log lines and writes a backend health summary every 5m; a backend warning shows at both levels; errors stay (default: normal, env URNETWORK_LOG_LEVEL)",
	"  h1-plus             on|off        enable H1+ transport fallback (applies live)",
	"  ip-version          dual|ipv4|ipv6|legacy  IP family preference for provider connections",
	"  proxy-target-family v4|proxy      target IP family for proxied traffic",
	"  p2p-source-binding  off|count|drop  bound peer source handling (default: drop). Multihop P2P requires count or off",
	"  p2p-forged-source-drop on|off     drop direct frames claiming platform or self (default: on)",
	"  send-window-growth  on|off        let a send window grow on long fast paths (default: off, beta). Needs a 4 MiB window and a host with 3000 MiB or more",
	"  send-window-peer-limit on|off     limit a sender to the peer's advertised receive window after the peer holds data out of order (default: on)",
	"  h3-datagram         on|off        offer QUIC DATAGRAM on H3 connections (default: on). A server that accepts the offer sends small frames as datagrams, while provider sends stay on the stream unless h3-datagram-send is on. Live: re-dials H3, which does not count as a drop",
	"  h3-datagram-send    on|off        send small frames as QUIC datagrams too (default: on, needs h3-datagram). Both ends must support sending. Falls back to the reliable stream if congested or blackholed",
	"  platform-auth       default|on|off  post-quantum check of the platform's own servers, beside the normal certificate check (default: default). default: check, count and warn, never refuse. on: refuse a connection that fails the check, which takes the provider offline while the check fails. off: no check. Custom api or connect urls are never checked. Live, no restart. on closes the connections that did not pass the check and dials them again (restart claim daemons so they follow); other values apply to new connections. sn status and proxy doctor also refuse under on, but do not see a value set only in the provider service environment. Clearing returns to URNETWORK_PLATFORM_AUTH",
	"  tls-hello           go|chrome     which TLS ClientHello new connections present (default: chrome). chrome: a Chrome browser hello, which a filtering network is less likely to single out. go: Go's own hello. on and off also work: on is chrome, off is go. Live, no restart: only new dials change and open connections keep their handshake. Clearing returns to URNETWORK_TLS_HELLO (go or chrome). 'set tls-hello go' is the kill switch",
	"  dns-servers         <list>|off    your own DNS servers, comma separated: https DoH urls and ip addresses. A DoH url is asked before the default DoH servers. An ip address is a plain DNS server (port 53) that replaces the built-in plain DNS servers (9.9.9.10, 1.1.1.1, 1.0.0.1, 185.222.222.222, 45.11.45.11), which answer when DoH cannot. The defaults stay as DoH servers. Each server asked learns the names. Live, no restart",
	"  connection-region   cn|ir|kz|ru|off  the country this machine connects from (default: off). The provider then looks up the platform names over DNS over HTTPS only. For cn and ru it asks that country's DoH servers first. There is no plain DNS fallback: without a usable address the direct connection may stay offline. Plain addresses in dns-servers, and DoH urls with a host name, are ignored for these names. The choice stays on this machine. It does not hide the provider. The local network still sees the platform's address, and the name in the TLS handshake unless ECH is used. Live, no restart",
	"  connection-recovery on|off        let sign-in and API requests go through an extender relay when the direct connection fails (default: off). A relay learns this machine's public address and that it contacts the platform. It cannot read the requests. Traffic, the extender role and proxies never use it, so earning still needs the direct connection. off ends such requests at once. Live, no restart",
	"  dns-backup          on|off        ask the backup DoH servers (AliDNS, DNSPod, Yandex, DNS4EU, AdGuard) when none of the five default ones responds (default: on). Never asked while a default one works. AliDNS, DNSPod and Yandex are asked only for names the provider itself needs, and names the extender looks up for others go only to DNS4EU and AdGuard. off disables the backup list. Regional choices still apply. Each server asked learns the names. Live, no restart. One-shot commands read it when they start, and claim-daemon reads it only when it starts",
	"  baseline            on|off        record behavior, transport split, and lifetime counters to baseline.jsonl every 15m for 'baseline show|compare' (default: on)",
	"  pprof               on|off|<ip:port>  loopback pprof server for goroutine, heap, and thread profiles (default: on at 127.0.0.1:6060)",
	"  proxy-audit         on|off        grade proxies and park failing ones (default: off). Observe mode by default (logs verdicts only). Parks failing proxies only when hot-restart is also on",
	"  udp-probe           on|off        run background UDP coverage sweeps (default: on). Client safety checks stay active when sweeps are off",
	"  proxy-ipv6-probe    on|off        probe proxies for IPv6 capability during sweeps (default: on)",
	"  proxy-udp-ipv6      on|off        relay client UDP to IPv6 destinations via proxies measured to carry it (default: on). off refuses every IPv6 destination",
	"  identity-self-heal  on|off        replace confirmed missing clients (default: on)",
	"  proxy-dualstack     on|off        let IPv6-capable proxies connect to the platform over IPv6 as dual stack (default: on, emergency off switch)",
	"  extender            on|off        enable or disable the extender role (default: on)",
	"  extender-discovery  off|on|feed-only  serve directory feed and optionally join gossip (default: on when extender is on)",
	"  extender-tcp443     on|off        TLS carrier on TCP 443 (default: on; required for platform listing)",
	"  extender-udp443     on|off        QUIC carrier on UDP 443 (default: on)",
	"  extender-udp4053    on|off        DNS carrier on UDP 4053 (default: on)",
	"  extender-udp53      on|off        DNS carrier on UDP 53 (default: on, requires bind permission)",
	"  extender-camouflage on|off        authenticated camouflage on the extender's tcp carrier, splice off (default: on)",
	"  extender-seed-mirrors <urls>|off  https mirrors of the signed extender seed, comma separated, each url or url@ip[:port] (default: none). May be contacted even with recovery off when no relay is known, or after repeated relay failures with recovery on. The service sees your public address and list request",
}

// treatsOffAsClear reports whether `set <key> off` is turned into a generic
// clear (drop the override, revert to the startup default) rather than being
// sent to the provider as the value "off".
//
// For most keys the two are the same intent and the clear path is a fine
// shortcut. The exceptions send "off" as a real value, because their off state
// is not their default: hot_restart and ramlogs keep a concrete off behaviour,
// proxy_self_heal and metrics would otherwise revert to a default that is not
// off, oom_cap would revert to the "shadow" default, which decides and logs
// but enforces nothing, so the documented kill switch would never turn the
// feature off, baseline would revert to "on", so `set baseline off` would
// report success while the recorder kept writing, and h3 would revert to
// URNETWORK_H3, which may be on, so the box an operator switched off would
// come back on at the next start.
//
// extender is the same shape, and the sharper case: its default is ON, so
// treating `extender off` as a clear would turn the extender back on.
//
// tls_hello is the same shape: a clear hands the hello back to
// URNETWORK_TLS_HELLO, which may say on, so `set tls-hello off` must persist a
// real off value or the box an operator switched back to Go's hello returns to
// the parrot at the next start.
//
// platform_auth too: its default checks, so off must be saved as off.
//
// p2p_source_binding and p2p_forged_source_drop are the same shape. Their live
// defaults are "drop" and "on", so clearing either one puts the source guard
// back to dropping or back on, the opposite of the kill switch the operator
// asked for.
func treatsOffAsClear(canonicalKey string) bool {
	switch canonicalKey {
	case "hot_restart", "ramlogs", "proxy_self_heal", "p2p_source_binding", "p2p_forged_source_drop", "send_window_growth", "send_window_peer_limit", "metrics", "oom_cap", "mem_shed", "baseline", "h3", "tls_hello", "platform_auth", "extender", "extender_discovery", "extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53", "extender_camouflage", "pprof", "udp_probe", "identity_self_heal", "proxy_dualstack", "proxy_udp_ipv6", "proxy_ipv6_probe", "dns_backup", "connection_region", "connection_recovery":
		return false
	}
	return true
}

func printSetHelp() {
	fmt.Fprint(os.Stderr, logoHelp(`urnet-tools set: runtime tuning overrides

Usage: urnet-tools set <key> [<value>|off] [target]

Manage runtime overrides through the provider control socket
(~/.urnetwork/provider.sock). Most changes apply live without a restart.
The profile, ramlogs, and smart-dialer keys require a restart. When the
provider is stopped, changes queue in pending_overrides.json for next start.

Set a value:  urnet-tools set <key> <value>
Show current: urnet-tools set <key>
Clear it:     urnet-tools set <key> off (for keys that use off to clear)
              For carrier and feature toggles, off is saved as a value.
              Where off is a value (platform-auth, tls-hello, h3, baseline, oom-cap, mem-shed, dns-backup), go
              back to the startup default with: urnet-tools unset <key>
List all:     urnet-tools set

Available keys:
`))
	for _, l := range setKeyHelps {
		fmt.Fprintln(os.Stderr, l)
	}
	fmt.Fprint(os.Stderr, `
Duration format: Go-style, e.g. 30s, 5m, 1h, 24h.
Byte format: Go-style, e.g. 256MiB, 1GiB, 500MB.
`)
}

// cmdSet restores `urnet-tools set <key> [<value>|off] [target]`: it manages the
// provider's runtime overrides via its control socket, falling back to
// pending_overrides.json if the provider is not running.
func cmdSet(args []string, force, dryRun bool) error {
	t, rest, err := parseTargetFlags(args)
	if err != nil {
		return err
	}
	if len(rest) > 0 && rest[0] == "help" {
		printSetHelp()
		return nil
	}
	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	// Cross-user elevation: an unprivileged caller targeting another user's
	// provider must re-exec under sudo BEFORE trying to write its state dir,
	// or the mutation fails with a raw permission error. Mirror the
	// status/logs/report pattern. Read-only forms (no key / key only) don't
	// elevate because they cannot mutate.
	needsElevation := len(rest) >= 2
	if needsElevation && !dryRun {
		if elevated, err := maybeElevateForCrossUser("set", p, args, force, dryRun); elevated {
			return err
		}
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}

	// No key: list every active override.
	if len(rest) == 0 {
		return formatSets(p, "")
	}
	key := rest[0]
	// key only: show current value.
	if len(rest) == 1 {
		canonicalKey, ok := canonicalControlKey(key)
		if !ok {
			return fmt.Errorf("unknown key %q (see 'urnet-tools set help')", key)
		}
		return formatSets(p, canonicalKey)
	}
	if len(rest) > 2 {
		return fmt.Errorf("set takes <key> [<value>|off] (got %v)", rest[1:])
	}
	canonical, _ := canonicalControlKey(key)
	code, parseErr := connect.ParseIngressCountryCode(rest[1])
	if canonical == "connection_region" && parseErr == nil && code != "" {
		// An unreadable value must not stop the operator from setting a region.
		// The backups then count as on, which names the most recipients.
		backup, _, _, _ := queryControlOverride(p, "dns_backup")
		servers, _, _, serverErr := queryControlOverride(p, "dns_servers")
		if serverErr != nil {
			fmt.Fprintf(os.Stderr, "warning: dns-servers could not be read, so the list below may miss your own servers: %v\n", serverErr)
		}
		fmt.Fprint(os.Stderr, resolverNotice(code, !strings.EqualFold(backup, "off"), servers))
	}
	printConnectionNotice(os.Stderr, key, rest[1])
	// Gate before mutating the state dir, like the other single-target write
	// commands (audit line to stderr even under -f; explicit yes otherwise).
	ok, err := confirmGate(fmt.Sprintf("set %s on %s", key, providerLabel(p)), p, force, dryRun)
	if err != nil {
		return err
	}
	if !ok {
		return nil // dry-run or declined: confirmGate printed the audit line
	}
	return applySetOverride(p, key, rest[1], dryRun)
}

func resolverNotice(code string, backup bool, custom string) string {
	names := "Cloudflare, Quad9, DNS.SB"
	switch code {
	case "cn":
		names = "AliDNS, DNSPod/Tencent (regional), " + names
	case "ru":
		names = "Yandex (regional), " + names
	}
	if backup {
		names += ", backups AliDNS, DNSPod, Yandex, DNS4EU and AdGuard"
	}
	servers, _ := connect.ParseDnsServers(custom)
	for _, endpoint := range servers.DohUrls {
		if u, err := url.Parse(endpoint); err == nil && net.ParseIP(u.Hostname()) != nil {
			names += ", " + u.Host
		}
	}
	notice := "Encrypted DNS services may see your public address and the names you ask for. Possible recipients include " + names + ".\n"
	if code == "ir" {
		notice += "Warning: In tests from Iran in December 2026, the built-in encrypted DNS servers did not answer. With this region set, the provider may not find URnetwork. Leave the region off unless you have an encrypted DNS server that works from Iran. To add one, use its IP address, for example: urnet-tools set dns-servers https://192.0.2.10/dns-query (put your server's address in place of 192.0.2.10; its certificate must cover that address). With the region off, the provider can fall back to plain DNS, which your network can read.\n"
	}
	return notice
}

// connectionNotice is what the operator should know before a connection setting
// is turned on. It is printed before the confirmation, and with -f too.
func connectionNotice(key string, value string) string {
	canonicalKey, _ := canonicalControlKey(key)
	value = strings.ToLower(strings.TrimSpace(value))
	switch canonicalKey {
	case "connection_recovery":
		if value != "on" {
			return ""
		}
		return `Your network can see direct attempts and which relay or seed service you contact.
Direct and relay attempts may overlap. A relay can see your public address and the platform you contact.
The platform still receives your login over encrypted HTTPS.
A seed service can see who asks for its list.
This does not hide your provider or guarantee it can carry traffic.
It helps only when a relay is known. The provider learns relays while it is online, or from
extender-seed-mirrors. One-shot commands such as auth never use a relay.
`
	case "extender_seed_mirrors":
		if value == "off" || value == "" {
			return ""
		}
		return "This separately permits list requests, even with recovery off. The list service sees your public address and request.\n"
	case "connection_region":
		code, err := connect.ParseIngressCountryCode(value)
		if err != nil {
			return ""
		}
		if code == "" {
			return "Turning the region off can expose platform names to your network through plain DNS.\n"
		}
		return `This setting does not hide your provider. Your network can see which addresses you
contact and may see the platform name. The DNS transport shows a platform name in its packets.
The platform names are looked up over encrypted DNS only. If no encrypted DNS server
answers, a direct connection may fail. A SOCKS5 proxy may receive and resolve the
name by configuration or after encrypted DNS fails. An unencrypted proxy connection
can expose it on the way. The proxy's own DNS may be plain.
The direct slot can publish your address, accept incoming connections and send other
people's traffic from your connection. A proxy list still leaves the direct slot active
by default.
`
	}
	return ""
}

func printConnectionNotice(w io.Writer, key string, value string) {
	if notice := connectionNotice(key, value); notice != "" {
		fmt.Fprint(w, notice)
	}
}

// cmdUnset clears a runtime override: `urnet-tools unset <key> [target]`.
//
// It exists because `set <key> off` cannot mean "go back to the startup
// default" for the keys where off is a real value: `tls-hello off` selects Go's
// own TLS hello, `h3 off` is H1 only, and so are baseline and oom-cap. `unset`
// drops the key instead, so the box follows its unit and the code default
// again. The provider applies the clear live over the control socket, or the
// command queues a clear for the next start when no provider is listening.
func cmdUnset(args []string, force, dryRun bool) error {
	t, rest, err := parseTargetFlags(args)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return fmt.Errorf("unset requires a key: `urnet-tools unset <key>` (run 'set help' for the list)")
	}
	if len(rest) > 1 {
		return fmt.Errorf("unset takes one key and no value (got %v)", rest)
	}
	key := rest[0]
	canonicalKey, ok := canonicalControlKey(key)
	if !ok {
		return fmt.Errorf("unknown key %q (see 'urnet-tools set help')", key)
	}
	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}
	if !dryRun {
		if elevated, err := maybeElevateForCrossUser("unset", p, args, force, dryRun); elevated {
			return err
		}
	}
	if canonicalKey == "connection_region" {
		printConnectionNotice(os.Stderr, key, "off")
	}
	ok, err = confirmGate(fmt.Sprintf("unset %s on %s", key, providerLabel(p)), p, force, dryRun)
	if err != nil {
		return err
	}
	if !ok {
		return nil // dry-run or declined: confirmGate printed the audit line
	}
	return applyUnsetOverride(p, key, canonicalKey, dryRun)
}

// applyUnsetOverride clears one key on a resolved provider, live over the
// control socket or queued when the provider is stopped.
func applyUnsetOverride(p Provider, key, canonicalKey string, dryRun bool) error {
	if canonicalKey == "fast_auth" {
		return setFastAuthMarker(p, false, dryRun)
	}
	if dryRun {
		fmt.Printf("[dry-run] would clear %s for %s and revert to startup default\n", key, providerLabel(p))
		return nil
	}
	appliedLive, needsRestart, err := applyControlOverride(p, "clear", canonicalKey, "", false)
	if err != nil {
		return err
	}
	switch {
	case appliedLive && needsRestart:
		fmt.Printf("%s cleared for %s (persisted; takes effect at the next start)\n", key, providerLabel(p))
		fmt.Printf("  ⚠ %s requires a restart to take effect\n", key)
	case appliedLive:
		fmt.Printf("%s cleared for %s (applied live via control socket)\n", key, providerLabel(p))
	default:
		fmt.Printf("%s cleared for %s (provider not running; queued in pending_overrides.json, takes effect on next start)\n", key, providerLabel(p))
	}
	return nil
}

// applySetOverride writes, clears, or shows the runtime override for one key
// on a resolved provider. It talks to the provider's control socket if reachable,
// or queues the change in pending_overrides.json if the provider is down.
func applySetOverride(p Provider, key, value string, dryRun bool) error {
	canonicalKey, ok := canonicalControlKey(key)
	if !ok {
		return fmt.Errorf("unknown key %q (see 'urnet-tools set help')", key)
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}

	// fast-auth is existence-based, not value-based — manage via fast_auth helper
	if canonicalKey == "fast_auth" {
		switch value {
		case "on":
			return setFastAuthMarker(p, true, dryRun)
		case "off":
			return setFastAuthMarker(p, false, dryRun)
		default:
			// A typo must not silently enable the bypass.
			return fmt.Errorf("set fast-auth accepts 'on' or 'off' only (got %q); 'fast-auth <on|off|status>' queries status", value)
		}
	}

	// EqualFold, matching validateControlValue: an exact match let "OFF"
	// pass validation and reach the provider as a set rather than a clear.
	if strings.EqualFold(value, "off") && treatsOffAsClear(canonicalKey) {
		if dryRun {
			fmt.Printf("[dry-run] would clear %s for %s and revert to startup default\n", key, providerLabel(p))
			return nil
		}
		appliedLive, needsRestart, err := applyControlOverride(p, "clear", canonicalKey, "", false)
		if err != nil {
			return err
		}
		switch {
		case appliedLive && needsRestart:
			// The socket accepted the clear; the running process keeps its
			// current value. Saying "applied live" here would claim an effect
			// on the process that does not happen.
			fmt.Printf("%s cleared for %s (persisted; takes effect at the next start)\n", key, providerLabel(p))
			fmt.Printf("  ⚠ %s requires a restart to take effect\n", key)
		case appliedLive:
			fmt.Printf("%s cleared for %s (applied live via control socket)\n", key, providerLabel(p))
		default:
			fmt.Printf("%s cleared for %s (provider not running; queued in pending_overrides.json, takes effect on next start)\n", key, providerLabel(p))
		}
		return nil
	}

	if err := validateControlValue(canonicalKey, value); err != nil {
		return err
	}

	if dryRun {
		fmt.Printf("[dry-run] would set %s=%s for %s\n", key, value, providerLabel(p))
		return nil
	}

	appliedLive, needsRestart, err := applyControlOverride(p, "set", canonicalKey, value, false)
	if err != nil {
		return err
	}
	switch {
	case appliedLive && needsRestart:
		// Same distinction as the clear path: accepted by the socket, adopted
		// at the next start, not by the running process.
		fmt.Printf("%s set to %s for %s (persisted; takes effect at the next start)\n", key, value, providerLabel(p))
		fmt.Printf("  ⚠ %s requires a restart to take effect\n", key)
	case appliedLive:
		fmt.Printf("%s set to %s for %s (applied live via control socket)\n", key, value, providerLabel(p))
	default:
		fmt.Printf("%s set to %s for %s (provider not running; queued in pending_overrides.json, takes effect on next start)\n", key, value, providerLabel(p))
	}
	return nil
}

// setFastAuthMarker sets or clears the auth-rate-limiter bypass marker in the
// provider's control state, honouring --dry-run.
func setFastAuthMarker(p Provider, on bool, dryRun bool) error {
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}
	if !on {
		if dryRun {
			fmt.Printf("[dry-run] would disable fast-auth for %s\n", providerLabel(p))
			return nil
		}
		appliedLive, _, err := applyControlOverride(p, "clear", "fast_auth", "", false)
		if err != nil {
			return err
		}
		if appliedLive {
			fmt.Printf("fast-auth: off for %s — auth rate limiter active (applied live via control socket)\n", providerLabel(p))
		} else {
			fmt.Printf("fast-auth: off for %s — auth rate limiter active (queued in pending_overrides.json)\n", providerLabel(p))
		}
		return nil
	}
	if dryRun {
		fmt.Printf("[dry-run] would enable fast-auth for %s\n", providerLabel(p))
		return nil
	}
	appliedLive, _, err := applyControlOverride(p, "set", "fast_auth", "on", false)
	if err != nil {
		return err
	}
	if appliedLive {
		fmt.Printf("fast-auth: on for %s — auth rate limiter bypassed (effective immediately via control socket)\n", providerLabel(p))
	} else {
		fmt.Printf("fast-auth: on for %s — auth rate limiter bypassed (queued in pending_overrides.json, takes effect on next start)\n", providerLabel(p))
	}
	return nil
}

// fastAuthDisplayValue renders the answer for fast-auth. A live socket or a
// stored value carries the setting itself: only "on" bypasses the limiter, and
// a stored "off" must not read as on. The legacy marker has no value to read;
// its existence is the state, so it answers "on".
func fastAuthDisplayValue(val, source string) string {
	if source == "legacy" {
		return "on"
	}
	return val
}

// formatSets prints active runtime overrides from the provider's control state.
// When want is non-empty it prints only that one setting's status; otherwise it
// lists every override in canonical key order.
func formatSets(p Provider, want string) error {
	if want != "" {
		canonicalKey, ok := canonicalControlKey(want)
		if !ok {
			return fmt.Errorf("unknown key %q (see 'urnet-tools set help')", want)
		}
		val, source, found, err := queryControlOverride(p, canonicalKey)
		if err != nil {
			return err
		}
		if found {
			if canonicalKey == "fast_auth" {
				// The answer is the value the provider holds, with its source:
				// a value queued for a stopped provider used to print exactly
				// like a live one, and a stored "off" used to read as on.
				if label := overrideSourceLabel(source); label != "" {
					fmt.Printf("fast-auth: %s for %s (%s)\n", fastAuthDisplayValue(val, source), providerLabel(p), label)
				} else {
					fmt.Printf("fast-auth: %s for %s\n", fastAuthDisplayValue(val, source), providerLabel(p))
				}
			} else if label := overrideSourceLabel(source); label != "" {
				fmt.Printf("%s: %s (%s)\n", want, val, label)
			} else {
				fmt.Printf("%s: %s\n", want, val)
			}
		} else {
			if canonicalKey == "fast_auth" {
				fmt.Printf("fast-auth: off for %s (not set)\n", providerLabel(p))
			} else {
				fmt.Printf("%s: not set for %s (using startup default)\n", want, providerLabel(p))
			}
		}
		return nil
	}

	fmt.Printf("Runtime overrides (%s/):\n", p.StateDir)
	found := 0
	orderedKeys := []struct {
		cliName      string
		canonicalKey string
	}{
		{"node-name", "node_name"},
		{"fast-auth", "fast_auth"},
		{"self-heal", "proxy_self_heal"},
		{"proxy-url-max", "proxy_url_max"},
		{"metrics-proxy-series", "metrics_proxy_series"},
		{"metrics-cache-seconds", "metrics_cache_seconds"},
		{"mem-shed", "mem_shed"},
		{"proxy-url-refresh", "proxy_url_refresh"},
		{"cleanup-scope", "proxy_dead_cleanup_scope"},
		{"cleanup-interval", "proxy_dead_cleanup_interval"},
		{"hot-restart", "hot_restart"},
		{"oom-cap", "oom_cap"},
		{"smart-dialer", "smart_dialer"},
		{"gomemlimit", "gomemlimit"},
		{"gogc", "gogc"},
		{"profile", "profile"},
		{"ramlogs", "ramlogs"},
		{"metrics", "metrics"},
		{"extender", "extender"},
		{"extender-discovery", "extender_discovery"},
		{"extender-camouflage", "extender_camouflage"},
		{"extender-seed-mirrors", "extender_seed_mirrors"},
		{"metrics-listen", "metrics_listen"},
		{"h3", "h3"},
		{"tls-hello", "tls_hello"},
		{"platform-auth", "platform_auth"},
		{"dns-servers", "dns_servers"},
		{"dns-backup", "dns_backup"},
		{"connection-region", "connection_region"},
		{"connection-recovery", "connection_recovery"},
		{"p2p-source-binding", "p2p_source_binding"},
		{"p2p-forged-source-drop", "p2p_forged_source_drop"},
		{"send-window-growth", "send_window_growth"},
		{"send-window-peer-limit", "send_window_peer_limit"},
		{"h3-datagram", "h3_datagram"},
		{"h3-datagram-send", "h3_datagram_send"},
		{"ip-version", "ip_version"},
		{"proxy-target-family", "proxy_target_family"},
		{"proxy-ipv6-probe", "proxy_ipv6_probe"},
		{"proxy-udp-ipv6", "proxy_udp_ipv6"},
		{"identity-self-heal", "identity_self_heal"},
		{"proxy-dualstack", "proxy_dualstack"},
		{"h1-plus", "h1_plus"},
		{"baseline", "baseline"},
		{"proxy-audit", "proxy_audit"},
		{"pprof", "pprof"},
		{"log-level", "log_level"},
	}

	for _, item := range orderedKeys {
		val, source, isFound, err := queryControlOverride(p, item.canonicalKey)
		if err != nil {
			// Not "no overrides": a state file that cannot be read has told us
			// nothing about the list.
			return err
		}
		if !isFound {
			continue
		}
		found++
		label := overrideSourceLabel(source)
		if item.canonicalKey == "fast_auth" {
			if label != "" {
				fmt.Printf("  %-32s %s (%s)\n", item.cliName, fastAuthDisplayValue(val, source), label)
			} else {
				fmt.Printf("  %-32s %s\n", item.cliName, fastAuthDisplayValue(val, source))
			}
		} else if label != "" {
			fmt.Printf("  %-32s %s (%s)\n", item.cliName, val, label)
		} else {
			fmt.Printf("  %-32s %s\n", item.cliName, val)
		}
	}
	if found == 0 {
		fmt.Println("No runtime overrides set (all using startup defaults).")
	}
	return nil
}
