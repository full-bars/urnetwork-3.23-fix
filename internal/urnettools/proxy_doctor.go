package urnettools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/urnetwork/connect"
)

// proxyDoctorHomeDir resolves the home directory whose .urnetwork state
// directory is inspected when no explicit provider target overrides it.
// Tests override this var (or HOME) for deterministic fixture runs.
var proxyDoctorHomeDir = os.UserHomeDir

// doctorControlSocketAnswers reports whether the provider's control socket for
// stateDir answers. It tells a running provider apart from a stopped one where
// discovery returns no stopped row (macOS, Windows, Linux outside a service).
// Tests override this var.
var doctorControlSocketAnswers = func(stateDir string) bool {
	return controlSocketReachable(Provider{StateDir: stateDir})
}

// proxyDoctorNow returns the current UTC time for header formatting and thrash
// cap expiry checks. Tests override this var for deterministic output.
var proxyDoctorNow = func() time.Time { return time.Now().UTC() }

const doctorStage1PassBar = 0.6

// Local tolerant decode structs so proxy doctor never depends on provider/
// package changes from parallel branches (for example last_launch_error and
// last_launch_at).

type doctorProxyState struct {
	Version   int                         `json:"version,omitempty"`
	Source    string                      `json:"source"`
	StartedAt time.Time                   `json:"started_at"`
	NextID    int                         `json:"next_id"`
	Proxies   map[string]doctorProxyEntry `json:"proxies"`
}

type doctorProxyEntry struct {
	ID              int     `json:"id"`
	Health          string  `json:"health"`
	DownSince       string  `json:"down_since,omitempty"`
	Source          string  `json:"source,omitempty"`
	AuthFailures    int64   `json:"auth_failures,omitempty"`
	Score           float64 `json:"score,omitempty"`
	Graded          bool    `json:"graded,omitempty"`
	LastLaunchError string  `json:"last_launch_error,omitempty"`
	LastLaunchAt    string  `json:"last_launch_at,omitempty"`
}

type doctorProxyURLState struct {
	Sources        []string                       `json:"sources"`
	Cache          map[string]doctorProxyURLEntry `json:"cache"`
	Blacklist      map[string]time.Time           `json:"blacklist,omitempty"`
	TargetPoolSize int                            `json:"target_pool_size,omitempty"`
}

type doctorProxyURLEntry struct {
	User       string    `json:"user,omitempty"`
	Password   string    `json:"password,omitempty"`
	ProbeOK    bool      `json:"probe_ok"`
	ProbeFails int       `json:"probe_fails,omitempty"`
	LastProbe  time.Time `json:"last_probe,omitempty"`
	Score      float64   `json:"score,omitempty"`
	Graded     bool      `json:"graded,omitempty"`
}

type doctorOOMCapState struct {
	Cap        int     `json:"cap"`
	Reductions []int64 `json:"reductions"`
	SinceUnix  int64   `json:"since_unix"`
}

type doctorThrashCapState struct {
	Cap         int     `json:"cap"`
	SetUnix     int64   `json:"set_unix"`
	ExpiresUnix int64   `json:"expires_unix"`
	Restarts    []int64 `json:"restarts"`
}

// ProxyDoctorReport is the structured diagnostic summary printed by
// `urnet-tools proxy doctor` (and emitted verbatim with --json).
type ProxyDoctorReport struct {
	Time               string `json:"time"`
	TimeZone           string `json:"time_zone"`
	ProviderStartedAt  string `json:"provider_started_at"`
	ProviderRunning    *bool  `json:"provider_running,omitempty"`
	ProviderStartStale bool   `json:"provider_start_stale,omitempty"`
	StateDir           string `json:"state_dir"`
	CacheCount         int    `json:"cache_count"`
	RunningCount       int    `json:"running_count"`
	UpCount            int    `json:"up_count"`
	// SavedCount is the proxies in proxy.state that no cap holds, running or
	// not. RunningCount leaves out those the running provider does not have.
	SavedCount int `json:"saved_count"`
	// CountsNote says where the up counts come from when they are not live.
	CountsNote       string                `json:"counts_note,omitempty"`
	NotUpCount       int                   `json:"not_up_count"`
	BlacklistCount   int                   `json:"blacklist_count"`
	CachedNotRunning int                   `json:"cached_not_running_count"`
	Caps             ProxyDoctorCaps       `json:"caps"`
	CachedMissing    []ProxyDoctorItem     `json:"cached_not_running"`
	RunningNotUp     []ProxyDoctorItem     `json:"running_not_up"`
	Summary          string                `json:"summary"`
	SummaryCounts    map[string]int        `json:"summary_counts"`
	CapExplainsAll   bool                  `json:"cap_explains_all"`
	CapExplanation   string                `json:"cap_explanation,omitempty"`
	Warnings         []string              `json:"warnings,omitempty"`
	Verdict          ProxyDoctorVerdict    `json:"verdict"`
	Traffic          *ProxyDoctorTraffic   `json:"traffic,omitempty"`
	Platform         *ProxyDoctorPlatform  `json:"platform,omitempty"`
	HeldClients      []ProxyDoctorHeld     `json:"held_clients,omitempty"`
	HeldTests        *ProxyDoctorHeldTests `json:"held_tests,omitempty"`

	state     *doctorProxyState
	urlState  *doctorProxyURLState
	fileCreds *doctorProxyFileCreds
	// heldTargets are the raw held proxies (cap-held and client-limit held),
	// kept for the held-proxy tests and never printed raw.
	heldTargets []doctorHeldTarget
}

// ProxyDoctorCaps records every pool cap read from disk and which one binds.
// SelfHeal gates the target pool size: the provider only enforces the target
// while self-heal is on.
type ProxyDoctorCaps struct {
	OperatorTrim        int    `json:"operator_trim"`
	OperatorTrimInvalid string `json:"operator_trim_invalid,omitempty"`
	OOMCap              int    `json:"oom_cap"`
	OOMMode             string `json:"oom_mode"`
	OOMModeSource       string `json:"oom_mode_source,omitempty"`
	SelfHeal            bool   `json:"self_heal_enabled"`
	SelfHealSource      string `json:"self_heal_source,omitempty"`
	ThrashCap           int    `json:"thrash_cap,omitempty"`
	ThrashExpiresAt     string `json:"thrash_expires_at,omitempty"`
	TargetPoolSize      int    `json:"target_pool_size"`
	BindingCap          int    `json:"binding_cap"`
	BindingSource       string `json:"binding_source"`
}

// ProxyDoctorItem describes one cached-but-not-running or running-but-not-up proxy.
type ProxyDoctorItem struct {
	Address      string `json:"address"`
	State        string `json:"state"`
	Reason       string `json:"reason"`
	Health       string `json:"health,omitempty"`
	Source       string `json:"source,omitempty"`
	DownSince    string `json:"down_since,omitempty"`
	AuthFailures int64  `json:"auth_failures,omitempty"`
	LastLaunchAt string `json:"last_launch_at,omitempty"`
}

// doctorTargetInfo is what the doctor learned about the provider it inspects.
// procEnv is nil when no provider process was found or its environment could
// not be read. provider is nil when no provider was discovered at all (an
// explicit --state-dir with no matching process, or nothing on the box).
type doctorTargetInfo struct {
	stateDir string
	procEnv  map[string]string
	provider *Provider
	note     string
	// dryRun asks the platform nothing and saves nothing.
	dryRun bool
}

// proxyDoctorUsage is the `proxy doctor -h` page. The generic proxy page hid
// the doctor's own flags and exit codes.
const proxyDoctorUsage = `urnet-tools proxy doctor: say why proxies are missing or earn nothing

Usage: urnet-tools proxy doctor [--json] [--dry-run] [--test-all] [target]

Say in plain words why proxies are missing or earn nothing, and what to do
next. The verdict comes first, then warnings, billable traffic, what the
platform says about idle proxies, and local details. It changes nothing in
the provider.

Held proxies (held by a cap, or held by the platform client limit) are
tested through the proxy itself: TCP connect, SOCKS5 handshake and auth,
DNS through the proxy, and three small HTTP GETs with timing. The report
names the step that failed and the data added per tested proxy (about
3 KB). 20 or fewer held proxies are all tested; more than 20 are sampled
at random across sources: 10 percent, at least 20 and at most 50. The
tests run on their own connections and do not touch the running provider.

  --json, -j     print the full report as JSON. Lists every proxy and shows
                 saved platform answers; asks the platform nothing.
  -n, --dry-run  ask the platform nothing, test no held proxy and save
                 nothing.
  --test-all     test every held proxy instead of the sample.

Exit codes:
  0  no warnings
  2  warnings (the running pool is below its target, an enforced memory
     cap is standing, proxies are held or shed, a cap file is corrupt, or a
     local problem was found)
  1  the state could not be read

Targets one provider with --unit, --user, --network, --network-id,
--state-dir, or --pid. --all, --include and --exclude do not apply.
`

func cmdProxyDoctor(t Target, positionals []string) error {
	return runProxyDoctor(os.Stdout, os.Stderr, t, positionals)
}

// doctorExitError carries the doctor's script exit code with no error text,
// so the shell sees the code and nothing extra is printed to stderr.
type doctorExitError int

func (e doctorExitError) Error() string { return "" }
func (e doctorExitError) ExitCode() int { return int(e) }

// dockerProxyDoctorErr keeps the doctor's exit code across `docker exec`,
// which otherwise collapses every non-zero exit into a generic error.
func dockerProxyDoctorErr(err error) error {
	if err == nil {
		return nil
	}
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		return doctorExitError(coded.ExitCode())
	}
	return err
}

func runProxyDoctor(out, errOut io.Writer, t Target, positionals []string) error {
	jsonMode, dryRun, testAll := false, false, false
	var extra []string
	for _, a := range positionals {
		switch a {
		case "--json", "-j", "--json=true":
			jsonMode = true
		case "--dry-run":
			dryRun = true
		case "--test-all", "--test-all=true":
			testAll = true
		default:
			extra = append(extra, a)
		}
	}
	if len(extra) > 0 {
		return errUnexpectedPositional("proxy doctor", extra)
	}

	target, err := resolveProxyDoctorTarget(t)
	if err != nil {
		return err
	}
	if target.note != "" {
		if jsonMode {
			fmt.Fprintln(errOut, target.note)
		} else {
			fmt.Fprintln(out, target.note)
		}
	}

	now := proxyDoctorNow()
	report, err := buildProxyDoctorReport(target, now)
	if err != nil {
		return err
	}

	// the file of a stopped provider says nothing about now
	if report.ProviderRunning == nil || *report.ProviderRunning {
		report.HeldClients = readHeldClients(report.StateDir, now)
	}
	appendDoctorClientHeldTargets(report, report.HeldClients)
	report.HeldTests = runProxyDoctorHeldTests(report, dryRun, testAll)

	target.dryRun = dryRun
	var idle []doctorIdleProxy
	report.Traffic, idle = readDoctorTraffic(target, report, now)
	report.Platform = runProxyDoctorPlatform(errOut, target, report, idle, jsonMode)
	report.Verdict = proxyDoctorVerdict(report)
	// A local problem must not look healthy to a script: it is a warning, so
	// the exit code is 2 and the warning list carries the reason.
	if report.Verdict.Status == "local_problem" {
		report.Warnings = append(report.Warnings, report.Verdict.Text)
	}
	if !jsonMode {
		if err := writeProxyDoctorText(out, report); err != nil {
			return err
		}
	} else {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	}
	// Script contract: 0 healthy, 2 warnings, 1 unreadable state (an error).
	if len(report.Warnings) > 0 {
		return doctorExitError(2)
	}
	return nil
}

func resolveProxyDoctorTarget(t Target) (doctorTargetInfo, error) {
	if t.StateDir != "" {
		info := doctorTargetInfo{stateDir: t.StateDir}
		// An explicit state dir still uses the matching process's environment
		// and running state when one is discovered; without one the files are
		// all the doctor has.
		for _, p := range Discover() {
			if p.StateDir == "" || filepath.Clean(p.StateDir) != filepath.Clean(t.StateDir) {
				continue
			}
			matched, merr := doctorTargetForProvider(p, "")
			if merr != nil {
				return doctorTargetInfo{}, merr
			}
			matched.stateDir = t.StateDir
			return matched, nil
		}
		return info, nil
	}
	hasSelector := t.Unit != "" || t.User != "" || t.Network != "" || t.NetworkID != "" || t.PID > 0
	providers := Discover()
	if hasSelector {
		p, serr := selectTarget(providers, t)
		if serr != nil {
			return doctorTargetInfo{}, serr
		}
		return doctorTargetForProvider(p, "")
	}
	if len(providers) > 0 {
		p, narrowed, serr := selectTargetOrSoleAccessible(providers, t, false)
		if serr != nil {
			return doctorTargetInfo{}, serr
		}
		var note string
		if narrowed {
			note = fmt.Sprintf("Note: %d providers found; only user=%s is accessible without root; showing its proxy doctor.", len(providers), p.User)
			if !isPrivileged() {
				note += " To inspect all of them: urnet-tools providers --all (as root)"
			}
		}
		return doctorTargetForProvider(p, note)
	}
	home, herr := proxyDoctorHomeDir()
	if herr != nil {
		return doctorTargetInfo{}, fmt.Errorf("resolve home directory: %w", herr)
	}
	return doctorTargetInfo{stateDir: filepath.Join(home, ".urnetwork")}, nil
}

func doctorTargetForProvider(p Provider, note string) (doctorTargetInfo, error) {
	var env map[string]string
	if p.PID > 0 {
		env = readEnviron(p.PID)
	}
	stateDir, err := providerDoctorStateDir(p)
	if err != nil {
		return doctorTargetInfo{}, err
	}
	provider := p
	return doctorTargetInfo{stateDir: stateDir, procEnv: env, provider: &provider, note: note}, nil
}

func providerDoctorStateDir(p Provider) (string, error) {
	if p.StateDir != "" {
		return p.StateDir, nil
	}
	if p.User != "" {
		if home := homeForUser(p.User); home != "" {
			return filepath.Join(home, ".urnetwork"), nil
		}
	}
	home, err := proxyDoctorHomeDir()
	if err != nil {
		return "", fmt.Errorf("provider %s has no resolvable state dir: %w", providerLabel(p), err)
	}
	return filepath.Join(home, ".urnetwork"), nil
}

func buildProxyDoctorReport(target doctorTargetInfo, now time.Time) (*ProxyDoctorReport, error) {
	stateDir := target.stateDir
	state, err := readDoctorProxyState(filepath.Join(stateDir, "proxy.state"))
	if err != nil {
		return nil, err
	}
	urlState, err := readDoctorProxyURLState(filepath.Join(stateDir, "proxy_url.json"))
	if err != nil {
		return nil, err
	}
	fileCreds := readDoctorHeldProxyCreds(stateDir, state)
	heldCreds := doctorHeldCreds{urlState: urlState, state: state, file: fileCreds}

	caps, warnings, err := readDoctorCaps(stateDir, target.procEnv, urlState.TargetPoolSize, now)
	if err != nil {
		return nil, err
	}

	// proxy.state keeps started_at after the provider stops, so the value is
	// only current when a discovered provider is actually running.
	startedAt := "not recorded"
	if !state.StartedAt.IsZero() {
		startedAt = state.StartedAt.UTC().Format(time.RFC3339)
	}
	var providerRunning *bool
	providerStartStale := false
	if target.provider != nil {
		running := target.provider.Running
		providerRunning = &running
		providerStartStale = !running
	} else if !state.StartedAt.IsZero() && !doctorControlSocketAnswers(stateDir) {
		// Discovery may have no stopped row (macOS, Windows, or a Linux
		// provider outside a service). A saved start time then means the
		// provider is stopped unless its control socket still answers.
		running := false
		providerRunning = &running
		providerStartStale = true
	}
	if providerStartStale {
		startedAt += " (stale: provider not running)"
	}

	var liveCells map[int]ProxyCellDetail
	countsNote := ""
	if !providerStartStale {
		cells, cellsErr := doctorLiveCellsFn(Provider{StateDir: stateDir})
		if cellsErr == nil {
			liveCells = cells
		} else {
			// a note, not a warning: it says nothing is wrong with a proxy
			countsNote = "from the last saved state, because the running provider did not answer"
		}
	}
	applyDoctorLiveHealth(state, liveCells, providerStartStale)

	runningBareAddrs := make(map[string]bool, len(state.Proxies))
	runningCount := 0
	upCount := 0
	runningURLCount := 0
	// the caps and the cache are judged on the saved inventory
	savedCount := 0
	savedURLCount := 0
	runningNotUp := make([]ProxyDoctorItem, 0)

	for key, entry := range state.Proxies {
		if key == "direct" {
			continue
		}
		// A trim-cap placeholder records a cached proxy that a cap holds (or
		// shed); the provider never launched it, so it is cached but not
		// running and must stay out of every running count.
		if isDoctorHeldPlaceholder(entry) {
			continue
		}
		addr, _ := connect.SplitProxyKey(key)
		runningBareAddrs[addr] = true
		savedCount++
		running := !providerStartStale
		if liveCells != nil {
			_, running = liveCells[entry.ID]
		}
		if running {
			runningCount++
		}

		isURL := entry.Source == "url"
		if !isURL && entry.Source == "" {
			if _, ok := urlState.Cache[addr]; ok {
				isURL = true
			}
		}
		if isURL {
			savedURLCount++
			if running {
				runningURLCount++
			}
		}

		if running && entry.Health == "up" {
			upCount++
			continue
		}

		itemState := entry.Health
		if itemState == "" {
			if entry.LastLaunchError != "" {
				if doctorHeldReasonPrefix(entry.LastLaunchError) != "" {
					itemState = "held"
				} else {
					itemState = "failed"
				}
			} else {
				itemState = "not yet launched"
			}
		}
		reason := formatRunningNotUpReason(entry)
		runningNotUp = append(runningNotUp, ProxyDoctorItem{
			Address:      doctorMaskedAddress(key),
			State:        itemState,
			Reason:       reason,
			Health:       entry.Health,
			Source:       entry.Source,
			DownSince:    entry.DownSince,
			AuthFailures: entry.AuthFailures,
			LastLaunchAt: entry.LastLaunchAt,
		})
	}
	sortDoctorItems(runningNotUp)

	// Classify cached URL proxies that are not present in proxy.state.
	type cachedCandidate struct {
		addr  string
		entry doctorProxyURLEntry
	}
	var eligible []cachedCandidate
	cachedMissing := make([]ProxyDoctorItem, 0)
	summaryCounts := make(map[string]int)
	recordedHeldCount := 0
	var heldTargets []doctorHeldTarget

	for addr, entry := range urlState.Cache {
		if isCachedProxyRunning(addr, entry, state, runningBareAddrs) {
			continue
		}
		// The state entry records a cap hold for this cached proxy, so report
		// it as held with the provider's own reason instead of "no reason
		// recorded" or a failure bucket.
		if heldEntry, ok := doctorStateEntryForCache(addr, entry, state); ok && isDoctorHeldPlaceholder(heldEntry) {
			reason := formatDoctorHeldPlaceholderReason(heldEntry)
			cachedMissing = append(cachedMissing, ProxyDoctorItem{
				Address: doctorMaskedAddress(addr),
				State:   "held",
				Reason:  reason,
			})
			summaryCounts[doctorHeldPlaceholderBucket(heldEntry)]++
			recordedHeldCount++
			addDoctorHeldTarget(&heldTargets, doctorHeldTarget{
				Addr:   addr,
				Source: doctorHeldTargetSource(addr, heldEntry, urlState),
				Why:    strings.TrimSuffix(reason, "."),
			}, heldCreds)
			continue
		}
		if blAt, ok := urlState.Blacklist[addr]; ok {
			reason := "Blacklisted after repeated failures."
			if !blAt.IsZero() {
				reason = fmt.Sprintf("Blacklisted at %s after repeated failures.", blAt.UTC().Format(time.RFC3339))
			}
			cachedMissing = append(cachedMissing, ProxyDoctorItem{
				Address: doctorMaskedAddress(addr),
				State:   "blacklisted",
				Reason:  reason,
			})
			summaryCounts["blacklisted"]++
			continue
		}
		if isFailedURLCacheEntry(entry) {
			cachedMissing = append(cachedMissing, ProxyDoctorItem{
				Address: doctorMaskedAddress(addr),
				State:   "failed",
				Reason:  formatFailedURLCacheReason(entry),
			})
			summaryCounts["failed probe"]++
			continue
		}
		eligible = append(eligible, cachedCandidate{addr: addr, entry: entry})
	}

	// Deterministic worst-first ordering (ungraded or lowest score first, then
	// address) matching startupTrimSelection / selectWorstRunningProxies so the
	// held subset is stable across runs.
	sort.Slice(eligible, func(i, j int) bool {
		ei, ej := eligible[i].entry, eligible[j].entry
		if ei.Graded != ej.Graded {
			return !ei.Graded
		}
		if ei.Score != ej.Score {
			return ei.Score < ej.Score
		}
		return eligible[i].addr < eligible[j].addr
	})

	heldCount, heldCapVal, heldCapSource := computeHeldByCaps(len(eligible), savedCount, savedURLCount, caps)
	if heldCount > 0 {
		// Raw cap values are on different scales, so name the cap that
		// leaves the fewest open slots.
		caps.BindingCap, caps.BindingSource = heldCapVal, heldCapSource
		warnings = append(warnings, formatDoctorHeldWarning(heldCount, heldCapSource, heldCapVal, caps.ThrashExpiresAt))
	}
	if recordedHeldCount > 0 {
		warnings = append(warnings, formatDoctorHeldWarning(recordedHeldCount, "", 0, caps.ThrashExpiresAt))
	}
	if !providerStartStale && caps.SelfHeal && caps.TargetPoolSize > 0 && runningURLCount < caps.TargetPoolSize {
		warnings = append(warnings, fmt.Sprintf(
			"Only %d of the %d target URL proxies are running while self-heal is on. Add proxies with 'urnet-tools proxy add' or a source with 'urnet-tools proxy add-source <url>', and check the proxy lines above for load failures.",
			runningURLCount, caps.TargetPoolSize))
	}
	heldBucketLabel := ""
	heldReason := ""
	if heldCount > 0 {
		heldBucketLabel = fmt.Sprintf("held by %s %d", heldCapLabelForSummary(heldCapSource), heldCapVal)
		heldReason = fmt.Sprintf("Held by %s %d.", heldCapLabelForReason(heldCapSource), heldCapVal)
	}

	for idx, c := range eligible {
		if idx < heldCount {
			cachedMissing = append(cachedMissing, ProxyDoctorItem{
				Address: doctorMaskedAddress(c.addr),
				State:   "held",
				Reason:  heldReason,
			})
			summaryCounts[heldBucketLabel]++
			srcEntry, _ := doctorStateEntryForCache(c.addr, c.entry, state)
			addDoctorHeldTarget(&heldTargets, doctorHeldTarget{
				Addr:   c.addr,
				Source: doctorHeldTargetSource(c.addr, srcEntry, urlState),
				Why:    strings.TrimSuffix(heldReason, "."),
			}, heldCreds)
		} else {
			cachedMissing = append(cachedMissing, ProxyDoctorItem{
				Address: doctorMaskedAddress(c.addr),
				State:   "not yet launched",
				Reason:  "no reason recorded",
			})
			summaryCounts["no reason recorded"]++
		}
	}
	sortDoctorItems(cachedMissing)

	summary := formatDoctorSummary(runningCount, len(cachedMissing), summaryCounts, heldBucketLabel)
	capExplainsAll := len(cachedMissing) > 0 && heldCount+recordedHeldCount == len(cachedMissing)
	capExplanation := ""
	if capExplainsAll {
		if heldCapVal > 0 {
			capExplanation = fmt.Sprintf("The %s of %d explains all %d missing proxies.", heldCapLabelForReason(heldCapSource), heldCapVal, len(cachedMissing))
		} else {
			capExplanation = fmt.Sprintf("Recorded cap holds explain all %d missing proxies.", len(cachedMissing))
		}
	}

	return &ProxyDoctorReport{
		Time:               now.UTC().Format(time.RFC3339),
		TimeZone:           proxyDoctorTimeZone(),
		ProviderStartedAt:  startedAt,
		ProviderRunning:    providerRunning,
		ProviderStartStale: providerStartStale,
		StateDir:           stateDir,
		CacheCount:         len(urlState.Cache),
		RunningCount:       runningCount,
		UpCount:            upCount,
		SavedCount:         savedCount,
		CountsNote:         countsNote,
		NotUpCount:         runningCount - upCount,
		BlacklistCount:     len(urlState.Blacklist),
		CachedNotRunning:   len(cachedMissing),
		Caps:               caps,
		CachedMissing:      cachedMissing,
		RunningNotUp:       runningNotUp,
		Summary:            summary,
		SummaryCounts:      summaryCounts,
		CapExplainsAll:     capExplainsAll,
		CapExplanation:     capExplanation,
		Warnings:           warnings,
		state:              state,
		urlState:           urlState,
		fileCreds:          fileCreds,
		heldTargets:        heldTargets,
	}, nil
}

func readDoctorProxyState(path string) (*doctorProxyState, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &doctorProxyState{Proxies: map[string]doctorProxyEntry{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var s doctorProxyState
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if s.Proxies == nil {
		s.Proxies = map[string]doctorProxyEntry{}
	}
	return &s, nil
}

func readDoctorProxyURLState(path string) (*doctorProxyURLState, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &doctorProxyURLState{
			Cache:     map[string]doctorProxyURLEntry{},
			Blacklist: map[string]time.Time{},
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var s doctorProxyURLState
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if s.Cache == nil {
		s.Cache = map[string]doctorProxyURLEntry{}
	}
	if s.Blacklist == nil {
		s.Blacklist = map[string]time.Time{}
	}
	return &s, nil
}

// doctorOOMCapStaleAfter is how old a standing OOM cap may be before the
// doctor warns that it cannot relax until the provider restarts. The cap only
// relaxes inside oomCapDecide, which runs once per provider start.
const doctorOOMCapStaleAfter = 7 * 24 * time.Hour

func readDoctorCaps(stateDir string, procEnv map[string]string, targetPoolSize int, now time.Time) (ProxyDoctorCaps, []string, error) {
	var warnings []string
	opTrim, opTrimRaw, err := readTrimFile(stateDir)
	if err != nil {
		return ProxyDoctorCaps{}, nil, fmt.Errorf("read proxy_trim: %w", err)
	}
	var opTrimInvalid string
	if opTrim < 0 {
		opTrimInvalid = opTrimRaw
		opTrim = 0
	}

	oomMode, oomModeSource := resolveDoctorOOMCapMode(stateDir, procEnv)
	selfHeal, selfHealSource := resolveDoctorSelfHeal(stateDir, procEnv)
	var oomSt doctorOOMCapState
	if err := readDoctorOptionalJSON(filepath.Join(stateDir, "oom_cap.json"), &oomSt); err != nil {
		warnings = append(warnings, formatDoctorCorruptCapWarning("oom_cap.json", err))
	}
	// Shadow and off modes keep the file but trim nothing, so only an enforced
	// cap is worth a warning.
	if oomMode == "on" && oomSt.Cap > 0 {
		age := time.Duration(0)
		if oomSt.SinceUnix > 0 {
			age = now.Sub(time.Unix(oomSt.SinceUnix, 0))
		}
		if age > doctorOOMCapStaleAfter {
			warnings = append(warnings, fmt.Sprintf(
				"OOM cap %d has been standing for %d days and relaxes only when the provider starts. Restart the provider, or run 'urnet-tools set oom-cap off' to clear it now.",
				oomSt.Cap, int(age/(24*time.Hour))))
		} else {
			warnings = append(warnings, fmt.Sprintf(
				"OOM cap %d is active and trims the pool to %d proxies. Run 'urnet-tools set oom-cap off' to clear the standing cap, or restart the provider to let it relax.",
				oomSt.Cap, oomSt.Cap))
		}
	}

	var thrashSt doctorThrashCapState
	if err := readDoctorOptionalJSON(filepath.Join(stateDir, "thrash_cap.json"), &thrashSt); err != nil {
		warnings = append(warnings, formatDoctorCorruptCapWarning("thrash_cap.json", err))
	}
	thrashCap := 0
	thrashExpiresAt := ""
	if thrashSt.Cap > 0 && thrashSt.ExpiresUnix > 0 && now.Unix() < thrashSt.ExpiresUnix {
		thrashCap = thrashSt.Cap
		thrashExpiresAt = time.Unix(thrashSt.ExpiresUnix, 0).UTC().Format(time.RFC3339)
	}

	// Compute the binding trim cap using the same precedence as
	// provider/oom_cap.go effectiveTrimCapSource:
	// OOM cap (only in "on" mode) vs active thrash cap (tighter wins),
	// then tighter positive between auto and operator trim.
	autoCap := 0
	autoSource := ""
	if oomMode == "on" && oomSt.Cap > 0 {
		autoCap = oomSt.Cap
		autoSource = "OOM cap"
	}
	if thrashCap > 0 && (autoCap == 0 || thrashCap < autoCap) {
		autoCap = thrashCap
		autoSource = "thrash cap"
	}

	bindingTrimCap := 0
	bindingTrimSource := ""
	switch {
	case autoCap > 0 && (opTrim == 0 || autoCap < opTrim):
		bindingTrimCap = autoCap
		bindingTrimSource = autoSource
	case opTrim > 0:
		bindingTrimCap = opTrim
		bindingTrimSource = "operator trim"
	}

	bindingCap := bindingTrimCap
	bindingSource := bindingTrimSource
	// The provider only applies the AIMD target pool size while self-heal is
	// on (resolveEffectiveProxyURLMax and runPoolController both gate on
	// resolveSelfHealEnabled). Off by default, it is not a cap at all.
	if selfHeal && targetPoolSize > 0 && (bindingCap == 0 || targetPoolSize < bindingCap) {
		bindingCap = targetPoolSize
		bindingSource = "target pool size"
	}
	if bindingCap == 0 {
		bindingSource = "none"
	}

	return ProxyDoctorCaps{
		OperatorTrim:        opTrim,
		OperatorTrimInvalid: opTrimInvalid,
		OOMCap:              oomSt.Cap,
		OOMMode:             oomMode,
		OOMModeSource:       oomModeSource,
		SelfHeal:            selfHeal,
		SelfHealSource:      selfHealSource,
		ThrashCap:           thrashCap,
		ThrashExpiresAt:     thrashExpiresAt,
		TargetPoolSize:      targetPoolSize,
		BindingCap:          bindingCap,
		BindingSource:       bindingSource,
	}, warnings, nil
}

// formatDoctorCorruptCapWarning says which cap file is unreadable, why, and
// what to do: the provider ignores it, so the cap stays whatever it was.
func formatDoctorCorruptCapWarning(name string, err error) string {
	return fmt.Sprintf("Cannot read %s: %v. The provider ignores a corrupt cap file. Fix its JSON or delete the file to clear the cap.", name, err)
}

// formatDoctorHeldWarning explains why cached proxies are held back by a cap
// and names the command that lifts it.
func formatDoctorHeldWarning(count int, source string, capVal int, thrashExpiresAt string) string {
	subject := doctorCountPhrase(count, "proxy is", "proxies are")
	switch source {
	case "operator trim":
		return fmt.Sprintf("%s held back by the operator trim cap of %d. Run 'urnet-tools proxy trim off' to clear it, or raise it with 'urnet-tools proxy trim <N>'.", subject, capVal)
	case "OOM cap":
		return fmt.Sprintf("%s held back by the OOM cap of %d. Run 'urnet-tools set oom-cap off' to clear the standing cap.", subject, capVal)
	case "thrash cap":
		return fmt.Sprintf("%s held back by the thrash cap of %d, which expires at %s. It lifts by itself then; frequent restarts keep renewing it.", subject, capVal, thrashExpiresAt)
	case "target pool size":
		return fmt.Sprintf("%s held back by the target pool size of %d while self-heal is on. Lower memory pressure so self-heal raises the target, or turn self-heal off with 'urnet-tools self-heal off'.", subject, capVal)
	default:
		return fmt.Sprintf("%s held or shed by a cap recorded in proxy.state. Check the caps above, or clear a cap with 'urnet-tools proxy trim off' or 'urnet-tools set oom-cap off'.", subject)
	}
}

func doctorCountPhrase(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

// readDoctorOptionalJSON decodes an optional state file into dst. A missing
// file is normal and stays silent; any other read or parse failure is returned
// so the doctor can report it as a warning instead of hiding a corrupt file.
func readDoctorOptionalJSON(path string, dst any) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	return nil
}

// resolveDoctorOOMCapMode mirrors provider/oom_cap.go oomCapMode: the running
// provider's own environment, then the control value the provider persisted to
// provider_state.json. The doctor's own shell environment is never a source,
// because the provider only reads it at its own process start. Any source
// saying off wins, else any saying on, else shadow (the provider default).
func resolveDoctorOOMCapMode(stateDir string, procEnv map[string]string) (mode, source string) {
	type capSource struct {
		value string
		label string
	}
	var sources []capSource
	if v := strings.TrimSpace(procEnv["URNETWORK_OOM_CAP"]); v != "" {
		sources = append(sources, capSource{v, "provider env"})
	}
	if v := readPersistedControlKey(filepath.Join(stateDir, "provider_state.json"), "oom_cap"); v != "" {
		sources = append(sources, capSource{v, "provider state"})
	}
	mode, source = "shadow", "provider default"
	for _, s := range sources {
		switch strings.ToLower(strings.TrimSpace(s.value)) {
		case "off", "0", "false", "no":
			return "off", s.label
		case "on", "1", "true", "yes":
			mode, source = "on", s.label
		case "shadow":
			// shadow never takes over from a source that says on
			if mode != "on" {
				mode, source = "shadow", s.label
			}
		}
	}
	return mode, source
}

// resolveDoctorSelfHeal mirrors provider/proxy_url_source.go
// resolveSelfHealEnabled: the control value the provider persisted beats the
// marker file, which beats the provider's startup environment. Self-heal is
// off unless one of those sources turns it on — it is opt-in.
func resolveDoctorSelfHeal(stateDir string, procEnv map[string]string) (enabled bool, source string) {
	if v := readPersistedControlKey(filepath.Join(stateDir, "provider_state.json"), "proxy_self_heal"); v != "" {
		return strings.EqualFold(strings.TrimSpace(v), "on"), "provider state"
	}
	if b, err := os.ReadFile(filepath.Join(stateDir, "proxy_self_heal")); err == nil {
		if v := strings.TrimSpace(string(b)); v != "" {
			return strings.EqualFold(v, "on"), "marker file"
		}
	}
	if v, ok := procEnv["URNETWORK_SELF_HEAL"]; ok {
		return v == "1", "provider env"
	}
	return false, "provider default"
}

// proxyDoctorTimeZone reports the box time zone so a reader can line provider
// log times up with this report. Tests override it for deterministic output.
var proxyDoctorTimeZone = detectDoctorTimeZone

// detectDoctorTimeZone prefers the TZ setting, then the distro timezone file,
// then the zoneinfo target of /etc/localtime. Returns "" when none is readable.
func detectDoctorTimeZone() string {
	if v := strings.TrimSpace(os.Getenv("TZ")); v != "" {
		return strings.TrimPrefix(v, ":")
	}
	if b, err := os.ReadFile("/etc/timezone"); err == nil {
		if v := strings.TrimSpace(string(b)); v != "" {
			return v
		}
	}
	if link, err := os.Readlink("/etc/localtime"); err == nil {
		if i := strings.Index(link, "zoneinfo/"); i >= 0 {
			return link[i+len("zoneinfo/"):]
		}
	}
	return ""
}

func readPersistedControlKey(path, key string) string {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return ""
	}
	var env struct {
		Version int               `json:"version"`
		Values  map[string]string `json:"values"`
	}
	if err := json.Unmarshal(b, &env); err == nil && env.Version > 0 {
		return env.Values[key]
	}
	var flat map[string]string
	if err := json.Unmarshal(b, &flat); err == nil {
		return flat[key]
	}
	return ""
}

// doctorStateEntryForCache returns the proxy.state entry that a cache address
// resolves to, using the same key precedence as isCachedProxyRunning: the
// user-scoped key first, then the bare address.
func doctorStateEntryForCache(addr string, entry doctorProxyURLEntry, state *doctorProxyState) (doctorProxyEntry, bool) {
	if state == nil {
		return doctorProxyEntry{}, false
	}
	if entry.User != "" {
		if e, ok := state.Proxies[addr+"\x1f"+entry.User]; ok {
			return e, true
		}
	}
	e, ok := state.Proxies[addr]
	return e, ok
}

func isCachedProxyRunning(addr string, entry doctorProxyURLEntry, state *doctorProxyState, runningBareAddrs map[string]bool) bool {
	if state == nil {
		return false
	}
	// A trim-cap placeholder is present in proxy.state but was never launched,
	// so it must not mark its cached address as running.
	if e, ok := doctorStateEntryForCache(addr, entry, state); ok {
		return !isDoctorHeldPlaceholder(e)
	}
	if entry.User == "" && runningBareAddrs[addr] {
		return true
	}
	return false
}

// doctorHeldReasonPrefix returns the cap-hold prefix recorded by the provider
// ("held by" or "shed by", case-insensitive after trimming) or "" for any other
// launch error.
func doctorHeldReasonPrefix(errText string) string {
	s := strings.ToLower(strings.TrimSpace(errText))
	for _, prefix := range []string{"held by", "shed by"} {
		if s == prefix || strings.HasPrefix(s, prefix+" ") {
			return prefix
		}
	}
	return ""
}

// isDoctorHeldPlaceholder reports whether a proxy.state entry is a trim-cap
// placeholder: the provider records a proxy it never launched with an empty
// health and a last launch error such as "held by trim cap 33" or
// "shed by trim cap 33".
func isDoctorHeldPlaceholder(entry doctorProxyEntry) bool {
	if strings.TrimSpace(entry.Health) != "" {
		return false
	}
	return doctorHeldReasonPrefix(entry.LastLaunchError) != ""
}

// formatDoctorHeldPlaceholderReason renders the recorded hold as a sentence,
// keeping the provider's verb: "Held by ..." or "Shed by ...".
func formatDoctorHeldPlaceholderReason(entry doctorProxyEntry) string {
	reason := sanitizeDoctorSentence(connect.RedactProxyCredentials(entry.LastLaunchError))
	r := []rune(reason)
	if len(r) == 0 {
		return reason
	}
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

// doctorHeldPlaceholderBucket labels a recorded hold for the summary line,
// keeping held and shed apart.
func doctorHeldPlaceholderBucket(entry doctorProxyEntry) string {
	reason := strings.TrimSuffix(formatDoctorHeldPlaceholderReason(entry), ".")
	prefix := doctorHeldReasonPrefix(reason)
	if prefix == "" {
		return "held"
	}
	rest := strings.TrimSpace(reason[len(prefix):])
	if rest == "" {
		return "held"
	}
	return prefix + " " + rest
}

func isFailedURLCacheEntry(entry doctorProxyURLEntry) bool {
	if entry.Graded && entry.Score < doctorStage1PassBar {
		return true
	}
	if !entry.ProbeOK && (entry.ProbeFails > 0 || !entry.LastProbe.IsZero()) {
		return true
	}
	return false
}

func formatFailedURLCacheReason(entry doctorProxyURLEntry) string {
	if entry.Graded && entry.Score < doctorStage1PassBar {
		return fmt.Sprintf("Failed stage-1 quality probe with score %.2f.", entry.Score)
	}
	if entry.ProbeFails > 0 {
		return fmt.Sprintf("Failed %d reachability probe(s).", entry.ProbeFails)
	}
	return "Failed reachability probe."
}

func formatRunningNotUpReason(entry doctorProxyEntry) string {
	if strings.TrimSpace(entry.LastLaunchError) != "" {
		redacted := connect.RedactProxyCredentials(entry.LastLaunchError)
		return sanitizeDoctorSentence(redacted)
	}
	switch {
	case entry.AuthFailures > 0 && entry.DownSince != "":
		return fmt.Sprintf("Down since %s with %d auth failure(s); no reason recorded.", entry.DownSince, entry.AuthFailures)
	case entry.AuthFailures > 0:
		return fmt.Sprintf("%d auth failure(s); no reason recorded.", entry.AuthFailures)
	case entry.DownSince != "":
		return fmt.Sprintf("Down since %s; no reason recorded.", entry.DownSince)
	default:
		return "no reason recorded"
	}
}

func sanitizeDoctorSentence(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "no reason recorded"
	}
	last := s[len(s)-1]
	if last != '.' && last != '!' && last != '?' {
		s += "."
	}
	return s
}

func doctorMaskedAddress(keyOrAddr string) string {
	addr, _ := connect.SplitProxyKey(keyOrAddr)
	if addr == "" || addr == "direct" {
		return addr
	}
	if safe := connect.SafeProxyDisplayAddress(addr); safe != "<unparsable proxy address>" {
		return safe
	}
	stripped := connect.RedactProxyCredentials(addr)
	return connect.SafeProxyDisplayAddress(stripped)
}

func computeHeldByCaps(eligibleCount, runningNonDirect, runningURL int, caps ProxyDoctorCaps) (heldCount, capVal int, capSource string) {
	if eligibleCount <= 0 {
		return 0, 0, ""
	}
	trimCap, trimSource := activeTrimCapFromDoctor(caps)
	openSlots := eligibleCount

	if trimCap > 0 {
		rem := trimCap - runningNonDirect
		if rem < 0 {
			rem = 0
		}
		if rem < openSlots {
			openSlots = rem
			capVal = trimCap
			capSource = trimSource
		}
	}
	// The target pool size only binds while self-heal is on. With self-heal
	// off the provider keeps admitting up to the configured ceiling and never
	// sheds toward the AIMD target, so it holds nothing.
	if caps.SelfHeal && caps.TargetPoolSize > 0 {
		rem := caps.TargetPoolSize - runningURL
		if rem < 0 {
			rem = 0
		}
		if rem < openSlots {
			openSlots = rem
			capVal = caps.TargetPoolSize
			capSource = "target pool size"
		}
	}
	heldCount = eligibleCount - openSlots
	if heldCount <= 0 {
		return 0, 0, ""
	}
	return heldCount, capVal, capSource
}

func activeTrimCapFromDoctor(caps ProxyDoctorCaps) (int, string) {
	autoCap := 0
	autoSource := ""
	if caps.OOMMode == "on" && caps.OOMCap > 0 {
		autoCap = caps.OOMCap
		autoSource = "OOM cap"
	}
	if caps.ThrashCap > 0 && (autoCap == 0 || caps.ThrashCap < autoCap) {
		autoCap = caps.ThrashCap
		autoSource = "thrash cap"
	}
	switch {
	case autoCap > 0 && (caps.OperatorTrim == 0 || autoCap < caps.OperatorTrim):
		return autoCap, autoSource
	case caps.OperatorTrim > 0:
		return caps.OperatorTrim, "operator trim"
	default:
		return 0, ""
	}
}

func heldCapLabelForSummary(source string) string {
	switch source {
	case "operator trim":
		return "trim cap"
	case "OOM cap":
		return "OOM cap"
	case "thrash cap":
		return "thrash cap"
	case "target pool size":
		return "target pool size"
	default:
		return source
	}
}

func heldCapLabelForReason(source string) string {
	switch source {
	case "operator trim":
		return "operator trim cap"
	case "OOM cap":
		return "OOM cap"
	case "thrash cap":
		return "thrash cap"
	case "target pool size":
		return "target pool size"
	default:
		return source
	}
}

func isDoctorHeldBucketLabel(label string) bool {
	return strings.HasPrefix(label, "held by ") || strings.HasPrefix(label, "shed by ")
}

func formatDoctorSummary(runningCount, cachedMissingCount int, counts map[string]int, heldBucketLabel string) string {
	if cachedMissingCount == 0 {
		return fmt.Sprintf("%d running, 0 cached but not running.", runningCount)
	}
	var order []string
	if heldBucketLabel != "" {
		order = append(order, heldBucketLabel)
	}
	// Recorded hold buckets (from proxy.state placeholders) sit next to the
	// computed cap bucket, before the failure buckets.
	var recordedHeld []string
	for k, n := range counts {
		if k != heldBucketLabel && n > 0 && isDoctorHeldBucketLabel(k) {
			recordedHeld = append(recordedHeld, k)
		}
	}
	sort.Strings(recordedHeld)
	order = append(order, recordedHeld...)
	order = append(order, "failed probe", "blacklisted", "no reason recorded")

	var parts []string
	seen := make(map[string]bool, len(order))
	for _, k := range order {
		if n := counts[k]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, k))
		}
		seen[k] = true
	}
	var extra []string
	for k := range counts {
		if !seen[k] && counts[k] > 0 {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		parts = append(parts, fmt.Sprintf("%d %s", counts[k], k))
	}
	return fmt.Sprintf("%d running, %d cached but not running: %s.", runningCount, cachedMissingCount, strings.Join(parts, ", "))
}

func sortDoctorItems(items []ProxyDoctorItem) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Address != items[j].Address {
			return items[i].Address < items[j].Address
		}
		if items[i].State != items[j].State {
			return items[i].State < items[j].State
		}
		return items[i].Reason < items[j].Reason
	})
}

func writeProxyDoctorText(out io.Writer, r *ProxyDoctorReport) error {
	fmt.Fprintln(out, "Proxy Doctor")
	writeProxyDoctorFindings(out, r)
	if len(r.HeldClients) > 0 {
		fmt.Fprintln(out)
		writeHeldClients(out, r.HeldClients, doctorTextListMax)
	}
	writeProxyDoctorHeldTests(out, r.HeldTests)
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Local details:")
	fmt.Fprintf(out, "  Time:             %s\n", r.Time)
	if r.TimeZone == "" {
		fmt.Fprintln(out, "  Time zone:        zone unknown")
	} else {
		fmt.Fprintf(out, "  Time zone:        %s (log times are local to this zone)\n", r.TimeZone)
	}
	fmt.Fprintf(out, "  Provider started: %s\n", r.ProviderStartedAt)
	fmt.Fprintf(out, "  State dir:        %s\n", r.StateDir)
	fmt.Fprintf(out, "  Cached URLs:      %d\n", r.CacheCount)
	fmt.Fprintf(out, "  Running proxies:  %d (%d up, %d not up)\n", r.RunningCount, r.UpCount, r.NotUpCount)
	if r.SavedCount != r.RunningCount {
		fmt.Fprintf(out, "  Saved proxies:    %d\n", r.SavedCount)
	}
	if r.CountsNote != "" {
		fmt.Fprintf(out, "    %s\n", r.CountsNote)
	}
	fmt.Fprintf(out, "  Blacklisted:      %d\n", r.BlacklistCount)

	fmt.Fprintln(out)
	fmt.Fprintln(out, "Caps:")
	if r.Caps.OperatorTrim > 0 {
		fmt.Fprintf(out, "  Operator trim:    %d\n", r.Caps.OperatorTrim)
	} else if r.Caps.OperatorTrimInvalid != "" {
		fmt.Fprintf(out, "  Operator trim:    none (invalid proxy_trim %q, ignored)\n", r.Caps.OperatorTrimInvalid)
	} else {
		fmt.Fprintln(out, "  Operator trim:    none")
	}

	oomMode := r.Caps.OOMMode
	if r.Caps.OOMModeSource == "provider default" {
		oomMode += ", provider default"
	}
	switch {
	case r.Caps.OOMCap > 0 && r.Caps.OOMMode == "on":
		fmt.Fprintf(out, "  OOM cap:          %d (mode: %s)\n", r.Caps.OOMCap, r.Caps.OOMMode)
	case r.Caps.OOMCap > 0:
		fmt.Fprintf(out, "  OOM cap:          %d (mode: %s, not enforced)\n", r.Caps.OOMCap, oomMode)
	default:
		fmt.Fprintf(out, "  OOM cap:          none (mode: %s)\n", oomMode)
	}

	if r.Caps.ThrashCap > 0 {
		fmt.Fprintf(out, "  Thrash cap:       %d (active, expires %s)\n", r.Caps.ThrashCap, r.Caps.ThrashExpiresAt)
	}

	switch {
	case r.Caps.SelfHeal:
		fmt.Fprintln(out, "  Self-heal:        on")
	case r.Caps.SelfHealSource == "provider default":
		fmt.Fprintln(out, "  Self-heal:        off (provider default)")
	default:
		fmt.Fprintln(out, "  Self-heal:        off")
	}

	if r.Caps.TargetPoolSize > 0 {
		if r.Caps.SelfHeal {
			fmt.Fprintf(out, "  TargetPoolSize:   %d\n", r.Caps.TargetPoolSize)
		} else {
			fmt.Fprintf(out, "  TargetPoolSize:   %d (not enforced, self-heal off)\n", r.Caps.TargetPoolSize)
		}
	} else {
		fmt.Fprintln(out, "  TargetPoolSize:   none")
	}

	if r.Caps.BindingCap > 0 {
		fmt.Fprintf(out, "  Binding cap:      %d (%s)\n", r.Caps.BindingCap, r.Caps.BindingSource)
	} else {
		fmt.Fprintln(out, "  Binding cap:      no cap set")
	}

	fmt.Fprintln(out)
	if len(r.CachedMissing) == 0 {
		fmt.Fprintln(out, "Cached URL proxies not running: none")
	} else {
		fmt.Fprintf(out, "Cached URL proxies not running (%d):\n", len(r.CachedMissing))
		writeDoctorItems(out, r.CachedMissing)
	}

	fmt.Fprintln(out)
	if len(r.RunningNotUp) == 0 {
		fmt.Fprintln(out, "Running proxies not up: none")
	} else {
		fmt.Fprintf(out, "Running proxies not up (%d):\n", len(r.RunningNotUp))
		writeDoctorItems(out, r.RunningNotUp)
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, r.Summary)
	if r.CapExplanation != "" {
		fmt.Fprintln(out, r.CapExplanation)
	}
	return nil
}

// doctorTextListMax keeps the text report readable on a pool of thousands.
const doctorTextListMax = 20

func writeDoctorItems(out io.Writer, items []ProxyDoctorItem) {
	for i, item := range items {
		if i == doctorTextListMax {
			fmt.Fprintf(out, "  ... and %d more ('urnet-tools proxy doctor --json' lists all)\n", len(items)-i)
			return
		}
		fmt.Fprintf(out, "  %s  [%s]  %s\n", item.Address, item.State, item.Reason)
	}
}
