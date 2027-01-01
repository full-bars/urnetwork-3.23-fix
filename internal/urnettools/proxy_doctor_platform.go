package urnettools

import (
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/urnetwork/connect"
	"golang.org/x/term"
)

const (
	proxyDoctorPlatformCacheFile = "proxy_doctor_platform.json"
	// the platform reuses an answer for 5 minutes, so asking sooner is waste
	proxyDoctorPlatformCacheTTL = 5 * time.Minute
	// how long an answer is still worth showing
	proxyDoctorPlatformAnswerTTL = 6 * time.Hour
	proxyDoctorPlatformRunLimit  = 3 * time.Minute
	// total requests in one window, the account request included
	proxyDoctorPlatformMaxRequests          = 100
	proxyDoctorPlatformPace                 = time.Second
	proxyDoctorPlatformEarlyStopMin         = 30
	proxyDoctorPlatformEarlyStopShare       = 0.8
	proxyDoctorPlatformErrorStopConsecutive = 3
	proxyDoctorPlatformMinHistogramBuckets  = 60
	// the wait after a 429 that names none
	proxyDoctorPlatformThrottleWait = 15 * time.Minute
	// a group of at least this many proxies must have this many answers of
	// its own before a run may stop early
	proxyDoctorPlatformGroupMin     = 5
	proxyDoctorPlatformGroupSamples = 3
	// the provider counts from its own start, so zero says nothing before this
	proxyDoctorTrafficMinUptime = 15 * time.Minute
)

var (
	proxyDoctorStdoutIsTerminal = func() bool {
		return term.IsTerminal(int(os.Stdout.Fd()))
	}
	proxyDoctorPlatformNow = func() time.Time {
		return proxyDoctorNow()
	}
	proxyDoctorPlatformSleep = func(ctx context.Context, d time.Duration) bool {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		}
	}
	proxyDoctorPlatformShuffle = func(n int, swap func(i, j int)) {
		rng := rand.New(rand.NewSource(time.Now().UnixNano()))
		rng.Shuffle(n, swap)
	}
	proxyDoctorPlatformRequestTimeout = 10 * time.Second
	// SIGTERM stops a run the way Ctrl-C does, so answers are saved and shown.
	proxyDoctorPlatformSignals       = []os.Signal{os.Interrupt, syscall.SIGTERM}
	proxyDoctorPlatformSignalContext = func() (context.Context, context.CancelFunc) {
		return signal.NotifyContext(context.Background(), proxyDoctorPlatformSignals...)
	}
	proxyDoctorPlatformGet = func(ctx context.Context, strategy *connect.ClientStrategy, requestURL, byJwt string) ([]byte, error) {
		return connect.HttpGetWithStrategyRaw(ctx, strategy, requestURL, byJwt)
	}
	proxyDoctorPlatformNewStrategy = func(ctx context.Context, apiURL string, stateDir string) *connect.ClientStrategy {
		// this command runs outside the provider, so the hello follows
		// URNETWORK_TLS_HELLO and the Chrome default, as sn-status does
		switch strings.ToLower(strings.TrimSpace(os.Getenv("URNETWORK_TLS_HELLO"))) {
		case "go", "off", "0", "false", "no":
			connect.SetTlsClientHelloChrome(false)
		default:
			connect.SetTlsClientHelloChrome(true)
		}
		settings := connect.DefaultClientStrategySettings()
		settings.SetPlatformNames(apiURL)
		usePlatformAuth(settings, apiURL, stateDir)
		useAltApiRoute(settings, apiURL)
		return connect.NewClientStrategy(ctx, settings)
	}
)

// ProxyDoctorTraffic says what the local counters show. The provider counts
// from its own start, so zero means zero since then.
type ProxyDoctorTraffic struct {
	Status       string `json:"status"` // known or unknown
	Note         string `json:"note,omitempty"`
	SnapshotAt   string `json:"snapshot_at,omitempty"`
	CountingFor  string `json:"counting_for,omitempty"`
	UpCount      int    `json:"up_count"`
	EarningCount int    `json:"earning_count"`
	IdleCount    int    `json:"idle_count"`
	UnknownCount int    `json:"unknown_count"`
}

// ProxyDoctorPlatform is what the platform says about the idle proxies. The
// answers come from this run and from earlier runs of the last hours.
type ProxyDoctorPlatform struct {
	Status                 string                     `json:"status"` // checked or not_checked
	Note                   string                     `json:"note,omitempty"`
	APIHost                string                     `json:"api_host,omitempty"`
	IdleCount              int                        `json:"idle_count"`
	CheckedCount           int                        `json:"checked_count"`
	NotCheckedCount        int                        `json:"not_checked_count"`
	NoIdentityCount        int                        `json:"no_identity_count,omitempty"`
	NetworkMismatchCount   int                        `json:"network_mismatch_count,omitempty"`
	DuplicateIdentityCount int                        `json:"duplicate_identity_count,omitempty"`
	OldestAnswerAt         string                     `json:"oldest_answer_at,omitempty"`
	NewestAnswerAt         string                     `json:"newest_answer_at,omitempty"`
	RequestCount           int                        `json:"request_count"`
	RefusedCount           int                        `json:"refused_count,omitempty"`
	TimeoutCount           int                        `json:"timeout_count,omitempty"`
	ErrorCount             int                        `json:"error_count,omitempty"`
	StoppedReason          string                     `json:"stopped_reason,omitempty"`
	NextCheckAt            string                     `json:"next_check_at,omitempty"`
	Network                *ProxyDoctorNetwork        `json:"network,omitempty"`
	Causes                 []ProxyDoctorCause         `json:"causes,omitempty"`
	Groups                 []ProxyDoctorGroup         `json:"groups,omitempty"`
	Proxies                []ProxyDoctorPlatformProxy `json:"proxies,omitempty"`
}

// ProxyDoctorNetwork is the platform's answer for the whole account.
type ProxyDoctorNetwork struct {
	ProviderClients *int   `json:"provider_clients,omitempty"`
	Epoch           uint64 `json:"epoch,omitempty"`
	UsageByteCount  uint64 `json:"usage_byte_count"`
	UnpaidByteCount uint64 `json:"unpaid_byte_count,omitempty"`
	LowerBound      bool   `json:"lower_bound,omitempty"`
}

// ProxyDoctorCause is one answer shared by a number of idle proxies.
type ProxyDoctorCause struct {
	Class    string             `json:"class"`
	Cause    string             `json:"cause"`
	Count    int                `json:"count"`
	Line     string             `json:"line"`
	Action   string             `json:"action"`
	Groups   []ProxyDoctorGroup `json:"groups"`
	Examples []string           `json:"examples"`
}

// ProxyDoctorGroup is a set of proxies with one origin: a list, a vendor
// domain or an address range. Checked counts the ones in the enclosing cause,
// or all answers in the platform list.
type ProxyDoctorGroup struct {
	Kind    string `json:"kind"`
	Label   string `json:"label"`
	Idle    int    `json:"idle"`
	Checked int    `json:"checked"`
}

// ProxyDoctorPlatformProxy is the answer for one proxy. Only --json lists them.
type ProxyDoctorPlatformProxy struct {
	Proxy     string `json:"proxy"`
	Cause     string `json:"cause"`
	Offers    int64  `json:"offers_last_hour,omitempty"`
	CheckedAt string `json:"checked_at"`
}

type doctorPlatformStatusResponse struct {
	Providers    []doctorPlatformProviderStatus `json:"providers"`
	Truncated    bool                           `json:"truncated,omitempty"`
	TotalClients *int                           `json:"total_clients,omitempty"`
	Provided     *doctorPlatformProvided        `json:"provided,omitempty"`
	Error        *doctorPlatformErrorMessage    `json:"error,omitempty"`
}

type doctorPlatformErrorMessage struct {
	Message string `json:"message"`
}

type doctorPlatformProviderStatus struct {
	ClientID    string                     `json:"client_id"`
	Reason      string                     `json:"reason"`
	ReasonCode  string                     `json:"reason_code"`
	Admission   *doctorPlatformAdmission   `json:"admission,omitempty"`
	Appearances *doctorPlatformAppearances `json:"appearances,omitempty"`
	Provided    *doctorPlatformProvided    `json:"provided,omitempty"`
}

type doctorPlatformAdmission struct {
	Connected     *bool   `json:"connected"`
	LocationValid *bool   `json:"location_valid"`
	ProvidePublic *bool   `json:"provide_public"`
	ReliabilityOk *bool   `json:"reliability_ok"`
	SpeedTestDone *bool   `json:"speed_test_done"`
	Egress        *string `json:"egress"`
}

type doctorPlatformAppearances struct {
	StartMinute          int64   `json:"start_minute"`
	BucketSeconds        int     `json:"bucket_seconds"`
	AppearancesPerMinute []int64 `json:"appearances_per_minute"`
}

type doctorPlatformProvided struct {
	Epoch           uint64 `json:"epoch"`
	UsageByteCount  uint64 `json:"usage_byte_count"`
	UnpaidByteCount uint64 `json:"unpaid_byte_count"`
	Truncated       bool   `json:"truncated"`
}

type doctorPlatformTrafficRow struct {
	index        int
	address      string
	billableZero bool
	billableOK   bool
}

type doctorPlatformTrafficSnapshot struct {
	ok         bool
	updated    string
	rowsByID   map[int]doctorPlatformTrafficRow
	rowsByAddr map[string][]doctorPlatformTrafficRow
}

type doctorPlatformCandidate struct {
	proxy      string // proxy[N] address, safe to print
	id         int
	clientID   string
	memoryKey  string
	groupKind  string
	groupLabel string
}

func (c doctorPlatformCandidate) groupKey() string {
	return c.groupKind + "\x00" + c.groupLabel
}

type doctorIdleProxy struct {
	key   string
	entry doctorProxyEntry
}

// doctorPlatformLocal is what a platform check needs from the state files.
type doctorPlatformLocal struct {
	networkID  string
	apiURL     string
	jwt        string
	candidates []doctorPlatformCandidate
}

// readDoctorTraffic sorts the up proxies into earning, idle and unknown.
func readDoctorTraffic(target doctorTargetInfo, report *ProxyDoctorReport, now time.Time) (*ProxyDoctorTraffic, []doctorIdleProxy) {
	t := &ProxyDoctorTraffic{Status: "unknown", UpCount: report.UpCount, UnknownCount: report.UpCount}
	state := report.state
	// proxy.state keeps its up rows after the provider stops.
	if report.ProviderRunning != nil && !*report.ProviderRunning {
		t.Note = "the provider is not running"
		return t, nil
	}
	if report.UpCount == 0 {
		t.Note = "no proxy is up"
		return t, nil
	}
	if !state.StartedAt.IsZero() {
		uptime := now.Sub(state.StartedAt)
		if uptime >= 0 && uptime < proxyDoctorTrafficMinUptime {
			t.Note = fmt.Sprintf("the provider started %s and counts traffic from then, so it is too early to tell", formatDuration(uptime))
			return t, nil
		}
		t.CountingFor = strings.TrimSuffix(formatDuration(uptime), " ago")
	}
	snapshot, note := loadDoctorTraffic(target, report.StateDir, state.StartedAt, now)
	t.SnapshotAt = snapshot.updated
	if note != "" {
		t.Note = note
		return t, nil
	}
	t.Status = "known"
	t.UnknownCount = 0
	var idle []doctorIdleProxy
	for key, entry := range state.Proxies {
		if key == "direct" || entry.Health != "up" {
			continue
		}
		row, ok := matchDoctorTrafficRow(snapshot, key, entry)
		switch {
		case !ok || !row.billableOK:
			t.UnknownCount++
		case row.billableZero:
			idle = append(idle, doctorIdleProxy{key: key, entry: entry})
		default:
			t.EarningCount++
		}
	}
	t.IdleCount = len(idle)
	sort.Slice(idle, func(i, j int) bool { return idle[i].key < idle[j].key })
	return t, idle
}

// loadDoctorPlatformLocal reads the login and maps every idle proxy to its
// client identity. A note says why the platform cannot be asked at all.
func loadDoctorPlatformLocal(target doctorTargetInfo, report *ProxyDoctorReport, idle []doctorIdleProxy, p *ProxyDoctorPlatform) (*doctorPlatformLocal, string) {
	local := &doctorPlatformLocal{}
	stateDir := report.StateDir
	rawJwt, err := readStateFileNoFollow(stateDir, "jwt")
	if err != nil || strings.TrimSpace(string(rawJwt)) == "" {
		return nil, "the provider's login (the jwt file) cannot be read"
	}
	local.jwt = strings.TrimSpace(string(rawJwt))
	_, networkID, _, err := decodeJWTBytes([]byte(local.jwt))
	if err != nil || strings.TrimSpace(networkID) == "" {
		return nil, "the provider's login (the jwt file) names no network"
	}
	local.networkID = networkID
	var args []string
	if target.provider != nil && target.provider.PID > 0 {
		// without the command line an --api_url cannot be ruled out, and the
		// login must not go to a host the provider does not use
		if args = readProcessArgs(target.provider.PID); args == nil {
			return nil, "the running provider's command line cannot be read, so its login was not sent anywhere"
		}
	}
	local.apiURL, err = doctorPlatformAPIURL(stateDir, args)
	if err != nil {
		return nil, "the platform address the provider uses cannot be read, so its login was not sent anywhere"
	}
	if u, err := url.Parse(local.apiURL); err == nil {
		p.APIHost = u.Host
	}
	store, err := loadClientJWTStore(stateDir)
	if err != nil {
		return nil, "the client identities (.client_jwts.json) cannot be read"
	}
	seen := map[string]bool{}
	for _, proxy := range idle {
		entry := store[proxy.key]
		clientID := strings.ToLower(strings.TrimSpace(entry.ClientID))
		switch {
		case clientID == "":
			p.NoIdentityCount++
			continue
		case entry.NetworkID != "" && !strings.EqualFold(entry.NetworkID, networkID):
			p.NetworkMismatchCount++
			continue
		case seen[clientID]:
			p.DuplicateIdentityCount++
			continue
		}
		seen[clientID] = true
		kind, label := doctorPlatformGroupFor(proxy.key, proxy.entry, report.urlState, report.state.Source)
		sum := sha256.Sum256([]byte(networkID + "\x00" + clientID))
		local.candidates = append(local.candidates, doctorPlatformCandidate{
			proxy:      fmt.Sprintf("proxy[%d] %s", proxy.entry.ID, doctorMaskedAddress(proxy.key)),
			id:         proxy.entry.ID,
			clientID:   clientID,
			memoryKey:  hex.EncodeToString(sum[:16]),
			groupKind:  kind,
			groupLabel: label,
		})
	}
	return local, ""
}

// loadDoctorTraffic reads the per-proxy counters, or says why they cannot be
// used. The provider rewrites the file on every health heartbeat.
func loadDoctorTraffic(target doctorTargetInfo, stateDir string, startedAt, now time.Time) (doctorPlatformTrafficSnapshot, string) {
	dir := stateDir
	if d := target.procEnv["URNETWORK_PROXY_HEALTH_DIR"]; d != "" {
		dir = d
	}
	traffic, err := readDoctorTrafficSnapshot(dir)
	if err != nil {
		return traffic, "proxy_traffic.state cannot be read"
	}
	if !traffic.ok {
		return traffic, "there is no traffic snapshot (proxy_traffic.state) yet; the provider writes it every few minutes"
	}
	updated, err := time.Parse(time.RFC3339, traffic.updated)
	if err != nil {
		return traffic, "proxy_traffic.state has no readable time"
	}
	if !startedAt.IsZero() && updated.Before(startedAt.Truncate(time.Second)) {
		return traffic, "the traffic snapshot is from before the provider started; run this again in a few minutes"
	}
	heartbeat := 5 * time.Minute
	if d, err := time.ParseDuration(target.procEnv["URNETWORK_HEALTH_INTERVAL"]); err == nil && d >= time.Minute {
		heartbeat = d
	}
	if age := now.Sub(updated); age > 3*heartbeat {
		return traffic, fmt.Sprintf("the traffic snapshot is too old (written %s); check that the provider is running", formatDuration(age))
	}
	return traffic, ""
}

// doctorPlatformAPIURL resolves the API the way the provider does: its own
// --api_url flag, then the saved network, then the main network. The login is
// sent there, so a source that exists but cannot be read is an error and never
// falls through to the next one.
func doctorPlatformAPIURL(stateDir string, args []string) (string, error) {
	if raw, ok := doctorAPIURLFlag(args); ok {
		return validateDoctorPlatformAPIURL(raw)
	}
	b, err := readStateFileNoFollow(stateDir, "network.json")
	if errors.Is(err, os.ErrNotExist) {
		return "https://api.bringyour.com", nil
	}
	if err != nil {
		return "", err
	}
	var nc struct {
		ApiUrl string `json:"api_url"`
	}
	if err := json.Unmarshal(b, &nc); err != nil {
		return "", err
	}
	return validateDoctorPlatformAPIURL(nc.ApiUrl)
}

// doctorAPIURLFlag finds --api_url in a provider command line. The provider's
// parser also takes a shortened name, so "--api" counts.
func doctorAPIURLFlag(args []string) (string, bool) {
	for i, arg := range args {
		name, value, hasValue := strings.Cut(arg, "=")
		if len(name) < len("--api") || !strings.HasPrefix("--api_url", name) {
			continue
		}
		if !hasValue && i+1 < len(args) {
			value = args[i+1]
		}
		return value, true
	}
	return "", false
}

// readProcessArgs returns the command line of a running process, or nil when
// it cannot be read. Tests override it.
var readProcessArgs = func(pid int) []string {
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil && len(raw) > 0 {
		return strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	}
	if runtime.GOOS == "windows" {
		out, err := execWithTimeout(15*time.Second, "powershell", "-NoProfile", "-NonInteractive", "-Command",
			fmt.Sprintf("(Get-CimInstance Win32_Process -Filter 'ProcessId=%d').CommandLine", pid))
		if err != nil {
			return nil
		}
		return processArgsFromOutput(strings.ReplaceAll(string(out), `"`, ""))
	}
	out, err := execWithTimeout(5*time.Second, "ps", "-ww", "-p", strconv.Itoa(pid), "-o", "args=")
	if err != nil {
		return nil
	}
	return processArgsFromOutput(string(out))
}

// processArgsFromOutput splits a command line printed by ps or PowerShell.
// Empty output means the command line was not read, so it returns nil.
func processArgsFromOutput(out string) []string {
	if args := strings.Fields(out); len(args) > 0 {
		return args
	}
	return nil
}

func validateDoctorPlatformAPIURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("invalid api url")
	}
	return strings.TrimRight(raw, "/"), nil
}

func readDoctorTrafficSnapshot(stateDir string) (doctorPlatformTrafficSnapshot, error) {
	snap := doctorPlatformTrafficSnapshot{
		rowsByID:   map[int]doctorPlatformTrafficRow{},
		rowsByAddr: map[string][]doctorPlatformTrafficRow{},
	}
	b, err := readStateFileNoFollow(stateDir, "proxy_traffic.state")
	if errors.Is(err, os.ErrNotExist) {
		return snap, nil
	}
	if err != nil {
		return snap, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Updated:") {
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(strings.TrimPrefix(trimmed, "Updated:"))); err == nil {
				snap.updated = t.UTC().Format(time.RFC3339)
			}
			continue
		}
		if !strings.HasPrefix(trimmed, "|") {
			continue
		}
		parts := strings.Split(trimmed, "|")
		if len(parts) < 7 {
			continue
		}
		idField := strings.TrimSpace(parts[1])
		if !strings.HasPrefix(idField, "proxy[") || !strings.HasSuffix(idField, "]") {
			continue
		}
		index, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(idField, "proxy["), "]"))
		if err != nil || index <= 0 {
			continue
		}
		addr := strings.TrimSpace(parts[2])
		billable := strings.TrimSpace(parts[5])
		zero, ok := doctorBillableZero(billable)
		row := doctorPlatformTrafficRow{index: index, address: addr, billableZero: zero, billableOK: ok}
		snap.rowsByID[index] = row
		snap.rowsByAddr[addr] = append(snap.rowsByAddr[addr], row)
	}
	snap.ok = true
	return snap, nil
}

func doctorBillableZero(s string) (zero bool, ok bool) {
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return false, false
	}
	for _, part := range parts {
		fields := strings.Fields(part)
		if len(fields) == 0 {
			return false, false
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			return false, false
		}
		if v != 0 {
			return false, true
		}
	}
	return true, true
}

func matchDoctorTrafficRow(snap doctorPlatformTrafficSnapshot, key string, entry doctorProxyEntry) (doctorPlatformTrafficRow, bool) {
	if entry.ID > 0 {
		if row, ok := snap.rowsByID[entry.ID]; ok {
			return row, true
		}
	}
	addr := doctorMaskedAddress(key)
	rows := snap.rowsByAddr[addr]
	if len(rows) == 1 {
		if entry.ID == 0 || rows[0].index == entry.ID {
			return rows[0], true
		}
	}
	return doctorPlatformTrafficRow{}, false
}

func doctorPlatformGroupFor(key string, entry doctorProxyEntry, urlState *doctorProxyURLState, stateSource string) (kind, label string) {
	address, _ := connect.SplitProxyKey(key)
	source := entry.Source
	isURL := source == "url"
	if source == "" {
		if _, ok := urlState.Cache[address]; ok {
			isURL = true
			source = "url"
		}
	}
	switch {
	case source == "file" && stateSource != "":
		return "source list", stateSource
	case source == "internal":
		return "source list", "internal config"
	case isURL && len(urlState.Sources) == 1:
		if sanitized := sanitizeDoctorPlatformURL(urlState.Sources[0]); sanitized != "" {
			return "source URL", sanitized
		}
	}
	masked := doctorMaskedAddress(key)
	host := masked
	if h, _, err := net.SplitHostPort(masked); err == nil {
		host = h
	} else if strings.HasPrefix(masked, "<") {
		host = ""
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil {
		return "address range", doctorPlatformAddressRange(ip)
	}
	if strings.TrimSpace(host) != "" {
		return "domain", strings.ToLower(host)
	}
	return "address range", "unknown"
}

// sanitizeDoctorPlatformURL keeps the scheme and host only. Proxy vendors put
// login data and download tokens in the user part, the query and the path.
func sanitizeDoctorPlatformURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func doctorPlatformAddressRange(ip net.IP) string {
	if ip4 := ip.To4(); ip4 != nil {
		masked := ip4.Mask(net.CIDRMask(24, 32))
		return masked.String() + "/24"
	}
	if ip16 := ip.To16(); ip16 != nil {
		masked := ip16.Mask(net.CIDRMask(64, 128))
		return masked.String() + "/64"
	}
	return "unknown"
}

// doctorPlatformMemory is proxy_doctor_platform.json (0600). It keeps the
// answer for each proxy, so later runs on a large pool go on with the proxies
// not looked at yet. It holds no token, client id, address or list name: a
// proxy is a hash of its client id.
type doctorPlatformMemory struct {
	Version        int                             `json:"version"`
	Scope          string                          `json:"scope"`
	RetryNotBefore time.Time                       `json:"retry_not_before"`
	NextCheckAt    time.Time                       `json:"next_check_at"`
	WindowStart    time.Time                       `json:"window_start"`
	WindowCount    int                             `json:"window_count"`
	NetworkAt      time.Time                       `json:"network_at"`
	Network        *ProxyDoctorNetwork             `json:"network,omitempty"`
	Answers        map[string]doctorPlatformAnswer `json:"answers"`
}

type doctorPlatformAnswer struct {
	Cause  string    `json:"cause"`
	Offers int64     `json:"offers,omitempty"`
	At     time.Time `json:"at"`
}

const doctorPlatformMemoryVersion = 2

// readDoctorPlatformMemory returns what earlier runs learned, without
// anything too old to repeat or from another account or platform. A time in
// the future comes from a clock that was wrong and is dropped too.
func readDoctorPlatformMemory(stateDir string, local *doctorPlatformLocal, now time.Time) *doctorPlatformMemory {
	sum := sha256.Sum256([]byte(local.networkID + "\x00" + local.apiURL))
	fresh := &doctorPlatformMemory{
		Version: doctorPlatformMemoryVersion,
		Scope:   hex.EncodeToString(sum[:16]),
		Answers: map[string]doctorPlatformAnswer{},
	}
	b, err := readStateFileNoFollow(stateDir, proxyDoctorPlatformCacheFile)
	if err != nil {
		return fresh
	}
	var m doctorPlatformMemory
	if json.Unmarshal(b, &m) != nil || m.Version != fresh.Version || m.Scope != fresh.Scope {
		return fresh
	}
	if m.Answers == nil {
		m.Answers = fresh.Answers
	}
	soon := now.Add(time.Minute)
	for key, a := range m.Answers {
		if _, known := doctorPlatformCauses[a.Cause]; !known || a.At.After(soon) || now.Sub(a.At) > proxyDoctorPlatformAnswerTTL {
			delete(m.Answers, key)
		}
	}
	if m.NextCheckAt.After(now.Add(proxyDoctorPlatformCacheTTL)) {
		m.NextCheckAt = time.Time{}
	}
	if m.RetryNotBefore.After(now.Add(24 * time.Hour)) {
		m.RetryNotBefore = time.Time{}
	}
	if m.WindowStart.After(soon) || now.Sub(m.WindowStart) >= proxyDoctorPlatformCacheTTL {
		m.WindowStart, m.WindowCount = time.Time{}, 0
	}
	if m.NetworkAt.After(soon) || now.Sub(m.NetworkAt) > proxyDoctorPlatformAnswerTTL {
		m.NetworkAt, m.Network = time.Time{}, nil
	}
	return &m
}

// lockDoctorPlatform keeps two runs from sharing one request window.
func lockDoctorPlatform(stateDir string) (func(), error) {
	h, err := openStateDirIn("", stateDir)
	if err != nil {
		return nil, err
	}
	release, err := h.lockFile(proxyDoctorPlatformCacheFile+".lock", 2*time.Second)
	if err != nil {
		h.Close()
		return nil, err
	}
	return func() {
		release()
		h.Close()
	}, nil
}

func writeDoctorPlatformMemory(stateDir string, m *doctorPlatformMemory) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	h, err := openStateDirIn("", stateDir)
	if err != nil {
		return err
	}
	defer h.Close()
	var suffix [8]byte
	if _, err := crand.Read(suffix[:]); err != nil {
		return err
	}
	tmp := ".proxy-doctor-platform-" + hex.EncodeToString(suffix[:]) + ".tmp"
	if err := h.writeOwned(tmp, b, 0o600); err != nil {
		_ = h.removeAll(tmp)
		return err
	}
	if err := h.rename(tmp, proxyDoctorPlatformCacheFile); err != nil {
		_ = h.removeAll(tmp)
		return err
	}
	return nil
}

func doctorPlatformGet(ctx context.Context, strategy *connect.ClientStrategy, apiURL, byJwt string, params url.Values) ([]byte, int, time.Duration, error) {
	endpoint, err := doctorPlatformEndpoint(apiURL, params)
	if err != nil {
		return nil, 0, 0, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, proxyDoctorPlatformRequestTimeout)
	defer cancel()
	body, err := proxyDoctorPlatformGet(reqCtx, strategy, endpoint, byJwt)
	if err == nil {
		return body, http.StatusOK, 0, nil
	}
	if ctx.Err() != nil {
		return nil, 0, 0, ctx.Err()
	}
	var statusErr *connect.HttpStatusError
	if errors.As(err, &statusErr) {
		return nil, statusErr.StatusCode, statusErr.RetryAfter, fmt.Errorf("platform request failed with status %d", statusErr.StatusCode)
	}
	if errors.Is(err, context.DeadlineExceeded) || reqCtx.Err() == context.DeadlineExceeded || doctorPlatformTimeoutError(err) {
		return nil, 0, 0, context.DeadlineExceeded
	}
	return nil, 0, 0, fmt.Errorf("platform request failed")
}

func doctorPlatformTimeoutError(err error) bool {
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) && timeoutErr.Timeout() {
		return true
	}
	return os.IsTimeout(err)
}

func doctorPlatformEndpoint(base string, params url.Values) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("invalid api url")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/network/provider-status"
	u.RawQuery = ""
	if params != nil {
		u.RawQuery = params.Encode()
	}
	return u.String(), nil
}

func doctorSameClientID(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	aid, aerr := connect.ParseId(a)
	bid, berr := connect.ParseId(b)
	if aerr == nil && berr == nil {
		return aid == bid
	}
	return strings.EqualFold(a, b)
}

// doctorPlatformRetryAt is when the platform may be asked again after it
// throttled a request that has just been answered.
func doctorPlatformRetryAt(retryAfter time.Duration) time.Time {
	if retryAfter <= 0 {
		retryAfter = proxyDoctorPlatformThrottleWait
	}
	return proxyDoctorPlatformNow().Add(retryAfter)
}

// spreadDoctorCandidates takes one proxy of each group in turn, so a large
// group cannot use up the run before a small one is looked at.
func spreadDoctorCandidates(candidates []doctorPlatformCandidate) []doctorPlatformCandidate {
	var order []string
	byGroup := map[string][]doctorPlatformCandidate{}
	for _, c := range candidates {
		if _, ok := byGroup[c.groupKey()]; !ok {
			order = append(order, c.groupKey())
		}
		byGroup[c.groupKey()] = append(byGroup[c.groupKey()], c)
	}
	out := make([]doctorPlatformCandidate, 0, len(candidates))
	for round := 0; len(out) < len(candidates); round++ {
		for _, key := range order {
			if round < len(byGroup[key]) {
				out = append(out, byGroup[key][round])
			}
		}
	}
	return out
}

func doctorPlatformAdmissionPasses(a *doctorPlatformAdmission) (pass bool, missing bool) {
	if a == nil {
		return false, true
	}
	if a.Connected == nil || a.LocationValid == nil || a.ProvidePublic == nil ||
		a.ReliabilityOk == nil || a.SpeedTestDone == nil || a.Egress == nil {
		return false, true
	}
	pass = *a.Connected && *a.LocationValid && *a.ProvidePublic &&
		*a.ReliabilityOk && *a.SpeedTestDone && *a.Egress == "pass"
	return pass, false
}

func doctorPlatformAppearanceSum(a *doctorPlatformAppearances) (sum int64, known bool) {
	if a == nil || a.BucketSeconds != 60 || len(a.AppearancesPerMinute) != proxyDoctorPlatformMinHistogramBuckets {
		return 0, false
	}
	for _, count := range a.AppearancesPerMinute {
		if count < 0 {
			return 0, false
		}
		sum += count
	}
	return sum, true
}

// runProxyDoctorPlatform asks the platform about the idle proxies when this is
// a terminal run, and reports all answers known so far. It returns nil when no
// proxy is idle.
func runProxyDoctorPlatform(progress io.Writer, target doctorTargetInfo, report *ProxyDoctorReport, idle []doctorIdleProxy, jsonMode bool) *ProxyDoctorPlatform {
	if len(idle) == 0 {
		return nil
	}
	p := &ProxyDoctorPlatform{Status: "not_checked", IdleCount: len(idle), NotCheckedCount: len(idle)}
	local, note := loadDoctorPlatformLocal(target, report, idle, p)
	if note != "" {
		p.Note = note
		return p
	}
	now := proxyDoctorPlatformNow()
	busy := false
	if !jsonMode && !target.dryRun && proxyDoctorStdoutIsTerminal() {
		release, err := lockDoctorPlatform(report.StateDir)
		if err != nil {
			busy = true
		} else {
			defer release()
		}
	}
	mem := readDoctorPlatformMemory(report.StateDir, local, now)
	switch {
	case len(local.candidates) == 0:
		p.Note = "none of the idle proxies has a client identity to ask about"
	case mem.RetryNotBefore.After(now):
		p.StoppedReason = "throttled"
	case busy || jsonMode || target.dryRun || !proxyDoctorStdoutIsTerminal():
		p.StoppedReason = "saved_answers_only"
	case mem.NextCheckAt.After(now):
		p.StoppedReason = "asked_recently"
	default:
		run := &doctorPlatformRun{local: local, mem: mem, p: p, progress: progress, started: now, stateDir: report.StateDir, report: report}
		p.StoppedReason = run.do()
		end := proxyDoctorPlatformNow()
		// A failed run asks again no sooner than a finished one; a throttled
		// run waits on RetryNotBefore and an interrupt may resume at once.
		if p.StoppedReason != "throttled" && p.StoppedReason != "interrupted" {
			mem.NextCheckAt = end.Add(proxyDoctorPlatformCacheTTL).UTC()
		}
		run.save()
	}
	if mem.RetryNotBefore.After(now) {
		p.NextCheckAt = mem.RetryNotBefore.UTC().Format(time.RFC3339)
	} else if mem.NextCheckAt.After(now) {
		p.NextCheckAt = mem.NextCheckAt.UTC().Format(time.RFC3339)
	}
	p.Network = mem.Network
	summarizeDoctorAnswers(p, local.candidates, mem.Answers, jsonMode)
	return p
}

// doctorPlatformRun is one round of requests.
type doctorPlatformRun struct {
	local      *doctorPlatformLocal
	mem        *doctorPlatformMemory
	p          *ProxyDoctorPlatform
	progress   io.Writer
	started    time.Time
	stateDir   string
	report     *ProxyDoctorReport
	dnsWarned  bool
	strategy   *connect.ClientStrategy
	saveFailed bool
}

// save writes the window and every answer so far. A crash or kill then cannot
// hand the next run a fresh request budget or forget answers already given.
func (run *doctorPlatformRun) save() {
	if err := writeDoctorPlatformMemory(run.stateDir, run.mem); err != nil && !run.saveFailed {
		run.saveFailed = true
		fmt.Fprintln(run.progress, "Note: the answers could not be saved, so the next run starts over.")
	}
}

// do asks one proxy per second, at most 100 requests in 5 minutes, and returns
// why it stopped ("" when nothing was left to ask).
func (run *doctorPlatformRun) do() string {
	mem, p := run.mem, run.p
	pending := pendingDoctorCandidates(run.local.candidates, mem.Answers, run.started)
	if len(pending) == 0 {
		return "asked_recently"
	}
	if mem.WindowStart.IsZero() {
		mem.WindowStart = run.started.UTC()
	}
	run.save()
	ctx, cancel := proxyDoctorPlatformSignalContext()
	defer cancel()
	if err := applyDnsSettings(run.stateDir); err != nil && !run.dnsWarned {
		run.dnsWarned = true
		warning := err.Error()
		if run.report != nil {
			run.report.Warnings = append(run.report.Warnings, warning)
		} else {
			fmt.Fprintf(run.progress, "warning: %s\n", warning)
		}
	}
	run.strategy = proxyDoctorPlatformNewStrategy(ctx, run.local.apiURL, run.stateDir)

	sent := false
	if now := proxyDoctorPlatformNow(); mem.Network == nil || now.Sub(mem.NetworkAt) >= proxyDoctorPlatformCacheTTL {
		sent = true
		resp, failure := run.ask(ctx, nil)
		if failure != "" {
			return failure
		}
		mem.Network, mem.NetworkAt = doctorNetworkFrom(resp), now.UTC()
	}
	budget := proxyDoctorPlatformMaxRequests - mem.WindowCount
	if budget <= 0 {
		return "run_limit"
	}
	planned := min(len(pending), budget)
	fmt.Fprintf(run.progress, "Asking the platform about %d of %d idle proxies, one per second. Ctrl-C stops and shows what is known.\n", planned, p.IdleCount)
	answers := map[string]int{}
	asked, failures := 0, 0
	for i, c := range pending[:planned] {
		if ctx.Err() != nil || ((i > 0 || sent) && !proxyDoctorPlatformSleep(ctx, proxyDoctorPlatformPace)) {
			return "interrupted"
		}
		if proxyDoctorPlatformNow().Sub(run.started) >= proxyDoctorPlatformRunLimit {
			return "run_limit"
		}
		resp, failure := run.ask(ctx, url.Values{"client_id": {c.clientID}, "format": {"compact"}})
		asked++
		if asked%10 == 0 && asked < planned {
			fmt.Fprintf(run.progress, "  %d of %d asked\n", asked, planned)
		}
		var answer doctorPlatformAnswer
		switch failure {
		case "":
			if len(resp.Providers) != 1 || !doctorSameClientID(resp.Providers[0].ClientID, c.clientID) {
				p.ErrorCount++
				failure = "error"
				break
			}
			answer.Cause, answer.Offers = classifyDoctorPlatformStatus(resp.Providers[0])
		case "not_found":
			answer.Cause = "not_found"
		case "interrupted", "throttled", "login_refused":
			return failure
		}
		if answer.Cause == "" {
			if failures++; failures >= proxyDoctorPlatformErrorStopConsecutive {
				return "repeated_errors"
			}
			continue
		}
		failures = 0
		answer.At = proxyDoctorPlatformNow().UTC()
		mem.Answers[c.memoryKey] = answer
		run.save()
		answers[answer.Cause]++
		if left := len(pending) - i - 1; left > proxyDoctorPlatformEarlyStopMin && doctorAnswersAgree(answers, run.local.candidates, mem.Answers) {
			return "same_answer"
		}
	}
	if planned < len(pending) {
		return "run_limit"
	}
	return ""
}

// ask sends one request and names the failure, if any.
func (run *doctorPlatformRun) ask(ctx context.Context, params url.Values) (*doctorPlatformStatusResponse, string) {
	run.p.RequestCount++
	run.mem.WindowCount++
	run.save()
	body, statusCode, retryAfter, err := doctorPlatformGet(ctx, run.strategy, run.local.apiURL, run.local.jwt, params)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return nil, "interrupted"
	case errors.Is(err, context.DeadlineExceeded):
		run.p.TimeoutCount++
		return nil, "unreachable"
	case statusCode == http.StatusTooManyRequests, statusCode == http.StatusServiceUnavailable && retryAfter > 0:
		run.mem.RetryNotBefore = doctorPlatformRetryAt(retryAfter).UTC()
		return nil, "throttled"
	case statusCode == http.StatusUnauthorized, statusCode == http.StatusForbidden:
		run.p.RefusedCount++
		return nil, "login_refused"
	case statusCode >= 400 && statusCode < 500:
		run.p.RefusedCount++
		return nil, "refused"
	default:
		run.p.ErrorCount++
		return nil, "unreachable"
	}
	var resp doctorPlatformStatusResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		run.p.ErrorCount++
		return nil, "unreachable"
	}
	if resp.Error != nil {
		if params != nil && resp.Error.Message == doctorPlatformNotFoundMessage {
			return nil, "not_found"
		}
		run.p.RefusedCount++
		return nil, "refused"
	}
	return &resp, ""
}

func doctorNetworkFrom(resp *doctorPlatformStatusResponse) *ProxyDoctorNetwork {
	n := &ProxyDoctorNetwork{ProviderClients: resp.TotalClients}
	if resp.Provided != nil {
		n.Epoch = resp.Provided.Epoch
		n.UsageByteCount = resp.Provided.UsageByteCount
		n.UnpaidByteCount = resp.Provided.UnpaidByteCount
		n.LowerBound = resp.Provided.Truncated
	}
	return n
}

// pendingDoctorCandidates puts the proxies with no answer first, in random
// order and spread over the groups, then the ones with the oldest answers.
func pendingDoctorCandidates(candidates []doctorPlatformCandidate, answers map[string]doctorPlatformAnswer, now time.Time) []doctorPlatformCandidate {
	var unknown, old []doctorPlatformCandidate
	for _, c := range candidates {
		a, ok := answers[c.memoryKey]
		switch {
		case !ok:
			unknown = append(unknown, c)
		case now.Sub(a.At) >= proxyDoctorPlatformCacheTTL:
			old = append(old, c)
		}
	}
	proxyDoctorPlatformShuffle(len(unknown), func(i, j int) { unknown[i], unknown[j] = unknown[j], unknown[i] })
	sort.SliceStable(old, func(i, j int) bool { return answers[old[i].memoryKey].At.Before(answers[old[j].memoryKey].At) })
	return append(spreadDoctorCandidates(unknown), old...)
}

// doctorAnswersAgree decides an early stop: at least 30 answers in this run,
// one of them with 80% and twice the next, and every group of 5 or more
// proxies has 3 answers of its own with the same cause in the lead.
func doctorAnswersAgree(run map[string]int, candidates []doctorPlatformCandidate, answers map[string]doctorPlatformAnswer) bool {
	lead, top, second, total := doctorLeadingCause(run)
	if total < proxyDoctorPlatformEarlyStopMin ||
		float64(top) < proxyDoctorPlatformEarlyStopShare*float64(total) || top < 2*second {
		return false
	}
	sizes := map[string]int{}
	byGroup := map[string]map[string]int{}
	for _, c := range candidates {
		key := c.groupKey()
		sizes[key]++
		if a, ok := answers[c.memoryKey]; ok {
			if byGroup[key] == nil {
				byGroup[key] = map[string]int{}
			}
			byGroup[key][a.Cause]++
		}
	}
	for key, size := range sizes {
		if size < proxyDoctorPlatformGroupMin {
			continue
		}
		if cause, _, _, n := doctorLeadingCause(byGroup[key]); n < proxyDoctorPlatformGroupSamples || cause != lead {
			return false
		}
	}
	return true
}

func doctorLeadingCause(counts map[string]int) (cause string, top, second, total int) {
	for c, n := range counts {
		total += n
		if n > top || (n == top && c < cause) {
			cause, top, second = c, n, top
		} else if n > second {
			second = n
		}
	}
	return cause, top, second, total
}
