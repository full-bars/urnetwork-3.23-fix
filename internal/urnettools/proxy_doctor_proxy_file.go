package urnettools

// Saved proxy logins for the doctor's held-proxy tests. The provider stores
// its internal proxy list in <state dir>/proxy as {"auths": {...}, "servers":
// {...}} (provider/proxy_config_store.go, provider/main.go), and an external
// --proxy_file list in the path proxy.state records as "source". The doctor
// only reads these files to get a login for a held proxy; it never writes them
// and never prints or marshals a password.

import (
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/urnetwork/connect"
)

// doctorProxyAddressWithCredentials mirrors the provider's compiled pattern
// (provider/main.go) so both read the same host:port:user:password forms.
var doctorProxyAddressWithCredentials = regexp.MustCompile("^(.*:\\d*):([^:]*):([^:]*)$")

// doctorParseProxyAddress mirrors the provider's parseProxyAddress. Accepted
// forms: host:port, host:port:user:password, the same two with a bracketed
// IPv6 host, and a proxy URL carrying userinfo in front of the address
// (user:password@host:port, with or without a scheme). Anything still holding
// a credential after every form is rejected (every field empty).
func doctorParseProxyAddress(proxyAddress string) (address string, user string, password string) {
	address, user, password = doctorSplitProxyAddress(proxyAddress)
	if strings.Contains(address, "@") {
		return "", "", ""
	}
	return
}

func doctorSplitProxyAddress(proxyAddress string) (address string, user string, password string) {
	if !doctorOpensWithHostPort(proxyAddress) {
		if rest, urlUser, urlPassword, ok := doctorSplitProxyURLUserinfo(proxyAddress); ok {
			proxyAddress, user, password = rest, urlUser, urlPassword
		}
	}
	if strings.HasPrefix(proxyAddress, "[") {
		if end := strings.Index(proxyAddress, "]"); end > 0 {
			rest := proxyAddress[end+1:]
			if strings.HasPrefix(rest, ":") {
				fields := strings.Split(rest[1:], ":")
				if doctorIsDigits(fields[0]) {
					switch len(fields) {
					case 1:
						return proxyAddress, user, password
					case 3:
						return proxyAddress[:end+1] + ":" + fields[0], fields[1], fields[2]
					}
				}
			}
		}
		return proxyAddress, user, password
	}
	groups := doctorProxyAddressWithCredentials.FindStringSubmatch(proxyAddress)
	if groups != nil {
		return groups[1], groups[2], groups[3]
	}
	if trailingAddress, trailingUser, trailingPassword, ok := doctorSplitTrailingAtSignCredential(proxyAddress); ok {
		return trailingAddress, trailingUser, trailingPassword
	}
	return proxyAddress, user, password
}

func doctorOpensWithHostPort(line string) bool {
	if _, _, _, ok := doctorSplitTrailingAtSignCredential(line); ok {
		return true
	}
	first := strings.IndexByte(line, ':')
	if first < 0 {
		return false
	}
	rest := line[first+1:]
	second := strings.IndexByte(rest, ':')
	if second < 0 {
		return false
	}
	return doctorPlainHostPort(line[:first+1+second])
}

func doctorSplitTrailingAtSignCredential(line string) (address string, user string, password string, ok bool) {
	if !strings.Contains(line, "@") {
		return "", "", "", false
	}
	first := strings.IndexByte(line, ':')
	if first < 0 {
		return "", "", "", false
	}
	rest := line[first+1:]
	second := strings.IndexByte(rest, ':')
	if second < 0 {
		return "", "", "", false
	}
	hostPort := line[:first+1+second]
	if !doctorPlainHostPort(hostPort) {
		return "", "", "", false
	}
	fields := line[first+1+second+1:]
	colon := strings.IndexByte(fields, ':')
	if colon < 0 {
		return "", "", "", false
	}
	return hostPort, fields[:colon], fields[colon+1:], true
}

func doctorSplitProxyURLUserinfo(line string) (address string, user string, password string, ok bool) {
	at := strings.LastIndexByte(line, '@')
	if at < 0 {
		return "", "", "", false
	}
	userinfo, hostPort := line[:at], line[at+1:]
	if scheme := strings.LastIndex(userinfo, "://"); 0 <= scheme {
		userinfo = userinfo[scheme+3:]
	}
	if !doctorPlainHostPort(hostPort) {
		return "", "", "", false
	}
	user, password, _ = strings.Cut(userinfo, ":")
	if user == "" || strings.ContainsAny(user, " \t/") {
		return "", "", "", false
	}
	return hostPort, user, password, true
}

func doctorIsDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func doctorPlainHostPort(s string) bool {
	host, port, err := net.SplitHostPort(s)
	return err == nil && connect.ProxyHostAllowed(host) && connect.ProxyPortAllowed(port)
}

// doctorProxyLogin is one stored login. It is only ever handed to the SOCKS5
// handshake, never printed or marshaled.
type doctorProxyLogin struct {
	User     string
	Password string
}

// doctorProxyFileCreds holds the logins from the provider's proxy files,
// keyed by the bare proxy address. Several entries can share an address with
// different logins (two accounts behind one gateway), so a lookup by address
// alone never picks one of them.
type doctorProxyFileCreds struct {
	byAddr map[string][]doctorProxyLogin
}

func (c *doctorProxyFileCreds) add(addr, user, password string) {
	if addr == "" {
		return
	}
	if c.byAddr == nil {
		c.byAddr = map[string][]doctorProxyLogin{}
	}
	for _, existing := range c.byAddr[addr] {
		if existing.User == user && existing.Password == password {
			return
		}
	}
	c.byAddr[addr] = append(c.byAddr[addr], doctorProxyLogin{User: user, Password: password})
}

func (c *doctorProxyFileCreds) sort() {
	for addr := range c.byAddr {
		logins := c.byAddr[addr]
		sort.Slice(logins, func(i, j int) bool {
			if logins[i].User != logins[j].User {
				return logins[i].User < logins[j].User
			}
			return logins[i].Password < logins[j].Password
		})
		c.byAddr[addr] = logins
	}
}

// lookup returns the login for addr. When user is known the login must match
// that user as well as the address. Without a user, the address is only used
// when every stored entry for it is the same login, so a shared address never
// hands over the wrong account.
func (c *doctorProxyFileCreds) lookup(addr, user string) (string, string, bool) {
	if c == nil {
		return "", "", false
	}
	logins := c.byAddr[addr]
	if len(logins) == 0 {
		return "", "", false
	}
	if user != "" {
		for _, l := range logins {
			if l.User == user {
				return l.User, l.Password, true
			}
		}
		return "", "", false
	}
	first := logins[0]
	for _, l := range logins[1:] {
		if l.User != first.User || l.Password != first.Password {
			return "", "", false
		}
	}
	if first.User == "" && first.Password == "" {
		return "", "", false
	}
	return first.User, first.Password, true
}

// readDoctorProxyConfig reads the provider's internal proxy config
// (<state dir>/proxy). A missing, unreadable or damaged file yields nil: the
// doctor still reports what it can from proxy.state and proxy_url.json.
func readDoctorProxyConfig(path string) *doctorProxyFileCreds {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cfg struct {
		Auths map[string]*struct {
			User     string `json:"user"`
			Password string `json:"password"`
		} `json:"auths"`
		Servers map[string]string `json:"servers"`
	}
	if json.Unmarshal(b, &cfg) != nil || len(cfg.Servers) == 0 {
		return nil
	}
	keys := make([]string, 0, len(cfg.Servers))
	for key := range cfg.Servers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	creds := &doctorProxyFileCreds{}
	for _, serverEntry := range keys {
		addr, user, password := doctorParseProxyAddress(serverEntry)
		if addr == "" {
			// The provider rejects this entry the same way.
			continue
		}
		authKey := cfg.Servers[serverEntry]
		if auth := cfg.Auths[authKey]; auth != nil {
			user, password = auth.User, auth.Password
		}
		creds.add(addr, user, password)
	}
	creds.sort()
	return creds
}

// readDoctorProxySourceFile reads the external --proxy_file list the provider
// records as proxy.state "source". Its lines are host:port:user:pass (or
// [v6]:port:user:pass); blank lines and comments are skipped, and an invalid
// line owns nothing.
func readDoctorProxySourceFile(path string) *doctorProxyFileCreds {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	creds := &doctorProxyFileCreds{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var host string
		var fields []string
		if strings.HasPrefix(line, "[") {
			end := strings.IndexByte(line, ']')
			if end < 0 || end+1 >= len(line) || line[end+1] != ':' {
				continue
			}
			host = line[1:end]
			if ip, err := netip.ParseAddr(host); err != nil || !ip.Is6() {
				continue
			}
			fields = strings.Split(line[end+2:], ":")
		} else {
			parts := strings.Split(line, ":")
			if len(parts) == 0 {
				continue
			}
			host, fields = parts[0], parts[1:]
		}
		if len(fields) != 3 {
			continue
		}
		port := fields[0]
		if host == "" || strings.TrimSpace(host) != host || strings.ContainsAny(host, " \t\r\n[]@/\\?#") {
			continue
		}
		if port == "" || !doctorIsDigits(port) {
			continue
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			continue
		}
		if fields[1] == "" || fields[2] == "" {
			continue
		}
		creds.add(net.JoinHostPort(host, port), fields[1], fields[2])
	}
	if len(creds.byAddr) == 0 {
		return nil
	}
	creds.sort()
	return creds
}

// readDoctorHeldProxyCreds loads every saved proxy login the doctor can use:
// the internal <state dir>/proxy config and, when proxy.state names one, the
// external --proxy_file list.
func readDoctorHeldProxyCreds(stateDir string, state *doctorProxyState) *doctorProxyFileCreds {
	creds := readDoctorProxyConfig(filepath.Join(stateDir, "proxy"))
	var sourceCreds *doctorProxyFileCreds
	if state != nil && state.Source != "" {
		sourceCreds = readDoctorProxySourceFile(state.Source)
	}
	if sourceCreds == nil {
		return creds
	}
	if creds == nil {
		return sourceCreds
	}
	for addr, logins := range sourceCreds.byAddr {
		for _, l := range logins {
			creds.add(addr, l.User, l.Password)
		}
	}
	creds.sort()
	return creds
}
