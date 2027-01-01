package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
)

// The platform's post-quantum server check (PLATFORM-AUTH.md) as the provider
// runs it. The platform_auth setting has three values:
//
//   - default: each connection to the platform is checked, a failure is counted
//     and warned about, and the connection goes on;
//   - on: a connection that fails the check is refused;
//   - off: nothing is checked and nothing is asked.
//
// Only the platform whose roots are pinned is checked, never another
// operator's hosts.

const (
	platformAuthDefault = "default"
	platformAuthOn      = "on"
	platformAuthOff     = "off"
)

// The states a status view shows.
const (
	platformAuthStateOff        = "off"
	platformAuthStateCustom     = "custom_platform"
	platformAuthStateNotChecked = "not_checked"
	platformAuthStateVerified   = "verified"
	platformAuthStateFailed     = "failed"
)

// The least time between two warnings of a failed check.
const platformAuthWarnInterval = 10 * time.Minute

// canonicalPlatformAuthValue is the stored spelling of a platform_auth value.
// urnet-tools does the same before it sends a value
// (internal/urnettools/control_client.go).
func canonicalPlatformAuthValue(value string) (string, bool) {
	switch v := strings.ToLower(strings.TrimSpace(value)); v {
	case platformAuthDefault, platformAuthOn, platformAuthOff:
		return v, true
	}
	return "", false
}

// resolvePlatformAuth is the value in force: the platform_auth control key when
// set, otherwise URNETWORK_PLATFORM_AUTH, otherwise default.
func resolvePlatformAuth(state *controlState) string {
	if state != nil {
		if v, ok := state.get("platform_auth"); ok {
			if canonical, ok := canonicalPlatformAuthValue(v); ok {
				return canonical
			}
		}
	}
	if canonical, ok := canonicalPlatformAuthValue(os.Getenv("URNETWORK_PLATFORM_AUTH")); ok {
		return canonical
	}
	return platformAuthDefault
}

// platformAuthCheck is the process's policy and what it found. Safe for
// concurrent use.
type platformAuthCheck struct {
	policy *connect.PlatformAuthPolicy
	// the services, api or connect, whose url is not the pinned platform's
	unchecked []string
	// time.Now outside tests
	now func() time.Time

	lock        sync.Mutex
	value       string
	verified    uint64
	failures    map[string]uint64
	lastFailed  bool
	lastReason  string
	warnedAt    time.Time
	unwarnedNew uint64

	// observe runs on the dial and request path, so a warning is written off
	// it, one at a time: a log nobody reads must not stall a connection
	writing atomic.Bool
	written sync.WaitGroup
}

// The installed check, nil before installPlatformAuth and when the pinned roots
// do not parse.
var globalPlatformAuth atomic.Pointer[platformAuthCheck]

// platformAuthHosts is the names of serviceUrl and its -v4 and -v6 forms that
// are under a pinned domain.
func platformAuthHosts(serviceUrl string) []string {
	names := []string{}
	for _, familyUrl := range []string{serviceUrl, familyServiceUrl(serviceUrl, 4), familyServiceUrl(serviceUrl, 6)} {
		parsedUrl, err := url.Parse(familyUrl)
		if err != nil {
			continue
		}
		host := connect.NormalizeExtenderNetworkHost(parsedUrl.Hostname())
		if connect.PlatformAuthPinnedHost(host) && !slices.Contains(names, host) {
			names = append(names, host)
		}
	}
	return names
}

// installPlatformAuth makes the process's policy and sets it as the one every
// strategy made from now on carries, so the direct slot, each proxy slot and
// the provider's own api requests are covered. The default platform's names are
// always named, for the parts that dial them whatever the command's urls are,
// such as a claim daemon with its own config.
func installPlatformAuth(apiUrl string, connectUrl string, state *controlState) {
	roots, err := connect.DefaultPlatformAuthRoots()
	if err != nil {
		tlog("⚠️ [platform-auth] the pinned roots did not parse, nothing is checked: %s\n", err)
		return
	}
	unchecked := []string{}
	apiHosts := platformAuthHosts(apiUrl)
	if len(apiHosts) == 0 {
		unchecked = append(unchecked, "api")
	}
	connectHosts := platformAuthHosts(connectUrl)
	if len(connectHosts) == 0 {
		unchecked = append(unchecked, "connect")
	}
	check := &platformAuthCheck{
		policy: connect.NewPlatformAuthPolicy(
			roots,
			append(apiHosts, platformAuthHosts(DefaultApiUrl)...),
			append(connectHosts, platformAuthHosts(DefaultConnectUrl)...),
			RequireVersion(),
			connect.DefaultPlatformAuthSettings(),
		),
		unchecked: unchecked,
		now:       time.Now,
		failures:  map[string]uint64{},
	}
	check.policy.SetOutcomeObserver(check.observe)
	check.setValue(resolvePlatformAuth(state))
	globalPlatformAuth.Store(check)
	connect.SetDefaultPlatformAuthPolicy(check.policy)
}

// warnUnusedPlatformAuth names a setting that is lost or not understood. The
// check then runs as value, which may refuse nothing where on was meant.
func warnUnusedPlatformAuth(stateErr error, value string) {
	if stateErr != nil {
		tlog("⚠️ [platform-auth] provider_state.json could not be read, so a stored platform_auth is not used and the check runs as %s: %s\n", value, stateErr)
	}
	env := os.Getenv("URNETWORK_PLATFORM_AUTH")
	if _, ok := canonicalPlatformAuthValue(env); !ok && strings.TrimSpace(env) != "" {
		tlog("⚠️ [platform-auth] URNETWORK_PLATFORM_AUTH=%q is not default, on or off; the check runs as %s\n", env, value)
	}
}

// initPlatformAuthForCommand installs the check for any provider command, with
// the stored or queued setting, before the command makes its first strategy.
func initPlatformAuthForCommand(apiUrl string, connectUrl string) {
	state, stateErr := loadControlState()
	if stateErr != nil {
		state = newControlState()
	}
	if err := replayPendingKey(state, "platform_auth"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		tlog("⚠️ [control] platform_auth queued overrides could not be read: %s\n", err)
	}
	warnUnusedPlatformAuth(stateErr, resolvePlatformAuth(state))
	installPlatformAuth(apiUrl, connectUrl, state)
}

// setValue applies a canonical value to connections dialed from now on. Turning
// on also drops the pooled and unverified connections already open
// (connect.PlatformAuthPolicy.SetMode).
func (self *platformAuthCheck) setValue(value string) {
	self.lock.Lock()
	self.value = value
	self.lock.Unlock()
	mode := connect.PlatformAuthModeLog
	if value == platformAuthOn {
		mode = connect.PlatformAuthModeEnforce
		if 0 < len(self.unchecked) {
			tlog("⚠️ [platform-auth] on does not cover the custom %s url: its roots are not pinned\n", strings.Join(self.unchecked, " and "))
		}
	}
	self.policy.SetMode(mode)
	// the policy checks for a post-quantum client only
	self.policy.SetPostQuantum(value != platformAuthOff)
}

// observe counts a connection's outcome and warns of a failed one, at most once
// per platformAuthWarnInterval. serverName is a platform host name or empty.
func (self *platformAuthCheck) observe(serverName string, outcome string) {
	now := self.now()
	self.lock.Lock()
	defer self.lock.Unlock()
	if outcome == connect.PlatformAuthOutcomeVerified {
		self.verified += 1
		self.lastFailed = false
		return
	}
	self.failures[outcome] += 1
	self.lastFailed = true
	self.lastReason = outcome
	if self.writing.Load() || !self.warnedAt.IsZero() && now.Sub(self.warnedAt) < platformAuthWarnInterval {
		self.unwarnedNew += 1
		return
	}
	// a verdict with no host came after its answer was used
	late := serverName == ""
	if late {
		serverName = "an api connection"
	}
	result := "connection kept (urnet-tools set platform-auth on closes unchecked connections and refuses each one that fails when it dials again; restart claim daemons so they follow)"
	if self.value == platformAuthOn && !late {
		result = "connection refused (an answer already received stays used)"
	}
	more := ""
	if 0 < self.unwarnedNew {
		more = fmt.Sprintf("; %d more since the last warning", self.unwarnedNew)
	}
	self.writing.Store(true)
	self.written.Add(1)
	go func() {
		defer self.written.Done()
		defer self.writing.Store(false)
		tlog("⚠️ [platform-auth] check failed: host=%s reason=%s, %s%s\n", serverName, outcome, result, more)
	}()
	self.warnedAt = now
	self.unwarnedNew = 0
}

// NodePlatformAuth is the platform server check as the status views and the
// metrics show it. State is off, custom_platform, not_checked, verified or
// failed, the last two by the newest outcome.
type NodePlatformAuth struct {
	Mode      string   `json:"mode"`
	State     string   `json:"state"`
	Verified  uint64   `json:"verified"`
	Failed    uint64   `json:"failed"`
	Reason    string   `json:"reason,omitempty"`
	Unchecked []string `json:"unchecked,omitempty"`
}

func (self *platformAuthCheck) snapshot() *NodePlatformAuth {
	// counts an h2 connection whose wait for a proof ended, through observe
	self.policy.Stats()
	self.lock.Lock()
	defer self.lock.Unlock()
	out := &NodePlatformAuth{
		Mode:      self.value,
		Verified:  self.verified,
		Reason:    self.lastReason,
		Unchecked: self.unchecked,
	}
	for _, count := range self.failures {
		out.Failed += count
	}
	switch {
	case self.value == platformAuthOff:
		out.State = platformAuthStateOff
	case self.lastFailed:
		out.State = platformAuthStateFailed
	case 0 < self.verified:
		out.State = platformAuthStateVerified
	case len(self.unchecked) == 2:
		out.State = platformAuthStateCustom
	default:
		out.State = platformAuthStateNotChecked
	}
	return out
}

// outcomeCounts is every outcome and its count so far.
func (self *platformAuthCheck) outcomeCounts() map[string]uint64 {
	self.policy.Stats()
	self.lock.Lock()
	defer self.lock.Unlock()
	counts := map[string]uint64{connect.PlatformAuthOutcomeVerified: self.verified}
	for outcome, count := range self.failures {
		counts[outcome] = count
	}
	return counts
}

// platformAuthRefuses is whether a failed check of apiUrl refuses now.
func platformAuthRefuses(apiUrl string) bool {
	check := globalPlatformAuth.Load()
	if check == nil {
		return false
	}
	parsedUrl, err := url.Parse(apiUrl)
	return err == nil && check.policy.Refuses(parsedUrl.Hostname())
}

// writePlatformAuthMetrics writes the setting and the outcome counts, each
// outcome of the closed set, so the series do not come and go.
func writePlatformAuthMetrics(b *strings.Builder) {
	check := globalPlatformAuth.Load()
	if check == nil {
		return
	}
	counts := check.outcomeCounts()
	fmt.Fprintf(b, "# HELP urnet_platform_auth_info The platform_auth setting (default, on or off), value always 1.\n# TYPE urnet_platform_auth_info gauge\n")
	fmt.Fprintf(b, "urnet_platform_auth_info{mode=%s} 1\n", connect.PrometheusLabelValue(check.snapshot().Mode))
	fmt.Fprintf(b, "# HELP urnet_platform_auth_checks_total Connections to the platform by the outcome of their post-quantum server check.\n# TYPE urnet_platform_auth_checks_total counter\n")
	for _, outcome := range connect.PlatformAuthOutcomes {
		fmt.Fprintf(b, "urnet_platform_auth_checks_total{outcome=%s} %d\n", connect.PrometheusLabelValue(outcome), counts[outcome])
	}
}
