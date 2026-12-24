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
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/connect"
	"golang.org/x/term"
)

const (
	proxyDoctorPlatformCacheFile            = "proxy_doctor_platform.json"
	proxyDoctorPlatformCacheTTL             = 5 * time.Minute
	proxyDoctorPlatformMaxClientRequests    = 100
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
	proxyDoctorPlatformSignalContext  = func() (context.Context, context.CancelFunc) {
		return signal.NotifyContext(context.Background(), os.Interrupt)
	}
	proxyDoctorPlatformGet = func(ctx context.Context, strategy *connect.ClientStrategy, requestURL, byJwt string) ([]byte, error) {
		return connect.HttpGetWithStrategyRaw(ctx, strategy, requestURL, byJwt)
	}
	proxyDoctorPlatformNewStrategy = func(ctx context.Context) *connect.ClientStrategy {
		// this command runs outside the provider, so the hello follows
		// URNETWORK_TLS_HELLO and the Chrome default, as sn-status does
		switch strings.ToLower(strings.TrimSpace(os.Getenv("URNETWORK_TLS_HELLO"))) {
		case "go", "off", "0", "false", "no":
			connect.SetTlsClientHelloChrome(false)
		default:
			connect.SetTlsClientHelloChrome(true)
		}
		return connect.NewClientStrategyWithDefaults(ctx)
	}
)

// ProxyDoctorPlatform carries the optional platform status section of the
// proxy doctor report.
type ProxyDoctorPlatform struct {
	Status                 string                       `json:"status"`
	Note                   string                       `json:"note,omitempty"`
	CheckedAt              string                       `json:"checked_at,omitempty"`
	Cached                 bool                         `json:"cached,omitempty"`
	LocalTrafficAt         string                       `json:"local_traffic_at,omitempty"`
	UpCount                int                          `json:"up_count,omitempty"`
	IdleUpCount            int                          `json:"idle_up_count,omitempty"`
	MappedCount            int                          `json:"mapped_count,omitempty"`
	UnmatchedCount         int                          `json:"unmatched_count,omitempty"`
	NetworkMismatchCount   int                          `json:"network_mismatch_count,omitempty"`
	DuplicateIdentityCount int                          `json:"duplicate_identity_count,omitempty"`
	TotalClients           *int                         `json:"network_total_clients,omitempty"`
	Truncated              bool                         `json:"network_truncated,omitempty"`
	Provided               *ProxyDoctorPlatformProvided `json:"network_provided,omitempty"`
	CheckedCount           int                          `json:"checked_count,omitempty"`
	RequestCount           int                          `json:"request_count,omitempty"`
	NotCheckedCount        int                          `json:"not_checked_count,omitempty"`
	NoTrafficRecordCount   int                          `json:"no_traffic_record_count,omitempty"`
	CountingFor            string                       `json:"counting_for,omitempty"`
	GroupsNotChecked       []string                     `json:"groups_not_checked,omitempty"`
	Groups                 []ProxyDoctorPlatformGroup   `json:"groups,omitempty"`
	RefusedCount           int                          `json:"refused_count,omitempty"`
	UnknownReasonCount     int                          `json:"unknown_reason_count,omitempty"`
	MissingEvidenceCount   int                          `json:"missing_evidence_count,omitempty"`
	TimeoutCount           int                          `json:"timeout_count,omitempty"`
	ErrorCount             int                          `json:"error_count,omitempty"`
	Interrupted            bool                         `json:"interrupted,omitempty"`
	StoppedReason          string                       `json:"stopped_reason,omitempty"`
	StoppedDetail          string                       `json:"stopped_detail,omitempty"`
	ThrottledUntil         string                       `json:"throttled_until,omitempty"`
}

type ProxyDoctorPlatformProvided struct {
	Epoch           uint64 `json:"epoch"`
	UsageByteCount  uint64 `json:"usage_byte_count"`
	UnpaidByteCount uint64 `json:"unpaid_byte_count,omitempty"`
	Truncated       bool   `json:"truncated,omitempty"`
}

type ProxyDoctorPlatformGroup struct {
	Kind    string                           `json:"kind"`
	Label   string                           `json:"label"`
	Checked int                              `json:"checked"`
	Reasons []ProxyDoctorPlatformReasonCount `json:"reasons"`
}

type ProxyDoctorPlatformReasonCount struct {
	Code   string `json:"code"`
	Line   string `json:"line"`
	Action string `json:"action"`
	Count  int    `json:"count"`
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
	key        string
	maskedAddr string
	clientID   string
	groupKind  string
	groupLabel string
}

func (c doctorPlatformCandidate) groupKey() string {
	return c.groupKind + "\x00" + c.groupLabel
}

type doctorPlatformLocal struct {
	stateDir             string
	networkID            string
	apiURL               string
	jwt                  string
	upCount              int
	idleCount            int
	uncoveredCount       int
	countingFor          string
	trafficOK            bool
	trafficAt            string
	skipNote             string
	candidates           []doctorPlatformCandidate
	unmatchedCount       int
	networkMismatchCount int
	duplicateCount       int
	mappedCount          int
}

// skipped is the platform section of a run that sent nothing, and why.
func (l *doctorPlatformLocal) skipped(note string) *ProxyDoctorPlatform {
	p := l.section("skipped")
	p.Note = note
	return p
}

func (l *doctorPlatformLocal) section(status string) *ProxyDoctorPlatform {
	return &ProxyDoctorPlatform{
		Status:                 status,
		LocalTrafficAt:         l.trafficAt,
		UpCount:                l.upCount,
		IdleUpCount:            l.idleCount,
		NoTrafficRecordCount:   l.uncoveredCount,
		CountingFor:            l.countingFor,
		MappedCount:            l.mappedCount,
		UnmatchedCount:         l.unmatchedCount,
		NetworkMismatchCount:   l.networkMismatchCount,
		DuplicateIdentityCount: l.duplicateCount,
	}
}

type doctorPlatformReasonOutcome struct {
	code    string
	kind    string // tells apart the answers that share the code none
	line    string
	action  string
	unknown bool
	missing bool
}

var doctorPlatformReasonMessages = map[string]struct {
	line   string
	action string
}{
	"not_providing": {
		line:   "Providing is off on this device.",
		action: "Turn providing on and check registration.",
	},
	"not_connected": {
		line:   "This device is not connected right now.",
		action: "Check the login, provider session and client limits.",
	},
	"location_invalid": {
		line:   "The exit address or location is not valid.",
		action: "Check for changing exits or an unknown exit location.",
	},
	"network_only": {
		line:   "This device provides only to its own network.",
		action: "Enable public service if serving clients is intended.",
	},
	"warming_up": {
		line:   "A measurement or history is still warming up.",
		action: "Keep this device connected and check again later.",
	},
	"reliability_low": {
		line:   "Reliability is below what clients need.",
		action: "Check disconnects and restarts, then keep it connected.",
	},
	"withheld": {
		line:   "A platform rule is holding this device back.",
		action: "Contact support if it persists; do not guess which check.",
	},
	"egress_failing": {
		line:   "Exit checks are failing or below the minimum.",
		action: "Check internet access, DNS and filtering through the exit, and update the app.",
	},
	"not_modern": {
		line:   "The platform has not confirmed the modern capabilities.",
		action: "Update the app on this device and wait for a retest.",
	},
	"slow": {
		line:   "The connection measured slower than clients need.",
		action: "Compare throughput and delay against the limits and improve the path.",
	},
}

const doctorPlatformUnknownReasonLine = "The platform returned an unrecognized or missing reason."
const doctorPlatformUnknownReasonAction = "Update urnet-tools if a newer release exists, then check again."

// runProxyDoctorPlatform computes, streams or caches the platform section
// after the local report has been written.
func runProxyDoctorPlatform(out io.Writer, target doctorTargetInfo, report *ProxyDoctorReport, jsonMode bool, now time.Time) *ProxyDoctorPlatform {
	now = proxyDoctorPlatformNow()
	stateDir := report.StateDir
	state, err := readDoctorProxyState(filepath.Join(stateDir, "proxy.state"))
	if err != nil {
		state = nil
	}
	urlState, err := readDoctorProxyURLState(filepath.Join(stateDir, "proxy_url.json"))
	if err != nil {
		urlState = nil
	}
	local := loadDoctorPlatformLocal(target, report, state, urlState, now)

	interactive := proxyDoctorStdoutIsTerminal()
	if jsonMode || !interactive {
		if local.skipNote != "" {
			p := local.skipped(local.skipNote)
			if !jsonMode {
				writeProxyDoctorPlatformText(out, p)
			}
			return p
		}
		fingerprint := doctorPlatformCacheFingerprint(local)
		rec := readProxyDoctorPlatformCache(stateDir)
		if rec != nil && rec.Fingerprint == fingerprint && doctorPlatformCacheFresh(rec, now) {
			p := rec.Report
			p.Cached = true
			if !jsonMode {
				writeProxyDoctorPlatformText(out, &p)
			}
			return &p
		}
		if rec != nil && rec.RetryNotBefore.After(now) {
			p := local.skipped(fmt.Sprintf("the platform throttled requests; wait until %s before checking again", rec.RetryNotBefore.UTC().Format(time.RFC3339)))
			p.ThrottledUntil = rec.RetryNotBefore.UTC().Format(time.RFC3339)
			if !jsonMode {
				writeProxyDoctorPlatformText(out, p)
			}
			return p
		}
		if rec != nil && rec.NextCheckAt.After(now) {
			p := local.skipped(fmt.Sprintf("the platform was asked less than 5 minutes ago and the idle proxies have changed since; run again after %s", rec.NextCheckAt.UTC().Format(time.RFC3339)))
			if !jsonMode {
				writeProxyDoctorPlatformText(out, p)
			}
			return p
		}
		p := local.skipped("cached results only and none match within 5 minutes; run 'urnet-tools proxy doctor' in a terminal to check the platform")
		if !jsonMode {
			writeProxyDoctorPlatformText(out, p)
		}
		return p
	}

	if local.skipNote != "" {
		p := local.skipped(local.skipNote)
		writeProxyDoctorPlatformText(out, p)
		return p
	}

	fingerprint := doctorPlatformCacheFingerprint(local)
	rec := readProxyDoctorPlatformCache(stateDir)
	if rec != nil && rec.Fingerprint == fingerprint && doctorPlatformCacheFresh(rec, now) {
		p := rec.Report
		p.Cached = true
		writeProxyDoctorPlatformText(out, &p)
		return &p
	}
	if rec != nil && rec.RetryNotBefore.After(now) {
		p := local.skipped(fmt.Sprintf("the platform throttled requests; wait until %s before checking again", rec.RetryNotBefore.UTC().Format(time.RFC3339)))
		p.ThrottledUntil = rec.RetryNotBefore.UTC().Format(time.RFC3339)
		writeProxyDoctorPlatformText(out, p)
		return p
	}

	if rec != nil && rec.NextCheckAt.After(now) {
		p := local.skipped(fmt.Sprintf("the platform was asked less than 5 minutes ago and the idle proxies have changed since; run again after %s", rec.NextCheckAt.UTC().Format(time.RFC3339)))
		writeProxyDoctorPlatformText(out, p)
		return p
	}

	ctx, cancel := proxyDoctorPlatformSignalContext()
	defer cancel()
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Platform check (fetching provider status; Ctrl-C keeps what was checked):")
	p, retryNotBefore := fetchDoctorPlatform(ctx, out, local, now)
	writeProxyDoctorPlatformBody(out, p)
	_ = writeProxyDoctorPlatformCache(stateDir, fingerprint, proxyDoctorPlatformNow(), retryNotBefore, *p)
	return p
}

// Idle means zero billable bytes since the provider started, read from the
// local proxy_traffic.state snapshot. An up proxy the snapshot does not cover
// is counted apart: its traffic is unknown, not zero.
func loadDoctorPlatformLocal(target doctorTargetInfo, report *ProxyDoctorReport, state *doctorProxyState, urlState *doctorProxyURLState, now time.Time) *doctorPlatformLocal {
	stateDir := report.StateDir
	local := &doctorPlatformLocal{stateDir: stateDir}
	// proxy.state keeps its up rows after the provider stops.
	if report.ProviderRunning != nil && !*report.ProviderRunning {
		local.skipNote = "the provider is not running, so no proxy can earn; start it with 'urnet-tools start'"
		return local
	}
	if state == nil {
		state = &doctorProxyState{Proxies: map[string]doctorProxyEntry{}}
	}
	if urlState == nil {
		urlState = &doctorProxyURLState{Cache: map[string]doctorProxyURLEntry{}}
	}

	type upProxy struct {
		key   string
		entry doctorProxyEntry
	}
	var up []upProxy
	for key, entry := range state.Proxies {
		if key == "direct" {
			continue
		}
		if isDoctorHeldPlaceholder(entry) {
			continue
		}
		if entry.Health == "up" {
			up = append(up, upProxy{key: key, entry: entry})
		}
	}
	local.upCount = len(up)
	if local.upCount == 0 {
		local.skipNote = "no idle proxies: no proxy is up"
		return local
	}

	if !state.StartedAt.IsZero() {
		uptime := now.Sub(state.StartedAt)
		if uptime >= 0 && uptime < proxyDoctorTrafficMinUptime {
			local.skipNote = fmt.Sprintf("too early to tell: the provider started %s and counts traffic from then; run this again when it has run for 15 minutes", formatDuration(uptime))
			return local
		}
		local.countingFor = strings.TrimSuffix(formatDuration(uptime), " ago")
	}
	traffic, note := loadDoctorTraffic(target, stateDir, state.StartedAt, now)
	if note != "" {
		local.skipNote = "which proxies are idle is not known, their traffic is unknown: " + note
		return local
	}
	local.trafficOK = true
	local.trafficAt = traffic.updated

	type idleProxy struct {
		key   string
		entry doctorProxyEntry
	}
	var idle []idleProxy
	for _, p := range up {
		row, ok := matchDoctorTrafficRow(traffic, p.key, p.entry)
		if !ok || !row.billableOK {
			local.uncoveredCount++
			continue
		}
		if !row.billableZero {
			continue
		}
		idle = append(idle, idleProxy{key: p.key, entry: p.entry})
	}
	local.idleCount = len(idle)
	if local.idleCount == 0 {
		covered := local.upCount - local.uncoveredCount
		if covered == 0 {
			local.skipNote = "which proxies are idle is not known: the traffic snapshot covers none of the up proxies"
			return local
		}
		local.skipNote = fmt.Sprintf("no idle proxies: none of the %d up prox%s in the local traffic snapshot has zero billable bytes", covered, pluralS(covered))
		return local
	}

	// Only now do auth and mapping matter; skip no-idle reports without them.
	rawJwt, err := readStateFileNoFollow(stateDir, "jwt")
	if err != nil || strings.TrimSpace(string(rawJwt)) == "" {
		local.skipNote = "no provider login JWT is readable"
		return local
	}
	local.jwt = strings.TrimSpace(string(rawJwt))
	_, networkID, _, err := decodeJWTBytes([]byte(local.jwt))
	if err != nil || strings.TrimSpace(networkID) == "" {
		local.skipNote = "the provider JWT has no readable network identity"
		return local
	}
	local.networkID = networkID
	var args []string
	if target.provider != nil && target.provider.PID > 0 {
		args = readProcessArgs(target.provider.PID)
	}
	apiURL, err := doctorPlatformAPIURL(stateDir, args)
	if err != nil {
		local.skipNote = "the platform address the provider uses cannot be read, so its login was not sent anywhere"
		return local
	}
	local.apiURL = apiURL
	store, err := loadClientJWTStore(stateDir)
	if err != nil {
		local.skipNote = "the client identity store (.client_jwts.json) could not be read"
		return local
	}

	seenClientIDs := map[string]bool{}
	for _, p := range idle {
		kind, label := doctorPlatformGroupFor(p.key, p.entry, urlState, state.Source)
		masked := doctorMaskedAddress(p.key)
		storeEntry, ok := store[p.key]
		clientID := strings.TrimSpace(storeEntry.ClientID)
		if !ok || clientID == "" {
			local.unmatchedCount++
			continue
		}
		if storeEntry.NetworkID != "" && !strings.EqualFold(storeEntry.NetworkID, local.networkID) {
			local.networkMismatchCount++
			continue
		}
		norm := strings.ToLower(clientID)
		if seenClientIDs[norm] {
			local.duplicateCount++
			continue
		}
		seenClientIDs[norm] = true
		local.mappedCount++
		local.candidates = append(local.candidates, doctorPlatformCandidate{
			key:        p.key,
			maskedAddr: masked,
			clientID:   clientID,
			groupKind:  kind,
			groupLabel: label,
		})
	}
	sort.Slice(local.candidates, func(i, j int) bool {
		return local.candidates[i].key < local.candidates[j].key
	})
	return local
}

func pluralS(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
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
		return nil
	}
	out, err := execWithTimeout(5*time.Second, "ps", "-ww", "-p", strconv.Itoa(pid), "-o", "args=")
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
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

func doctorPlatformCacheFingerprint(local *doctorPlatformLocal) string {
	h := sha256.New()
	io.WriteString(h, "v1\x00")
	io.WriteString(h, local.networkID)
	for _, c := range local.candidates {
		io.WriteString(h, "\x00"+c.key+"\x00"+c.clientID+"\x00"+c.groupKind+"\x00"+c.groupLabel)
	}
	fmt.Fprintf(h, "\x00%d\x00%d\x00%d\x00%d\x00%d",
		local.upCount, local.idleCount, local.unmatchedCount, local.networkMismatchCount, local.duplicateCount)
	return hex.EncodeToString(h.Sum(nil))
}

// Cache results 5 minutes in proxy_doctor_platform.json (0600, no tokens or
// client ids, only a hash fingerprint). --json and non-terminal runs read it
// without making requests.
type proxyDoctorPlatformCacheRecord struct {
	Version        int                 `json:"version"`
	Fingerprint    string              `json:"fingerprint"`
	CheckedAt      time.Time           `json:"checked_at"`
	RetryNotBefore time.Time           `json:"retry_not_before,omitempty"`
	NextCheckAt    time.Time           `json:"next_check_at,omitempty"`
	Report         ProxyDoctorPlatform `json:"report"`
}

func readProxyDoctorPlatformCache(stateDir string) *proxyDoctorPlatformCacheRecord {
	b, err := readStateFileNoFollow(stateDir, proxyDoctorPlatformCacheFile)
	if err != nil {
		return nil
	}
	var rec proxyDoctorPlatformCacheRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil
	}
	if rec.Version != 1 || rec.CheckedAt.IsZero() {
		return nil
	}
	return &rec
}

func doctorPlatformCacheFresh(rec *proxyDoctorPlatformCacheRecord, now time.Time) bool {
	if rec == nil {
		return false
	}
	if rec.CheckedAt.After(now.Add(time.Minute)) {
		return false
	}
	age := now.Sub(rec.CheckedAt)
	if age < 0 {
		age = 0
	}
	return age < proxyDoctorPlatformCacheTTL
}

func writeProxyDoctorPlatformCache(stateDir, fingerprint string, now time.Time, retryNotBefore time.Time, report ProxyDoctorPlatform) error {
	report.Cached = false
	rec := proxyDoctorPlatformCacheRecord{
		Version:        1,
		CheckedAt:      now.UTC(),
		RetryNotBefore: retryNotBefore.UTC(),
	}
	// A run that failed or was cut short is not an answer to repeat. Only the
	// wait the platform asked for outlives it.
	switch report.StoppedReason {
	case "", "early_stop", "request_budget":
		rec.Fingerprint = fingerprint
		rec.NextCheckAt = now.Add(proxyDoctorPlatformCacheTTL).UTC()
		rec.Report = report
	}
	b, err := json.Marshal(rec)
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

func fetchDoctorPlatform(ctx context.Context, out io.Writer, local *doctorPlatformLocal, now time.Time) (*ProxyDoctorPlatform, time.Time) {
	r := local.section("checked")
	r.CheckedAt = now.UTC().Format(time.RFC3339)
	var retryNotBefore time.Time
	strategy := proxyDoctorPlatformNewStrategy(ctx)

	markInterrupted := func() {
		r.Interrupted = true
		r.StoppedReason = "interrupted"
	}

	body, statusCode, retryAfter, err := doctorPlatformGet(ctx, strategy, local.apiURL, local.jwt, nil)
	r.RequestCount++
	if err != nil {
		if ctx.Err() != nil {
			markInterrupted()
			return r, retryNotBefore
		}
		if errors.Is(err, context.DeadlineExceeded) {
			r.TimeoutCount = 1
			r.StoppedReason = "timeout"
			return r, retryNotBefore
		}
		if statusCode == http.StatusTooManyRequests || (statusCode == http.StatusServiceUnavailable && retryAfter > 0) {
			retryNotBefore = doctorPlatformRetryAt(retryAfter)
			r.ThrottledUntil = retryNotBefore.UTC().Format(time.RFC3339)
			r.StoppedReason = "throttled"
			return r, retryNotBefore
		}
		if statusCode >= 400 && statusCode < 500 {
			r.RefusedCount = 1
			r.StoppedReason = "refused"
			return r, retryNotBefore
		}
		r.ErrorCount = 1
		r.StoppedReason = "error"
		return r, retryNotBefore
	}
	var general doctorPlatformStatusResponse
	if err := json.Unmarshal(body, &general); err != nil {
		r.ErrorCount = 1
		r.StoppedReason = "error"
		return r, retryNotBefore
	}
	if general.Error != nil {
		r.RefusedCount = 1
		r.StoppedReason = "refused"
		return r, retryNotBefore
	}
	r.TotalClients = general.TotalClients
	r.Truncated = general.Truncated
	if general.Provided != nil {
		r.Provided = &ProxyDoctorPlatformProvided{
			Epoch:           general.Provided.Epoch,
			UsageByteCount:  general.Provided.UsageByteCount,
			UnpaidByteCount: general.Provided.UnpaidByteCount,
			Truncated:       general.Provided.Truncated,
		}
	}

	candidates := append([]doctorPlatformCandidate(nil), local.candidates...)
	proxyDoctorPlatformShuffle(len(candidates), func(i, j int) {
		candidates[i], candidates[j] = candidates[j], candidates[i]
	})
	candidates = spreadDoctorCandidates(candidates)
	groupSizes := map[string]int{}
	for _, c := range candidates {
		groupSizes[c.groupKey()]++
	}
	limit := len(candidates)
	if limit > proxyDoctorPlatformMaxClientRequests {
		limit = proxyDoctorPlatformMaxClientRequests
	}
	groups := map[string]*ProxyDoctorPlatformGroup{}
	groupOrder := map[string]int{}
	reasonCodeCounts := map[string]int{}
	consecutiveErrors := 0

	for i := 0; i < limit; i++ {
		if i > 0 {
			if ctx.Err() != nil {
				markInterrupted()
				break
			}
			if !proxyDoctorPlatformSleep(ctx, proxyDoctorPlatformPace) {
				markInterrupted()
				break
			}
		}
		if ctx.Err() != nil {
			markInterrupted()
			break
		}
		cand := candidates[i]
		params := url.Values{}
		params.Set("client_id", cand.clientID)
		params.Set("format", "compact")
		body, statusCode, retryAfter, err := doctorPlatformGet(ctx, strategy, local.apiURL, local.jwt, params)
		r.RequestCount++
		if err != nil {
			if ctx.Err() != nil {
				markInterrupted()
				break
			}
			if errors.Is(err, context.DeadlineExceeded) {
				r.TimeoutCount++
				consecutiveErrors++
				if consecutiveErrors >= proxyDoctorPlatformErrorStopConsecutive {
					r.StoppedReason = "repeated_errors"
					break
				}
				continue
			}
			if statusCode == http.StatusTooManyRequests || (statusCode == http.StatusServiceUnavailable && retryAfter > 0) {
				retryNotBefore = doctorPlatformRetryAt(retryAfter)
				r.ThrottledUntil = retryNotBefore.UTC().Format(time.RFC3339)
				r.StoppedReason = "throttled"
				break
			}
			if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
				r.RefusedCount++
				r.StoppedReason = "refused"
				break
			}
			if statusCode >= 400 && statusCode < 500 {
				r.RefusedCount++
				consecutiveErrors++
				if consecutiveErrors >= proxyDoctorPlatformErrorStopConsecutive {
					r.StoppedReason = "repeated_errors"
					break
				}
				continue
			}
			r.ErrorCount++
			consecutiveErrors++
			if consecutiveErrors >= proxyDoctorPlatformErrorStopConsecutive {
				r.StoppedReason = "repeated_errors"
				break
			}
			continue
		}

		var resp doctorPlatformStatusResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			r.ErrorCount++
			consecutiveErrors++
			if consecutiveErrors >= proxyDoctorPlatformErrorStopConsecutive {
				r.StoppedReason = "repeated_errors"
				break
			}
			continue
		}
		if resp.Error != nil {
			r.RefusedCount++
			consecutiveErrors++
			if consecutiveErrors >= proxyDoctorPlatformErrorStopConsecutive {
				r.StoppedReason = "repeated_errors"
				break
			}
			continue
		}
		if len(resp.Providers) != 1 || !doctorSameClientID(resp.Providers[0].ClientID, cand.clientID) {
			r.ErrorCount++
			consecutiveErrors++
			if consecutiveErrors >= proxyDoctorPlatformErrorStopConsecutive {
				r.StoppedReason = "repeated_errors"
				break
			}
			continue
		}
		consecutiveErrors = 0
		outcome := classifyDoctorPlatformStatus(resp.Providers[0])
		r.CheckedCount++
		if outcome.unknown {
			r.UnknownReasonCount++
		}
		if outcome.missing {
			r.MissingEvidenceCount++
		}
		// "none" covers offered and never offered, which are different answers
		answer := outcome.code
		if outcome.kind != "" {
			answer += " (" + outcome.kind + ")"
		}
		reasonCodeCounts[answer]++

		groupKey := cand.groupKey()
		g, ok := groups[groupKey]
		if !ok {
			g = &ProxyDoctorPlatformGroup{Kind: cand.groupKind, Label: cand.groupLabel}
			groups[groupKey] = g
			groupOrder[groupKey] = doctorPlatformGroupOrder(cand.groupKind)
		}
		g.Checked++
		var found *ProxyDoctorPlatformReasonCount
		for idx := range g.Reasons {
			if g.Reasons[idx].Code == outcome.code && g.Reasons[idx].Line == outcome.line {
				found = &g.Reasons[idx]
				break
			}
		}
		if found == nil {
			g.Reasons = append(g.Reasons, ProxyDoctorPlatformReasonCount{
				Code:   outcome.code,
				Line:   outcome.line,
				Action: outcome.action,
				Count:  1,
			})
		} else {
			found.Count++
		}
		fmt.Fprintf(out, "  [%s %s] %s: %s\n", cand.groupKind, cand.groupLabel, cand.maskedAddr, outcome.line)

		if r.CheckedCount >= proxyDoctorPlatformEarlyStopMin && doctorPlatformGroupsSampled(groupSizes, groups) {
			if topCode, topCount, _, ok := doctorPlatformDominantReason(reasonCodeCounts, r.CheckedCount); ok {
				r.StoppedReason = "early_stop"
				r.StoppedDetail = fmt.Sprintf("%s accounts for %d of %d checked (at least 80%% and at least twice the next)", topCode, topCount, r.CheckedCount)
				break
			}
		}
	}

	r.NotCheckedCount = len(local.candidates) - r.CheckedCount
	if r.StoppedReason == "" && len(local.candidates) > proxyDoctorPlatformMaxClientRequests {
		r.StoppedReason = "request_budget"
	}
	for _, c := range local.candidates {
		if groups[c.groupKey()] == nil && groupSizes[c.groupKey()] > 0 {
			r.GroupsNotChecked = append(r.GroupsNotChecked, fmt.Sprintf("%s %s (%d)", c.groupKind, c.groupLabel, groupSizes[c.groupKey()]))
			groupSizes[c.groupKey()] = 0
		}
	}

	ordered := make([]*ProxyDoctorPlatformGroup, 0, len(groups))
	for _, g := range groups {
		ordered = append(ordered, g)
	}
	sort.Slice(ordered, func(i, j int) bool {
		ki, kj := groupOrder[ordered[i].Kind+"\x00"+ordered[i].Label], groupOrder[ordered[j].Kind+"\x00"+ordered[j].Label]
		if ki != kj {
			return ki < kj
		}
		if ordered[i].Kind != ordered[j].Kind {
			return ordered[i].Kind < ordered[j].Kind
		}
		return ordered[i].Label < ordered[j].Label
	})
	for _, g := range ordered {
		sort.Slice(g.Reasons, func(i, j int) bool {
			if g.Reasons[i].Code != g.Reasons[j].Code {
				return g.Reasons[i].Code < g.Reasons[j].Code
			}
			return g.Reasons[i].Line < g.Reasons[j].Line
		})
		r.Groups = append(r.Groups, *g)
	}
	return r, retryNotBefore
}

func doctorPlatformGroupOrder(kind string) int {
	switch kind {
	case "source list":
		return 0
	case "source URL":
		return 1
	case "domain":
		return 2
	case "address range":
		return 3
	default:
		return 4
	}
}

func classifyDoctorPlatformStatus(status doctorPlatformProviderStatus) doctorPlatformReasonOutcome {
	code := strings.TrimSpace(status.ReasonCode)
	if code == "none" {
		pass, missingAdmission := doctorPlatformAdmissionPasses(status.Admission)
		appearances, appearancesKnown := doctorPlatformAppearanceSum(status.Appearances)
		missing := missingAdmission || !appearancesKnown
		switch {
		case pass && appearancesKnown && appearances == 0:
			return doctorPlatformReasonOutcome{
				code:    "none",
				kind:    "not offered",
				line:    "No platform limit holds it back: eligible, not offered this hour (zero appearances, admission passes).",
				action:  "Check again later and watch for offers.",
				missing: missing,
			}
		case pass && appearancesKnown && appearances > 0:
			return doctorPlatformReasonOutcome{
				code:    "none",
				kind:    "offered",
				line:    fmt.Sprintf("Eligible; offered %d time(s) this hour.", appearances),
				action:  "Check billable traffic and contract outcomes; offers exist but no billable bytes moved locally.",
				missing: missing,
			}
		case pass && !appearancesKnown:
			return doctorPlatformReasonOutcome{
				code:    "none",
				kind:    "offers unknown",
				line:    "Eligible, but this hour's appearances are unknown.",
				action:  "Check again later; the platform did not report a complete appearance history.",
				missing: true,
			}
		default:
			return doctorPlatformReasonOutcome{
				code:    "none",
				kind:    "incomplete",
				line:    "No platform limit is listed, but admission or appearance evidence is incomplete.",
				action:  "Check again later; the platform did not return complete admission and appearance evidence.",
				missing: true,
			}
		}
	}
	if msg, ok := doctorPlatformReasonMessages[code]; ok {
		return doctorPlatformReasonOutcome{code: code, line: msg.line, action: msg.action}
	}
	return doctorPlatformReasonOutcome{
		code:    "unknown",
		line:    doctorPlatformUnknownReasonLine,
		action:  doctorPlatformUnknownReasonAction,
		unknown: true,
	}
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

// doctorPlatformGroupsSampled reports whether every group large enough to
// matter has answers of its own.
func doctorPlatformGroupsSampled(sizes map[string]int, groups map[string]*ProxyDoctorPlatformGroup) bool {
	for key, size := range sizes {
		if size >= proxyDoctorPlatformGroupMin && (groups[key] == nil || groups[key].Checked < proxyDoctorPlatformGroupSamples) {
			return false
		}
	}
	return true
}

// doctorPlatformDominantReason applies the early-stop rule: after at least
// proxyDoctorPlatformEarlyStopMin checked results, stop when one reason_code
// holds at least 80% of the results and at least twice the runner-up's count.
func doctorPlatformDominantReason(counts map[string]int, total int) (code string, top, second int, ok bool) {
	if total < proxyDoctorPlatformEarlyStopMin {
		return "", 0, 0, false
	}
	for c, n := range counts {
		if n > top {
			second = top
			top = n
			code = c
		} else if n > second {
			second = n
		}
	}
	if top == 0 {
		return "", 0, 0, false
	}
	if float64(top)/float64(total) < proxyDoctorPlatformEarlyStopShare {
		return "", 0, 0, false
	}
	if top < 2*second {
		return "", 0, 0, false
	}
	return code, top, second, true
}

func writeProxyDoctorPlatformText(out io.Writer, p *ProxyDoctorPlatform) {
	if p == nil {
		return
	}
	fmt.Fprintln(out)
	if p.Cached {
		fmt.Fprintf(out, "Platform check (cached at %s, no new requests):\n", p.CheckedAt)
	} else {
		fmt.Fprintln(out, "Platform check:")
	}
	writeProxyDoctorPlatformBody(out, p)
}

func writeProxyDoctorPlatformBody(out io.Writer, p *ProxyDoctorPlatform) {
	if p.Status == "skipped" {
		fmt.Fprintf(out, "  Skipped: %s\n", p.Note)
		return
	}
	if p.LocalTrafficAt != "" {
		since := ""
		if p.CountingFor != "" {
			since = " in the " + p.CountingFor + " since the provider started"
		}
		fmt.Fprintf(out, "  Idle up proxies: %d of %d (zero billable bytes%s; snapshot %s)\n",
			p.IdleUpCount, p.UpCount, since, p.LocalTrafficAt)
	} else if p.UpCount > 0 {
		fmt.Fprintf(out, "  Idle up proxies: %d of %d (zero billable bytes in the local traffic snapshot)\n",
			p.IdleUpCount, p.UpCount)
	}
	if p.NoTrafficRecordCount > 0 {
		fmt.Fprintf(out, "  Not judged: %d with no traffic record\n", p.NoTrafficRecordCount)
	}
	if p.TotalClients != nil {
		truncated := ""
		if p.Truncated {
			truncated = "truncated; "
		}
		fmt.Fprintf(out, "  Network has %d provider clients (%sgeneral answer lists the oldest 32, not a sample)\n", *p.TotalClients, truncated)
	} else {
		fmt.Fprintln(out, "  Network provider clients: unknown (general answer lists the oldest 32, not a sample)")
	}
	if p.Provided != nil {
		truncated := ""
		if p.Provided.Truncated {
			truncated = ", lower bound"
		}
		fmt.Fprintf(out, "  Latest settled epoch: epoch %d, %s provided, %s unpaid%s\n",
			p.Provided.Epoch, formatBytes(float64(p.Provided.UsageByteCount)),
			formatBytes(float64(p.Provided.UnpaidByteCount)), truncated)
	}
	fmt.Fprintf(out, "  Mapped: %d; unmatched: %d; network mismatch: %d; duplicate identities: %d\n",
		p.MappedCount, p.UnmatchedCount, p.NetworkMismatchCount, p.DuplicateIdentityCount)

	switch p.StoppedReason {
	case "early_stop":
		fmt.Fprintf(out, "  Stopped early after %d checked: %s.\n", p.CheckedCount, p.StoppedDetail)
	case "request_budget":
		fmt.Fprintf(out, "  Stopped after %d checked: request budget reached (at most %d per run).\n",
			p.CheckedCount, proxyDoctorPlatformMaxClientRequests)
	case "throttled":
		if p.ThrottledUntil != "" {
			fmt.Fprintf(out, "  Stopped after %d checked: the platform throttled requests; wait until %s.\n", p.CheckedCount, p.ThrottledUntil)
		} else {
			fmt.Fprintf(out, "  Stopped after %d checked: the platform throttled requests.\n", p.CheckedCount)
		}
	case "repeated_errors":
		fmt.Fprintf(out, "  Stopped after %d checked: repeated request errors in a row.\n", p.CheckedCount)
	case "interrupted":
		fmt.Fprintf(out, "  Interrupted after %d checked: kept the results checked so far.\n", p.CheckedCount)
	case "timeout":
		fmt.Fprintf(out, "  Stopped: platform request timed out.\n")
	case "refused":
		fmt.Fprintf(out, "  Stopped: platform refused the request.\n")
	case "error":
		fmt.Fprintf(out, "  Stopped: platform request failed.\n")
	}

	if p.RefusedCount > 0 || p.UnknownReasonCount > 0 || p.MissingEvidenceCount > 0 || p.TimeoutCount > 0 || p.ErrorCount > 0 {
		fmt.Fprintf(out, "  Refused: %d; unrecognized reason: %d; missing evidence: %d; timeout: %d; request errors: %d\n",
			p.RefusedCount, p.UnknownReasonCount, p.MissingEvidenceCount, p.TimeoutCount, p.ErrorCount)
	}

	if p.NotCheckedCount > 0 {
		fmt.Fprintf(out, "  Not checked: %d idle prox%s\n", p.NotCheckedCount, pluralS(p.NotCheckedCount))
	}
	for _, g := range p.GroupsNotChecked {
		fmt.Fprintf(out, "  No answer yet for %s\n", g)
	}
	for _, g := range p.Groups {
		fmt.Fprintf(out, "  By %s %s (%d checked):\n", g.Kind, g.Label, g.Checked)
		for _, reason := range g.Reasons {
			fmt.Fprintf(out, "    %d  %s: %s\n", reason.Count, reason.Code, reason.Line)
			fmt.Fprintf(out, "       Action: %s\n", reason.Action)
		}
	}
}
