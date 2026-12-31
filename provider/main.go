package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	mathrand "math/rand"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/proxy"
	"golang.org/x/term"

	"github.com/docopt/docopt-go"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urfoundation/sn/miner/onchain"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
)

const DefaultApiUrl = "https://api.bringyour.com"
const DefaultConnectUrl = "wss://connect.bringyour.com"

// proxyLaunchCount tracks how many proxy goroutines have passed the stagger
// delay and entered provideWithProxy. Used by paceMonitor for progress logging.
var proxyLaunchCount atomic.Int64

var provideStartTime time.Time

// proxyWarmupDone is set true once the initial file-proxy warmup phase
// completes. Hot-reloaded URL-sourced proxies and the URL fetcher wait
// for this before launching, so file proxies get an uncontested ramp.
var proxyWarmupDone atomic.Bool

// urlWarmupLaunchGrace bounds that wait. The hold must never outlive the ramp
// it protects: a public-list node carries a permanent tail of file proxies that
// will never auth (down/dead), and paceMonitor's ratio is taken over every
// registered proxy, so warmup can stay unreachable for a whole run. Unbounded,
// the gate then blocks every qualified URL replacement — and the URL fetcher —
// behind proxies that are already dead, while the running pool drains. After
// this long the ramp has had its uncontested window and the URL pool refills.
const urlWarmupLaunchGrace = 5 * time.Minute

// urlWarmupHold reports whether unproven URL-sourced proxies must still wait
// for the file-proxy warmup. Bounded by urlWarmupLaunchGrace from the moment
// the process started: a zero provideStartTime (only reachable without
// provide() having run) saturates time.Since and can never hold.
func urlWarmupHold() bool {
	return !proxyWarmupDone.Load() && time.Since(provideStartTime) < urlWarmupLaunchGrace
}

// backoffPacerWithDelay calculates the effective start delay using a cumulative base delay
// and slotDuration for jitter calculation.
func backoffPacerWithDelay(baseDelay time.Duration, slotDuration time.Duration, proxyCtx context.Context) bool {
	if baseDelay <= 0 && slotDuration <= 0 {
		return true
	}

	var jitter time.Duration
	if slotDuration > 0 {
		halfSlotMs := int(slotDuration.Milliseconds()) / 2
		if halfSlotMs > 0 {
			jMs := mathrand.Intn(halfSlotMs + 1)
			if mathrand.Intn(2) == 0 {
				jMs = -jMs
			}
			jitter = time.Duration(jMs) * time.Millisecond
		}
	}

	wait := baseDelay + jitter
	if wait < 0 {
		wait = 0
	}

	select {
	case <-proxyCtx.Done():
		return false
	case <-time.After(wait):
	}
	return true
}

// backoffPacer calculates the effective start delay for the n-th proxy goroutine.
// staggerMs is the base gap between consecutive proxy starts; ±50% random
// jitter spreads dials within each slot. File proxies typically pass 0 for
// immediate launch (the backend's own rate limiter handles bursts), while
// URL-sourced proxies use a non-zero stagger to avoid thundering-herd.
func backoffPacer(n int, staggerMs int, now time.Time, proxyCtx context.Context) bool {
	if staggerMs <= 0 {
		return true
	}
	baseDelay := time.Duration(n) * time.Duration(staggerMs) * time.Millisecond
	return backoffPacerWithDelay(baseDelay, time.Duration(staggerMs)*time.Millisecond, proxyCtx)
}

// scheduleURLWarmupGraceReload signals a proxy reload when the URL warmup hold
// expires by time. urlWarmupHold lets URL-sourced proxies through
// urlWarmupLaunchGrace after the process started even when the file-proxy
// warmup never completes, but reload() skips a held proxy without arranging a
// retry, and the reload is otherwise signaled only when paceMonitor declares
// warmup done. A cached URL list that has not changed also writes no trigger
// after the grace, so without this the held proxies would wait for the hourly
// reconciler. The caller stops the timer; it does nothing when warmup already
// completed, because that path signaled the reload itself.
func scheduleURLWarmupGraceReload() *time.Timer {
	wait := urlWarmupLaunchGrace - time.Since(provideStartTime)
	if wait < 0 {
		wait = 0
	}
	return time.AfterFunc(wait, func() {
		if proxyWarmupDone.Load() {
			return
		}
		if reloadPath, err := proxyReloadPath(); err == nil {
			if err := writeReloadTrigger(reloadPath); err != nil {
				tlog("[proxy] warn: failed to signal proxy reload at the url warmup grace (write .reload): %v\n", err)
			}
		}
	})
}

// paceMonitor logs real-time warmup progress every 30s. It uses the health
// snapshot to show the user how the proxy fleet is coming online. This is a
// passive observer — the jittered stagger (backoffPacer) and per-transport
// retry (transport.go) handle rate-limiting without global cooldowns.
func paceMonitor(ctx context.Context) {
	// The URL warmup hold also ends by time, which paceMonitor does not see as
	// a completion: schedule the reload that completion would have signaled.
	graceReload := scheduleURLWarmupGraceReload()
	defer graceReload.Stop()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		up, total, connecting := paceCounts()
		line, over := paceLine(up, total, connecting, time.Since(provideStartTime))
		tlog("🔥 [pace] %s\n", line)
		if !over {
			continue
		}
		proxyWarmupDone.Store(true)
		if reloadPath, err := proxyReloadPath(); err == nil {
			if err := writeReloadTrigger(reloadPath); err != nil {
				tlog("[proxy] warn: failed to signal proxy reload after warmup (write .reload): %v\n", err)
			}
		}
		return // the warmup is over, stop repeating
	}
}

// this value is set via the linker, e.g.
// -ldflags "-X main.Version=$WARP_VERSION-$WARP_VERSION_CODE"
var Version string

// AuthVersion is the upstream-style version this build reports to the backend
// in its connect auth, e.g. 2026.10.20-1076956260-fix.34.1. The backend keeps
// only the leading YYYY.M.D for its provider rollout gauge, and a git tag like
// v3.23.0-fix.34.1 reads there as year 3 and falls into "other".
// Set via: -ldflags "-X main.AuthVersion=$(scripts/compute-app-version.sh $TAG)"
var AuthVersion string

// AuthAppVersion is the app_version for the connect auth. It is only the
// platform-facing identity: RequireVersion stays the build's real version for
// logs, metrics, hotswap and update checks. A build without AuthVersion
// reports its plain version, as before.
func AuthAppVersion() string {
	if AuthVersion != "" {
		return AuthVersion
	}
	return RequireVersion()
}

// VersionStamp is an alternative version marker embedded as program data
// (not buildinfo). Unlike -ldflags main.Version which is stripped by
// -trimpath, VersionStamp survives because it is a Go string literal written
// into the binary's data segment. urnet-tools reads this via a file grep
// when buildinfo is empty (the -trimpath case), enabling version detection
// on stopped providers and fixing the false "failed to update" on
// v30.9 -> v31 upgrades.
// Set via: -ldflags "-X main.VersionStamp=URNET_VERSION_STAMP=$VERSION"
var VersionStamp string

// VersionStampRef prevents the linker from dead-code eliminating VersionStamp
// when -trimpath strips buildinfo. The stamp is read by urnet-tools from the
// binary file to detect the provider version without executing it.
func init() {
	if isLongRunningSubcommand() {
		// One-shot commands keep the default SIGPIPE behavior, so a pipe to head ends them.
		protectLogPipes()
	}
	prepareHotswapStderr()
	// debug.SetGCPercent(10)

	// Must run before initGlog(): initGlog reads URNETWORK_PROFILE/
	// URNETWORK_RAMLOGS from the environment to make its one-shot,
	// unrepeatable decision about redirecting stdout/stderr to a ramlog.
	// See startup_env_seed.go for why this can't just be a later call in
	// provide() the way every other control-socket key works.
	seedEnvFromControlState()
	initGlog()

	// initPprof()
}

// isLongRunningSubcommand reports whether os.Args invokes the long-running
// provide (or auth-provide) command, as opposed to a one-shot CLI
// subcommand like `proxy remove-dead` or `proxy summary`. Used to decide
// whether stdout/stderr should be redirected into the ramlog: doing so for
// one-shot commands left them producing no visible output to the caller at
// all, since the redirect is process-wide, not scoped to `provide`.
//
// -h/--help/--version are excluded even on `provide`/`auth-provide`: this
// runs from init(), before docopt.ParseArgs gets a chance to handle those
// flags and exit, so a terminating invocation like `provide --help` would
// otherwise have its usage/version text redirected into the ramlog too.
func isLongRunningSubcommand() bool {
	if len(os.Args) < 2 {
		return false
	}
	// `start` is the friendly alias of `provide`, rewritten only after this runs
	if os.Args[1] != "provide" && os.Args[1] != "auth-provide" && os.Args[1] != "start" {
		return false
	}
	for _, arg := range os.Args[2:] {
		switch arg {
		case "-h", "--help", "--version":
			return false
		}
	}
	return true
}

// The process's own stderr, kept before initGlog points os.Stderr at stdout.
// A command whose stdout is a document the operator saves keeps its advice on
// this stream, so the document stays one document.
var processStderr io.Writer = os.Stderr

func initGlog() {
	flag.Set("logtostderr", "true")
	flag.Set("stderrthreshold", "INFO")
	flag.Set("v", "0")
	// unlike unix, the android/ios standard is for diagnostics to go to stdout
	os.Stderr = os.Stdout

	profile := os.Getenv("URNETWORK_PROFILE")
	ramlogs := os.Getenv("URNETWORK_RAMLOGS") == "1"
	if (profile == "lowmem" || profile == "eco" || ramlogs) && isLongRunningSubcommand() {
		// If explicitly requested via profile or env, just start it.
		// Auto-detection handover is handled in main() with a countdown.
		// One-shot CLI subcommands print directly to the terminal instead.
		fmt.Fprintf(os.Stderr, "[ramlogs] Logs redirected to RAM — view with: urnet-tools logs\n")
		initSHMLogger()
	}
}

func initSHMLoggerWithHandover() {
	fmt.Printf("\n[audit] Slow disk detected. Moving all subsequent logs to RAM (/dev/shm) for performance.\n")
	tlog("[audit] >>> Live logs: urnet-tools logs  |  tail -F /dev/shm/urnetwork.log")
	tlog("[audit] Redirecting in 3...")
	time.Sleep(1 * time.Second)
	fmt.Printf(" 2...")
	time.Sleep(1 * time.Second)
	fmt.Printf(" 1...\n")
	time.Sleep(1 * time.Second)
	os.Setenv("URNETWORK_RAMLOGS", "1")
	initSHMLogger()
}

// RunStartupAudit prints the host-limit checks. benchmarkDisk asks for the
// disk write benchmark too; pass true only when the result is acted on (the
// auto profile), because the benchmark touches the disk. It is skipped
// regardless when RAM logs are already on or the profile is lowmem/eco, and it
// only ever writes inside the provider's state dir.
func RunStartupAudit(benchmarkDisk bool) (slowDisk bool, lowSpace bool) {
	if os.Getenv("URNETWORK_SKIP_AUDIT") == "1" {
		tlog("[audit] System audit skipped (URNETWORK_SKIP_AUDIT=1)\n")
		return false, false
	}
	tlog("[audit] Running system checks...\n")
	profile := os.Getenv("URNETWORK_PROFILE")
	ramlogs := os.Getenv("URNETWORK_RAMLOGS")

	skipDisk := !benchmarkDisk || ramlogs == "1" || profile == "lowmem" || profile == "eco"

	dir, ok := proxyHealthDir()
	if !ok {
		dir = "" // no state dir: no disk test, never fall back to the working dir
	}
	return connect.RunSystemAudit(dir, skipDisk)
}

func applyLowmodeSettings(clientSettings *connect.ClientSettings, localUserNatSettings *connect.LocalUserNatSettings) {
	if os.Getenv("URNETWORK_PROFILE") != "lowmem" {
		return
	}

	// 1. Initial Contract Size: 2 MiB -> 256 KiB
	clientSettings.ContractManagerSettings.InitialContractTransferByteCount = 256 * 1024

	// 2. IP Buffer Depth: 256 -> 16
	localUserNatSettings.SequenceBufferSize = 16
	localUserNatSettings.TcpBufferSettings.SequenceBufferSize = 16
	localUserNatSettings.UdpBufferSettings.SequenceBufferSize = 16

	// 3. TCP Accordion Window: 1MB -> 32KB
	localUserNatSettings.TcpBufferSettings.MaxWindowSize = 32 * 1024
}

// detectEffectiveRAMLimitBytes returns the effective RAM ceiling in bytes.
// Checks cgroup v2, then cgroup v1, then /proc/meminfo MemTotal.
func detectEffectiveRAMLimitBytes() int64 {
	return connect.DetectEffectiveRAMLimitBytes()
}

// effectiveRAMLimit returns the effective RAM ceiling in bytes and whether it is
// a real reading rather than the connect package's unreadable placeholder. The
// placeholder is 850 MiB, so the byte count alone cannot say whether a small-box
// floor is justified; connect.EffectiveRAMLimitKnown decides it by source.
//
// It is a variable so a test can simulate a failed detection, which cannot be
// provoked on a host whose memory is readable.
var effectiveRAMLimit = func() (int64, bool) {
	return connect.EffectiveRAMLimitKnown()
}

// effectiveProfile is URNETWORK_PROFILE under its canonical name. The control
// socket stores v4 and v8 as turbo-v4 and turbo-v8, but an env var or a queued
// value can still carry the short alias.
func effectiveProfile() string {
	profile := strings.ToLower(strings.TrimSpace(os.Getenv("URNETWORK_PROFILE")))
	switch profile {
	case "v4":
		return "turbo-v4"
	case "v8":
		return "turbo-v8"
	}
	return profile
}

func applyTurboSettings(clientSettings *connect.ClientSettings, localUserNatSettings *connect.LocalUserNatSettings) {
	profile := effectiveProfile()
	var windowSize uint32
	var queueBytes connect.ByteCount
	switch profile {
	case "turbo-v4":
		windowSize = 4 * 1024 * 1024
		queueBytes = 8 * 1024 * 1024
	case "turbo-v8":
		windowSize = 8 * 1024 * 1024
		queueBytes = 16 * 1024 * 1024
	default:
		return
	}

	// TCP Accordion window — primary per-connection throughput ceiling (window / RTT)
	localUserNatSettings.TcpBufferSettings.MaxWindowSize = windowSize
	localUserNatSettings.UdpBufferSettings.MaxWindowSize = windowSize

	// IP-layer packet queue depth
	localUserNatSettings.SequenceBufferSize = 512
	localUserNatSettings.TcpBufferSettings.SequenceBufferSize = 512
	localUserNatSettings.UdpBufferSettings.SequenceBufferSize = 512

	// Transfer-layer send/receive queues — must scale with window or they become the bottleneck
	clientSettings.SendBufferSettings.ResendQueueMaxByteCount = queueBytes
	clientSettings.ReceiveBufferSettings.ReceiveQueueMaxByteCount = queueBytes

	// Transfer-layer goroutine queue depth
	clientSettings.SendBufferSettings.SequenceBufferSize = 64
	clientSettings.ReceiveBufferSettings.SequenceBufferSize = 64

	// Retention telemetry: wire retained-item ack/drop events to the
	// persistent health event log so retention data survives restarts.
	clientSettings.SendBufferSettings.RetentionEventCallback = appendRetentionEvent

	// WebRTC per-peer DataChannel buffer
	clientSettings.WebRtcSettings.ReceiveBufferSize = connect.ByteCount(windowSize) * 2

	// Faster contract ramp: reach StandardContractTransferByteCount in 3 contracts instead of 4
	clientSettings.ContractManagerSettings.ContractTransferByteSeqScale = 3

	if os.Getenv("GOGC") == "" && !persistedRuntimeTuningActive("gogc") {
		debug.SetGCPercent(200)
	}
}

func init() {
	// The auto-profile tiers must not override a persisted `urnet-tools set
	// gogc`: precedence is env var > persisted control value > tier default.
	connect.AutoTuneOperatorPinned = persistedRuntimeTuningActive
}

// applyTurboMemoryLimit sets GOMEMLIMIT to 80% of effective RAM for the
// turbo profiles, unless an operator-explicit value already wins: the
// GOMEMLIMIT env var, --max-memory, or a persisted control-socket
// gomemlimit (see persistedRuntimeTuningActive for the full precedence
// order). Called on every provideWithProxy invocation (once per proxy), so
// this guard has to be checked every time, not just at startup — the first
// version of this code only checked the env var and silently clobbered a
// persisted gomemlimit back to the turbo default on the next proxy add.
func applyTurboMemoryLimit(profile string, maxMemory connect.ByteCount) {
	if profile != "turbo-v4" && profile != "turbo-v8" {
		return
	}
	if os.Getenv("GOMEMLIMIT") != "" || maxMemory != 0 || persistedRuntimeTuningActive("gomemlimit") {
		return
	}
	ramBytes := detectEffectiveRAMLimitBytes()
	debug.SetMemoryLimit(ramBytes * 80 / 100)
}

// applyPoolAutoSize scales the message pool free-list capacity to RAM/32 at
// startup. The pool default (1 MiB) is badly undersized for 4000+ proxies —
// almost every packet misses the pool and falls back to a GC allocation.
// Skipped when lowmem is active (it manages its own footprint) or when
// --max-memory was set (that path already resizes via maxMemory/8).
func applyPoolAutoSize(maxMemory connect.ByteCount) {
	if maxMemory > 0 {
		return
	}
	if os.Getenv("URNETWORK_PROFILE") == "lowmem" {
		return
	}
	ram := detectEffectiveRAMLimitBytes()
	poolBytes := connect.ByteCount(ram) / 32
	const floor = 8 * 1024 * 1024
	const ceiling = 256 * 1024 * 1024
	if poolBytes < floor {
		poolBytes = floor
	}
	if poolBytes > ceiling {
		poolBytes = ceiling
	}
	connect.ResizeMessagePoolsPerClass(poolBytes)
	tlog("📦 [pool] message pool %dMiB (RAM=%dMiB)\n", poolBytes/1024/1024, connect.ByteCount(ram)/1024/1024)
}

func applyEcoSettings(maxMemory connect.ByteCount) {
	if os.Getenv("URNETWORK_PROFILE") != "eco" {
		return
	}

	if os.Getenv("GOGC") == "" && !persistedRuntimeTuningActive("gogc") {
		debug.SetGCPercent(50)
	}

	// Only set GOMEMLIMIT if neither --max-memory, the GOMEMLIMIT env var,
	// nor a persisted control-socket value were provided explicitly; those
	// take precedence (see persistedRuntimeTuningActive for the full order).
	if os.Getenv("GOMEMLIMIT") == "" && maxMemory == 0 && !persistedRuntimeTuningActive("gomemlimit") {
		ramBytes := detectEffectiveRAMLimitBytes()
		ecoLimit := ramBytes * 75 / 100
		debug.SetMemoryLimit(ecoLimit)
	}
}

// ensureMemoryLimit guarantees every provider code path runs under a finite
// GOMEMLIMIT so heap growth is always bounded by the runtime (the low-memory
// outage class: turbo/Tier3/Tier4 and bare `provide` left the process with
// no limit, so nothing pushed back and the kernel chose swap). Call it once
// AFTER all profile/tier eco/turbo application so turbo and eco limits are
// already in place and win. Operator overrides always win.
//
// Order of precedence (first match wins):
//  1. GOMEMLIMIT set in the environment (operator explicit)
//  2. --max-memory flag (maxMemory > 0, applied earlier)
//  3. a finite limit already set by any tier/profile (eco, turbo)
//  4. this function's default: 80% of effective RAM, absolute headroom
//     capped at 1 GiB so a RAM-rich box does not claim RAM other tenants need.
func ensureMemoryLimit(maxMemory connect.ByteCount) {
	if os.Getenv("GOMEMLIMIT") != "" || maxMemory > 0 {
		return // operator precedence, already applied
	}
	// A finite limit from a tier/profile means the box is already protected.
	if cur := debug.SetMemoryLimit(-1); cur > 0 && cur < math.MaxInt64 {
		return
	}
	ram := detectEffectiveRAMLimitBytes()
	if ram <= 0 {
		tlog("[mem] memory limit: cannot detect effective RAM; leaving unset\n")
		return
	}
	// tighter of 80% and (ram - 1 GiB) reserves headroom for other tenants on
	// large boxes while still bounding runaway growth.
	const gib = int64(1) << 30
	const mib = int64(1) << 20
	// ram-gib is negative below 1 GiB; clamp so min() can never pick a negative
	// limit (the tiny-box guard below would correct it, but not by design).
	limit := min(ram*80/100, max(ram-gib, 0))
	if limit < 256*mib {
		// tiny-box guard: a sub-256MiB default would choke a small host.
		limit = ram * 80 / 100
	}
	debug.SetMemoryLimit(limit)
	tlog("[mem] memory limit: %.0fMiB (RAM=%.0fMiB, no explicit GOMEMLIMIT/--max-memory)\n",
		float64(limit)/float64(mib), float64(ram)/float64(mib))
}

func readMemAvailableMiB() int64 {
	v, ok := connect.HostMemoryAvailableBytes()
	if !ok {
		return -1
	}
	return v / 1024 / 1024
}

// readCgroupAvailableMiB returns the free headroom within the active cgroup
// memory limit in MiB, or -1 if no cgroup limit is set.
// This is necessary for correct pressure detection inside Docker containers
// where /proc/meminfo MemAvailable reflects host RAM, not the container limit.
func readCgroupAvailableMiB() int64 {
	const oneTiB = int64(1) << 40

	// cgroup v2: the process's own cgroup and its ancestors (systemd MemoryMax=
	// and MemoryHigh= live there, not at the mount root, which only a
	// container's own cgroup makes meaningful).
	if room, ok := connect.CgroupMemoryHeadroomBytes(); ok && room < oneTiB {
		return room / 1024 / 1024
	}

	// cgroup v1
	limitData, limitErr := os.ReadFile("/sys/fs/cgroup/memory/memory.limit_in_bytes")
	usageData, usageErr := os.ReadFile("/sys/fs/cgroup/memory/memory.usage_in_bytes")
	if limitErr == nil && usageErr == nil {
		limit, err1 := strconv.ParseInt(strings.TrimSpace(string(limitData)), 10, 64)
		usage, err2 := strconv.ParseInt(strings.TrimSpace(string(usageData)), 10, 64)
		if err1 == nil && err2 == nil && limit > 0 && limit < oneTiB {
			if avail := (limit - usage) / 1024 / 1024; avail >= 0 {
				return avail
			}
			return 0
		}
	}

	return -1
}

// ErrTokenInvalid is returned when a token is invalid or expired.
var ErrTokenInvalid = errors.New("auth: token is invalid or expired")

// validateJWTExpiry parses the JWT locally to check the 'exp' claim.
// It returns ErrTokenInvalid if the token is definitely expired (with 30s leeway).
func validateJWTExpiry(byJwt string) error {
	return validateJWTExpiryAt(byJwt, time.Now())
}

// validateJWTExpiryAt is validateJWTExpiry at an explicit time, so a caller
// with an injected clock (the renewal watcher) decides expiry on that clock.
func validateJWTExpiryAt(byJwt string, now time.Time) error {
	expParser := gojwt.NewParser()
	if tok, _, parseErr := expParser.ParseUnverified(byJwt, gojwt.MapClaims{}); parseErr == nil {
		if claims, ok := tok.Claims.(gojwt.MapClaims); ok {
			if exp, ok := claims["exp"].(float64); ok && now.Unix() > int64(exp)+30 {
				return ErrTokenInvalid
			}
		}
	}
	return nil
}

// parseJWTExpiryTime extracts the exp claim from a JWT without signature verification.
func parseJWTExpiryTime(byJwt string) *time.Time {
	parser := gojwt.NewParser()
	tok, _, err := parser.ParseUnverified(byJwt, gojwt.MapClaims{})
	if err != nil {
		return nil
	}
	claims, ok := tok.Claims.(gojwt.MapClaims)
	if !ok {
		return nil
	}
	exp, ok := claims["exp"].(float64)
	if !ok {
		return nil
	}
	t := time.Unix(int64(exp), 0)
	return &t
}

func jwtContainsClientId(byJwt string) bool {
	parser := gojwt.NewParser()
	tok, _, err := parser.ParseUnverified(byJwt, gojwt.MapClaims{})
	if err != nil {
		return false
	}
	claims, ok := tok.Claims.(gojwt.MapClaims)
	if !ok {
		return false
	}
	_, hasClientId := claims["client_id"]
	return hasClientId
}

// hotRestartEnabled reports whether persisted client JWTs should be reused
// across process restarts. Checks the control-socket state first (see
// control_state.go — `urnet-tools hot-restart on|off`), then the
// URNETWORK_HOT_RESTART env var (systemd override.conf, historically the
// only way to set this). On by default unless disabled by either. The client
// accepts on/off/1/0/true/false/yes/no for the hot_restart key
// (validateControlValue), so treat any recognized "off" form — and only those
// — as disabled; everything else stays on, matching the historical
// URNETWORK_HOT_RESTART != "0" default-on semantics.
func hotRestartEnabled() bool {
	if v, ok := globalControlState.get("hot_restart"); ok {
		switch v {
		case "off", "0", "false", "no":
			return false
		case "on", "1", "true", "yes":
			return true
		default:
			// Unknown stored value: don't silently flip behavior off a bad
			// write; keep the historical default-on baseline.
			return true
		}
	}
	return os.Getenv("URNETWORK_HOT_RESTART") != "0"
}

// jwtNetworkId extracts the network_id claim from byJwt, if present.
func jwtNetworkId(byJwt string) (string, bool) {
	parser := gojwt.NewParser()
	tok, _, err := parser.ParseUnverified(byJwt, gojwt.MapClaims{})
	if err != nil {
		return "", false
	}
	claims, ok := tok.Claims.(gojwt.MapClaims)
	if !ok {
		return "", false
	}
	networkId, ok := claims["network_id"].(string)
	return networkId, ok
}

// jwtClientId extracts the client_id claim from a client JWT, if present.
func jwtClientId(byJwt string) string {
	parser := gojwt.NewParser()
	tok, _, err := parser.ParseUnverified(byJwt, gojwt.MapClaims{})
	if err != nil {
		return ""
	}
	claims, ok := tok.Claims.(gojwt.MapClaims)
	if !ok {
		return ""
	}
	clientId, _ := claims["client_id"].(string)
	return clientId
}

// accountNetworkId extracts the network_id claim from an account JWT (may be
// empty for malformed tokens — the store treats a mismatch as mint-fresh).
func accountNetworkId(byJwt string) string {
	if nid, ok := jwtNetworkId(byJwt); ok {
		return nid
	}
	return ""
}

// readAccountJWT reads the account (network) JWT from disk. The account-JWT
// refresher may have rotated it, so renewal reads it fresh on every attempt.
func readAccountJWT() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(home, ".urnetwork", "jwt"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func printNetworkIdCmd(opts docopt.Opts) {
	filePath, _ := opts.String("<file>")
	data, err := os.ReadFile(filePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: cannot read %s: %v\n", filePath, err)
		os.Exit(1)
	}
	byJwt := strings.TrimSpace(string(data))
	networkId, ok := jwtNetworkId(byJwt)
	if !ok {
		fmt.Fprintf(os.Stderr, "ERROR: could not extract network_id from %s\n", filePath)
		os.Exit(1)
	}
	fmt.Println(networkId)
}

type fileOwner struct {
	uid, gid int
}

var chownFile = os.Chown

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	return atomicWriteFileOwned(path, data, perm, nil)
}

func atomicWriteFileOwned(path string, data []byte, perm os.FileMode, owner *fileOwner) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	// fsync before the rename: without it a power cut can leave the renamed
	// file empty on some filesystems, and the provider key, the TLS
	// certificate and the login are all written through this helper.
	if err := atomicFileSync(f); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		os.Remove(tmp)
		return err
	}
	if owner != nil {
		if err := chownFile(tmp, owner.uid, owner.gid); err != nil {
			os.Remove(tmp)
			return fmt.Errorf("keep owner %d:%d of %s: %w", owner.uid, owner.gid, path, err)
		}
	}
	if err := renameSynced(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// sessionFilesAllowlist mirrors internal/urnettools/session_cmds.go's
// sessionFiles. Only these files are promoted from staging to the live
// identity directory.
var sessionFilesAllowlist = map[string]bool{
	".client_jwts.json": true,
	"jwt":               true,
	"jwt_last_refresh":  true,
	".provider.key":     true,
	".provider.cert":    true,
	"proxy":             true,
	"proxy_url.json":    true,
	"proxy.state":       true,
}

func isSessionFile(name string) bool {
	return sessionFilesAllowlist[name]
}

// applyStagedSession atomically swaps in identity and proxy-list files
// from ~/.urnetwork/.session-staging/ if a .session-pending marker exists.
// This is the provider-side counterpart to `urnet-tools session load`:
// the shell wrapper writes files to staging, and the provider applies
// them on the next startup so the running process never sees a partial
// or torn set of files.
func applyStagedSession() {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	urNetworkDir := filepath.Join(home, ".urnetwork")
	stagingDir := filepath.Join(urNetworkDir, ".session-staging")
	pending := filepath.Join(urNetworkDir, ".session-pending")

	if _, err := os.Stat(pending); os.IsNotExist(err) {
		return
	}

	tlog("[session] applying staged session from %s\n", stagingDir)

	entries, err := os.ReadDir(stagingDir)
	if err != nil {
		tlog("[session] could not read staging dir: %v\n", err)
		return
	}
	for _, e := range entries {
		// G-M11 fix: only promote files in the session allowlist.
		// The writer side (session_cmds.go) carefully iterates this
		// list; the reader side must match to prevent stray files
		// (older tool versions, manual copies) from landing in the
		// live identity directory.
		if !isSessionFile(e.Name()) {
			continue
		}
		// CR: only promote REGULAR files. An allowlisted symlink or
		// directory in staging must not be promoted — later reads of
		// ~/.urnetwork/jwt could follow a symlink to an attacker-controlled
		// target. os.ReadDir's DirEntry.Type() reports the file type without
		// following symlinks.
		if info, err := e.Info(); err != nil || !info.Mode().IsRegular() {
			tlog("[session] skip staged %s: not a regular file\n", e.Name())
			continue
		}
		src := filepath.Join(stagingDir, e.Name())
		dst := filepath.Join(urNetworkDir, e.Name())
		if err := os.Rename(src, dst); err != nil {
			tlog("[session] rename %s -> %s failed: %v\n", src, dst, err)
		}
	}
	os.RemoveAll(stagingDir)
	os.Remove(pending)
	tlog("[session] staged session applied\n")
}

// sanitizeRootPath rewrites PATH when running as root. Instead of replacing
// PATH with a fixed FHS list (which drops reachable entries on NixOS and
// similar where systemctl lives under /run/current-system/sw/bin), it keeps
// only existing absolute directories that are not group- or world-writable —
// NOR any of their ancestor directories (M8: a root-owned leaf inside an
// attacker-writable parent can be swapped for a malicious binary after
// sanitization at process start; the leaf's permissions alone don't protect
// it) — then appends the safe FHS defaults. Missing/relative/attacker-
// writable entries are dropped.
func sanitizeRootPath() {
	seen := map[string]bool{}
	// Ancestor checks are memoized per sanitized run: PATH entries share
	// deep prefixes (e.g. /usr/lib/...), and stat-ing the whole chain for
	// every entry is wasteful. Cached verdicts stay valid for the lifetime
	// of the call, which is the same window the filter is meant to cover.
	ancestorSafe := map[string]bool{}
	isDirWritableByOthers := func(path string) bool {
		info, err := os.Stat(path)
		if err != nil {
			// Missing ancestor: treat as unsafe — it could be created
			// (and made writable) between now and exec time.
			return true
		}
		if !info.IsDir() {
			return true
		}
		return info.Mode().Perm()&0o022 != 0
	}
	ancestorWritable := func(abs string) bool {
		// Walk from root down to the entry's parent (the leaf itself is
		// checked separately by the caller). "/" (Clean's stop) is skipped.
		p := filepath.Clean(abs)
		var chain []string
		for {
			parent := filepath.Dir(p)
			if parent == p {
				break
			}
			chain = append(chain, p)
			p = parent
		}
		// chain is [leaf, ..., /]; check ancestors only (exclude leaf at 0).
		for i := len(chain) - 1; i >= 1; i-- {
			dir := chain[i]
			if v, ok := ancestorSafe[dir]; ok {
				if !v {
					return true
				}
				continue
			}
			unsafe := isDirWritableByOthers(dir)
			ancestorSafe[dir] = !unsafe
			if unsafe {
				return true
			}
		}
		return false
	}
	var filtered []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		abs := dir
		if !filepath.IsAbs(dir) {
			continue // relative entries are ambiguous for a root child exec
		}
		info, err := os.Stat(abs)
		if err != nil || !info.IsDir() {
			continue // missing or not a dir
		}
		mode := info.Mode()
		// Drop group/world-writable dirs (attacker-jump targets), keep the rest.
		if mode.Perm()&0o022 != 0 {
			continue
		}
		if strings.Contains(abs, "..") {
			continue
		}
		// M8 TOCTOU fix: also drop entries whose ANY ancestor directory is
		// group/world-writable (or missing) — an unprivileged user who can
		// write to a parent can replace the safe leaf after this filter ran.
		if ancestorWritable(abs) {
			continue
		}
		key := filepath.Clean(abs)
		if !seen[key] {
			seen[key] = true
			filtered = append(filtered, key)
		}
	}
	// Append safe FHS defaults (dedup) — through the SAME filter as the
	// existing-PATH loop above. These are well-known paths, but on a host
	// where one is missing, group/world-writable, or has an unsafe ancestor
	// (e.g. a container image with a misconfigured /usr/local), appending it
	// unchecked would re-introduce exactly the class of directory the filter
	// above exists to remove.
	for _, dir := range []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"} {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		if info.Mode().Perm()&0o022 != 0 {
			continue
		}
		if ancestorWritable(dir) {
			continue
		}
		key := filepath.Clean(dir)
		if !seen[key] {
			seen[key] = true
			filtered = append(filtered, key)
		}
	}
	os.Setenv("PATH", strings.Join(filtered, string(os.PathListSeparator)))
}

func main() {
	if handled, ok := handleExtenderBindProbe(os.Args[1:], net.Listen, os.Stdout, os.Stderr); handled {
		if !ok {
			os.Exit(1)
		}
		return
	}
	// G-M2: sanitize PATH when running as root to prevent hijacking
	// of exec.Command bare names (systemctl, docker, etc.) via attacker-writable
	// directories earlier in root's PATH. Filter rather than replace so
	// reachable entries (e.g. NixOS /run/current-system/sw/bin) survive.
	if os.Getuid() == 0 {
		sanitizeRootPath()
	}

	// `provider snclaim ...` hands the whole argument list to sn's on-chain
	// submission library untouched. It has its own usage and flags, which this
	// command's docopt would reject, so it runs before the banners, the logger
	// and the parse: its output stays exactly what the sn `snclaim` tool prints.
	if isSnclaimInvocation(os.Args) {
		if Version != "" {
			onchain.Version = Version
		}
		onchain.Run(os.Args[2:])
		return
	}

	profile := os.Getenv("URNETWORK_PROFILE")
	ramlogs := os.Getenv("URNETWORK_RAMLOGS")

	// If in auto mode and RAM logs aren't already explicitly on, we audit the disk speed
	// BEFORE initializing the logger. This allows us to auto-enable it.
	autoRamLogTriggered := false
	finishAudit := bannerPhase("System audit")
	if profile == "auto" && isLongRunningSubcommand() {
		manualRamLogs := (ramlogs == "1")
		slowDisk, _ := RunStartupAudit(true)
		if slowDisk && !manualRamLogs {
			finishAudit("slow disk → auto RAM logs", "⚠")
			autoRamLogTriggered = true
		} else {
			detail := "disk OK"
			if slowDisk {
				detail = "slow disk (RAM logs manually set)"
			}
			finishAudit(detail)
		}
	} else if isLongRunningSubcommand() {
		RunStartupAudit(false)
		finishAudit("manual profile")
	} else {
		finishAudit("not long-running")
	}

	finishInit := bannerPhase("Logger init")
	initGlog()
	finishInit("glog + stderr")
	if isLongRunningSubcommand() {
		if path, err := proxyStatePath(); err == nil {
			globalProxyUDPCheck.enablePersistence(filepath.Join(filepath.Dir(path), "proxy_udp_state.json"), time.Now())
		}
	}

	// If auto-tuner enabled RAM logs, perform the countdown handover now.
	// Only for the long-running provide process — see isLongRunningSubcommand.
	if autoRamLogTriggered && isLongRunningSubcommand() {
		initSHMLoggerWithHandover()
	}

	// The friendly front answers a bare invocation, `help`, `--version` and an
	// unknown command itself, and a usage error prints one short message
	// instead of the whole reference. Every existing invocation still parses
	// exactly as before, and --help keeps printing the complete reference.
	opts, done, code := runCliParse(os.Args[1:], os.Stdout, os.Stderr)
	if done {
		os.Exit(code)
	}

	// Every command that dials the platform presents the hello the setting
	// names, not only provide(): auth, claim and wallet run before it.
	initTlsHelloForCommand()
	daemon, _ := opts.Bool("claim-daemon")
	daemonV2, _ := opts.Bool("claim-daemon-v2")
	if daemon || daemonV2 {
		// a daemon has no control socket, so it follows the stored setting
		useStoredConnectionRegion()
	}

	// Support auth code via environment variable for Docker/dash-prefixed tokens.
	// An explicit CLI positional argument takes precedence over the env var.
	if cur, _ := opts.String("<auth_code>"); cur == "" {
		if envAuthCode := os.Getenv("URNETWORK_AUTH_CODE"); envAuthCode != "" {
			opts["<auth_code>"] = envAuthCode
		}
	}

	if proxy, _ := opts.Bool("proxy"); proxy {
		if auth, _ := opts.Bool("auth"); auth {
			if add, _ := opts.Bool("add"); add {
				exitOnProxyError("proxy auth add", proxyAuthAdd(opts))
			} else if remove, _ := opts.Bool("remove"); remove {
				exitOnProxyError("proxy auth remove", proxyAuthRemove(opts))
			}
		} else if addSource, _ := opts.Bool("add-source"); addSource {
			proxyAddSource(opts)
		} else if paste, _ := opts.Bool("paste"); paste {
			proxyPaste(opts)
		} else if removeSource, _ := opts.Bool("remove-source"); removeSource {
			proxyRemoveSource(opts)
		} else if exclude, _ := opts.Bool("exclude"); exclude {
			proxyExclude(opts)
		} else if add, _ := opts.Bool("add"); add {
			exitOnProxyError("proxy add", proxyAdd(opts))
		} else if removeDead, _ := opts.Bool("remove-dead"); removeDead {
			proxyRemoveDead(opts)
		} else if remove, _ := opts.Bool("remove"); remove {
			exitOnProxyError("proxy remove", proxyRemove(opts))
		} else if refresh, _ := opts.Bool("refresh"); refresh {
			proxyRefresh(opts)
		} else if activity, _ := opts.Bool("activity"); activity {
			proxyActivity()
		} else if summary, _ := opts.Bool("summary"); summary {
			proxySummary()
		} else if trim, _ := opts.Bool("trim"); trim {
			proxyTrim(opts)
		}
	} else if wallet, _ := opts.Bool("wallet"); wallet {
		if hotkey, _ := opts.Bool("hotkey"); hotkey {
			hotkeyWalletCmd(opts)
		} else if set, _ := opts.Bool("set"); set {
			walletSet(opts)
		} else if challenge, _ := opts.Bool("challenge"); challenge {
			if err := walletChallenge(opts, os.Stdout); err != nil {
				fmt.Printf("wallet challenge failed: %s\n", err)
				os.Exit(1)
			}
		} else if status, _ := opts.Bool("status"); status {
			walletStatus(opts)
		} else if sign, _ := opts.Bool("sign"); sign {
			walletSign(opts)
		}
	} else if snStatus, _ := opts.Bool("sn-status"); snStatus {
		snStatusCmd(opts)
	} else if headStatus, _ := opts.Bool("head-status"); headStatus {
		os.Exit(headStatusCmd(opts, os.Stdout))
	} else if operators, _ := opts.Bool("operators"); operators {
		operatorsCmd(opts)
	} else if claim_, _ := opts.Bool("claim"); claim_ {
		claim(opts)
	} else if claimDaemon, _ := opts.Bool("claim-daemon"); claimDaemon {
		claimDaemonCmd(opts)
	} else if claimDaemonV2, _ := opts.Bool("claim-daemon-v2"); claimDaemonV2 {
		claimDaemonV2Cmd(opts)
	} else if fleet_, _ := opts.Bool("fleet"); fleet_ {
		fleetCmd(opts)
	} else if bindHead_, _ := opts.Bool("bind-head"); bindHead_ {
		bindHead(opts)
	} else if unbindHead_, _ := opts.Bool("unbind-head"); unbindHead_ {
		unbindHead(opts)
	} else if auth_, _ := opts.Bool("auth"); auth_ {
		if operator, _ := opts.String("--operator"); operator != "" {
			operatorAuthCmd(opts)
		} else {
			auth(opts)
		}
	} else if provide_, _ := opts.Bool("provide"); provide_ {
		// docopt-go matches the plain provide pattern even when
		// --all-operators is present (the option lands outside the matched
		// pattern and is dropped), so detect it from the raw argv. The usage
		// grammar itself is final; this is the dispatch fix.
		allOperators := false
		for _, arg := range os.Args[1:] {
			if arg == "--all-operators" {
				allOperators = true
				break
			}
		}
		if allOperators {
			provideAllOperatorsCmd(opts)
		} else {
			provide(opts)
		}
	} else if authProvide, _ := opts.Bool("auth-provide"); authProvide {
		if os.Getenv(EnvHotSwap) != "1" {
			auth(opts)
		}
		provide(opts)
	} else if logs, _ := opts.Bool("logs"); logs {
		providerLogs(opts)
	} else if printNetworkId, _ := opts.Bool("print-network-id"); printNetworkId {
		printNetworkIdCmd(opts)
	} else if chooseNetwork, _ := opts.Bool("choose_network"); chooseNetwork {
		chooseNetworkCmd(opts)
	} else if direct_, _ := opts.Bool("direct"); direct_ {
		cmdDirect(opts)
	}
}

func auth(opts docopt.Opts) {
	home, err := os.UserHomeDir()
	if err != nil {
		shmLogFatal(10, "could not determine home directory: %v", err)
	}
	urNetworkDir := filepath.Join(home, ".urnetwork")
	jwtPath := filepath.Join(urNetworkDir, "jwt")

	// ONE buffered reader for the whole command. A bufio.Reader reads a whole
	// chunk from the pipe, not just the one line it returns, so a second reader
	// created later sees only EOF - which is exactly how the auth code that
	// followed the overwrite answer on the same pipe was being lost.
	stdinReader := bufio.NewReader(os.Stdin)

	if _, err := os.Stat(jwtPath); !errors.Is(err, os.ErrNotExist) {
		// jwt exists
		if force, _ := opts.Bool("-f"); !force {
			fmt.Printf("%s exists. Overwrite? [yN]\n", jwtPath)

			confirm, _ := stdinReader.ReadString('\n')
			if strings.ToLower(strings.TrimSpace(confirm)) != "y" {
				return
			}

		}
	}

	apiUrl, err := resolveApiUrl(opts)
	if err != nil {
		fmt.Printf("network config error: %s\n", err)
		os.Exit(1)
	}

	maxMemory, err := parseMaxMemoryOption(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if 0 < maxMemory {
		connect.ResizeMessagePoolsPerClass(maxMemory / 8)
		debug.SetMemoryLimit(maxMemory)
	}

	event := connect.NewEventWithContext(context.Background())
	event.SetOnSignals(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM)

	ctx, cancel := context.WithCancel(event.Ctx())
	defer cancel()

	clientStrategy := newProviderPlatformStrategy(ctx, apiUrl)

	apiCtx, lookupFailed := connect.WithPlatformLookupReport(ctx)
	api := connect.NewBringYourApi(apiCtx, clientStrategy, apiUrl)

	var byJwt string
	if userAuth, err := opts.String("--user_auth"); err == nil {
		// user_auth and password

		password, err := userAuthPassword(opts, func() ([]byte, error) {
			return term.ReadPassword(int(syscall.Stdin))
		})
		if err != nil {
			shmLogFatal(14, "%v", err)
		}

		// fmt.Printf("userAuth='%s'; password='%s'\n", userAuth, password)

		loginCallback, loginChannel := connect.NewBlockingApiCallback[*connect.AuthLoginWithPasswordResult](ctx)

		loginArgs := &connect.AuthLoginWithPasswordArgs{
			UserAuth: userAuth,
			Password: password,
		}

		api.AuthLoginWithPassword(loginArgs, loginCallback)

		var loginResult connect.ApiCallbackResult[*connect.AuthLoginWithPasswordResult]
		select {
		case <-ctx.Done():
			tlog("[auth] exiting: signal received during login\n")
			os.Exit(0)
		case loginResult = <-loginChannel:
		}

		if loginResult.Error != nil {
			printAuthSteps(os.Stderr, loginResult.Error, lookupFailed())
			shmLogFatal(11, "authentication request failed: %v", loginResult.Error)
		}
		if loginResult.Result.Error != nil {
			shmLogFatal(12, "authentication failed: %s", loginResult.Result.Error.Message)
		}
		if loginResult.Result.VerificationRequired != nil {
			shmLogFatal(13, "verification required for %s — complete account setup via the app or web first", loginResult.Result.VerificationRequired.UserAuth)
		}

		byJwt = loginResult.Result.Network.ByJwt
	} else {
		// auth_code
		authCode, _ := opts.String("<auth_code>")
		if authCode == "" {
			fmt.Print("Enter auth code: ")
			authCodeBytes, err := term.ReadPassword(int(syscall.Stdin))
			if err != nil {
				// Not a terminal: the code arrived on a pipe or a redirect.
				// term.ReadPassword needs a TTY (it ioctls to suppress echo),
				// and the old code PANICKED here, so every scripted auth -
				// the OpenRC installer's prompt, `urnetwork auth <<<code`,
				// any provisioning automation - crashed instead of working.
				// Read one plain line instead; there is no echo to suppress
				// on a pipe anyway.
				line, readErr := stdinReader.ReadString('\n')
				if line == "" && readErr != nil {
					shmLogFatal(14, "could not read the auth code from stdin: %v", readErr)
				}
				authCodeBytes = []byte(line)
			}
			authCode = strings.TrimSpace(string(authCodeBytes))
			fmt.Printf("\n")
		}

		authCodeLogin := &connect.AuthCodeLoginArgs{
			AuthCode: authCode,
		}

		authCodeLoginCallback, authCodeLoginChannel := connect.NewBlockingApiCallback[*connect.AuthCodeLoginResult](ctx)

		api.AuthCodeLogin(authCodeLogin, authCodeLoginCallback)

		var authCodeLoginResult connect.ApiCallbackResult[*connect.AuthCodeLoginResult]
		select {
		case <-ctx.Done():
			tlog("[auth] exiting: signal received during auth-code login\n")
			os.Exit(0)
		case authCodeLoginResult = <-authCodeLoginChannel:
		}

		if authCodeLoginResult.Error != nil {
			printAuthSteps(os.Stderr, authCodeLoginResult.Error, lookupFailed())
			shmLogFatal(14, "authentication code request failed: %v", authCodeLoginResult.Error)
		}
		if authCodeLoginResult.Result.Error != nil {
			shmLogFatal(15, "authentication code rejected: %s — auth codes are single-use; if restarting, mount /root/.urnetwork as a persistent volume", authCodeLoginResult.Result.Error.Message)
		}

		byJwt = authCodeLoginResult.Result.ByJwt
	}

	if byJwt != "" {
		if err := os.MkdirAll(urNetworkDir, 0700); err != nil {
			shmLogFatal(16, "could not create %s: %v", urNetworkDir, err)
		}
		if err := atomicWriteFile(jwtPath, []byte(byJwt), 0600); err != nil {
			shmLogFatal(17, "could not write jwt to %s: %v", jwtPath, err)
		}
		fmt.Printf("Jwt written to %s\n", jwtPath)
	}
}

// metricBytesToMiB converts a runtime/metrics Value to MiB. Checks Kind before
// dispatching to avoid panics; logs a warning and returns 0 for unrecognised kinds
// so a wrong metric name surfaces in logs rather than silently reading 0.
func metricBytesToMiB(name string, v metrics.Value) uint64 {
	switch v.Kind() {
	case metrics.KindUint64:
		return v.Uint64() / 1024 / 1024
	case metrics.KindFloat64:
		return uint64(v.Float64()) / 1024 / 1024
	default:
		tlog("[health] warning: metric %q has unreadable kind %v — check metric name\n", name, v.Kind())
		return 0
	}
}

// trafficBytes holds per-proxy byte counters for one tick, used to compute deltas.
type trafficBytes struct {
	rx, tx uint64
}

// trafficVelocity tracks the previous tick's aggregate rates so a velocity
// alert compares like with like and prints the previous tick's real rate.
type trafficVelocity struct {
	rxRate, txRate float64
	lastLog        time.Time
}

const (
	velocityLogInterval = 5 * time.Minute
	// velocityMinDeltaBytes is the minimum change, in bytes over the current
	// tick, before the ratio justifies a line. This preserves the old floor
	// while allowing ticks with different elapsed times to be compared as rates.
	velocityMinDeltaBytes = 100 * 1024
)

// observe consumes one tick and returns a formatted velocity line, or "" when
// there is no dramatic rate change or the alert is throttled.
func (v *trafficVelocity) observe(now time.Time, elapsed float64, rxBytes, txBytes uint64) string {
	if elapsed < 1 {
		elapsed = 1
	}
	rxRate := float64(rxBytes) / elapsed
	txRate := float64(txBytes) / elapsed
	line := ""
	prevRate := v.rxRate + v.txRate
	currRate := rxRate + txRate
	if prevRate > 0 && currRate > 0 && now.Sub(v.lastLog) > velocityLogInterval {
		switch {
		case currRate > prevRate*3 && (currRate-prevRate)*elapsed > velocityMinDeltaBytes:
			line = fmt.Sprintf("📈 [traffic] velocity: %.1fx → rx=%s tx=%s (was rx=%s tx=%s)\n",
				currRate/prevRate, fmtRate(rxRate), fmtRate(txRate), fmtRate(v.rxRate), fmtRate(v.txRate))
		case prevRate > currRate*3 && (prevRate-currRate)*elapsed > velocityMinDeltaBytes:
			line = fmt.Sprintf("📈 [traffic] velocity: %.1fx → rx=%s tx=%s (was rx=%s tx=%s) — traffic dropping\n",
				currRate/prevRate, fmtRate(rxRate), fmtRate(txRate), fmtRate(v.rxRate), fmtRate(v.txRate))
		}
		if line != "" {
			v.lastLog = now
		}
	}
	v.rxRate, v.txRate = rxRate, txRate
	return line
}

// trafficPeak tracks the highest observed per-second rates for this session.
type trafficPeak struct {
	rx, tx float64
}

// observe updates the peak rates from one tick's byte deltas and elapsed time.
func (p *trafficPeak) observe(elapsed float64, rxBytes, txBytes uint64) {
	if elapsed < 1 {
		elapsed = 1
	}
	if r := float64(rxBytes) / elapsed; r > p.rx {
		p.rx = r
	}
	if r := float64(txBytes) / elapsed; r > p.tx {
		p.tx = r
	}
}

// fmtRate formats a bytes-per-second rate as a human-readable string.
func fmtRate(bytesPerSec float64) string {
	switch {
	case bytesPerSec >= 1e9:
		return fmt.Sprintf("%.1f GB/s", bytesPerSec/1e9)
	case bytesPerSec >= 1e6:
		return fmt.Sprintf("%.1f MB/s", bytesPerSec/1e6)
	case bytesPerSec >= 1e3:
		return fmt.Sprintf("%.1f KB/s", bytesPerSec/1e3)
	default:
		return fmt.Sprintf("%.0f B/s", bytesPerSec)
	}
}

// fmtBytes formats a byte count as a human-readable string using binary units
// (KiB/MiB/GiB). fmtRate stays decimal (KB/s).
func fmtBytes(b uint64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(b)/float64(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.0f KiB", float64(b)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// fleetBillableToday sums every proxy's billable bytes since midnight and
// returns the per-proxy values keyed like bw. A proxy that moved no bytes this
// tick still contributes its earlier total, so billable_today does not depend
// on whether the proxy happened to have I/O in this tick. A proxy seen for the
// first time is anchored at its current total (a restored counter is not
// today's traffic), and a backwards counter rebases the checkpoint.
func fleetBillableToday(bw map[string]*connect.ProxyBandwidth, checkpoint map[string]uint64) (total uint64, today map[string]uint64) {
	today = make(map[string]uint64, len(bw))
	for key, b := range bw {
		billableTotal := b.BillableRx.Load() + b.BillableTx.Load()
		cp, seen := checkpoint[key]
		if !seen || billableTotal < cp {
			cp = billableTotal
			checkpoint[key] = billableTotal
		}
		d := billableTotal - cp
		today[key] = d
		total += d
	}
	return total, today
}

// trafficEarning reports whether the [traffic] total line should say
// earning=yes: billable bytes moved on this tick and at least one client is
// connected, the same test the [profit] line uses.
func trafficEarning(billableDelta uint64, clients int64) bool {
	return billableDelta > 0 && clients > 0
}

// nextMidnight returns the next local midnight after t.
func nextMidnight(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, t.Location())
}

// runEarningWindows emits a per-minute [earn] line with rolling billable windows.
// Tracks cumulative billable across all proxies and reports per-minute deltas for
// the 1m, 5m, 15m, and 60m windows. Handles counter resets (proxy restart) by
// treating a backwards counter as a zero-delta tick. Silent when no proxies are
// registered (non-proxy mode).
// encryptionManagers is a thread-safe registry of the live per-proxy encryption
// session managers. Multiple providers (a native client plus each proxy's
// client) each own their own connect client -> encryption manager, so a single
// pointer was both a data race (written per provideWithProxy, read by the
// periodic [pqe] line) and dropped every manager but the last. The [pqe] line
// sums counts across every registered manager.
var encryptionManagers = struct {
	mu  sync.Mutex
	set []*connect.EncryptionSessionManager
}{}

func registerEncryptionManager(m *connect.EncryptionSessionManager) {
	if m == nil {
		return
	}
	encryptionManagers.mu.Lock()
	defer encryptionManagers.mu.Unlock()
	encryptionManagers.set = append(encryptionManagers.set, m)
}

func unregisterEncryptionManager(m *connect.EncryptionSessionManager) {
	if m == nil {
		return
	}
	encryptionManagers.mu.Lock()
	defer encryptionManagers.mu.Unlock()
	for i, x := range encryptionManagers.set {
		if x == m {
			// Preserve this manager's lifetime counts before dropping it, or
			// the exported _total series would decrease on every proxy exit.
			retirePQE(m.PQECounts())
			encryptionManagers.set = append(encryptionManagers.set[:i], encryptionManagers.set[i+1:]...)
			return
		}
	}
}

// pqeRetired accumulates the lifetime counts of encryption managers that have
// unregistered. Each proxy owns its manager, and unregistering on exit would
// otherwise drop that proxy's history, so a _total would go backwards and
// rate() would read the drop as a counter reset. Only monotonic values are
// carried over: the windowed (hour/day/week) and active counts describe live
// sessions and must not be summed from retired managers.
var pqeRetired = struct {
	mu     sync.Mutex
	counts connect.PQECounts
	curves map[string]int64
}{curves: map[string]int64{}}

// retirePQE folds a departing manager's lifetime counts into pqeRetired.
// Caller holds encryptionManagers.mu, which keeps the retirement ordered
// against pqeTotalCounts's snapshot (same lock order there).
func retirePQE(c connect.PQECounts) {
	pqeRetired.mu.Lock()
	defer pqeRetired.mu.Unlock()
	pqeRetired.counts.PQELifetime += c.PQELifetime
	pqeRetired.counts.ClasLifetime += c.ClasLifetime
	pqeRetired.counts.TLSOnlyLifetime += c.TLSOnlyLifetime
	pqeRetired.counts.Attempts += c.Attempts
	pqeRetired.counts.Established += c.Established
	pqeRetired.counts.TLSFailed += c.TLSFailed
	pqeRetired.counts.Verified += c.Verified
	pqeRetired.counts.IdentityFailed += c.IdentityFailed
	for _, cc := range c.Curves {
		pqeRetired.curves[cc.Curve] += cc.Count
	}
}

// pqeTotalCounts sums PQECounts across all live encryption managers.
func pqeTotalCounts() connect.PQECounts {
	var total connect.PQECounts
	curveTotals := map[string]int64{}
	encryptionManagers.mu.Lock()
	// Read the retired totals under the registry lock so a concurrent
	// unregister cannot be counted twice (once in the snapshot, once here).
	pqeRetired.mu.Lock()
	total.PQELifetime = pqeRetired.counts.PQELifetime
	total.ClasLifetime = pqeRetired.counts.ClasLifetime
	total.TLSOnlyLifetime = pqeRetired.counts.TLSOnlyLifetime
	total.Attempts = pqeRetired.counts.Attempts
	total.Established = pqeRetired.counts.Established
	total.TLSFailed = pqeRetired.counts.TLSFailed
	total.Verified = pqeRetired.counts.Verified
	total.IdentityFailed = pqeRetired.counts.IdentityFailed
	for name, count := range pqeRetired.curves {
		curveTotals[name] = count
	}
	pqeRetired.mu.Unlock()
	// Live counts are collected while the registry lock is held: an unregister
	// after the unlock would add a snapshotted manager's counts to pqeRetired
	// and the loop would add them again.
	for _, m := range encryptionManagers.set {
		c := m.PQECounts()
		total.ActivePQE += c.ActivePQE
		total.ActiveClas += c.ActiveClas
		total.ActiveTLSOnly += c.ActiveTLSOnly
		total.PQEHour += c.PQEHour
		total.PQEDay += c.PQEDay
		total.PQEWeek += c.PQEWeek
		total.PQELifetime += c.PQELifetime
		total.ClasHour += c.ClasHour
		total.ClasDay += c.ClasDay
		total.ClasWeek += c.ClasWeek
		total.ClasLifetime += c.ClasLifetime
		total.TLSOnlyLifetime += c.TLSOnlyLifetime
		total.Attempts += c.Attempts
		total.Established += c.Established
		total.TLSFailed += c.TLSFailed
		total.Verified += c.Verified
		total.IdentityFailed += c.IdentityFailed
		for _, cc := range c.Curves {
			curveTotals[cc.Curve] += cc.Count
		}
	}
	encryptionManagers.mu.Unlock()
	if 0 < len(curveTotals) {
		total.Curves = make([]connect.CurveCount, 0, len(curveTotals))
		for name, count := range curveTotals {
			total.Curves = append(total.Curves, connect.CurveCount{Curve: name, Count: count})
		}
		sort.Slice(total.Curves, func(i, j int) bool {
			if total.Curves[i].Count != total.Curves[j].Count {
				return total.Curves[i].Count > total.Curves[j].Count
			}
			return total.Curves[i].Curve < total.Curves[j].Curve
		})
	}
	return total
}

// lifetimeStore persists all-time operator metrics across restarts
// (~/.urnetwork/lifetime_metrics.json). Collectors feed it guarded deltas;
// flushes are throttled internally.
var lifetimeStore = loadLifetimeMetrics(lifetimeMetricsPath())

// uDelta returns cur-prev guarding against counter resets (a reading below
// the previous sample means the source restarted; contribute 0, never wrap).
func uDelta(cur uint64, prev *uint64) uint64 {
	var d uint64
	if cur >= *prev {
		d = cur - *prev
	}
	*prev = cur
	return d
}

// u64At returns a pointer to a stable uint64 slot for key, creating the
// entry if absent. Map values are not addressable in Go, so the slot is
// held via *uint64 indirection.
func u64At(m map[string]*uint64, key string) *uint64 {
	if p, ok := m[key]; ok {
		return p
	}
	v := uint64(0)
	m[key] = &v
	return &v
}

// iDelta is uDelta's counterpart for signed counters (contract totals are
// int64 atomics): negative or decreasing readings contribute zero.
func iDelta(cur int64, prev *int64) uint64 {
	var d int64
	if cur >= *prev {
		d = cur - *prev
	}
	*prev = cur
	if d < 0 {
		return 0
	}
	return uint64(d)
}

// runLifetimeCollector samples the existing exported counters periodically,
// converts them to deltas, and feeds the persistent store. Read-only over the
// network stack: nothing here can affect the hot path.
var (
	proxyWorkerWG           sync.WaitGroup
	lifetimeCollectorMu     sync.Mutex
	lifetimeCollectorDone   chan struct{}
	lifetimeCollectorCancel context.CancelFunc
)

func waitForLifetimeCollector(timeout time.Duration) bool {
	lifetimeCollectorMu.Lock()
	cancel := lifetimeCollectorCancel
	done := lifetimeCollectorDone
	lifetimeCollectorMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func waitForProxyWorkers(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		proxyWorkerWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// flushLifetimeAndClientsOnExit stops and waits (bounded) for the lifetime
// collector, takes the process-local proxy byte deltas retired during shutdown
// and the clients found since the collector's last sample, and flushes the
// store to disk.
func flushLifetimeAndClientsOnExit(waitTimeout time.Duration) {
	collectorStopped := waitForLifetimeCollector(waitTimeout)
	if !collectorStopped {
		tlog("[metrics] lifetime collector did not stop within %s before exit\n", waitTimeout)
	}
	proxyWorkersStopped := true
	if isHotSwapDraining.Load() {
		proxyWorkersStopped = waitForProxyWorkers(2 * time.Second)
		if !proxyWorkersStopped {
			tlog("[metrics] proxy workers did not stop within 2s before final bandwidth sample\n")
		}
	}
	// Stop observations after the worker wait so the last count includes them.
	connect.SetNATClientObserver(nil)
	if lifetimeStore != nil {
		found := foundClients()
		deadline := time.Now().Add(waitTimeout)
		sampled := false
		for time.Until(deadline) > 0 {
			if lifetimeStore.trafficMu.TryLock() {
				// Read the TLS-only counter under the collector's lock, then
				// apply it under the store mutex with the shared baseline.
				pq := pqeTotalCounts()
				if lifetimeStore.mu.TryLock() {
					billable, moved := connect.TakeProxyBandwidthDeltas()
					lifetimeStore.BillableBytes += billable
					lifetimeStore.MovedBytes += moved
					if billable != 0 || moved != 0 {
						lifetimeStore.dirty = true
					}
					lifetimeStore.countClientsLocked(found)
					if delta := uDelta(uint64(pq.TLSOnlyLifetime), &lifetimeStore.tlsOnlyBaseline); delta != 0 {
						lifetimeStore.TLSOnlyPeers += delta
						lifetimeStore.dirty = true
					}
					lifetimeStore.mu.Unlock()
					sampled = true
				}
				lifetimeStore.trafficMu.Unlock()
			}
			if sampled {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if !sampled {
			// The collector still holds trafficMu, so a sample or a reset is in
			// flight. Waiting it out past the deadline would drop the final
			// process-local bytes entirely, so take them under the store mutex
			// alone: the deltas are consumed once either way, and the only cost
			// is that a reset racing this sample could attribute them to the era
			// that just ended. The TLS-only counter is left for the collector
			// here, since its baseline is guarded by trafficMu.
			retry := time.Now().Add(waitTimeout)
			for time.Until(retry) > 0 {
				if lifetimeStore.mu.TryLock() {
					billable, moved := connect.TakeProxyBandwidthDeltas()
					lifetimeStore.BillableBytes += billable
					lifetimeStore.MovedBytes += moved
					if billable != 0 || moved != 0 {
						lifetimeStore.dirty = true
					}
					lifetimeStore.countClientsLocked(found)
					lifetimeStore.mu.Unlock()
					sampled = true
					break
				}
				time.Sleep(time.Millisecond)
			}
		}
		if !sampled {
			tlog("[metrics] skipped final bandwidth sample: store is busy\n")
		}
		// The sample loop can consume the whole deadline when the collector holds
		// the store, so the flush gets its own bound rather than a negative one.
		flushWait := time.Until(deadline)
		if flushWait <= 0 {
			flushWait = waitTimeout
		}
		if !lifetimeStore.FlushTimeout(flushWait) {
			tlog("[metrics] lifetime store did not flush within %s before exit\n", waitTimeout)
		}
	}
}

func startLifetimeCollector(ctx context.Context) {
	colCtx, colCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	lifetimeCollectorMu.Lock()
	lifetimeCollectorDone = done
	lifetimeCollectorCancel = colCancel
	lifetimeCollectorMu.Unlock()
	go connect.HandleError(func() {
		defer colCancel()
		runLifetimeCollectorWithDone(colCtx, nil, nil, nil, done)
	})
}

func runLifetimeCollector(ctx context.Context) {
	runLifetimeCollectorWithClock(ctx, nil, nil)
}

func runLifetimeCollectorWithClock(ctx context.Context, ticks <-chan time.Time, nowFn func() time.Time) {
	colCtx, colCancel := context.WithCancel(ctx)
	defer colCancel()
	done := make(chan struct{})
	lifetimeCollectorMu.Lock()
	lifetimeCollectorDone = done
	lifetimeCollectorCancel = colCancel
	lifetimeCollectorMu.Unlock()
	runLifetimeCollectorWithDone(colCtx, ticks, nil, nowFn, done)
}

// lifetimeEpochSyncInterval bounds how long this process can miss a traffic
// reset made by another one. Untaken traffic cannot be split at the reset,
// so it is attributed to the new epoch.
const lifetimeEpochSyncInterval = time.Second

func runLifetimeCollectorWithDone(ctx context.Context, ticks, syncTicks <-chan time.Time, nowFn func() time.Time, done chan struct{}) {
	defer close(done)
	if nowFn == nil {
		nowFn = time.Now
	}
	var prevPQE, prevClas uint64
	var prevUp, prevDeny int64
	prevRxPerProxy := map[string]uint64{}
	prevTxPerProxy := map[string]uint64{}
	var prevTime time.Time
	var lifetimeLog lifetimeLogState
	lifetimeLog.trafficSince, lifetimeLog.trafficApprox, lifetimeLog.epoch = lifetimeStore.trafficLogState()

	// A reset holds trafficMu while it persists and consumes any untaken
	// process-local proxy deltas. The collector holds the same lock across
	// sampling and adding deltas, so no sample taken before the reset can be
	// applied afterwards.
	lifetimeStore.trafficMu.Lock()
	lifetimeStore.resetTrafficBaseline = func() {
		_, _ = connect.TakeProxyBandwidthDeltas()
	}
	lifetimeStore.trafficMu.Unlock()
	defer func() {
		lifetimeStore.trafficMu.Lock()
		lifetimeStore.resetTrafficBaseline = nil
		lifetimeStore.trafficMu.Unlock()
	}()

	var ticker *time.Ticker
	if ticks == nil {
		ticker = time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		ticks = ticker.C
		syncTicker := time.NewTicker(lifetimeEpochSyncInterval)
		defer syncTicker.Stop()
		syncTicks = syncTicker.C
	}
	// Sampling runs every 10s, but the operator-facing [lifetime] and [relay]
	// lines keep the one-minute cadence they had before the sampling got
	// faster: six copies a minute is noise, not monitoring.
	const logEvery = time.Minute
	var lastLifetimeLog, lastRelayLog time.Time
	var relayRx, relayTx uint64
	for {
		stopping := false
		select {
		case <-ctx.Done():
			stopping = true
		case <-ticks:
		case <-syncTicks:
			lifetimeStore.trafficMu.Lock()
			lifetimeStore.syncTrafficEpoch()
			lifetimeStore.trafficMu.Unlock()
			continue
		}

		now := nowFn()
		lifetimeStore.trafficMu.Lock()
		lifetimeStore.syncTrafficEpoch()
		pq := pqeTotalCounts()
		up, deny := globalContractMetrics.totals()
		billableSum, movedSum := connect.TakeProxyBandwidthDeltas()
		lifetimeStore.Add(
			uDelta(uint64(pq.PQELifetime), &prevPQE),
			uDelta(uint64(pq.ClasLifetime), &prevClas),
			iDelta(up, &prevUp),
			iDelta(deny, &prevDeny),
			0, 0, // recovered/lost are fed by the health-heartbeat owner
			billableSum,
		)
		lifetimeStore.AddMoved(movedSum)
		lifetimeStore.AddTLSOnly(uDelta(uint64(pq.TLSOnlyLifetime), &lifetimeStore.tlsOnlyBaseline))
		lifetimeStore.CountClients(foundClients())
		lifetimeStore.trafficMu.Unlock()
		if stopping {
			lifetimeStore.Flush()
			return
		}
		lifetimeStore.MaybeFlush(now)

		_, _, _, bw, _ := connect.ProxyHealthSnapshot()
		clients, serving := proxyClientsAndServing(bw)

		// All-time rollup line (only once something changed since the last
		// printed line, and at most once a minute).
		rollup, lifeSince, lifeApprox, trafficSince, trafficApprox, trafficEpoch := lifetimeStore.RollupSnapshot()
		a1, a2, a3, a4, a5, a6, a7 := rollup[0], rollup[1], rollup[2], rollup[3], rollup[4], rollup[5], rollup[6]
		tlsOnly := lifetimeStore.TLSOnlyTotal()
		current := lifetimeLogState{tlsOnly: tlsOnly, counters: [7]uint64{a1, a2, a3, a4, a5, a6, a7}, trafficSince: trafficSince, trafficApprox: trafficApprox, epoch: trafficEpoch}
		if current.shouldLog(lifetimeLog, now.Sub(lastLifetimeLog) >= logEvery) {
			tlog("♾️ [lifetime] all-time (%s): post-quantum=%d classical=%d tls-only=%d contracts_acquired=%d denied=%d proxies_recovered=%d lost=%d billable_total=%s (%s)\n",
				sinceLabel(lifeSince, lifeApprox),
				a1, a2, tlsOnly, a3, a4, a5, a6, fmtBytes(a7), sinceLabel(trafficSince, trafficApprox))
			lifetimeLog = current
			lastLifetimeLog = now
		}

		// Transit visibility: traffic forwarded THROUGH this node to other
		// peers (as opposed to 🔐 [pqe] which counts tunnels terminating HERE).
		if clients > 0 && !prevTime.IsZero() {
			elapsed := now.Sub(prevTime).Seconds()
			if elapsed < 1 {
				elapsed = 1
			}
			// Per-proxy reset guards on the rate sums:
			// an aggregate-only guard lets a churned proxy's return dump
			// its whole counter into one tick's rate.
			curRxByKey := make(map[string]uint64, len(bw))
			curTxByKey := make(map[string]uint64, len(bw))
			for key, b := range bw {
				curRxByKey[key] = b.TotalRx.Load()
				curTxByKey[key] = b.TotalTx.Load()
			}
			// Per-key deltas with first sight skipped, so a proxy that appears
			// carrying its persisted totals does not enter this rate.
			rxDelta := addProxyDeltas(prevRxPerProxy, curRxByKey)
			txDelta := addProxyDeltas(prevTxPerProxy, curTxByKey)
			// Accumulate across the faster sampling so the printed rate still
			// covers a whole minute, as it did on the one-minute tick.
			relayRx += rxDelta
			relayTx += txDelta
			if lastRelayLog.IsZero() || now.Sub(lastRelayLog) >= logEvery {
				window := now.Sub(lastRelayLog).Seconds()
				if lastRelayLog.IsZero() || window < 1 {
					window = elapsed
				}
				tlog("🛰️ [relay] as-hop: %d clients via %d proxies — %s in, %s out\n",
					clients, serving,
					fmtRate(float64(relayRx)/window),
					fmtRate(float64(relayTx)/window))
				lastRelayLog = now
				relayRx, relayTx = 0, 0
			}
		} else {
			relayRx, relayTx = 0, 0
			lastRelayLog = time.Time{}
			// Idle tick: re-anchor per-proxy rate baselines so bytes moved
			// during the idle window are not smeared into the next active
			// tick's rate display.
			for key, b := range bw {
				prevRxPerProxy[key] = b.TotalRx.Load()
				prevTxPerProxy[key] = b.TotalTx.Load()
			}
		}
		prevTime = now
	}
}

func runEarningWindows(ctx context.Context) {
	const maxSamples = 60
	deltas := make([]uint64, 0, maxSamples)
	prevCumByKey := map[string]uint64{}
	var prevSet bool
	var prevEarnActive bool

	ticker := time.NewTicker(earnCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		c := pqeTotalCounts()
		if c.ActivePQE != 0 || c.ActiveClas != 0 || c.PQEHour != 0 || c.PQEDay != 0 ||
			c.PQEWeek != 0 || c.PQELifetime != 0 || c.ClasHour != 0 || c.ClasDay != 0 ||
			c.ClasWeek != 0 || c.ClasLifetime != 0 ||
			c.Attempts != 0 || c.Established != 0 || c.Verified != 0 || c.IdentityFailed != 0 ||
			0 < len(c.Curves) {
			// "direct-e2e": per-peer TLS tunnels THIS node terminates. Client
			// traffic merely forwarded through us (transit hops) never opens
			// such a session here — those appear on 🛰️ [relay] / 📈 [traffic].
			tlog("🔐 [pqe] direct-e2e tunnels terminated: live pqe=%d classical=%d | since-start (%s): pqe=%d classical=%d | 1h: pqe=%d classical=%d | 24h: pqe=%d classical=%d | 7d: pqe=%d classical=%d\n",
				c.ActivePQE, c.ActiveClas,
				clockLabel(provideStartTime),
				c.PQELifetime, c.ClasLifetime,
				c.PQEHour, c.ClasHour, c.PQEDay, c.ClasDay, c.PQEWeek, c.ClasWeek)
			// The stage/curve line explains a zero classical count: attempts
			// minus tls_ok is failed handshakes, and the curve histogram shows
			// which key-exchange group peers actually negotiated. attempts and
			// tls_ok are per handshake (rekeys count again); verified is per
			// session.
			curves := make([]string, 0, len(c.Curves))
			for _, cc := range c.Curves {
				curves = append(curves, fmt.Sprintf("%s=%d", cc.Curve, cc.Count))
			}
			tlog("🔐 [pqe] handshake stages: attempts=%d tls_ok=%d verified=%d identity_failed=%d | curves: %s\n",
				c.Attempts, c.Established, c.Verified, c.IdentityFailed,
				strings.Join(curves, " "))
			allPQE, allClas, _, _, _, _, _ := lifetimeStore.Snapshot()
			allSince, allApprox := lifetimeStore.Started()
			tlog("🔐 [pqe] all-time (%s): pqe=%d classical=%d\n", sinceLabel(allSince, allApprox), allPQE, allClas)
		}

		if connect.ProxyHealthCount() == 0 {
			prevSet = false
			for k := range prevCumByKey {
				delete(prevCumByKey, k)
			}
			// No live proxies: clear the per-address earn tracker too, so
			// an address that re-appears later cannot inherit stale
			// "earning" state that would wrongly suppress its first paid
			// probe (an empty snapshot prunes every address).
			globalPerProxyEarnTracker.Update(nil)
			continue
		}

		_, _, _, bw, _ := connect.ProxyHealthSnapshot()

		// Feed the per-proxy earn tracker so the paid grader's earn-skip and
		// proxy audit's park decisions see the same liveness signal the
		// [earn] log reports in aggregate, keyed by proxy IDENTITY
		// (ProxySettings.Key()) — both consumers look up by identity key,
		// and a tracker keyed by bare address would read every credentialed
		// proxy at a shared gateway as never-earning (delta-based, never
		// cumulative).
		globalPerProxyEarnTracker.Update(connect.ProxyBandwidthSnapshotByKey())

		// Fold the same counters into the persistent earnings history, but
		// keyed by proxy IDENTITY (ProxySettings.Key()), never by bare
		// address: two accounts sharing one gateway address are different
		// identities and must not collide in — or be re-migrated out of —
		// the identity-keyed store. Crediting the bare address would
		// recreate legacy keys that adoptLegacy then re-adopts, clobbering
		// the identity entry's accumulated score on every reload.
		// Unlike the liveness tracker above, this one never prunes an
		// address that leaves the snapshot: an offline proxy still has an
		// earnings record, and that record is the whole point of the store.
		globalProxyEarningsStore.Observe(connect.ProxyBandwidthSnapshotByKey(), time.Now())
		globalProxyEarningsStore.MaybeSave(time.Now())

		curByKey := make(map[string]uint64, len(bw))
		for key, p := range bw {
			curByKey[key] = p.BillableRx.Load() + p.BillableTx.Load()
		}

		if prevSet {
			// Per key, first sight skipped: a seeded proxy must not dump its
			// persisted total into the one-minute window.
			deltas = append(deltas, addProxyDeltas(prevCumByKey, curByKey))
			if len(deltas) > maxSamples {
				deltas = deltas[len(deltas)-maxSamples:]
			}

			billable1m := sumLastN(deltas, 1)
			billable5m := sumLastN(deltas, 5)
			billable15m := sumLastN(deltas, 15)
			billable60m := sumLastN(deltas, 60)

			active := "no"
			if billable1m > 0 {
				active = "yes"
			}

			nowActive := billable1m > 0
			if nowActive != prevEarnActive || nowActive {
				tlog("💰 [earn] billable_1m=%s billable_5m=%s billable_15m=%s billable_60m=%s active=%s\n",
					fmtBytes(billable1m), fmtBytes(billable5m), fmtBytes(billable15m), fmtBytes(billable60m), active)
				prevEarnActive = nowActive
			}
		} else {
			for key, v := range curByKey {
				prevCumByKey[key] = v
			}
		}
		prevSet = true
	}
}

// sumLastN sums the last n entries from a slice of uint64. If fewer than n
// entries exist, sums all available (partial window).
func sumLastN(deltas []uint64, n int) uint64 {
	if len(deltas) < n {
		n = len(deltas)
	}
	var total uint64
	for _, d := range deltas[len(deltas)-n:] {
		total += d
	}
	return total
}

// earningReason returns a short, greppable token for the [profit] line's
// reason= field explaining why billable traffic is or isn't moving, so an
// operator can distinguish "no demand" from "no proxies" from "still warming
// up" without cross-referencing other lines. Returns "-" while earning. The
// checks are ordered most-fundamental first: a healthy earning provider needs
// a live transport, matched clients, and bytes actually moving.
func earningReason(earning bool, proxiesUp int, clients int64, warmup bool, directUp bool) string {
	return earningReasonHeld(earning, proxiesUp, clients, warmup, directUp, 0)
}

// earningReasonHeld is earningReason that also knows how many slots wait on a
// platform client limit hold. With nothing up and slots held the reason is
// "held", so the operator does not read a platform hold as a proxy outage.
func earningReasonHeld(earning bool, proxiesUp int, clients int64, warmup bool, directUp bool, held int) string {
	switch {
	case earning:
		return "-"
	case warmup:
		return "warmup"
	case proxiesUp == 0 && !directUp && held > 0:
		return "held"
	case proxiesUp == 0 && !directUp:
		return "no_proxies"
	case clients == 0:
		return "idle"
	default:
		return "no_traffic"
	}
}

// profitTransportCounts keeps native transport traffic separate from proxy counts.
func profitTransportCounts(proxiesUp int, bw map[string]*connect.ProxyBandwidth, health map[string]connect.ProxyHealthStatus) (billable uint64, clients int64, serving, proxiesOnly int, directUp bool) {
	// directUp tracks the native [direct] identity separately. It is a
	// real transport that earns, but it is NOT a proxy: counting it in
	// proxies_up made a direct-only box read as "1 proxy up, earning",
	// which is the number an operator (or an alert keyed on proxies_up)
	// would take at face value. Report true proxies only, and say which
	// mode the node is in via mode=.
	directUp = health[directProxyKey].Health == "up"
	for addr, p := range bw {
		billable += p.BillableRx.Load() + p.BillableTx.Load()
		pc := p.Clients.Load()
		clients += pc
		if isDirectAddr(addr) {
			continue
		}
		if pc > 0 {
			serving++
		}
	}
	// proxiesUp counted the direct identity too; subtract it so the field
	// means "proxies actually running".
	proxiesOnly = proxiesUp
	if directUp && proxiesOnly > 0 {
		proxiesOnly--
	}

	return
}

// proxyClientsAndServing counts client sessions across every transport and how
// many real proxies carry at least one. The native [direct] slot is not a
// proxy: its clients count in clients but not in serving (matching the
// [profit] line).
func proxyClientsAndServing(bw map[string]*connect.ProxyBandwidth) (clients int64, serving int) {
	for key, b := range bw {
		if c := b.Clients.Load(); c > 0 {
			clients += c
			if !isDirectAddr(key) {
				serving++
			}
		}
	}
	return
}

// hasRealProxy reports whether any non-direct proxy identity is registered.
func hasRealProxy(health map[string]connect.ProxyHealthStatus) bool {
	for key := range health {
		if !isDirectAddr(key) {
			return true
		}
	}
	return false
}

// proxyHealthDisplay converts a raw health heartbeat report into proxy-only
// counts for [health][proxies], [earn] and the Verdict. The native [direct]
// slot is not a proxy: it is excluded from every proxy count and from serving
// (matching profitTransportCounts), while its client sessions still count in
// clients. It also remembers the event totals of the previous heartbeat, so the
// "Last ..." line covers only what happened since then.
type proxyHealthDisplay struct {
	prevConnections    int
	prevDisconnections int
}

// events returns the connections and disconnections since the previous call.
func (d *proxyHealthDisplay) events(connections, disconnections int) (newConnections, newDisconnections int) {
	newConnections, newDisconnections = connections-d.prevConnections, disconnections-d.prevDisconnections
	d.prevConnections, d.prevDisconnections = connections, disconnections
	return
}

type proxyHealthDisplayCounts struct {
	up, dead, degraded, held int
	connecting, parked       int
	loginFailing             int
	serving                  int
	clients                  int64
}

func proxyDisplayCounts(report connect.ProxyHealthReport, health map[string]connect.ProxyHealthStatus) proxyHealthDisplayCounts {
	// health was read after the report, so only the report says whether its up
	// count holds direct
	_, clients, serving, _, _ := profitTransportCounts(report.Up, report.Bandwidth, health)
	up := report.Up
	if report.DirectUp {
		up--
	}
	c := proxyHealthDisplayCounts{up: up, serving: serving, clients: clients}
	for _, entry := range report.Dead {
		if !isDirectAddr(entry) {
			c.dead++
		}
	}
	for _, entry := range report.Degraded {
		if !isDirectAddr(entry) {
			c.degraded++
		}
	}
	for _, held := range report.Held {
		if !isDirectAddr(held.Entry) {
			c.held++
		}
	}
	c.loginFailing = len(withoutDirectEntries(report.LoginFailing))
	c.connecting = len(withoutDirectEntries(report.Connecting)) - c.loginFailing
	c.parked = len(withoutDirectEntries(report.Parked))
	return c
}

// withoutDirectEntries drops the native [direct] slot from a formatted proxy
// list so the dead/degraded detail lines match the proxy-only counts.
func withoutDirectEntries(entries []string) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !isDirectAddr(entry) {
			out = append(out, entry)
		}
	}
	return out
}

// withoutDirectHeld drops the native [direct] slot from a held-proxy list.
func withoutDirectHeld(held []connect.HeldProxy) []connect.HeldProxy {
	out := make([]connect.HeldProxy, 0, len(held))
	for _, h := range held {
		if !isDirectAddr(h.Entry) {
			out = append(out, h)
		}
	}
	return out
}

// profitContractFields formats the contracts=/denied=/avg_util= group of the
// [profit] line. With no acquired contracts the mean utilization is undefined
// (denials only), so it prints n/a instead of a false 0%.
func profitContractFields(acquired, denied, utilSum uint64) string {
	if acquired+denied == 0 {
		return ""
	}
	if acquired == 0 {
		return fmt.Sprintf(" contracts=%d denied=%d avg_util=n/a", acquired, denied)
	}
	return fmt.Sprintf(" contracts=%d denied=%d avg_util=%d%%", acquired, denied, utilSum/acquired)
}

// profitIdleLogInterval caps how often a non-earning [profit] line is
// printed, so quiet periods (warmup, no assigned clients) don't flood the
// log at the 15s tick rate.
const profitIdleLogInterval = 5 * time.Minute

// runProfitHeartbeat logs a [profit] line focused on whether billable traffic
// is moving right now, distinct from runEarningWindows' longer rolling
// trend. It ticks every 15s but only prints every tick while earning=yes;
// once earning drops to no it prints immediately (so the exact stop time is
// visible) and then throttles to profitIdleLogInterval until traffic resumes.
func runProfitHeartbeat(ctx context.Context) {
	const interval = 15 * time.Second

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	prevBillableByKey := map[string]uint64{}
	var prevSet bool
	prevTickTime := time.Now()
	var lastLogTime time.Time
	wasEarning := false
	var prevClients int64

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		if connect.ProxyHealthCount() == 0 {
			prevSet = false
			for k := range prevBillableByKey {
				delete(prevBillableByKey, k)
			}
			continue
		}

		pool := connect.ProxyPoolSnapshotExcluding(nil)
		proxiesUp, bw, connecting := pool.Up, pool.Bandwidth, pool.Connecting

		_, clients, serving, _, _ := profitTransportCounts(proxiesUp, bw, nil)
		proxiesOnly, directUp := poolProxiesUp(pool)

		curBillableByKey := make(map[string]uint64, len(bw))
		for key, p := range bw {
			curBillableByKey[key] = p.BillableRx.Load() + p.BillableTx.Load()
		}

		now := time.Now()
		if !prevSet {
			for key, v := range curBillableByKey {
				prevBillableByKey[key] = v
			}
			prevTickTime = now
			prevSet = true
			continue
		}

		elapsed := now.Sub(prevTickTime).Seconds()
		if elapsed < 1 {
			elapsed = 1
		}
		// Per-key deltas: a proxy that appears mid-run can carry the totals
		// persisted for its identity, and folding that into the aggregate
		// would read as one tick at the lifetime rate.
		delta := addProxyDeltas(prevBillableByKey, curBillableByKey)
		prevTickTime = now

		earning := delta > 0 && clients > 0
		justStopped := wasEarning && !earning

		// Traffic start/stop markers (✈️/🛬 on clients transition)
		if prevClients == 0 && clients > 0 {
			tlog("✈️ [traffic] started (clients=%d)\n", clients)
		} else if prevClients > 0 && clients == 0 {
			tlog("🛬 [traffic] stopped (was=%d clients)\n", prevClients)
		}
		prevClients = clients

		wasEarning = earning

		if earning || justStopped || lastLogTime.IsZero() || now.Sub(lastLogTime) >= profitIdleLogInterval {
			status := "no"
			if earning {
				status = "yes"
			}
			idle := proxiesOnly - serving
			if idle < 0 {
				idle = 0
			}
			// Still actively connecting a meaningful batch == warmup, so a
			// quiet provider mid-ramp reports reason=warmup rather than a
			// false "idle"/"no_traffic". Mirrors paceMonitor's done threshold.
			warmup := len(connecting) >= 5
			reason := earningReasonHeld(earning, proxiesOnly, clients, warmup, directUp, countHeldHealth(connect.ProxyHealthByKey()))
			mode := earningMode(directUp, proxiesOnly)
			modeNote := profitModeNote(mode, proxiesOnly)
			profitEmoji := ""
			if status == "yes" {
				profitEmoji = "💰 "
			}
			acquired, denied, utilSum := connect.ContractMetricsSnapshot()
			contractFields := profitContractFields(acquired, denied, utilSum)
			// mode= is the stable, greppable field (direct|proxies|mixed|none);
			// modeNote is a human tail that only appears when there is
			// something non-obvious to say, so a healthy earning pool stays a
			// clean one-line record.
			tlog("%s[profit] earning=%s reason=%s mode=%s clients=%d rate=%s proxies_up=%d serving=%d idle=%d%s%s\n",
				profitEmoji, status, reason, mode, clients, fmtRate(float64(delta)/elapsed), proxiesOnly, serving, idle, contractFields, modeNote)
			lastLogTime = now
		}
	}
}

// runBillableRateWriter writes the aggregate billable traffic rate (bytes/sec)
// to ~/.urnetwork/billable_rate every 10 seconds. Used by urnet-tools
// idle-update to detect traffic lulls before applying updates.
func runBillableRateWriter(ctx context.Context) {
	const interval = 10 * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	prevBillable := make(map[string]uint64)
	prevTickTime := time.Now()

	tlog("[billable_rate] writer started (interval=%s)\n", interval)

	for {
		select {
		case <-ctx.Done():
			tlog("[billable_rate] writer stopped (shutdown)\n")
			return
		case <-ticker.C:
		}

		if connect.ProxyHealthCount() == 0 {
			for k := range prevBillable {
				delete(prevBillable, k)
			}
			writeRate(0)
			continue
		}

		_, _, _, bw, _ := connect.ProxyHealthSnapshot()
		if len(bw) == 0 {
			for k := range prevBillable {
				delete(prevBillable, k)
			}
			writeRate(0)
			continue
		}

		var totalDelta uint64
		for key, p := range bw {
			cur := p.BillableRx.Load() + p.BillableTx.Load()
			if prev, ok := prevBillable[key]; ok {
				if cur >= prev {
					totalDelta += cur - prev
				}
			}
			prevBillable[key] = cur
		}
		for k := range prevBillable {
			if _, ok := bw[k]; !ok {
				delete(prevBillable, k)
			}
		}

		now := time.Now()
		elapsed := now.Sub(prevTickTime).Seconds()
		if elapsed < 1 {
			elapsed = 1
		}
		prevTickTime = now

		rate := uint64(float64(totalDelta) / elapsed)
		writeRate(rate)
	}
}

func writeRate(rate uint64) {
	dir, ok := proxyHealthDir()
	if !ok {
		return
	}
	path := filepath.Join(dir, "billable_rate")
	tmp := path + ".tmp"
	content := strconv.FormatUint(rate, 10) + "\n"
	if err := os.WriteFile(tmp, []byte(content), 0644); err != nil {
		tlog("[billable_rate] warn: failed to write billable rate file (~/.urnetwork/health/billable_rate): %v\n", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		tlog("[billable_rate] warn: failed to finalize billable rate file (rename tmp -> billable_rate): %v\n", err)
	}
}

// runHealthHeartbeat logs a [health] line at a regular interval with runtime
// memory stats and uptime. Interval is configurable via URNETWORK_HEALTH_INTERVAL
// (e.g. "10m", "1h"); defaults to 5 minutes. Minimum 1 minute.
func runHealthHeartbeat(ctx context.Context, startTime time.Time, profile string) {
	interval := 5 * time.Minute
	if s := os.Getenv("URNETWORK_HEALTH_INTERVAL"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d >= time.Minute {
			interval = d
		}
	}
	if profile == "" {
		profile = "default"
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// poolHealth carries the idle-floor history across ticks so the pool line
	// can report a trend rather than an instant.
	poolHealth := newPoolHealthWindow(interval)

	// deadConfirmDelay gates confirmed-dead event logging until one pulse cycle has
	// elapsed, so the startup ramp is not recorded as dead.
	const deadConfirmDelay = 65 * time.Minute

	// per-proxy byte counts from the previous tick, used to compute rates.
	prevTick := map[string]trafficBytes{}
	prevTickTime := time.Now()
	// per-proxy billable totals from the previous tick, for earning=.
	prevBillable := map[string]uint64{}

	// per-proxy billable byte checkpoint at midnight, to show "today" totals.
	midnightCheckpoint := map[string]uint64{}
	nextMidnightReset := nextMidnight(time.Now())

	// velocity and peak tracking
	var peak trafficPeak
	velocity := trafficVelocity{lastLog: time.Now()}
	var display proxyHealthDisplay
	// the recovery totals already given to the all-time store
	var prevRecovered, prevLost int

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		samples := []metrics.Sample{
			{Name: "/memory/classes/heap/objects:bytes"},
			{Name: "/memory/classes/total:bytes"},
		}
		metrics.Read(samples)
		heapMiB := metricBytesToMiB("/memory/classes/heap/objects:bytes", samples[0].Value)
		sysMiB := metricBytesToMiB("/memory/classes/total:bytes", samples[1].Value)
		uptime := time.Since(startTime).Truncate(time.Second)
		dohFailures := connect.GetDohFailureCount()

		// Build identity leads the block: every other line in a tick is only
		// interpretable once you know which build produced it, and an operator
		// reading a tail or a pasted log excerpt has no other way to tell.
		buildVersion := RequireVersion()
		if buildVersion == "" {
			buildVersion = "unknown"
		}
		buildLine := fmt.Sprintf("🏷️ [health][build] %s profile=%s", buildVersion, profile)
		if host := heartbeatHostLabel(); host != "" {
			buildLine += fmt.Sprintf(" host=%s", host)
		}
		// the version the platform records, when it differs from the build's own
		if reported := AuthAppVersion(); reported != RequireVersion() {
			buildLine += fmt.Sprintf(" reports=%s", reported)
		}
		tlog("%s\n", buildLine)

		healthLine := healthSummaryLine(uptime.String(), profile, heapMiB, sysMiB, runtime.NumGoroutine(), connect.ActiveConnectionCount(), dohFailures)
		healthLine += connect.TransportModeStats().HealthSuffix()
		healthLine += connect.H3DatagramCounters().HealthSuffix()
		tlog("%s\n", healthLine)
		tlog("%s\n", proxiesConnectedNowLine(int(connect.ActiveProxyConnectionsExcludingDirect()), connect.DirectTransportActive()))
		// The extender's whole standing on one line, so nobody sifts the log to
		// learn whether it is on, which ports are up, what each address family
		// is doing, and whom it is helping.
		tlog("%s\n", formatExtenderHealthLine(globalExtenderManager.Reading(), time.Now()))
		if line := globalHeldWhy.logLine(); line != "" {
			tlog("%s\n", line)
		}

		// Message-pool heartbeat: one aggregated line per tick, written so an
		// operator who has never read message_pool.go can act on it. See
		// pool_health.go for why the idle floor is the signal and the return
		// percentage is only context.
		if pools := connect.MessagePoolSummary(); pools != nil {
			var totalTaken, totalReturned, totalCreated uint64
			for _, b := range pools {
				totalTaken += b.Taken
				totalReturned += b.Returned
				totalCreated += b.Created
			}
			if totalTaken > 0 {
				var inUse uint64
				if totalTaken >= totalReturned {
					inUse = totalTaken - totalReturned
				}
				reading := poolHealth.observe(inUse, totalCreated, interval)
				tlog("❤️ [health][pool] %s\n",
					poolHealthLine(reading, inUse, totalCreated, totalTaken, totalReturned))
				// Leak attribution: with URNETWORK_POOL_DEBUG_TAGS=1 the
				// pools stamp each allocation with its call site; when a
				// verdict is not healthy, name the worst offending caller
				// so the operator knows what code path is leaking before
				// digging through 5 pool-size buckets of logs.
				if reading.Verdict == poolVerdictLeak || reading.Verdict == poolVerdictWatch {
					// Attribution is always on (debugTags defaults true), so
					// name the worst offending caller for the operator.
					if hints := connect.MessagePoolLeakHint(3); len(hints) > 0 {
						for _, h := range hints {
							tlog("❤️ [health][pool][leak] tag=%d caller=%s leaked=%d returned=%.2f%% (%.2f%% reused)\n",
								h.Tag, h.Caller, h.Leaked, h.ReturnedPct, h.ReusedPct)
						}
					}
				}
			}
		}

		if connect.ProxyHealthCount() == 0 {
			continue // non-proxy mode: no [health][proxies] lines
		}

		now := time.Now()
		report := connect.ProxyHealthHeartbeat(uptime >= deadConfirmDelay)
		health := connect.ProxyHealthByKey()
		counts := proxyDisplayCounts(report, health)
		hasProxies := hasRealProxy(health)
		deadList := withoutDirectEntries(report.Dead)
		degradedList := withoutDirectEntries(report.Degraded)
		// held= comes after the existing fields so a parser that reads the
		// leading ones keeps working. Held slots wait on the platform's client
		// limit and are neither up nor down. The direct slot is not a proxy and
		// is excluded from every proxy count, matching the [profit] line.
		tlog("%s\n", formatProxyHealthSummaryLine(counts, clockLabel(startTime)))
		connections, disconnections := connect.ProxyConnectionEvents()
		newConnections, newDisconnections := display.events(connections, disconnections)
		windowLine, restartLine := proxyEventLines(interval, newConnections, newDisconnections, connections, disconnections)
		tlog("%s\n", windowLine)
		tlog("%s\n", restartLine)
		tlog("%s\n", governHealthLine(connect.GovernorStatusNow()))
		// Feed the persistent all-time store: this loop is its only feeder for
		// these two counters. They are counted at each connection change, so a
		// flap between two heartbeats is in them. A proxy that never connected
		// was not lost.
		recovered, lost := connect.ProxyRecoveryEvents()
		lifetimeStore.Add(0, 0, 0, 0, uint64(recovered-prevRecovered), uint64(lost-prevLost), 0)
		prevRecovered, prevLost = recovered, lost
		if line := directDownLine(report); line != "" {
			tlog("%s\n", line)
		}
		if len(deadList) > 0 {
			tlog("[health][proxies] unreachable (dead): %s\n", capProxyList(deadList, proxyHealthListCap))
		}
		if len(degradedList) > 0 {
			tlog("[health][proxies] failing (degraded): %s\n", capProxyList(degradedList, proxyHealthListCap))
		}

		// Reset midnight checkpoints when the day rolls over.
		if now.After(nextMidnightReset) {
			for k, bw := range report.Bandwidth {
				midnightCheckpoint[k] = bw.BillableRx.Load() + bw.BillableTx.Load()
			}
			nextMidnightReset = nextMidnight(now)
		}

		// Compute per-tick rates and emit [traffic] lines.
		elapsed := now.Sub(prevTickTime).Seconds()
		if elapsed < 1 {
			elapsed = 1
		}
		totalBillable, billableToday := fleetBillableToday(report.Bandwidth, midnightCheckpoint)
		curBillable := make(map[string]uint64, len(report.Bandwidth))
		for key, bw := range report.Bandwidth {
			curBillable[key] = bw.BillableRx.Load() + bw.BillableTx.Load()
		}
		billableDelta := addProxyDeltas(prevBillable, curBillable)
		var totalRxDelta, totalTxDelta uint64
		totalClients := counts.clients
		serving := counts.serving
		for key, bw := range report.Bandwidth {
			rx := bw.TotalRx.Load()
			tx := bw.TotalTx.Load()
			clients := bw.Clients.Load()
			prev, seen := prevTick[key]
			if !seen {
				// First sight of this proxy: anchor its rate baseline at the
				// current value. A restored counter already carries the
				// previous process's traffic, so treating it as this tick's
				// delta would print a lifetime-scale rate once per restart.
				prev = trafficBytes{rx: rx, tx: tx}
			}
			// Guard against counter resets: a proxy goroutine restart / hot-reload
			// hands back a fresh zeroed ProxyBandwidth, so the current value can be
			// below the persisted previous one. An unguarded uint64 subtraction would
			// wrap to ~18 EB and print absurd Tbps rates. Treat a backwards counter as
			// a fresh baseline with zero delta for this tick.
			var rxDelta, txDelta uint64
			if rx >= prev.rx {
				rxDelta = rx - prev.rx
			}
			if tx >= prev.tx {
				txDelta = tx - prev.tx
			}
			totalRxDelta += rxDelta
			totalTxDelta += txDelta
			prevTick[key] = trafficBytes{rx: rx, tx: tx}

			if rxDelta == 0 && txDelta == 0 {
				continue
			}

			// Only emit a per-proxy line when the proxy is actually carrying client
			// sessions. Connected-but-idle proxies still move a few bytes per tick
			// (keepalive), so without this gate every proxy prints a line every tick
			// (thousands of lines), burying other log output. The total rollup below
			// still accounts for all proxies, active or idle.
			// quiet hides the per-proxy detail; the total line below and the
			// backend health summary stay
			if clients == 0 || connect.QuietLog() {
				continue
			}
			ageStr := ""
			if age := bw.MaxAge(); age > 0 {
				ageStr = fmt.Sprintf(" age=%s", age.Round(time.Second))
			}
			tlog("📈 [traffic] %s rx=%s tx=%s clients=%d%s billable_today=%s\n",
				key,
				fmtRate(float64(rxDelta)/elapsed),
				fmtRate(float64(txDelta)/elapsed),
				clients,
				ageStr,
				fmtBytes(billableToday[key]),
			)
		}
		prevTickTime = now

		// velocity alerts: detect dramatic rate changes
		totalRx := totalRxDelta
		totalTx := totalTxDelta
		if line := velocity.observe(now, elapsed, totalRx, totalTx); line != "" {
			tlog("%s", line)
		}

		// Prune per-proxy bookkeeping for addresses that left the health
		// snapshot (hot-reload removal, degraded reaper, URL-proxy churn under
		// AIMD shed, `proxy remove`). Without this, prevTick/midnightCheckpoint
		// each leak one entry per departed address for the life of the process
		// (finding #7) — the same prune runLifetimeCollector and
		// runBillableRateWriter already do. Live map keys are exactly the
		// report.Bandwidth set.
		live := make(map[string]struct{}, len(report.Bandwidth))
		for key := range report.Bandwidth {
			live[key] = struct{}{}
		}
		for key := range prevTick {
			if _, ok := live[key]; !ok {
				delete(prevTick, key)
				delete(midnightCheckpoint, key)
			}
		}

		// peak tracking: compare rates, not raw bytes, so a longer slower tick
		// cannot replace a faster peak.
		peak.observe(elapsed, totalRx, totalTx)

		earning := "no"
		if trafficEarning(billableDelta, totalClients) {
			earning = "yes"
		}
		tlog("%s\n", formatTrafficTotalLine(
			fmtRate(float64(totalRxDelta)/elapsed),
			fmtRate(float64(totalTxDelta)/elapsed),
			totalClients,
			fmtBytes(totalBillable),
			earning,
			fmtRate(peak.rx),
			fmtRate(peak.tx),
		))
		tlog("%s\n", trafficServingNowLine(serving, directServing(report.Bandwidth)))
		// [earn] surfaces utilization: how many up proxies are actually carrying
		// users (serving) vs sitting idle. Sustained high idle with up>0 means the
		// platform is not assigning users to this node — an earning signal distinct
		// from [traffic] (bytes) and [contract] (assignments).
		idle := counts.up - serving
		if idle < 0 {
			idle = 0
		}
		tlog("[earn] proxies_up=%d serving=%d idle=%d clients=%d\n",
			counts.up, serving, idle, totalClients)

		// Plain-sentence verdict (readability contract): one line, checked in
		// severity order. "earning" means traffic RIGHT NOW (serving > 0),
		// not billable-today, so a box that is quiet after the midnight reset
		// reads idle rather than unhealthy. A direct-only node has no proxy
		// pool to judge and gets its verdict from the [profit] line instead.
		verdict := ""
		if hasProxies {
			verdict = proxyHealthVerdict(uptime, deadConfirmDelay, counts, earliestHold(withoutDirectHeld(report.Held)))
		}
		// a tcp 443 that stays blocked keeps this host out of the extender list,
		// which the proxy counts above never show
		if line := withExtenderClause(verdict, extenderBlockedClause(globalExtenderManager.Reading(), time.Now())); line != "" {
			tlog("%s\n", line)
		}

		// See desiredAddressesForHistoryPruning for why this isn't just
		// currently-registered health entries.
		keepAddrs, pruneErr := desiredAddressesForHistoryPruning()
		if pruneErr != nil {
			tlog("[proxy] warning: could not determine desired proxy identities for history pruning: %v\n", pruneErr)
			// Fallback to the live registry's IDENTITY keys, not this
			// report's display-formatted keys: the pruned stores are
			// identity-keyed, and "proxy[N] (addr)" formatting matches
			// nothing in them — pruning against it would wipe every
			// credentialed proxy's history on a transient read error.
			keepAddrs = make(map[string]bool)
			for k := range connect.ProxyBandwidthSnapshotByKey() {
				keepAddrs[k] = true
			}
		}
		pruneProxyIdentityStores(keepAddrs)

		// Update proxy.state health snapshot for use by proxy refresh subcommand.
		// proxyStateMu serializes this with reload()'s state write to prevent
		// resurrection of proxies that were removed between our read and write.
		// Entries absent from liveHealth are removed (not marked dead) — they are
		// either deregistered via hot-reload or stale from a prior run.
		go func() {
			// Take the cross-process lock too, so a concurrent CLI run
			// (`provider proxy remove --all` in another process) can't clobber
			// this read-modify-write and silently resurrect proxies the CLI
			// just removed. proxyStateMu alone only serializes in-process
			// writers (finding #11).
			lockRelease, lockErr := acquireProxyLockWithRetry()
			if lockErr != nil {
				tlog("[proxy] warn: health snapshot could not acquire proxy lock, skipping this tick: %v\n", lockErr)
				return
			}
			defer lockRelease()

			proxyStateMu.Lock()
			defer proxyStateMu.Unlock()
			state, err := readProxyState()
			if err != nil {
				return
			}
			if state.StartedAt.IsZero() {
				state.StartedAt = startTime
			}
			liveHealth := connect.ProxyHealthByKey()
			applyLiveProxyHealth(state, liveHealth)
			applyProxyLaunchReasons(state)
			if err := writeProxyState(state); err != nil {
				tlog("[proxy] warn: state write failed: %v\n", err)
			}
		}()

		if dir, ok := proxyHealthDir(); ok {
			writeProxyHealthState(dir, report, now)
			writeProxyHealthEvents(dir, report, now)
			writeProxyTrafficState(dir, report, now)
			writeUsageHistory(dir, usageHistoryEntries(connect.ProxyUsageByKey()), now)
		}
	}
}

// refreshJWT renews the provider's network JWT (the same token species originally
// minted by the auth command and stored at ~/.urnetwork/jwt). It tries
// POST /auth/network-refresh first, which renews the presented network token
// in one call, and falls back to the code-create → code-login flow for a
// server without the route or one that refuses the request. Both paths return
// a network JWT (no client_id claim) instead of a client JWT.
//
// Previous implementation used /network/auth-client which is a client-provisioning
// endpoint — every call minted a new throwaway client_id + device row and
// silently corrupted the on-disk token from network JWT to client JWT.
func refreshJWT(ctx context.Context, apiUrl, byJwt string) (string, error) {
	clientStrategy, err := newProviderDirectPlatformStrategy(ctx, apiUrl)
	if err != nil {
		return "", err
	}
	defer clientStrategy.Close()

	if !jwtContainsClientId(byJwt) {
		tlog("🔑 [jwt] refresh → network-refresh: renewing network JWT at %s/auth/network-refresh...\n", apiUrl)
		newJwt, fallback, err := networkRefreshJWT(ctx, clientStrategy, apiUrl, byJwt)
		if err == nil {
			tlog("🔑 [jwt] refresh → network-refresh ok: network JWT received (%d chars)\n", len(newJwt))
			if err := verifyRefreshedJWT(ctx, clientStrategy, apiUrl, newJwt, "network-refresh"); err != nil {
				return "", err
			}
			return newJwt, nil
		}
		if !fallback {
			return "", err
		}
		tlog("🔑 [jwt] refresh → network-refresh unavailable (%v); falling back to code-create/code-login\n", err)
	} else {
		tlog("🔑 [jwt] refresh → network-refresh skipped: the jwt file holds a client JWT, not a network JWT\n")
	}

	api := connect.NewBringYourApi(ctx, clientStrategy, apiUrl)
	api.SetByJwt(byJwt)

	tlog("🔑 [jwt] refresh → step 1/3: requesting auth code...\n")

	ccCallback, ccChannel := connect.NewBlockingApiCallback[*connect.AuthCodeCreateResult](ctx)
	api.AuthCodeCreate(&connect.AuthCodeCreateArgs{}, ccCallback)

	var ccResult connect.ApiCallbackResult[*connect.AuthCodeCreateResult]
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case ccResult = <-ccChannel:
	}
	if ccResult.Error != nil {
		return "", fmt.Errorf("code-create api error: %w", ccResult.Error)
	}
	if ccResult.Result == nil {
		return "", fmt.Errorf("empty result from code-create API")
	}
	if ccResult.Result.Error != nil {
		if ccResult.Result.Error.AuthCodeLimitExceeded {
			return "", fmt.Errorf("auth code limit exceeded: %s", ccResult.Result.Error.Message)
		}
		return "", fmt.Errorf("code-create rejected: %s", ccResult.Result.Error.Message)
	}
	if ccResult.Result.AuthCode == "" {
		return "", fmt.Errorf("empty auth code in response")
	}

	tlog("🔑 [jwt] refresh → step 1/3 ok: auth code received (%d chars)\n", len(ccResult.Result.AuthCode))

	tlog("🔑 [jwt] refresh → step 2/3: exchanging auth code for network JWT...\n")

	clCallback, clChannel := connect.NewBlockingApiCallback[*connect.AuthCodeLoginResult](ctx)
	api.AuthCodeLogin(&connect.AuthCodeLoginArgs{
		AuthCode: ccResult.Result.AuthCode,
	}, clCallback)

	var clResult connect.ApiCallbackResult[*connect.AuthCodeLoginResult]
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case clResult = <-clChannel:
	}
	if clResult.Error != nil {
		return "", fmt.Errorf("code-login api error: %w", clResult.Error)
	}
	if clResult.Result == nil {
		return "", fmt.Errorf("empty result from code-login API")
	}
	if clResult.Result.Error != nil {
		return "", fmt.Errorf("code-login rejected: %s", clResult.Result.Error.Message)
	}
	if clResult.Result.ByJwt == "" {
		return "", fmt.Errorf("empty ByJwt in code-login response")
	}
	if jwtContainsClientId(clResult.Result.ByJwt) {
		return "", fmt.Errorf("regression guard: code-login returned a client JWT instead of a network JWT")
	}

	newJwt := clResult.Result.ByJwt

	tlog("🔑 [jwt] refresh → step 2/3 ok: network JWT received (%d chars)\n", len(newJwt))

	if err := verifyRefreshedJWT(ctx, clientStrategy, apiUrl, newJwt, "step 3/3"); err != nil {
		return "", err
	}

	return newJwt, nil
}

// verifyRefreshedJWT checks a freshly minted network JWT against a
// lightweight read-only endpoint before the caller writes it to disk, so a
// dead token never replaces a working one. label keeps the legacy path's
// "step 3/3" log lines and names the network-refresh path in its own.
func verifyRefreshedJWT(ctx context.Context, clientStrategy *connect.ClientStrategy, apiUrl, byJwt, label string) error {
	tlog("🔑 [jwt] refresh → %s: verifying new token against %s/transfer/stats...\n", label, apiUrl)

	// Keep the original verification contract unless recovery was granted.
	if globalConnectionRecovery.Enabled() {
		verifyCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		if _, err := connect.HttpGetWithStrategyRaw(verifyCtx, clientStrategy, apiUrl+"/transfer/stats", byJwt); err != nil {
			return fmt.Errorf("fresh token failed verification: %w", err)
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, "GET", apiUrl+"/transfer/stats", nil)
	if err != nil {
		return fmt.Errorf("could not build verification request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+byJwt)
	verifyClient := &http.Client{Timeout: 30 * time.Second}
	if connect.IngressCountryCode() != "" {
		verifyClient = platformHTTPClient(apiUrl)
		defer verifyClient.CloseIdleConnections()
	}
	resp, err := verifyClient.Do(req)
	if err != nil {
		return fmt.Errorf("fresh token failed verification: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("fresh token rejected by server (HTTP %d)", resp.StatusCode)
	}

	var stats struct {
		PaidBytes   uint64 `json:"paid_bytes_provided"`
		UnpaidBytes uint64 `json:"unpaid_bytes_provided"`
	}
	if err := json.Unmarshal(body, &stats); err == nil {
		tlog("🔑 [jwt] refresh → %s ok: verification passed (HTTP %d, unpaid: %s, paid: %s)\n", label, resp.StatusCode, formatBytes(stats.UnpaidBytes), formatBytes(stats.PaidBytes))
	} else {
		tlog("🔑 [jwt] refresh → %s ok: verification passed (HTTP %d)\n", label, resp.StatusCode)
	}
	return nil
}

// runJWTRefresher polls once per hour and refreshes the JWT under two
// independent conditions (OR logic — either one triggers a refresh):
//
//  1. Periodic refresh: it has been >= 7 days since the last successful
//     refresh, regardless of the token's actual expiry. This is the primary
//     mechanism — it guarantees the token is rotated on a fixed cadence so
//     it never gets anywhere near expiry under normal operation.
//  2. Expiry fallback: the token's exp claim is within 48 hours of expiring.
//     This is a safety net in case the periodic refresh above failed
//     repeatedly (e.g. multi-day API outage) — it gives a last-resort window
//     to recover before the provider would otherwise hit the exit-78 cycle.
//
// The last successful refresh time is persisted to disk (next to the JWT
// file) so the 7-day cadence survives provider restarts.
func runJWTRefresher(ctx context.Context, apiUrl string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	jwtPath := filepath.Join(home, ".urnetwork", "jwt")
	lastRefreshPath := filepath.Join(home, ".urnetwork", "jwt_last_refresh")

	const periodicInterval = 7 * 24 * time.Hour
	const expiryFallbackWindow = 48 * time.Hour

	// Startup jitter (0-9 minutes) to desynchronize refresh checks across the fleet.
	jitterMs := time.Duration(mathrand.Intn(10)) * time.Minute
	select {
	case <-time.After(jitterMs):
	case <-ctx.Done():
		return
	}

	readLastRefreshTime := func() time.Time {
		data, err := os.ReadFile(lastRefreshPath)
		if err != nil {
			// No record on disk — treat as never refreshed so the periodic
			// condition fires on the first check and establishes a baseline.
			return time.Time{}
		}
		unixSec, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		if err != nil {
			return time.Time{}
		}
		return time.Unix(unixSec, 0)
	}

	writeLastRefreshTime := func(t time.Time) error {
		return atomicWriteFile(lastRefreshPath, []byte(strconv.FormatInt(t.Unix(), 10)), 0700)
	}

	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for {
		if isHotSwapDraining.Load() {
			return
		}
		byJwtBytes, err := os.ReadFile(jwtPath)
		if err != nil {
			if !os.IsNotExist(err) {
				// Log non-NotExist errors (permission denied, truncated file, etc.)
				// so operators can diagnose why the refresher is stuck.
				tlog("[auth] warn: could not read jwt file for refresh: %v\n", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				continue
			}
		}
		if err == nil {
			byJwt := strings.TrimSpace(string(byJwtBytes))

			lastRefreshTime := readLastRefreshTime()
			sinceLastRefresh := time.Since(lastRefreshTime)
			periodicDue := sinceLastRefresh >= periodicInterval

			// A zero-value lastRefreshTime (no on-disk record yet, e.g. a
			// fresh node) makes sinceLastRefresh ~2026 years, which
			// time.Duration silently saturates to its ~292-year int64 max
			// (2562047h47m16s) rather than overflowing. Report "never"
			// instead of that nonsensical ceiling value.
			sinceLastRefreshDesc := formatDuration(sinceLastRefresh)
			if lastRefreshTime.IsZero() {
				sinceLastRefreshDesc = "never"
			}

			exp := parseJWTExpiryTime(byJwt)
			expiryDue := exp != nil && time.Until(*exp) <= expiryFallbackWindow

			// Emit warning when expiry is within 48h
			if expiryDue && exp != nil {
				remaining := time.Until(*exp)
				tlog("🔑 [jwt] ⚠ expires in %s — refresh triggered\n", formatDuration(remaining))
			}

			if periodicDue || expiryDue {
				var reason string
				switch {
				case periodicDue && expiryDue:
					reason = fmt.Sprintf("7-day periodic refresh due (last refresh %s ago) and within %s of expiry",
						sinceLastRefreshDesc, formatDuration(expiryFallbackWindow))
				case periodicDue:
					reason = fmt.Sprintf("7-day periodic refresh due (last refresh %s ago)", sinceLastRefreshDesc)
				default:
					reason = fmt.Sprintf("expiry fallback triggered (expires in %s, within %s threshold)",
						formatDuration(time.Until(*exp)), formatDuration(expiryFallbackWindow))
				}
				tlog("🔑 [jwt] refreshing token — %s\n", reason)

				newJwt, err := refreshJWT(ctx, apiUrl, byJwt)
				if err != nil {
					tlog("🔑 [jwt] refresh FAILED: %v — keeping existing JWT (will retry in 1h)\n", err)
				} else if err := atomicWriteFile(jwtPath, []byte(newJwt), 0600); err != nil {
					tlog("🔑 [jwt] refresh FAILED on disk write: %v — keeping existing JWT in memory (will retry in 1h)\n", err)
				} else {
					now := time.Now()
					if err := writeLastRefreshTime(now); err != nil {
						tlog("🔑 [jwt] refresh OK but failed to persist last-refresh timestamp: %v\n", err)
					}
					tlog("🔑 [jwt] refresh OK — network JWT written to %s (%d bytes, next refresh in %s)\n",
						jwtPath, len(newJwt), formatDuration(periodicInterval))
				}
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// classifyAuthFailureCause derives a human-readable root cause for a proxy's
// final auth failure, so operators get an actionable message instead of a
// generic "JWT may be expired" that is wrong for the common cases below.
//
// "proxy unreachable" gets its own bucket, separate from real network errors
// reaching the API: it's synthesized by the local SOCKS5 reachability probe
// (probeProxySocks5) before any auth attempt is made, so it says nothing
// about api.bringyour.com's health — it just means this proxy's port is
// dead or not actually speaking SOCKS5. Bundling it with genuine API-side
// timeouts made dead entries in a public proxy list look identical to real
// API outages in the logs.
// authTimeoutCutShortThreshold is the measured attempt duration at or above
// which a timeout-family error counts as "the connect deadline cut this dial
// short" instead of "this proxy refused us". The underlying client's connect
// deadline is 15s; an attempt that ran into it was slow, not broken, and
// treating it as a proxy failure (or reporting it to the shared auth rate)
// turns latency into a failure spiral.
const authTimeoutCutShortThreshold = 12 * time.Second

// isTimeoutFamilyError reports whether err is a timeout/deadline failure, as
// opposed to a refusal, a reset, or an API rejection.
func isTimeoutFamilyError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	errMsg := err.Error()
	return strings.Contains(errMsg, "Timeout") ||
		strings.Contains(errMsg, "timeout") ||
		strings.Contains(errMsg, "deadline exceeded")
}

func classifyAuthFailureCause(err error, viaProxy bool) string {
	errMsg := err.Error()
	switch {
	case strings.Contains(errMsg, "proxy unreachable"):
		return "proxy itself is unreachable (dead/offline SOCKS endpoint — not an API issue)"
	case strings.Contains(errMsg, "tls handshake timeout"):
		if !viaProxy {
			// Direct connection: there is no proxy tunnel, so a TLS timeout
			// to the API endpoint is an API-reachability symptom, not a
			// proxy-path one.
			return "network error reaching API (check connectivity to api.bringyour.com)"
		}
		return "proxy tunnel stalled (TLS handshake timeout through the proxy, not the API)"
	case strings.Contains(errMsg, "connection reset by peer"):
		if !viaProxy {
			return "network error reaching API (check connectivity to api.bringyour.com)"
		}
		return "proxy tunnel reset the connection (the proxy path, not the API)"
	case errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, context.Canceled),
		strings.Contains(errMsg, "Timeout"),
		strings.Contains(errMsg, "timeout"),
		strings.Contains(errMsg, "deadline exceeded"),
		strings.Contains(errMsg, "connection refused"),
		strings.Contains(errMsg, "no such host"):
		return "network error reaching API (check connectivity to api.bringyour.com)"
	default:
		return "API rejected token (check JWT validity)"
	}
}

const (
	degradedReaperTicker      = 3 * time.Minute
	degradedReaperMinDownTime = 30 * time.Minute
	degradedReaperKeepPct     = 50
)

// degradedReaperKeepCount returns how many proxies to keep (ceil rounding).
// With keepPct=50: 0→1, 1→1, 2→1, 3→2, 4→2, 5→3, 10→5.
func degradedReaperKeepCount(total int) int {
	if total <= 0 {
		return 1
	}
	keep := (total*degradedReaperKeepPct + 99) / 100
	if keep < 1 {
		return 1
	}
	return keep
}

// scoredDegradedProxy pairs a degraded proxy with its lifetime-contribution
// score (traffic bytes plus a per-contract bonus). Exported field names kept
// lowercase-package-local since tests live in the same package.
type scoredDegradedProxy struct {
	entry connect.DegradedProxyEntry
	score uint64
}

// contractsAcquiredFunc returns the lifetime contracts-acquired count for a
// proxy index, or 0 if unknown. Lets tests inject a fake without touching the
// real globalContractMetrics registry.
type contractsAcquiredFunc func(index int) int64

// liveContractsAcquired adapts the real globalContractMetrics registry to
// contractsAcquiredFunc. This is what runDegradedProxyReaper uses in
// production; tests pass their own stub instead.
func liveContractsAcquired(index int) int64 {
	m := globalContractMetrics.get(index)
	if m == nil {
		return 0
	}
	acquired, _ := m.snapshot()
	return acquired
}

// scoreDegradedProxies ranks degraded proxies by lifetime contribution
// (traffic + contracts acquired), ascending — the worst contributors sort
// first. This is the single source of truth for the ranking: both the live
// reaper and its tests call this function, so a regression here (e.g. a
// reversed comparator) is caught by any test that exercises it, instead of
// silently passing against a second, hand-maintained copy.
func scoreDegradedProxies(entries []connect.DegradedProxyEntry, getContracts contractsAcquiredFunc) []scoredDegradedProxy {
	scored := make([]scoredDegradedProxy, len(entries))
	for i, d := range entries {
		score := d.TotalRxBytes + d.TotalTxBytes
		if getContracts != nil {
			if acquired := getContracts(d.Index); acquired > 0 {
				score += uint64(acquired) * 1024
			}
		}
		scored[i] = scoredDegradedProxy{entry: d, score: score}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		return scored[i].score < scored[j].score
	})
	return scored
}

// selectProxiesToReap picks which degraded proxies to cancel: everyone
// outside the top `keep` contributors (by score, so the worst-contributing
// proxies are chosen first), further filtered to those that have been
// degraded at least minDownTime. scored must already be sorted ascending by
// score (as scoreDegradedProxies returns it).
func selectProxiesToReap(scored []scoredDegradedProxy, keep int, minDownTime time.Duration) []connect.DegradedProxyEntry {
	var toReap []connect.DegradedProxyEntry
	for i := 0; i < len(scored)-keep; i++ {
		p := scored[i].entry
		if p.DownFor < minDownTime {
			continue
		}
		toReap = append(toReap, p)
	}
	return toReap
}

// scoresCarryNoRanking reports whether every candidate scored the same, which
// is what an unreachable upstream produces: no bytes move, so every proxy's
// contribution freezes at the same value. An ordering with no information in it
// cannot say which proxies are under-performing, and reaping on it would cut a
// healthy pool in half the moment the platform stops answering. One differing
// score means the ranking is real again.
func scoresCarryNoRanking(scored []scoredDegradedProxy) bool {
	if len(scored) < 2 {
		// Nothing to compare: one candidate cannot be ranked against anything.
		return true
	}
	for _, s := range scored[1:] {
		if s.score != scored[0].score {
			return false
		}
	}
	return true
}

// degradedEntryKey returns the identity key a DegradedProxyEntry was
// registered under: its Key when set (DegradedProxies always sets it), or
// the bare Address for entries constructed by hand — an unauthenticated
// proxy's Key() IS its address, so the fallback is exact, not approximate.
// The cancel map and the health registry are identity-keyed; looking up a
// credentialed proxy by bare address would silently never match.
func degradedEntryKey(e connect.DegradedProxyEntry) string {
	if e.Key != "" {
		return e.Key
	}
	return e.Address
}

// onlyCancellableProxies filters degraded proxies down to those the reaper
// can actually act on — i.e. present in proxyCancelMap. Native/"direct" mode
// is registered in the same health tracking as any proxy (so it can appear
// in connect.DegradedProxies()) but is deliberately never added to
// proxyCancelMap (it must be immune to hot-reload deletions) and must never
// be reaped. Filtering here, before scoring, keeps it from ever consuming a
// retention or reap slot — it previously could silently no-op after being
// selected, which both wastes a reap slot and skews the keep/reap split.
func onlyCancellableProxies(degraded []connect.DegradedProxyEntry, proxyCancelMap map[string]context.CancelFunc, proxyCancelMu *sync.Mutex) []connect.DegradedProxyEntry {
	proxyCancelMu.Lock()
	defer proxyCancelMu.Unlock()
	var out []connect.DegradedProxyEntry
	for _, d := range degraded {
		if _, ok := proxyCancelMap[degradedEntryKey(d)]; ok {
			out = append(out, d)
		}
	}
	return out
}

// stillDegradedFunc reports whether a proxy address is degraded right now.
// Lets tests inject a fake without touching the real connect-package health
// registry.
type stillDegradedFunc func(address string) bool

// liveIsDegraded adapts connect.IsDegraded to stillDegradedFunc — what
// reapProxies uses in production.
func liveIsDegraded(address string) bool {
	return connect.IsDegraded(address)
}

// reapProxies cancels each candidate in toReap, but only after re-verifying
// — right before pulling the trigger — that it is still actually degraded.
// Scoring and sorting thousands of proxies takes real wall-clock time; in
// that window a candidate may have reconnected on its own, or hot-reload may
// have torn it down and respawned a fresh instance at the same address.
// Either way the toReap decision was made about an instance that no longer
// exists in that state, so cancelling now would kill something other than
// what was actually decided about. isStillDegraded is checked under the same
// lock as the cancel/delete so nothing can change between the check and the
// act.
func reapProxies(toReap []connect.DegradedProxyEntry, proxyCancelMap map[string]context.CancelFunc, proxyCancelMu *sync.Mutex, isStillDegraded stillDegradedFunc) int64 {
	var reaped int64
	for _, p := range toReap {
		proxyCancelMu.Lock()
		if !isStillDegraded(degradedEntryKey(p)) || identityRecoveryExempted(degradedEntryKey(p), time.Now()) {
			proxyCancelMu.Unlock()
			continue
		}
		cancel, ok := proxyCancelMap[degradedEntryKey(p)]
		if ok {
			cancel()
			delete(proxyCancelMap, degradedEntryKey(p))
			reaped++
		}
		proxyCancelMu.Unlock()
	}
	return reaped
}

// degradedReaperFrozen reports whether the reaper must hold off. While a
// backend outage is under way, or ended within the minimum down time, a proxy
// that has been down since the outage is down because of it. Culling half the
// fleet then only forces a relaunch with fresh auth the moment the backend
// returns. Variable so tests can force either answer.
var degradedReaperFrozen = func() bool {
	return connect.OutageRecent(degradedReaperMinDownTime)
}

// degradedReaperPass is one tick of the degraded-proxy reaper. It returns how
// many proxies it cancelled and whether it held off because of an outage.
func degradedReaperPass(
	degradedProxies func() []connect.DegradedProxyEntry,
	frozen func() bool,
	isStillDegraded stillDegradedFunc,
	proxyCancelMap map[string]context.CancelFunc,
	proxyCancelMu *sync.Mutex,
) (int64, bool) {
	if frozen() {
		return 0, true
	}

	degraded := filterIdentityRecoveryExempt(degradedProxies(), time.Now())
	if len(degraded) <= 1 {
		return 0, false
	}

	cancellable := onlyCancellableProxies(degraded, proxyCancelMap, proxyCancelMu)
	if len(cancellable) <= 1 {
		return 0, false
	}

	scored := scoreDegradedProxies(cancellable, liveContractsAcquired)
	if scoresCarryNoRanking(scored) {
		// Every candidate ties, so the ordering ranks nothing: hold off for the
		// same reason an outage hold exists, rather than culling on noise.
		return 0, true
	}
	keep := degradedReaperKeepCount(len(scored))
	toReap := selectProxiesToReap(scored, keep, degradedReaperMinDownTime)

	reaped := reapProxies(toReap, proxyCancelMap, proxyCancelMu, isStillDegraded)

	if 0 < reaped {
		tlog("[proxy-quality] dropped %d under-performing proxies (kept best %d of %d)\n",
			reaped, keep, len(scored))
	}
	return int64(reaped), false
}

func runDegradedProxyReaper(ctx context.Context, proxyCancelMap map[string]context.CancelFunc, proxyCancelMu *sync.Mutex) {
	ticker := time.NewTicker(degradedReaperTicker)
	defer ticker.Stop()

	held := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		_, frozen := degradedReaperPass(connect.DegradedProxies, degradedReaperFrozen, liveIsDegraded, proxyCancelMap, proxyCancelMu)
		if frozen != held {
			held = frozen
			if frozen {
				// Two conditions hold the reaper: a backend outage, and a degraded set
				// whose scores rank nothing. Naming only the outage would send an
				// operator looking for one that may never have happened.
				tlog("[proxy-quality] reaper held off: downed proxies are not culled yet, either because a backend outage is under way or ended within %s, or because the degraded set carries no ranking to cull by\n", degradedReaperMinDownTime)
			} else {
				tlog("[proxy-quality] reaper resumed: no backend outage in the last %s and the degraded set ranks\n", degradedReaperMinDownTime)
			}
		}
	}
}

func provide(opts docopt.Opts) {
	// before anything reads the environment for the extender role
	applyNoPortMappingFlag(opts)
	applyNoFleetAutoSignFlag(opts)
	// An operator child of provide --all-operators gets the strict identity
	// gate: a missing .provider.key there is recovery work, never a request
	// for a new identity. Plain provide and auth-provide keep the v33
	// behavior: a missing key is minted and persisted on first run.
	if err := providerClientIdentityGateForOpts(opts); err != nil {
		fmt.Fprintf(os.Stderr, "provider client identity: %v\n", err)
		os.Exit(1)
	}
	connect.CritLogger = critLog
	installScoutScorer()
	// the durable enforcement log must exist before the governors emit their first
	// events (restart_marker and crash_loop fire inside InitGovernState and
	// NoteGovernStart), or those events never reach it
	initEnforcementLog()
	sweepProviderExtenderDirectoryOrphans()
	if home, err := os.UserHomeDir(); err == nil {
		// a restart in the middle of a backend outage starts throttled
		connect.InitGovernState(filepath.Join(home, ".urnetwork", "govern_outage"))
		// and so does the third start in ten minutes (a crash loop shorter than
		// the startup grace); a hot-swap successor is a planned handoff, not a start
		if os.Getenv(EnvHotSwap) != "1" && os.Getenv(EnvHotSwapExec) != "1" {
			connect.NoteGovernStart(filepath.Join(home, ".urnetwork", "govern_outage"))
		}
	}

	port, _ := opts.Int("--port")

	apiUrl, err := resolveApiUrl(opts)
	if err != nil {
		fmt.Printf("network config error: %s\n", err)
		os.Exit(1)
	}

	connectUrl, err := resolveConnectUrl(opts)
	if err != nil {
		fmt.Printf("network config error: %s\n", err)
		os.Exit(1)
	}

	maxMemory, err := parseMaxMemoryOption(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if 0 < maxMemory {
		connect.ResizeMessagePoolsPerClass(maxMemory / 8)
		debug.SetMemoryLimit(maxMemory)
	}
	applyPoolAutoSize(maxMemory)

	provideStartTime = time.Now()

	// Apply a staged session (from `urnet-tools session load`) before
	// loading any identity or starting transports. Skip when running as
	// a HotSwap candidate so the candidate preserves the parent's active session.
	if os.Getenv(EnvHotSwap) != "1" {
		applyStagedSession()
	}

	// HotSwap Candidate check: if running as a candidate child, execute pre-flight checks
	// and announce readiness to parent via IPC before starting transports.
	var isHotSwapCandidate bool
	var hotSwapIPC io.ReadWriteCloser
	var candidateAckOnce sync.Once
	var candidateAckFailed bool
	var candidateAckErr error
	if ipcFile, isChild := getHotSwapChildIPC(); isChild {
		isHotSwapCandidate = true
		// the parent owns the settings until the takeover
		applyConnectionPolicy(globalControlState, true)
		metricsHandoffPending.Store(true)
		hotSwapIPC = ipcFile
		defer hotSwapIPC.Close()
		if err := runHotSwapChildHandshake(hotSwapIPC, opts, apiUrl); err != nil {
			tlog("❌ [hotswap] Candidate pre-flight failed: %v\n", err)
			os.Exit(2)
		}
	}

	if !isHotSwapCandidate {
		finishIdentity := bannerPhase("Identity")
		host, _ := os.Hostname()
		critLog("STARTUP: version=%s pid=%d host=%s", RequireVersion(), os.Getpid(), host)
		if VersionStamp != "" {
			tlog("[startup] version stamp: %s", VersionStamp)
		}
		finishIdentity(RequireVersion())
	} else {
		tlog("⚡ [hotswap] Candidate PID %d promoted to live provider (version=%s)\n", os.Getpid(), RequireVersion())
	}

	// Log JWT expiry status at startup
	home, _ := os.UserHomeDir()
	if home != "" {
		jwtPath := filepath.Join(home, ".urnetwork", "jwt")
		if _, err := os.Stat(jwtPath); err == nil {
			if jwtBytes, err := os.ReadFile(jwtPath); err == nil {
				if exp := parseJWTExpiryTime(string(jwtBytes)); exp != nil {
					remaining := time.Until(*exp)
					daysUntil := remaining.Hours() / 24
					if daysUntil >= 1 {
						tlog("🔑 [jwt] expires in %d days\n", int(daysUntil))
					} else if daysUntil >= 0 {
						tlog("🔑 [jwt] expires in %s\n", formatDuration(remaining))
					} else {
						tlog("🔑 [jwt] EXPIRED %s ago — refresh needed\n", formatDuration(-remaining))
					}
				}
			}
		}
	}

	event := connect.NewEventWithContext(context.Background())
	event.SetOnSignals(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM)

	rawCtx, rawCancel := context.WithCancel(event.Ctx())
	ctx := rawCtx
	var cancelSource atomic.Value // stores string(debug.Stack()) of the first caller to cancel()
	cancel := func() {
		if cancelSource.Load() == nil {
			cancelSource.Store(string(debug.Stack()))
		}
		rawCancel()
	}
	defer cancel()

	// say when this provider's state directory is lost with its container, and
	// when a newer release is out and nothing here installs it. An operator
	// child leaves both to its supervisor, and a hot-swap candidate to the
	// provider it replaces.
	if operatorChild, _ := opts.Bool("--operator-child"); !operatorChild {
		defer startRunChecks(ctx, os.Stderr, runChecks{state: !isHotSwapCandidate, release: true})()
	}

	// observation-only reading of the external backend-health feed (off by default)
	startVerdictFeed(ctx)

	// Listen for SIGUSR2 to initiate in-process HotSwap handoff (Unix).
	// Only arm listener if running as live provider, not while acting as candidate.
	if !isHotSwapCandidate {
		startHotSwapSignalListener(ctx, cancel, opts)
		// Wire the control socket "hotswap" command so urnet-tools can
		// trigger a handoff on any platform (including Windows, which has
		// no SIGUSR2).
		setHotSwapTrigger(func() error {
			return runHotSwapParentHandoff(ctx, cancel, opts)
		})
	}

	// Drain buffered retention events before exit so a shutdown racing the
	// writer goroutine doesn't drop the tail of the log (proxy_health_log.go).
	defer flushRetentionEvents()

	// Load any settings a previous run of this provider persisted via the
	// control socket, then open the socket so `urnet-tools` can change them
	// live without a restart. The provider is the only writer of
	// provider_state.json; a load failure here just means we start with no
	// socket-set overrides (every resolve* function falls back to its legacy
	// file / startup default), not a fatal error. The connection region is the
	// exception: an unreadable one must not become "off" (readConnectionDoubt).
	finishControl := bannerPhase("Control state")
	loaded, loadErr := loadControlState()
	if loadErr != nil {
		tlog("[control] failed to load provider_state.json, starting with no socket-set overrides: %s\n", loadErr)
		finishControl("loaded (no overrides)", "⚠")
	} else {
		globalControlState = loaded
		finishControl("loaded")
	}
	// Apply anything urnet-tools queued while this provider wasn't running
	// (e.g. `urnet-tools set` on a freshly-installed box) before opening the
	// socket for new commands. This must run in the normal startup path —
	// not just the HotSwap candidate path (see merge in hotswap branch).
	queueMergedAt := time.Now()
	doubt := readConnectionDoubt(globalControlState, loadErr)
	mergePendingOverridesAtStartup(globalControlState)
	doubt.settle(globalControlState, !isHotSwapCandidate)
	applyStartupSettings(globalControlState, isHotSwapCandidate)
	initPersistentErrors()
	// Restore the cumulative /metrics counters (traffic, transports,
	// contracts, errors) before anything can serve a scrape, so the first
	// /metrics after a restart continues the series instead of showing zeros.
	// A HotSwap candidate restores but does not start the periodic writer: the
	// parent is still serving and must stay the only writer until takeover.
	initMetricsCountersPersistence(!isHotSwapCandidate)
	startClientIPv6Count(ctx)
	initAuditRing()
	// A Docker in-place execve successor is not a candidate process (no
	// IPC descriptor) but the env marker survives the exec, so both kinds
	// of handoff successor get labelled hotswap. The persist gate is armed
	// only for spawned candidates: the Docker successor's ring loaded
	// after the parent's pre-exec flush, so it persists immediately.
	recordProcessStart(isHotSwapCandidate || os.Getenv(EnvHotSwapExec) == "1", isHotSwapCandidate)
	// The cancel function is captured by the control socket's "shutdown"
	// command so a client can request graceful shutdown remotely.
	globalControlState.shutdownFn = cancel
	var cleanupControlSocket func()
	// A handoff abandoned after the commit point leaves the parent serving
	// with the control socket it closed for the successor. Rebind it so
	// urnet-tools can reach the provider again and the updater does not read
	// a silent socket as a failed update.
	setReopenHook(func() error {
		if cleanupControlSocket != nil {
			return nil
		}
		cleanup, err := startControlSocketAndMergeQueue(ctx, globalControlState, time.Time{})
		if err != nil {
			return err
		}
		cleanupControlSocket = cleanup
		globalControlState.setHandoff(false)
		return nil
	})
	defer setReopenHook(nil)
	if !isHotSwapCandidate {
		var err error
		// A command can arrive after the merge above consumed the queue but
		// before this listener bound: urnet-tools then finds no socket and
		// queues the op. The helper reads the queue again now that the socket
		// answers, with socket mutations held back until that read and its
		// live effects are done, so an older queued op cannot overwrite a
		// change acknowledged in between.
		cleanupControlSocket, err = startControlSocketAndMergeQueue(ctx, globalControlState, queueMergedAt)
		if err != nil {
			tlog("[control] failed to start control socket, urnet-tools will fall back to file-based overrides: %s\n", err)
			connect.RecordError(connect.ErrorControl, "control socket failed to start")
		} else {
			// A Docker in-place execve successor completed its takeover
			// at exec; stamp it now that this image bound the socket so
			// the version reply can prove the handoff to update
			// verification.
			if os.Getenv(EnvHotSwapExec) == "1" {
				markHotSwapTakeover()
			}
			// The hotswap commit point quiesces this socket so no command
			// accepted after the audit flush can be lost in the parent's
			// memory mid-handoff. The wrapper nils the closure on the way
			// out so a later graceful exit cannot clean up again and delete
			// the successor's freshly bound socket.
			setQuiesceHook(func() {
				globalControlState.setHandoff(true)
				if cleanupControlSocket != nil {
					cleanupControlSocket()
					cleanupControlSocket = nil
				}
			})
			defer func() {
				if cleanupControlSocket != nil {
					cleanupControlSocket()
					cleanupControlSocket = nil
				}
			}()
			unregSocketCloser := RegisterCoordinatorCloser(func() {
				if cleanupControlSocket != nil {
					cleanupControlSocket()
					cleanupControlSocket = nil
				}
			})
			defer unregSocketCloser()
		}
	}

	// Startup barrier. The provider is now self-managing: control state is
	// loaded, anything urnet-tools queued while it was stopped has been
	// drained, and the control socket is bound. Everything past this point is
	// retry loops that supervise themselves, so startup is complete in the
	// only sense systemd asks about.
	//
	// This deliberately does NOT wait for a proxy to authenticate. See
	// notifySystemdReady for the full reasoning; the short version is that
	// proxy auth can back off for hours, so gating READY on it would make a
	// Type=notify start time out and fail during an API outage.
	// Proxy health is reported continuously via STATUS= instead.
	//
	// The HotSwap candidate path sends its own READY after takeover completes
	// (see candidateAckOnce below). sd_notify READY is idempotent, so a second
	// send is harmless and the two paths do not need to coordinate.
	if !isHotSwapCandidate {
		if err := notifySystemdReady(); err != nil {
			tlog("[systemd] READY=1 notify failed: %s\n", err)
		}
		reportProxyStatusToSystemd()
		// systemd's watchdog runs from here: feed it through the whole of
		// startup, not only once the proxy list is loaded.
		startLivenessWatchdog(ctx)
	}

	// Exit-visibility: log what triggered the shutdown. The wrapped cancel
	// function captures a stack trace at the moment it is first invoked. If
	// cancel() was never called (e.g. the parent event.Ctx() was cancelled
	// by a signal or panic recovery in SetOnSignals), the shutdown goroutine
	// reports that instead.
	go func() {
		<-ctx.Done()
		source, _ := cancelSource.Load().(string)
		if source == "" {
			source = "context cancelled by parent (signal or event.Set())"
		}
		tlog("[provider] shutting down: main context cancelled\n")
		critLog("SIGNAL: context cancelled — draining goroutines\nsource:\n%s", source)
	}()

	// subnet claim wallet (sn/PLAN.md 7.3, decision D-2): validate the
	// ss58 coldkey locally and idempotently register it with the platform
	// before providing starts. A failure warns and does not block
	// providing — the wallet may already be set from a previous run, and
	// the call can be retried any time with `provider wallet set`.
	//
	// The main network requires the coldkey's signature, so the same proof
	// flags as `provider wallet set` apply here. Without one the request is
	// unsigned and refused unless the operator opted in.
	if coldkeySs58, walletErr := opts.String("--wallet"); walletErr == nil && coldkeySs58 != "" {
		walletProof, proofErr := snWalletProofFromOpts(opts)
		if proofErr != nil {
			fmt.Printf("subnet wallet not set: %s\n", proofErr)
			fmt.Printf("continuing to provide.\n")
		} else if walletProof.SeedFile != "" || walletProof.Message != "" || walletProof.Signature != "" {
			// The coldkey seed must not sit on a provider node and be used on
			// every start, restart and update; a pasted proof expires in
			// minutes and would be refused on the next start anyway. Prove the
			// coldkey on the operator's own machine with `provider wallet set`.
			fmt.Printf("subnet wallet not set: signing the wallet proof is not done while providing; run `provider wallet set <coldkey_ss58> --coldkey_seed_file=<path>` on your own machine\n")
			fmt.Printf("continuing to provide.\n")
		} else if walletProof.unsigned() {
			legacyNetwork, _ := opts.Bool("--legacy-network-wallet")
			if err := legacyNetworkWalletGate(legacyNetwork, "provide --wallet"); err != nil {
				fmt.Printf("subnet wallet not set: %s\n", err)
				fmt.Printf("continuing to provide.\n")
			} else {
				walletClientStrategy := newProviderPlatformStrategy(ctx, apiUrl)
				if err := snSetWalletSigned(ctx, walletClientStrategy, apiUrl, coldkeySs58, walletProof); err != nil {
					fmt.Printf("subnet wallet not set: %s\n", err)
					fmt.Printf("continuing to provide. Retry with: provider wallet set <coldkey_ss58> --legacy-network-wallet\n")
				}
			}
		} else {
			walletClientStrategy := newProviderPlatformStrategy(ctx, apiUrl)
			if err := snSetWalletSigned(ctx, walletClientStrategy, apiUrl, coldkeySs58, walletProof); err != nil {
				fmt.Printf("subnet wallet not set: %s\n", err)
				fmt.Printf("continuing to provide. Retry with: provider wallet set <coldkey_ss58> followed by the same proof flags\n")
			}
		}
	}

	// Hourly pulse: wakes all stalled transports and proxies so they retry
	// connections without needing a provider restart.
	go hourlyPulseLoop(ctx, time.Hour, hourlyPulseRetry)

	nodeName := strings.TrimSpace(os.Getenv("URNETWORK_NODE_NAME"))

	// Clear a proxy.lock left by the previous image before the goroutines below
	// can take one of their own. A hot swap execs in place, so the pid survives
	// and the old lock reads as held-by-a-live-holder. Cleanup removes a lock
	// stamped at or before this process's start, inclusive, so running it later
	// could delete a lock this image took inside the startup second.
	cleanStaleSelfProxyLock()
	startClientIdentityService(ctx)
	go connect.HandleError(func() { runHealthHeartbeat(ctx, provideStartTime, os.Getenv("URNETWORK_PROFILE")) })
	go connect.HandleError(func() { runHeldWhy(ctx, apiUrl) })
	go connect.HandleError(func() { runJWTRefresher(ctx, apiUrl) })
	go connect.HandleError(func() { runEarningWindows(ctx) })
	startLifetimeCollector(ctx)
	go connect.HandleError(func() { runProfitHeartbeat(ctx) })
	go connect.HandleError(func() { runBackendHealthLog(ctx) })
	go connect.HandleError(func() { runBillableRateWriter(ctx) })
	go connect.HandleError(func() { runNodeSnapshotSampler(ctx) })
	if os.Getenv("NOTIFY_SOCKET") != "" {
		go runSystemdProxyStatus(ctx)
	}

	// The baseline recorder. Started here, beside the other long-lived
	// samplers and tied to the SAME ctx, so it stops when the provider stops:
	// a recorder that outlives its process would be a second writer on the file
	// after a hot swap promoted the candidate. baselineStart writes the start
	// mark before launching the goroutine, because a sample with no start beside
	// it cannot be told apart from one the operator never had.
	baselineStart(ctx, currentVersionForBaseline(), previousVersionForBaseline())

	proxyURLs := resolveProxyURLs(opts)
	proxyURLRefresh := resolveDuration(opts, "--proxy_url_refresh", "PROXY_URL_REFRESH", 1*time.Hour)
	proxyURLMax := resolveInt(opts, "--proxy_url_max", "PROXY_URL_MAX", 500)
	cleanupScope := resolveString(opts, "--proxy_dead_cleanup_scope", "PROXY_DEAD_CLEANUP_SCOPE", "url")
	cleanupInterval := resolveDuration(opts, "--proxy_dead_cleanup_interval", "PROXY_DEAD_CLEANUP_INTERVAL", 6*time.Hour)
	// Self-heal defaults OFF: the pressure-based load shedding system is opt-in
	// via URNETWORK_SELF_HEAL=1 or `urnet-tools self-heal on`.
	selfHealEnabled := os.Getenv("URNETWORK_SELF_HEAL") == "1"
	// Proxy audit defaults OFF (observe mode): enabled via URNETWORK_PROXY_AUDIT=1
	// or `urnet-tools proxy audit on` at runtime without restarting.
	proxyAuditEnabled := resolveProxyAuditEnabled(os.Getenv("URNETWORK_PROXY_AUDIT") == "1")

	// Extract API host:port for the reachability probe (from the chosen
	// network's API URL, already resolved above via resolveApiUrl).
	apiProbeHost, apiProbePort := apiProbeHostPort(apiUrl)
	// Wrapped in connect.HandleError so a panic in paceMonitor degrades to
	// "that one loop dies" instead of taking the whole provider process down,
	// consistent with every other fleet background loop (#12 fault isolation).
	go connect.HandleError(func() { paceMonitor(ctx) })

	// Declared here (rather than next to the startup loop below) so
	// provideWithProxy can close over them directly: on a permanent give-up,
	// it needs to remove its own entry to make itself eligible for re-add by
	// the next reload() reconciliation pass. Both the initial startup loop
	// and ProxyReloader share this same map/mutex pair.
	var proxyCancelMu sync.Mutex
	proxyCancelMap := map[string]context.CancelFunc{}

	// Open or create the single durable client key seed before any slot starts,
	// so simultaneous first starts and concurrent slots never mint separate
	// unrecoverable keys.
	ownedClientKeySeed, err := ensureProviderClientKeySeed()
	if err != nil {
		shmLogFatal(20, "[provider] stored client key unusable: %v", err)
	}

	provideWithProxy := func(proxyCtx context.Context, proxySettings *connect.ProxySettings, isNative bool, isURLSourced bool) {
		var trafficReady atomic.Pointer[func() bool]
		if proxySettings == nil {
			proxyCtx = withProxyLaunchGen(proxyCtx, beginProxyLaunch("direct"))
			authWatch, stopWatch := context.WithCancel(proxyCtx)
			watched := make(chan struct{})
			go func() {
				defer close(watched)
				globalOfflineNotice.watch(authWatch, func() bool { check := trafficReady.Load(); return check != nil && (*check)() })
			}()
			defer func() { stopWatch(); <-watched }()
		}
		clientStrategySettings := providerClientStrategySettings(apiUrl)
		clientStrategySettings.ProxySettings = proxySettings
		// Share pools and probes. Transport races exclude directory dialers.
		clientStrategySettings.SetExtenderFallback(globalConnectionRecovery)
		// the slot's udp: its proxy's relay while the proxy carries udp, and
		// tcp only when it does not (proxy_slot_udp.go). It exists only for a
		// proxied slot, so the direct slot keeps its own sockets and the
		// extender role it alone can hold.
		var slotUdp *proxySlotUdp
		if proxySettings != nil {
			slotUdp = newProxySlotUdp(proxyCtx, proxySettings, nil, globalProxyUDPCheck, func(mode proxySlotUdpMode, cause error, retry time.Duration) {
				reportProxySlotUdp(proxySettings, mode, cause, retry)
			})
			defer slotUdp.close()
			defer trackProxyUDPSlot(slotUdp)()
		}
		clientSettings := connect.DefaultClientSettings()
		applyIdentityPeerSettings(clientSettings, proxySettings)
		if clientSettings.ContractManagerSettings != nil {
			if proxySettings != nil {
				clientSettings.ContractManagerSettings.ProxyDescription = fmt.Sprintf("proxy[%d] (%s)", proxySettings.Index, redactedProxyAddress(proxySettings.Address))
			} else if isNative {
				clientSettings.ContractManagerSettings.ProxyDescription = "proxy[0] (direct)"
			}
		}
		// Load previously-persisted long-lived identity material — the
		// Ed25519 client-key seed and the sequence-level TLS server
		// cert + private key. A missing file is a fresh install: the client
		// generates fresh values and we save them back after construction.
		// Any other failure refuses this slot, because starting without the
		// stored key would make the client mint a new one and the provider
		// would write it over the file.
		if err := loadProviderIdentityMaterialContext(proxyCtx, clientSettings); err != nil {
			if proxyCtx.Err() == nil {
				tlog("❌ [provider] %v. Refusing to start this slot so the stored identity is not replaced.\n", err)
			}
			return
		}
		clientSettings.ClientKeySeed = append([]byte(nil), ownedClientKeySeed...)
		enableProviderEncryption(clientSettings)
		localUserNatSettings := connect.DefaultLocalUserNatSettings()

		connect.ApplyAutoTuning(clientSettings, localUserNatSettings)
		applyLowmodeSettings(clientSettings, localUserNatSettings)
		applyTurboSettings(clientSettings, localUserNatSettings)

		applyTurboMemoryLimit(effectiveProfile(), maxMemory)
		applyEcoSettings(maxMemory)
		ensureMemoryLimit(maxMemory)
		// First proxy goroutine: the tier/profile limits are in place now, so
		// this is the first point where the soft memory limit in force is the
		// one this process will actually run under. Read at the old call site
		// (before the first launch) it saw no limit at all on every auto, eco,
		// turbo and default node, because the tier code sets GOMEMLIMIT here.
		resourceConfigWarningsOnce()
		applyIdentityNatConnectSettings(localUserNatSettings, clientStrategySettings.ConnectSettings, slotUdp)
		remoteUserNatProviderSettings := connect.DefaultRemoteUserNatProviderSettings()

		var clientStrategy *connect.ClientStrategy
		if proxySettings == nil {
			// The direct slot honours the operator's private extender override
			// (URNETWORK_PRIVATE_EXTENDER* or `urnet-tools extender private`).
			// Proxied slots keep their discovered extenders.
			var err error
			clientStrategy, err = newProviderClientStrategy(proxyCtx, clientStrategySettings)
			if err != nil {
				if proxyCtx.Err() == nil {
					tlog("❌ [provider] invalid private extender configuration: %v. Refusing to start the direct slot so traffic does not bypass the private extender; fix it or clear it with `urnet-tools extender private clear`.\n", err)
				}
				return
			}
		} else {
			clientStrategy = connect.NewClientStrategy(proxyCtx, clientStrategySettings)
		}
		probeTag := "proxy"
		if isNative {
			probeTag = "direct"
		}
		startSmartDialerProbes(proxyCtx, clientStrategy, apiUrl, probeTag)

		// Plumb the out-of-band peer-client-key fetcher so each
		// per-peer encryption session can cross-check the
		// contract-supplied public client key against the
		// canonical value served by the platform's unauthenticated
		// `/key/<peerId>` API. Today the session only logs on
		// mismatch; the contract value is still trusted, but
		// operators get an early-warning signal for a substitution
		// attack. Skipped if `EncryptionSettings` is nil
		// (encryption disabled).
		if clientSettings.EncryptionSettings != nil && clientSettings.EncryptionSettings.NewPeerClientPublicKeyFetcher == nil {
			clientSettings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(peerId connect.Id) func(context.Context) ([]byte, error) {
				return func(fetchCtx context.Context) ([]byte, error) {
					r, err := connect.HttpGetWithStrategy(
						fetchCtx,
						clientStrategy,
						fmt.Sprintf("%s/key/%s", apiUrl, peerId),
						"",
						&connect.GetClientKeyResult{},
						connect.NewNoopApiCallback[*connect.GetClientKeyResult](),
					)
					if err != nil {
						return nil, err
					}
					return r.PublicKey, nil
				}
			}
		}

		byClientJwt, clientId, _, err := func() (string, connect.Id, bool, error) {
			// Consecutive auth failures (network errors, API timeouts, or token
			// rejection). After maxAuthFailures the proxy gives up and goes offline
			// until the next hourly pulse.
			// "Jwt does not exist" is a configuration issue, not a network/token
			// error — it retries indefinitely until the user runs 'urnetwork auth'.
			//
			// A proxy that has never once succeeded gets a much shorter leash
			// than one with a proven track record: on a free list that's mostly
			// open-port-but-broken entries, ten retries against something that's
			// never worked even once is ten auth-rate-limiter slots spent
			// re-confirming what's already very likely true, instead of being
			// spent discovering whether a fresh, untried candidate works.
			const provenMaxAuthFailures = 10
			const unprovenMaxAuthFailures = 3
			maxAuthFailures := provenMaxAuthFailures
			if proxySettings != nil && !globalProvenProxies.HasSucceeded(proxySettings.Key()) {
				maxAuthFailures = unprovenMaxAuthFailures
			}
			authFailures := 0
			deferredFailures := 0
			// Per-attempt measurements for this retry ladder: how long the
			// attempt waited for an admission slot, how long the attempt itself
			// ran, its raw error, and whether it was cut short by the connect
			// deadline (slow rather than broken).
			var admitWait time.Duration
			var attemptDuration time.Duration
			var attemptErr error
			var cutShortByDeadline bool
			// Slow attempts (cut short by the deadline) and genuine failures
			// are counted separately: a slow-but-working proxy must not have
			// its attempts advance the give-up budget that ends in eviction.
			// Both counters share the same ceiling, so the ladder still
			// terminates for a proxy that only ever times out.
			cutShortAttempts := 0
			// slowRetryCycles counts consecutive slow (deadline-cut) give-up
			// cycles for the non-URL retry ramp. It is deliberately NOT
			// persisted: the persisted-state guard routes back through the
			// genuine-failure path, which clears it and continues on the
			// authFailures-based delay.
			slowRetryCycles := 0
			// genuineRetryCycles counts consecutive genuine (non-slow) give-up
			// cycles for the non-URL retry ramp's daily gate. authFailures is
			// pinned near its ceiling after each cycle (see below) rather than
			// growing without bound or resetting to 0, so it can no longer
			// drive the ramp math itself; this dedicated counter does.
			genuineRetryCycles := 0

			// Restart storm guard: if persisted slow-retry state shows
			// this proxy was recently attempted (or is dropped), skip the
			// fast-retry phase entirely. Without this, 356 dead proxies
			// would each run 10 fast auth attempts on restart — 3,560
			// unthrottled calls before any slow-retry code runs.
			if proxySettings != nil && !isURLSourced {
				if globalProxySlowRetryState.WasDropped(proxySettings.Key()) || globalProxySlowRetryState.TimeUntilNextAttempt(proxySettings.Key()) > 0 {
					authFailures = maxAuthFailures
				}
			}
			for {
				var err error
				var byClientJwt string
				var clientId connect.Id
				var reused bool

				// Per-attempt state must be fresh for this iteration: the
				// previous attempt's measurements and cut-short classification
				// describe a DIFFERENT error (e.g. a probe failure on this
				// iteration) and must not leak into its accounting.
				admitWait = 0
				attemptDuration = 0
				attemptErr = nil
				cutShortByDeadline = false

				// Only URL-sourced proxies get the pre-auth SOCKS5 reachability probe.
				// File/internal lists are operator-curated (paid) endpoints that should
				// always attempt auth; the probe exists to cheaply skip dead entries in
				// large free URL lists before spending a shared auth-rate-limiter slot.
				// URL-sourced proxies additionally carry a recorded stage-1 table score;
				// a below-bar score blocks auth even when the proxy is momentarily
				// reachable, so a quality-rejected entry cannot spend auth slots.
				if proxySettings != nil && isURLSourced && !urlProxyPassesAdmission(proxyCtx, proxySettings.Address) {
					// Either the proxy isn't speaking SOCKS5 right now (dead port,
					// broken service, captive portal — a dead local hop, not a signal
					// about the API's health), or its recorded stage-1 score is below
					// the quality bar. Both mean: skip the auth attempt (and the
					// shared rate limiter) entirely rather than spending a slot and
					// reporting a timeout that would falsely look like the API is
					// overloaded and throttle every other proxy's auth rate for no
					// reason.
					cfg := resolveProxyTableProbeConfig()
					if score, ok := cachedProxyURLScore(proxySettings.Address); ok && cfg.Enabled && score < cfg.PassBar {
						// QUALITY rejection: the recorded score is below
						// the bar AND the kill switch is ON. This is a filter, not a
						// failure of auth or reachability — it must not count in
						// authFailures, RecordFailure, or RecordGiveUp, and must never
						// trigger evictProxyURLAddress (a below-bar proxy is alive,
						// just not good enough; blacklisting it for 24h is wrong).
						// Exit the retry loop with a distinguishable error so the
						// give-up path below skips the accounting; the next fetch
						// cycle re-grades the entry (and the merge drops it from the
						// desired set) and a later score above the bar re-admits it.
						//
						// The cfg.Enabled guard is load-bearing: with the kill switch
						// OFF the gate never rejects on score (urlProxyPassesAdmission
						// skips it), so a gate failure here means the proxy is DEAD —
						// labeling it a quality rejection would suppress the give-up/
						// eviction/backoff machinery and the address would churn on
						// every reload forever.
						return "", connect.Id{}, false, fmt.Errorf("%w: %s (score %.2f)", errProxyURLBelowBar, redactedProxyAddress(proxySettings.Address), score)
					}
					err = fmt.Errorf("proxy unreachable: %s", redactedProxyAddress(proxySettings.Address))
				} else {
					// Weight this wait by the proxy's lifetime failure count
					// (persists across the 15-minute URL-source requeue, unlike
					// the local authFailures counter) so a chronically dead
					// address doesn't keep re-entering the lottery at full
					// "untried" priority every time it comes back.
					admitFailureCount := authFailures
					if proxySettings != nil {
						admitFailureCount = globalProxyFailureHistory.FailureCount(proxySettings.Key())
					}
					// Acquire slow-retry semaphore before admission gate so
					// at most slowRetryMaxConcurrent slow-retry proxies can
					// be in the auth pipeline at once. Select on proxyCtx
					// so a cancelled proxy doesn't hang on the semaphore.
					// The direct connection (proxySettings == nil) is the
					// provider's own identity, not a paid/free proxy: it must
					// never queue behind slow or dead proxies for a shared
					// 3-slot semaphore, even if it enters slow-retry mode
					// itself.
					useSemaphore := usesSlowRetrySemaphore(proxySettings != nil, isURLSourced, authFailures, maxAuthFailures, slowRetryCycles, genuineRetryCycles)
					if useSemaphore {
						select {
						case slowRetrySemaphore <- struct{}{}:
						case <-proxyCtx.Done():
							return "", connect.Id{}, false, proxyCtx.Err()
						}
					}
					admitStart := time.Now()
					release, waitErr := globalProxyAdmissionGate.Admit(proxyCtx, admitFailureCount)
					admitWait = time.Since(admitStart)
					if waitErr != nil {
						if useSemaphore {
							<-slowRetrySemaphore
						}
						return "", connect.Id{}, false, waitErr
					}
					identityKey := jwtStoreKey(proxySettings)
					attemptStart := time.Now()
					authCtx := proxyCtx
					var lookupFailed func() bool
					if proxySettings == nil {
						authCtx, lookupFailed = connect.WithPlatformLookupReport(proxyCtx)
					}
					byClientJwt, clientId, reused, err = provideAuth(authCtx, clientStrategy, apiUrl, opts, nodeName, identityKey)
					attemptDuration = time.Since(attemptStart)
					attemptErr = err
					release()
					// Decide, from the MEASURED duration, whether the connect
					// deadline cut this dial short. Such an attempt is slow, not
					// broken: it must not read as a proxy failure and must not drag
					// the shared auth rate down. Otherwise proxy latency turns into
					// a failure spiral — the rate drops, every remaining proxy
					// waits longer, and those wait past the deadline in turn.
					cutShortByDeadline = authTimeoutCutShortThreshold <= attemptDuration && isTimeoutFamilyError(attemptErr)
					// Limit concurrent slow-retry auth attempts to avoid
					// thundering-herd: a box with hundreds of dead proxies
					// would otherwise overwhelm the auth API on each daily
					// cycle, potentially causing genuine proxies to fail too.
					// Release immediately after auth — the slot must not be
					// held across the 24h sleep in the slow-retry block below.
					if useSemaphore {
						<-slowRetrySemaphore
					}
					if proxySettings != nil {
						// status shows a failed login as such instead of as
						// connecting; a slow attempt has not failed
						if !cutShortByDeadline {
							connect.NoteProxyLogin(proxySettings.Index, err)
						}
						if err == nil {
							globalProvenProxies.MarkSucceeded(proxySettings.Key())
							globalProxyFailureHistory.Reset(proxySettings.Key())
							// Clear any slow-retry state for a proxy that
							// just recovered — prevents stale "previously
							// dropped" log messages on next restart.
							globalProxySlowRetryState.ClearDropped(proxySettings.Key())
						}
						// An expired account token is a local check, not a
						// result from the API or a fault of the proxy.
						if !cutShortByDeadline && !errors.Is(err, ErrTokenInvalid) {
							globalAuthRateLimiter.ReportResultForProxy(err, globalProvenProxies.HasSucceeded(proxySettings.Key()))
						}
					} else if !errors.Is(err, ErrTokenInvalid) {
						// Direct (non-proxy) path: there is no proxy whose
						// latency could fake an API overload, so a sustained
						// timeout-family error IS an overload signal — report
						// it to the shared limiter even when the attempt was
						// cut short by the connect deadline.
						globalAuthRateLimiter.ReportResult(err)
						if err != nil && proxyCtx.Err() == nil {
							globalOfflineNotice.failedAttempt(lookupFailed())
						} else if err == nil {
							globalOfflineNotice.signedIn()
						}
					}
					if err == nil {
						if reused {
							fmt.Printf("♻️ client_id: %s (reused)\n", clientId)
						} else {
							fmt.Printf("✨ client_id: %s (new)\n", clientId)
						}
						return byClientJwt, clientId, reused, nil
					}
				}

				if quarantine, ok, quarantineErr := quarantineRejectedOperatorSignIn(opts, err); ok {
					fmt.Fprintf(os.Stderr, "provider network sign-in was rejected; set it aside at %s and exiting %d so the supervisor signs in again\n", quarantine.Path, providerQuarantinedExitCode)
					os.Exit(providerQuarantinedExitCode)
				} else if quarantineErr != nil {
					fmt.Fprintf(os.Stderr, "provider rejected network sign-in could not be set aside: %v\n", quarantineErr)
				}

				if errors.Is(err, ErrTokenInvalid) {
					// A slot never exits the process. Park it until a new
					// account token is on disk, then try again.
					authFailures = 0
					if waitErr := waitForAccountToken(proxyCtx, accountTokenPoll); waitErr != nil {
						return "", connect.Id{}, false, waitErr
					}
					continue
				}

				var damaged *damagedStoredIdentity
				if errors.As(err, &damaged) {
					account, readErr := readAccountJWT()
					if readErr == nil {
						recoveryKey := jwtStoreKey(proxySettings)
						decision, salvaged, confirmErr := handleDamagedSavedIdentity(
							proxyCtx,
							damaged,
							account,
							recoveryKey,
							globalClientJWTStore,
							func(rctx context.Context, bearer string, clientID connect.Id) (string, error) {
								release, admitErr := globalProxyAdmissionGate.Admit(rctx, 0)
								if admitErr != nil {
									return "", admitErr
								}
								defer release()
								checkCtx, cancel := context.WithTimeout(rctx, proxyJWTRenewTimeout)
								defer cancel()
								token, renewErr := renewClientJWTFn(checkCtx, apiUrl, bearer, clientID, providerDescription(nodeName), clientStrategy)
								globalAuthRateLimiter.ReportResult(renewErr)
								return token, renewErr
							},
							sessionRecoverySleep,
							func() bool {
								latest, err := readAccountJWT()
								return err == nil && latest == account && identityCurrent(proxyCtx, recoveryKey) && !isHotSwapDraining.Load()
							},
						)
						if decision == salvagedDamagedIdentity {
							tlog("[identity] %s: saved login renewed after a gone reply (client_id %s)\n", proxyKeyDisplay(recoveryKey), salvaged.ClientID)
							continue
						}
						if decision == retryDamagedIdentity {
							tlog("[identity] %s: saved login confirmation deferred (%s), keeping saved identity\n", proxyKeyDisplay(recoveryKey), redactedErrorMessage(confirmErr))
							deferredFailures++
							retryDelay := startupRenewalRetryDelay(confirmErr, deferredFailures)
							if wait := recoveryCurrentWait(account, recoveryKey, time.Now()); wait > retryDelay {
								retryDelay = wait
							}
							select {
							case <-proxyCtx.Done():
								return "", connect.Id{}, false, proxyCtx.Err()
							case <-time.After(retryDelay):
								continue
							}
						}
						cfg := proxyJWTWatcherConfig{
							IdentityKey:    recoveryKey,
							Description:    providerDescription(nodeName),
							DescribeFn:     func() string { return providerDescription(nodeName) },
							ApiURL:         apiUrl,
							ClientStrategy: clientStrategy,
							ProxyIndex:     0,
						}
						if proxySettings != nil {
							cfg.ProxyIndex = proxySettings.Index
						}
						next, reason := recoverDamagedIdentity(proxyCtx, cfg, account, damaged.Entry)
						if next.ByClientJWT != "" {
							tlog("[identity] %s: stored replacement (client_id %s) for unusable saved login\n", proxyKeyDisplay(recoveryKey), next.ClientID)
							continue
						}
						tlog("[identity] %s: unusable saved login replacement deferred (%s), keeping saved identity\n", proxyKeyDisplay(recoveryKey), reason)
						deferredFailures++
						retryDelay := startupRenewalRetryDelay(err, deferredFailures)
						if wait := recoveryCurrentWait(account, recoveryKey, time.Now()); wait > retryDelay {
							retryDelay = wait
						}
						select {
						case <-proxyCtx.Done():
							return "", connect.Id{}, false, proxyCtx.Err()
						case <-time.After(retryDelay):
							continue
						}
					}
				}

				var deferred *storedRenewalFailure
				if errors.As(err, &deferred) {
					if proxySettings != nil {
						tlog("[proxy][init] proxy[%d] (%s) saved login renewal deferred (%s), keeping saved identity\n",
							proxySettings.Index, redactedProxyAddress(proxySettings.Address), redactedErrorMessage(deferred.error))
					} else if isNative {
						tlog("[proxy][init] proxy[0] (direct) saved login renewal deferred (%s), keeping saved identity\n", redactedErrorMessage(deferred.error))
					} else {
						tlog("[init] saved login renewal deferred (%s), keeping saved identity\n", redactedErrorMessage(deferred.error))
					}
					if proxySettings != nil && isRenewalTransportFailure(deferred.error) {
						// A transport failure through the proxy is the proxy path's
						// failure too, so the normal ladder below counts it and a URL
						// proxy with a broken path is given up instead of holding its place.
					} else {
						deferredFailures++
						retryDelay := startupRenewalRetryDelay(deferred.error, deferredFailures)
						if account, readErr := readAccountJWT(); readErr == nil {
							if wait := recoveryCurrentWait(account, jwtStoreKey(proxySettings), time.Now()); wait > retryDelay {
								retryDelay = wait
							}
						}
						select {
						case <-proxyCtx.Done():
							return "", connect.Id{}, false, proxyCtx.Err()
						case <-time.After(retryDelay):
							continue
						}
					}
				}

				if strings.Contains(err.Error(), "Jwt does not exist") {
					authFailures = 0
					fmt.Printf("Authentication missing. Please run 'urnetwork auth' to configure your provider.\n")
					retryDelay := 30 * time.Second
					select {
					case <-proxyCtx.Done():
						return "", connect.Id{}, false, proxyCtx.Err()
					case <-time.After(retryDelay):
						continue
					}
				}

				// A deadline-cut attempt is slow, not broken: it must not move
				// the give-up budget that ends in eviction or the 14-day drop,
				// but it still counts toward the ladder's own ceiling so the
				// loop terminates for a proxy that only ever times out.
				if cutShortByDeadline {
					cutShortAttempts++
				} else {
					authFailures++
				}
				if proxySettings != nil {
					// Only genuine failures count against the proxy's history. A
					// dial cut off by the connect deadline is slow, not broken;
					// recording it would demote the proxy in the admission lottery
					// and start a spiral of longer waits and more timeouts.
					if !cutShortByDeadline {
						globalProxyFailureHistory.RecordFailure(proxySettings.Key())
					}
				}
				if authFailures >= maxAuthFailures || cutShortAttempts >= maxAuthFailures {
					// The ladder ended either on genuine failures or on slow
					// (deadline-cut) attempts. When the slow budget filled
					// first, the proxy is slow, not broken: it must not enter
					// the give-up accounting that ends in eviction (URL) or
					// the 14-day drop (non-URL).
					gaveUpOnSlow := cutShortByDeadline && cutShortAttempts >= maxAuthFailures && authFailures < maxAuthFailures
					ladderAttempts := authFailures + cutShortAttempts
					cause := classifyAuthFailureCause(err, proxySettings != nil)
					// One diagnostic line per give-up, with the raw error and the
					// measured split between waiting for an admission slot and the
					// attempt itself, so latency can be told apart from a refusal.
					if proxySettings != nil {
						tlog("[proxy][auth] proxy[%d] (%s) attempts=%d admit_wait=%s attempt=%s cut_short=%t err=%s\n",
							proxySettings.Index, redactedProxyAddress(proxySettings.Address), ladderAttempts,
							formatSeconds(admitWait), formatSeconds(attemptDuration), cutShortByDeadline, redactedErrorMessage(attemptErr))
					} else {
						tlog("[proxy][auth] direct attempts=%d admit_wait=%s attempt=%s cut_short=%t err=%s\n",
							ladderAttempts, formatSeconds(admitWait), formatSeconds(attemptDuration), cutShortByDeadline, redactedErrorMessage(attemptErr))
					}
					// URL-sourced (free lists) keep the short leash: give up and let
					// the requeue path bring them back later, so a huge mostly-dead
					// list does not pin a goroutine per entry.
					// Operator-curated proxies (file/internal) get a slow retry
					// with a 14-day ceiling: daily attempts give brief outages a
					// chance to recover, but truly dead proxies are dropped from
					// the active pool after two weeks. The proxy remains in the
					// config file and will be retried fresh on the next provider
					// restart. The native direct connection (proxySettings == nil)
					// is excluded — it is a single endpoint, not a paid proxy list.
					if isURLSourced {
						// Slow-shielding is a reward for a proven track record,
						// not a blanket amnesty for anything that hangs until
						// the deadline: an entry that has NEVER once succeeded
						// gets no signal from "slow" beyond "still unproven,"
						// and shielding it would retry forever with backoff
						// instead of ever reaching the normal give-up/eviction
						// path that a never-worked entry should take.
						if gaveUpOnSlow && globalProvenProxies.HasSucceeded(proxySettings.Key()) {
							// Slow, not broken: do not enter give-up accounting.
							// The outer handler recognizes the sentinel and
							// backs off + requeues without RecordGiveUp, so a
							// slow-but-working list entry is never evicted.
							return "", connect.Id{}, false, fmt.Errorf("%w: %s", errProxyURLSlowCutShort, redactedProxyAddress(proxySettings.Address))
						}
						return "", connect.Id{}, false, fmt.Errorf("authentication failed after %d attempts — %s: %w", maxAuthFailures, cause, err)
					}
					if gaveUpOnSlow {
						// Non-URL slow give-up: bounded slow retry WITHOUT the
						// 14-day drop clock. The delay ramps 5m/10m/15m then
						// daily, so a slow-but-working paid/direct proxy keeps
						// trying on that schedule instead of being dropped
						// from the active pool for being slow. Never
						// RecordSlowRetryStart/ShouldDrop/MarkDropped here.
						// The ramp advances on slowRetryCycles, NOT on
						// authFailures. cutShortAttempts is set to one below
						// its ceiling (not zeroed) so exactly ONE further
						// attempt — of either kind — re-enters this block,
						// correctly classified by its own outcome: one attempt
						// per ramp step, matching the pre-existing cadence,
						// instead of replaying a full ladder of up to
						// maxAuthFailures attempts every cycle. authFailures
						// is left untouched (it was already < maxAuthFailures
						// to have reached this branch), so a genuine failure
						// on that one attempt still needs its own share of the
						// ceiling before it can end in a genuine give-up — a
						// stale ceiling must not make it read as slow.
						slowRetryCycles++
						slowDelay := proxyAuthSlowRetryDelay(slowRetryCycles)
						if proxySettings != nil {
							tlog("[proxy][slow-retry] proxy[%d] (%s) auth slow after %d attempts (%s); retrying in %s (not counted as a drop)\n",
								proxySettings.Index, redactedProxyAddress(proxySettings.Address), ladderAttempts, cause, formatDuration(slowDelay))
						} else if isNative {
							tlog("[proxy][slow-retry] proxy[0] (direct) auth slow after %d attempts (%s); retrying in %s (not counted as a drop)\n",
								ladderAttempts, cause, formatDuration(slowDelay))
						}
						cutShortAttempts = maxAuthFailures - 1
						select {
						case <-proxyCtx.Done():
							return "", connect.Id{}, false, proxyCtx.Err()
						case <-time.After(slowDelay):
							continue
						}
					}
					// Persist slow-retry start time (survives reboots) and
					// check if this proxy has exceeded the 14-day drop window.
					// The genuine-failure path owns the persisted ramp: clear
					// the local slow-cycle counter so the semaphore condition
					// and the delay both fall back to the authFailures-based
					// accounting.
					slowRetryCycles = 0
					// genuineRetryCycles drives the ramp/daily-gate math below
					// instead of authFailures: authFailures is pinned one
					// below its ceiling (not left at/above it) so exactly ONE
					// further attempt — of either kind — re-enters this
					// give-up branch, correctly classified by its own outcome.
					// Leaving authFailures >= maxAuthFailures permanently (the
					// pre-fix behavior) made every later attempt's gaveUpOnSlow
					// check read authFailures < maxAuthFailures as false
					// forever, so a slow-but-working proxy could never be
					// reclassified as slow again after one genuine give-up —
					// it kept retrying every ~5 minutes instead of ramping to
					// the daily cadence, while the 14-day drop clock still
					// advanced underneath it.
					genuineRetryCycles++
					authFailures = maxAuthFailures - 1
					cutShortAttempts = maxAuthFailures - 1
					if proxySettings != nil {
						startedAt := globalProxySlowRetryState.RecordSlowRetryStart(proxySettings.Key())
						if globalProxySlowRetryState.ShouldDrop(proxySettings.Key()) {
							globalProxySlowRetryState.MarkDropped(proxySettings.Key())
							dropAge := time.Since(startedAt)
							tlog("[proxy][slow-retry] proxy[%d] (%s) dropped after %s of continuous failure (%d give-up cycles); removed from active pool\n",
								proxySettings.Index, redactedProxyAddress(proxySettings.Address), formatDuration(dropAge), genuineRetryCycles)
							// Clean up proxyCancelMap so the reloader can
							// relaunch this proxy if the operator refreshes
							// the proxy list.
							deleteProxyCancelIfCurrent(&proxyCancelMu, proxyCancelMap, proxyCtx, proxySettings.Key())
							return "", connect.Id{}, false, fmt.Errorf("proxy dropped after %s of continuous failure — %s", formatDuration(dropAge), cause)
						}
						// The 24h daily gate only applies after the first 3
						// slow retries (which use the 5m/10m/15m ramp via
						// proxyAuthSlowRetryDelay). Before that, fall through
						// to the ramp delay directly.
						if genuineRetryCycles > slowRetryRampAttempts && !globalProxySlowRetryState.RecordSlowRetryAttempt(proxySettings.Key()) {
							// Not time yet — sleep precisely until the
							// daily interval elapses from the last attempt.
							waitTime := globalProxySlowRetryState.TimeUntilNextAttempt(proxySettings.Key())
							tlog("[proxy][slow-retry] proxy[%d] (%s) auth still failing after %d cycles (%s); already attempted recently, next check in %s\n",
								proxySettings.Index, redactedProxyAddress(proxySettings.Address), genuineRetryCycles, cause, formatDuration(waitTime))
							dailyTimer := time.NewTimer(waitTime)
							select {
							case <-proxyCtx.Done():
								dailyTimer.Stop()
								return "", connect.Id{}, false, proxyCtx.Err()
							case <-dailyTimer.C:
								continue
							}
						}
					}
					slowDelay := proxyAuthSlowRetryDelay(genuineRetryCycles)
					if proxySettings != nil {
						tlog("[proxy][init] proxy[%d] (%s) auth still failing after %d cycles (%s); retrying in %s\n",
							proxySettings.Index, redactedProxyAddress(proxySettings.Address), genuineRetryCycles, cause, formatDuration(slowDelay))
					} else if isNative {
						tlog("[proxy][init] proxy[0] (direct) auth still failing after %d cycles (%s); retrying in %s\n",
							genuineRetryCycles, cause, formatDuration(slowDelay))
					} else {
						tlog("[init] auth still failing after %d cycles (%s); retrying in %s\n",
							genuineRetryCycles, cause, formatDuration(slowDelay))
					}
					select {
					case <-proxyCtx.Done():
						return "", connect.Id{}, false, proxyCtx.Err()
					case <-time.After(slowDelay):
						continue
					}
				}

				retryDelay := proxyAuthRetryDelay(err, authFailures)
				if proxySettings != nil {
					tlog("[proxy][init] proxy[%d] (%s) auth failed (attempt %d/%d): %s. Will retry in %.2fs\n",
						proxySettings.Index, redactedProxyAddress(proxySettings.Address), authFailures, maxAuthFailures, redactedErrorMessage(err), float64(retryDelay/time.Millisecond)/1000.0)
				} else if isNative {
					tlog("[proxy][init] proxy[0] (direct) auth failed (attempt %d/%d): %s. Will retry in %.2fs\n",
						authFailures, maxAuthFailures, redactedErrorMessage(err), float64(retryDelay/time.Millisecond)/1000.0)
				} else {
					tlog("[init] auth failed (attempt %d/%d): %s. Will retry in %.2fs\n", authFailures, maxAuthFailures, redactedErrorMessage(err), float64(retryDelay/time.Millisecond)/1000.0)
				}
				select {
				case <-proxyCtx.Done():
					return "", connect.Id{}, false, proxyCtx.Err()
				case <-time.After(retryDelay):
				}
			}
		}()
		if err != nil {
			if proxySettings != nil {
				// Record why this proxy is not running, for proxy.state. The
				// reason is redacted and length-bounded; the give-up
				// accounting below is untouched by it.
				if launchCancelled(proxyCtx, err) {
					recordProxyLaunchCancelled(proxySettings.Key(), time.Now())
				} else {
					recordProxyLaunchFailure(proxySettings.Key(), proxyLaunchFailureReason(err), time.Now())
				}
				if isURLSourced {
					deleteProxyCancelIfCurrent(&proxyCancelMu, proxyCancelMap, proxyCtx, proxySettings.Key())

					if errors.Is(err, errProxyURLBelowBar) {
						// Quality rejection: the proxy was filtered
						// by its recorded stage-1 score, not by auth or
						// reachability failure. No give-up accounting, no
						// eviction, no backoff — the next fetch cycle re-grades
						// the entry and the merge re-admits it if it clears the
						// bar.
						tlog("[proxy][init] proxy[%d] (%s) rejected by stage-1 quality gate: %s. Not counted as a failure; re-graded next fetch cycle.\n",
							proxySettings.Index, redactedProxyAddress(proxySettings.Address), redactedErrorMessage(err))
					} else if errors.Is(err, context.Canceled) || proxyCtx.Err() != nil {
						// Context cancellation (trim, reaper, reload, drain) is NOT an
						// auth failure. Do not record give-up — it would permanently
						// evict a healthy proxy after enough operational cycles.
						tlog("[proxy][init] proxy[%d] (%s) cancelled (not a give-up): %s\n",
							proxySettings.Index, redactedProxyAddress(proxySettings.Address), redactedErrorMessage(err))
					} else if !proxyGiveUpMayCount() {
						// The backend is failing, so this proxy failing to authenticate
						// is not evidence about the proxy: no give-up accounting and no
						// eviction, just a backoff and another try.
						tlog("[proxy][init] proxy[%d] (%s) auth failed while the backend is degraded; not a give-up, requeue with backoff: %s\n",
							proxySettings.Index, redactedProxyAddress(proxySettings.Address), redactedErrorMessage(err))
						delay := proxyURLGiveUpRetryDelay(proxyURLGiveUpEvictAfterCycles - 1)
						globalProxyFailureHistory.SetBackoffUntil(proxySettings.Key(), time.Now().Add(delay))
						if reloadPath, pathErr := proxyReloadPath(); pathErr == nil {
							time.AfterFunc(delay, func() {
								if err := writeReloadTrigger(reloadPath); err != nil {
									tlog("[proxy] warn: failed to signal proxy reload after outage backoff (write .reload): %v\n", err)
								}
							})
						}
					} else if errors.Is(err, errProxyURLSlowCutShort) {
						// Slow, not broken: the ladder ended on deadline-cut
						// attempts, not genuine failures. Back off and requeue
						// WITHOUT give-up accounting, so a slow-but-working
						// list entry is never permanently evicted by latency.
						tlog("[proxy][init] proxy[%d] (%s) auth slow (deadline-cut); not a give-up, requeue with backoff: %s\n",
							proxySettings.Index, redactedProxyAddress(proxySettings.Address), redactedErrorMessage(err))
						delay := proxyURLGiveUpRetryDelay(proxyURLGiveUpEvictAfterCycles - 1)
						globalProxyFailureHistory.SetBackoffUntil(proxySettings.Key(), time.Now().Add(delay))
						if reloadPath, pathErr := proxyReloadPath(); pathErr == nil {
							time.AfterFunc(delay, func() {
								if err := writeReloadTrigger(reloadPath); err != nil {
									tlog("[proxy] warn: failed to signal proxy reload after slow-auth backoff (write .reload): %v\n", err)
								}
							})
						}
					} else {
						giveUpCount := globalProxyFailureHistory.RecordGiveUp(proxySettings.Key())
						if giveUpCount >= proxyURLGiveUpEvictAfterCycles {
							if evictErr := evictProxyURLAddress(proxySettings.Address); evictErr != nil {
								fmt.Fprintf(os.Stderr, "[proxy][init] proxy[%d] (%s) could not evict after %d give-ups: %v\n",
									proxySettings.Index, redactedProxyAddress(proxySettings.Address), giveUpCount, evictErr)
								delay := proxyURLGiveUpRetryDelay(giveUpCount)
								globalProxyFailureHistory.SetBackoffUntil(proxySettings.Key(), time.Now().Add(delay))
							} else {
								fmt.Fprintf(os.Stderr, "[proxy][init] proxy[%d] (%s) authentication failed after retries: %s. Permanently removed after %d give-ups, will not be retried.\n",
									proxySettings.Index, redactedProxyAddress(proxySettings.Address), redactedErrorMessage(err), giveUpCount)
							}
						} else {
							delay := proxyURLGiveUpRetryDelay(giveUpCount)
							// Enforce the backoff at launch time, not just by
							// scheduling a one-shot reload: record the earliest
							// time this address may be relaunched so the reload
							// path skips it until the window elapses. Otherwise any
							// other reload (another proxy's give-up, a URL refresh)
							// would relaunch it immediately and defeat the backoff.
							globalProxyFailureHistory.SetBackoffUntil(proxySettings.Key(), time.Now().Add(delay))
							if reloadPath, pathErr := proxyReloadPath(); pathErr == nil {
								time.AfterFunc(delay, func() {
									if err := writeReloadTrigger(reloadPath); err != nil {
										tlog("[proxy] warn: failed to signal proxy reload after warmup (write .reload): %v\n", err)
									}
								})
							}
							fmt.Fprintf(os.Stderr, "[proxy][init] proxy[%d] (%s) authentication failed after retries: %s. URL-sourced, give-up %d of %d before eviction, will retry automatically in %s.\n",
								proxySettings.Index, redactedProxyAddress(proxySettings.Address), redactedErrorMessage(err), giveUpCount, proxyURLGiveUpEvictAfterCycles, formatDuration(delay))
						}
					}
				} else {
					fmt.Fprintf(os.Stderr, "[proxy][init] proxy[%d] (%s) authentication failed after retries: %v (proxy will remain offline; run 'urnet-tools proxy refresh' after fixing the underlying issue)\n",
						proxySettings.Index, redactedProxyAddress(proxySettings.Address), redactedErrorMessage(err))
				}
			} else if isNative {
				fmt.Fprintf(os.Stderr, "[proxy][init] proxy[0] (direct) authentication failed after retries: %s (proxy will remain offline, retry on next hourly pulse)\n", redactedErrorMessage(err))
			} else {
				fmt.Fprintf(os.Stderr, "[init] authentication failed after retries: %s\n", redactedErrorMessage(err))
			}
			return
		}

		// The proxy is authenticated and starting: whatever the last failure
		// was, it is no longer why this proxy is down.
		if proxySettings != nil {
			recordProxyLaunchSuccess(proxySettings.Key(), time.Now())
		}

		identityKey := jwtStoreKey(proxySettings)
		proxyIndex := 0
		if proxySettings != nil {
			proxyIndex = proxySettings.Index
		}

		// If candidate child, announce ACK to parent once the first live transport is active
		var unregSocketCloser func()
		defer func() {
			if unregSocketCloser != nil {
				unregSocketCloser()
			}
		}()
		acknowledge := func() {
			candidateAckOnce.Do(func() {
				if isHotSwapCandidate && hotSwapIPC != nil {
					candidateAckErr = runHotSwapChildAck(hotSwapIPC)
					candidateAckFailed = candidateAckErr != nil
					// hotSwapIPC is not reassigned: provide()'s deferred Close() also
					// runs on this same handle, and Close() on both *os.File (Unix)
					// and net.Conn (Windows) is safe to call twice (the second call
					// returns an error that the deferred call discards). Reassigning
					// to nil here raced with that deferred read since sync.Once only
					// orders callers of Do, not the unrelated deferred statement in
					// provide().
					_ = hotSwapIPC.Close()
					// Now that takeover is complete and process is live, arm signal listener for future hotswaps
					startHotSwapSignalListener(ctx, cancel, opts)
					setHotSwapTrigger(func() error {
						return runHotSwapParentHandoff(ctx, cancel, opts)
					})

					// Wait for the parent to actually release the control socket before
					// reloading state and binding our own. The parent only closes it when
					// it processes our ACK inside yieldCoordinatorSession (hotswap.go), so
					// reloading/binding immediately after sending ACK races it: a `set`
					// to the still-open parent socket would persist after our snapshot,
					// and binding while the parent's listener is still alive makes
					// removeStaleSocket refuse (correctly). The binder would retry and
					// bind once the parent lets go, but waiting here keeps the window
					// without a socket short. So wait until the parent's socket
					// is gone; any set in that window then fails and falls back to
					// pending_overrides.json, which the merge below consumes.
					waitForControlSocketRelease(HotSwapAckTimeout + 15*time.Second)

					// Reload persisted control state now, not the snapshot loaded at
					// candidate spawn time: the parent still owned provider_state.json
					// and could accept `urnet-tools set` (and its own control socket)
					// for the whole pre-flight+drain window. A command that landed
					// there after this candidate started but before it reaches this
					// point would otherwise be silently dropped — the promoted
					// candidate would bind its own socket on the stale snapshot.
					reloaded, reloadErr := loadControlState()
					if reloadErr != nil {
						tlog("[control] candidate failed to reload provider_state.json on takeover, keeping pre-flight snapshot: %s\n", reloadErr)
					} else {
						// Adopt the reloaded values in place rather than
						// reassigning globalControlState itself: other proxy
						// goroutines call globalControlState.get(...) (e.g.
						// hotRestartEnabled) concurrently with this takeover, and
						// swapping the pointer out from under them is an
						// unsynchronized race distinct from anything s.mu
						// protects.
						globalControlState.replaceAllWithMetaAndClaims(reloaded.values, reloaded.meta, reloaded.appliedClaims, reloaded.superseded, reloaded.supersededKeys)
					}
					takeoverDoubt := readConnectionDoubt(globalControlState, reloadErr)
					// this process's first merge may have consumed the bad value
					takeoverDoubt.region = cmp.Or(takeoverDoubt.region, doubt.region)
					takeoverDoubt.recovery = cmp.Or(takeoverDoubt.recovery, doubt.recovery)
					mergePendingOverridesAtStartup(globalControlState)
					takeoverDoubt.settle(globalControlState, true)
					// the connection settings stay shared until the socket is ours
					applyStartupSettings(globalControlState, true)

					// The parent flushed its final audit entries before the
					// takeover message; this ring was loaded at spawn time and
					// predates that write, so pull them in now. Without this the
					// handoff event and the last control-socket commands would
					// exist only on disk and be dropped by the next persist.
					mergeAuditRingFromDisk()
					// The parent persists again at the end of its drain, from a ring
					// without our entries. Re-merge and persist once that is over so
					// a crash soon after takeover cannot lose our start entry.
					go connect.HandleError(func() {
						reconcileAuditRingAfterHandoff(ctx, HotSwapDrainTimeout+auditReconcileGrace)
					})

					startMetricsAfterTakeover(globalControlState)
					// The candidate restored the counter store at spawn time, before
					// the parent's final flush. Catch up to it and only now become
					// the store's writer.
					startMetricsCountersAfterTakeover(ctx)

					// Bind control socket now that the parent yielded its listener.
					// The helper merges the queue again after the bind with socket
					// mutations held back, so a command queued while the parent
					// still held the socket cannot be overwritten by an older op.
					if cleanup, err := startControlSocketAndMergeQueue(ctx, globalControlState, time.Time{}); err != nil {
						tlog("[control] candidate failed to start control socket on takeover: %s\n", err)
						connect.RecordError(connect.ErrorControl, "control socket failed to start on takeover")
						if connectionRecoveryValue(globalControlState) == "on" {
							tlog("⚠️ [control] connection_recovery stays off until a restart, because it could not be turned off without the control socket.\n")
						}
						// Do not carry the parent's socket closer into the hotswap
						// commit point: this process never bound that socket.
						setQuiesceHook(nil)
					} else {
						cleanupControlSocket = cleanup
						if !candidateAckFailed {
							globalControlState.setHandoff(false)
						}
						// Takeover is complete and this process owns the
						// socket: stamp it so the version reply proves the
						// handoff to update verification.
						markHotSwapTakeover()
						// Same nil-out wrapper as the parent path: quiesce once,
						// then this process's socket is no longer ours to remove.
						setQuiesceHook(func() {
							globalControlState.setHandoff(true)
							if cleanupControlSocket != nil {
								cleanupControlSocket()
								cleanupControlSocket = nil
							}
						})
						unregSocketCloser = RegisterCoordinatorCloser(func() {
							if cleanupControlSocket != nil {
								cleanupControlSocket()
								cleanupControlSocket = nil
								setQuiesceHook(nil)
							}
						})
					}
				}
				_ = notifySystemdReady()
				startLivenessWatchdog(ctx)
			})
		}

		// Retain the launch, strategy, counters and cancel registration across
		// sessions. Only the objects bound to one client ID are rebuilt.
		firstSession := true
		for identityCurrent(proxyCtx, identityKey) {
			next := func(proxyCtx context.Context) clientJWTEntry {
				proxyCtx, stop := context.WithCancel(proxyCtx)
				defer stop()
				var workers sync.WaitGroup
				replaced := make(chan clientJWTEntry, 1)
				instanceId := connect.NewId()

				clientOob := connect.NewApiOutOfBandControl(proxyCtx, clientStrategy, byClientJwt, apiUrl)
				connectClient := connect.NewClient(proxyCtx, clientId, clientOob, clientSettings)
				defer func() {
					unregisterEncryptionManager(connectClient.EncryptionSessionManager())
					connectClient.Close()
				}()
				registerEncryptionManager(connectClient.EncryptionSessionManager())

				// Persist the live identity material so the next process
				// start loads the same values. Skip when running as a HotSwap
				// candidate: the parent has already persisted these, and writing
				// from two live processes risks stale-map overwrites (F-9).
				if firstSession && !isHotSwapCandidate {
					if keyManager := connectClient.ClientKeyManager(); keyManager != nil {
						if seed := keyManager.Seed(); 0 < len(seed) {
							if err := writeProviderClientKeySeed(seed); err != nil {
								fmt.Printf("provider client key save failed: %s\n", err)
							}
						}
					}
					if encManager := connectClient.EncryptionSessionManager(); encManager != nil {
						certPem := encManager.ProvideTlsCertificatePem()
						keyPem := encManager.ProvideTlsPrivateKeyPem()
						if 0 < len(certPem) && 0 < len(keyPem) {
							if err := writeProviderTlsCertAndKey(certPem, keyPem); err != nil {
								fmt.Printf("provider tls cert/key save failed: %s\n", err)
							}
						}
					}
				}

				// routeManager := connect.NewRouteManager(connectClient)
				// contractManager := connect.NewContractManagerWithDefaults(connectClient)
				// connectClient.Setup(routeManager, contractManager)
				// go connectClient.Run()

				fmt.Printf("instance_id: %s\n", instanceId)

				auth := newProviderClientAuth(byClientJwt, instanceId)
				// The bandwidth record has to exist before the transport starts. With
				// URNETWORK_H3 the transport launches runH3 in its own goroutine, and
				// runH3 wraps the host UDP socket through the identity's bandwidth
				// record: a record registered after this call leaves that socket
				// unwrapped and its bytes uncounted for the life of the session.
				var bw *connect.ProxyBandwidth
				if proxySettings != nil {
					bw = connect.RegisterProxyBandwidth(proxySettings.Index)
				} else if isNative {
					bw = connect.RegisterProxyBandwidth(0)
				}
				// the identity's settings, with its fallback carriers pointed at the alt
				// service of the platform's space (alt_url.go)
				platformSettings := providerPlatformTransportSettings(proxySettings, isNative, connectUrl, slotUdp)
				// the native identity's transports keep per-family counters and write the
				// [ipv6] connect / session lines (connect/transport_family_stats.go)
				platformSettings.FamilyEvents = isNative && proxySettings == nil
				// one H1+ collector for every identity, exported as urnet_h1plus_*
				platformSettings.H1PlusStats = h1PlusProcessStats
				// one live H1 gauge for every identity: websocket and H1+ connections
				// up right now, reported with the live traffic sample
				platformSettings.H1ConnectionStats = h1ConnectionProcessStats
				startH1PlusSummaryLog(context.Background())
				if platformSettings.EnableH3 {
					tlog("[t]h3 eligible for the direct identity, currently %s (urnet-tools set h3 on|off or URNETWORK_H3): H3 runs beside H1 and falls back to H1 quietly\n",
						onOff(resolveH3Setting(globalControlState, currentProxyResolution())))
				}
				platformSettings.ClientLimitBackoff = clientLimitHoldWithContext(proxyCtx, clientId, time.Now(), jwtStoreKey(proxySettings))
				globalHeldWhy.watch(proxyCtx, clientId.String(), jwtStoreKey(proxySettings), proxyIndex, platformSettings.ClientLimitBackoff, clientStrategy)
				if proxySettings != nil {
					connect.SetProxyClientLimitBackoff(proxySettings.Index, proxySettings.Key(), platformSettings.ClientLimitBackoff)
				} else if isNative {
					connect.SetProxyClientLimitBackoff(0, "direct", platformSettings.ClientLimitBackoff)
				}
				// The platform refusing the credential (revoked, expired, rejected) is the
				// signal to renew it now: the transport holds the refused JWT for minutes,
				// and only a new one ends the hold early. Nonblocking, as the engine requires.
				renewNow := make(chan struct{}, 1)
				// a refusal forces a renewal: it is counted by neither the OOB 401 counter
				// nor the transport auth-failure counter the watcher otherwise reads
				refused := make(chan struct{}, 1)
				platformSettings.AuthorizationClosed = func(cause connect.AuthorizationCloseCause) {
					switch cause {
					case connect.AuthorizationCloseRevoked, connect.AuthorizationCloseExpired, connect.AuthorizationCloseRejected:
						select {
						case refused <- struct{}{}:
						default:
						}
					}
				}
				// Only the direct identity can hold a transport per address family (see
				// family_transport.go); every proxied identity builds exactly the single
				// transport it always has.
				useFamily, familyReason := useFamilyTransports(proxySettings, isNative, connectUrl)
				if useFamily && privateExtenderUsesLegacyTransport() {
					// The family-pinned transports cannot carry a private
					// extender override; the single legacy transport uses the
					// direct slot's strategy, which does.
					useFamily, familyReason = false, "private-extender"
				}
				if isNative {
					recordFamilyTransportDecision(useFamily, familyReason)
				}
				platformTransport, _, familyGroup := newProviderPlatformTransport(
					proxyCtx, clientStrategySettings, clientStrategy, connectClient.RouteManager(),
					connectUrl, auth, platformSettings, useFamily,
				)
				// A proxied identity keeps exactly the legacy transport it always had. When
				// its proxy was measured to carry IPv6, a controller adds one IPv6 pinned
				// transport through the same proxy beside it (proxy_dualstack.go), so the
				// platform sees the proxy's IPv6 exit and categorizes the identity as dual
				// stack. The wrapper forwards credential renewals to both and closes both.
				if proxySettings != nil && !useFamily {
					proxiedTransport := newProxiedPlatformTransport(platformTransport, auth)
					platformTransport = proxiedTransport
					if buildIPv6 := newProxiedIPv6Builder(proxyCtx, clientStrategySettings, connectClient.RouteManager(), connectUrl, platformSettings); buildIPv6 != nil {
						ipv6Controller := &proxiedIPv6Controller{
							store:     globalProxyUDPCheck,
							key:       proxySettings.Key(),
							transport: proxiedTransport,
							build:     buildIPv6,
							enabled:   proxyDualstackEnabled,
						}
						workers.Go(func() { connect.HandleError(func() { ipv6Controller.run(proxyCtx, proxyDualstackPollInterval) }) })
					}
				}
				// Register coordinator closer so HotSwap yields the coordinator session cleanly during handoff.
				// Defer unregister so proxy reloads or shutdowns don't leak stale closers (F-5).
				unregCloser := RegisterCoordinatorCloser(func() {
					platformTransport.Close()
				})
				defer unregCloser()
				defer closeIdentityTransport(platformTransport)
				if proxySettings == nil {
					clientLimit := platformSettings.ClientLimitBackoff
					ready := func() bool {
						return platformTransport.IsConnected() || clientLimit != nil && clientLimit.Status().Exceeded
					}
					trafficReady.Store(&ready)
					defer trafficReady.Store(nil)
				}
				if familyGroup != nil {
					familyGroupLive.Store(familyGroup)
					defer familyGroupLive.CompareAndSwap(familyGroup, nil)
					stopFamilyStatus := startFamilyStatusReporter(proxyCtx, familyGroup)
					defer stopFamilyStatus()
				}

				acknowledge()
				if candidateAckFailed {
					tlog("❌ [hotswap] candidate takeover ACK failed (%v); exiting so the old process keeps the provider\n", candidateAckErr)
					stop()
					workers.Wait()
					os.Exit(2)
				}
				extenderJwt := newJwtHolder(byClientJwt)
				// what the platform said of that token, shared by this slot's loops
				// that post with it and by no other slot
				extenderTokenRefusal := connect.NewExtenderTokenRefusal()
				// a refused extender post asks for a renewal at once, as a refused
				// transport connection does
				wireExtenderTokenRefusalRenewal(extenderTokenRefusal, extenderJwt.Get, refused)
				onRenewed := extenderJwt.Set
				if isNative && proxySettings == nil {
					onRenewed = func(byJwt string) {
						extenderJwt.Set(byJwt)
						globalExtenderManager.ActivationTokenChanged()
					}
				}
				watcherConfig := proxyJWTWatcherConfig{
					Replacement: replaced,
					OnRenewed:   onRenewed,
					IdentityKey: identityKey,
					ClientID:    clientId,
					CurrentJWT:  byClientJwt,
					// Recompute on every renewal instead of reusing the startup value:
					// providerDescription re-resolves the node-name override and public
					// IP each call, so a runtime `urnet-tools rename`/show-ip change
					// reaches the server on the next hourly/401 renewal, not just mint.
					DescribeFn:     func() string { return providerDescription(nodeName) },
					ApiURL:         apiUrl,
					ClientStrategy: clientStrategy,
					OOB:            clientOob,
					Transport:      platformTransport,
					RenewNow:       renewNow,
					Refused:        refused,
					ProxyIndex:     proxyIndex,
					InstanceId:     instanceId,
				}
				// A panic here would end the process, and a watcher that is not
				// started again leaves the slot's token to expire.
				workers.Go(func() {
					restartOnPanic(proxyCtx, "jwt_watcher", func() {
						cfg := watcherConfig
						cfg.Description = providerDescription(nodeName)
						// a restart reads the stored token, which may be newer
						watcherConfig.CurrentJWT = ""
						runProxyJWTWatcher(proxyCtx, cfg)
					})
				})

				// The extender role listens from process start but can only ask the
				// platform to list this host once the direct slot has authenticated.
				// Attach the activation now, with the live token and a strategy that
				// can only dial direct. Only the direct slot qualifies.
				if isNative && proxySettings == nil {
					activation := &extenderActivationInputs{
						ctx:            proxyCtx,
						apiUrl:         apiUrl,
						byJwt:          extenderJwt.Get,
						tokenRefusal:   extenderTokenRefusal,
						clientStrategy: newExtenderActivationStrategy(proxyCtx, apiUrl),
						webRtcManager:  connectClient.WebRtcManager(),
					}
					globalExtenderManager.AttachActivation(activation)
					defer globalExtenderManager.DetachActivation(activation)
				}

				// Every authenticated provider slot attests its own extender latency
				// probes under its own client key and reports them under its own live
				// client JWT (GEOMAP B5): the direct slot on the process network
				// client, each proxied slot through its own paced runner over the
				// shared directory and its own proxy strategy.
				if keyManager := connectClient.ClientKeyManager(); keyManager != nil {
					label := "direct"
					if proxySettings != nil {
						label = fmt.Sprintf("proxy[%d] %s", proxyIndex, redactedProxyAddress(proxySettings.Address))
					}
					detachProbe := globalExtenderManager.AttachProviderProbe(&extenderProbeSlotInputs{
						ctx:            proxyCtx,
						slotKey:        identityKey,
						direct:         proxySettings == nil,
						clientId:       clientId,
						sign:           keyManager.Sign,
						apiUrl:         apiUrl,
						byJwt:          extenderJwt.Get,
						clientStrategy: clientStrategy,
						label:          label,
						tokenRefusal:   extenderTokenRefusal,
						webRtcManager:  connectClient.WebRtcManager(),
					})
					defer detachProbe()
				}

				// Top 200 auto-signing: ask the server, slowly, whether this network
				// chose this client, and sign a checked binding with its client key.
				// Verify that the client key and client JWT are durably recoverable on
				// disk before signing so `provider fleet leave` can always revoke it.
				if keyManager := connectClient.ClientKeyManager(); keyManager != nil && fleetAutoSignEnabled() {
					if seed := keyManager.Seed(); 0 < len(seed) {
						if verifyErr := verifyProviderAutoSignCredentials(identityKey, clientId, seed, ownedClientKeySeed); verifyErr != nil {
							fmt.Fprintf(os.Stderr, "provider %d Top 200 auto-signing is off: %v\n", proxyIndex, verifyErr)
						} else {
							stopFleetAutoSign := startProviderFleetAutoSign(proxyCtx, apiUrl, clientStrategy, extenderJwt.Get, clientId, seed, proxyIndex, os.Stderr)
							defer stopFleetAutoSign()
						}
					}
				}

				localUserNat := connect.NewLocalUserNat(proxyCtx, clientId.String(), bw, localUserNatSettings)
				defer localUserNat.Close()
				remoteUserNatProvider := connect.NewRemoteUserNatProvider(connectClient, localUserNat, bw, remoteUserNatProviderSettings)
				defer remoteUserNatProvider.Close()
				if proxySettings != nil {
					startProxyBenchmarks(proxyCtx, bw, proxySettings)
				}

				provideModes := map[protocol.ProvideMode]bool{
					protocol.ProvideMode_Public:  true,
					protocol.ProvideMode_Network: true,
				}
				connectClient.ContractManager().SetProvideModes(provideModes)

				if proxySettings != nil {
					retireMetrics := registerContractCallback(proxySettings.Index, connectClient)
					defer retireMetrics()
				}

				defer func() { stop(); workers.Wait() }()
				select {
				case <-proxyCtx.Done():
					return clientJWTEntry{}
				case entry := <-replaced:
					return entry
				}
			}(proxyCtx)
			if next.ByClientJWT == "" || !identityCurrent(proxyCtx, identityKey) {
				return
			}
			firstSession = false
			// The first session may have generated the shared key and certificate.
			waitedLogged := false
			for identityCurrent(proxyCtx, identityKey) {
				account, readErr := readAccountJWT()
				if readErr == nil && accountNetworkId(account) == next.NetworkID &&
					!isHotSwapDraining.Load() && globalClientJWTStore.matchesIdentity(identityKey, next.ClientID, next.NetworkID) &&
					loadProviderIdentityMaterialContext(proxyCtx, clientSettings) == nil {
					break
				}
				if !waitedLogged {
					waitedLogged = true
					tlog("[identity] proxy[%d] waiting for replacement identity %s to be ready (account, store or key material changed)\n", proxyIndex, next.ClientID)
				}

				select {
				case <-proxyCtx.Done():
					return
				case <-time.After(time.Minute):
				}
			}
			byClientJwt = next.ByClientJWT
			clientId, err = connect.ParseId(next.ClientID)
			if err != nil {
				return
			}
		}
	}

	var wg sync.WaitGroup
	workersStopped := trackProviderWorkers()

	// Sentinel goroutine to prevent wg.Wait() from unblocking
	// if the hot-reloader drops active proxies to zero.
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ctx.Done()
	}()

	if profile := effectiveProfile(); profile == "turbo-v4" || profile == "turbo-v8" {
		var windowMiB, queueMiB uint32
		switch profile {
		case "turbo-v4":
			windowMiB, queueMiB = 4, 8
		case "turbo-v8":
			windowMiB, queueMiB = 8, 16
		}
		tlog("[turbo] profile=%s window=%dMiB resendQueue=%dMiB\n", profile, windowMiB, queueMiB)
	}

	// Load proxy.state to assign address-stable IDs. Known addresses keep their ID
	// across restarts/reloads; new addresses get the next monotonic counter value.
	// Startup imports identity/provenance into proxy.state and persists it. Take
	// the cross-process lock across the read-modify-write so a clear or reload
	// cannot replace this transaction with a stale snapshot.
	releaseProxyLock, err := acquireProxyLockWait(ctx, proxyStartLockWait)
	if err != nil {
		shmLogFatal(20, "[proxy] could not acquire proxy lock: %v", err)
	}
	defer releaseProxyLock()

	proxyState, stateErr := readProxyState()
	if stateErr != nil {
		tlog("[proxy] warning: could not read proxy.state: %v\n", stateErr)
		proxyState = &ProxyState{Proxies: map[string]ProxyEntry{}}
	}
	proxyState.StartedAt = provideStartTime

	// Advance the ID counter above any IDs already in state so they are never reused.
	highestID := -1
	for _, e := range proxyState.Proxies {
		if e.ID > highestID {
			highestID = e.ID
		}
	}
	initProxyIDCounter(highestID)

	// Select the proxy source: external file (Workflow A) or internal config (Workflow B).
	proxyFile, _ := opts.String("--proxy_file")
	if proxyFile == "" {
		proxyFile, _ = opts.String("--file")
	}
	// Also accept PROXY_FILE env var (for Docker/Pelican where CLI flags
	// cannot be set by the user — the env var is the only knob).
	if proxyFile == "" {
		proxyFile = os.Getenv("PROXY_FILE")
	}
	var allProxySettings []*connect.ProxySettings
	var proxyAuthKeys map[string][]string
	savedProxiesOff := false
	if proxyFile != "" {
		proxyFile = expandPath(proxyFile)
		settings, err := readProxySettingsFromFile(proxyFile)
		if err != nil {
			shmLogFatal(20, "[proxy] could not read proxy file: %v", err)
		}
		if len(settings) == 0 {
			shmLogFatal(21, "[proxy] proxy file %s contained no valid proxies (expected one ip:port:user:pass per line)", proxyFile)
		}
		allProxySettings = settings
		proxyState.Source = proxyFile
	} else {
		settings, authKeys, err := loadInternalProxies(nil)
		if err != nil {
			// The direct slot and the URL proxies still run. The saved list
			// stays on disk as it is, for the operator to repair.
			tlog("[proxy] Error: starting without the saved proxies: %v\n", err)
			savedProxiesOff = true
		}
		allProxySettings = settings
		proxyAuthKeys = authKeys
		proxyState.Source = ""
	}

	// Merge in any already-cached URL-sourced proxies (Workflow A/B + URL
	// source are additive, not mutually exclusive). proxySourceOf records
	// each address's provenance for tagProxySourceIfUnset below.
	primarySource := "internal"
	if proxyFile != "" {
		primarySource = "file"
	}
	// proxyDesiredSet is keyed by proxy IDENTITY (ProxySettings.Key()), not
	// bare address — see proxy_reload.go's reload() for the full rationale
	// (two accounts sharing one gateway address, e.g. Decodo, must never
	// collide). Every map below built from it stays keyed the same way.
	proxyDesiredSet := make(map[string]*connect.ProxySettings, len(allProxySettings))
	proxySourceOf := make(map[string]string, len(allProxySettings))
	for _, s := range allProxySettings {
		proxyDesiredSet[s.Key()] = s
		proxySourceOf[s.Key()] = primarySource
	}
	proxyURLStateRead := true
	if urlState, err := readProxyURLState(); err != nil {
		proxyURLStateRead = false
		tlog("[proxy][url] warning: could not read proxy_url.json: %v\n", err)
	} else {
		mergeProxyURLCache(proxyDesiredSet, proxySourceOf, urlState)
	}
	allProxySettings = allProxySettings[:0]
	for _, s := range proxyDesiredSet {
		allProxySettings = append(allProxySettings, s)
	}
	// Migrate any legacy (pre-identity) entries in proxyState before
	// anything below reads or writes it by key — mirrors reload()'s
	// adoption call, and is equally required here: this is the FIRST
	// touch of proxyState after a binary upgrade on a fresh boot, and
	// without this a legacy entry would look unclaimed under the new
	// identity-keyed set and get a fresh ID/zero history instead of being
	// adopted. Idempotent: harmless if reload() already ran this boot.
	// The earnings-store and slow-retry-state adoption calls are made
	// further below, right after each is loaded from disk — calling them
	// here would be a silent no-op against their still-empty zero values.
	adoptLegacyProxyState(proxyState, allProxySettings)
	var savedUp []string
	for key := range proxyDesiredSet {
		if proxyState.Proxies[key].Health == "up" {
			savedUp = append(savedUp, key)
		}
	}
	connect.SetSavedProxyUp(savedUp)
	// The saved client logins (hot-restart reuse) move to identity keys too, and
	// before the warmth evaluation below reads them.
	if globalClientJWTStore != nil {
		globalClientJWTStore.AdoptLegacy(allProxySettings)
		// Tell the store which logins are still configured, so an old login of a
		// configured proxy is never pruned and can be renewed with its client_id.
		// The set is complete here (file or config plus the cached URL list). When
		// the URL cache could not be read it is not, so nothing is pruned yet.
		if proxyURLStateRead {
			globalClientJWTStore.SetConfigured(proxySettingsStoreKeys(allProxySettings))
		}
	}
	// Load the per-proxy earnings history. It is loaded here rather than at
	// package init so a test never picks up the real home directory's
	// history (the failure mode fixed in #589). The launch scheduler
	// consumes this history to rank proxies by earnings within each
	// warmth tier and provenance group.
	if err := globalProxyEarningsStore.Load(); err != nil {
		tlog("⚠️ [earn] could not read proxy earnings history: %v\n", err)
	}
	globalProxyEarningsStore.adoptLegacy(allProxySettings)

	// Prioritize proxies by warmth (cached client JWTs) and source provenance.
	// Hot proxies with valid unexpired JWTs dial with a tight 25ms stagger,
	// renewable proxies at 50ms, and cold proxies at 150ms (or 500ms for URL).
	currentNetworkId := currentProviderNetworkID()
	// Honor the operator trim cap BEFORE launching. Applying it after launch
	// meant a restart briefly opened every desired proxy (thousands of
	// connections) and only then shed down to the cap, a burst on exactly the
	// boxes short of memory. Held proxies stay desired; the reload budget admits
	// them when the cap rises.
	// The OOM-aware cap decides FIRST so a cap set by an OOM kill since the last
	// start applies to this very start (enforced only with URNETWORK_OOM_CAP=on;
	// otherwise it is reported as a shadow decision; see oom_cap.go).
	bootID, oomKills := readOOMKillEpoch()
	for _, line := range oomCapDecide(len(allProxySettings), bootID, oomKills, time.Now()) {
		importantLogf("%s\n", line)
	}
	launchSettings := allProxySettings
	resetTrimHeld()
	if trimCap, trimSource, terr := effectiveTrimCapSource(); terr == nil && trimCap > 0 && len(allProxySettings) > trimCap {
		startupURLState, _ := readProxyURLState()
		gradeFor := buildTrimGradeResolver(proxyState, startupURLState)
		var held []*connect.ProxySettings
		launchSettings, held = startupTrimSelection(allProxySettings, trimCap, proxyState.Proxies, gradeFor,
			func(key string) float64 { return proxyEarningsScore(key, time.Now()) })
		startupHeld(held)
		// Say on each held entry why it is not running: a proxy the cap has
		// held since startup has no entry in proxy.state at all, so the reason
		// is the only thing that tells an operator it is parked rather than
		// missing from the config.
		holdReason := trimCapSentence("held", trimCap, trimSource)
		for _, s := range held {
			recordProxyLaunchHold(proxyState, s.Key(), holdReason, time.Now())
		}
		importantLogf("[proxy][trim] startup: cap=%d, launching %d of %d desired, holding %d worst-graded until the cap is raised\n",
			trimCap, len(launchSettings), len(allProxySettings), len(held))
	}
	// Prime the reload loop's change-detector with the cap (and its source)
	// this start already saw and applied above, whether or not it bound (a
	// cap looser than the desired count still counts as "seen"). Without this
	// the first reload after a capped startup reads the same cap fresh and
	// treats it as new: a duplicate "[proxy][trim] received" line and a
	// duplicate ledger "applied" entry whose From is a partial mid-ramp
	// running count, even though startup already logged and applied it.
	if startupCap, startupSource, serr := effectiveTrimCapSource(); serr == nil && startupCap > 0 {
		primeTrimCapSeen(startupCap, startupSource)
	}
	// Store the launch count for the startup resource warning, which runs from
	// the first proxy goroutine (after the tier memory limits are applied) and
	// needs the pool size this start actually opens, not the desired count.
	resourceConfigLaunchCount.Store(int64(len(launchSettings)))
	// Startup holds no reload lock, so any critical-log line the cap lookup
	// queued (an unparseable proxy_trim) is written straight away here rather
	// than waiting for a reload that may be hours away.
	for _, line := range drainDeferredCrit() {
		critLog("%s", line)
	}
	{
		// Say once, at startup, what RAM ceiling this process tunes itself
		// against (see resource_config_warn.go). The short-pool warning that
		// used to sit here moved into the first launch goroutine, because the
		// soft memory limit it reports is only in force after the tier code
		// has run.
		ceilingBytes, ceilingSource := connect.EffectiveRAMLimit()
		importantLogf("%s\n", ramCeilingLogLine(ceilingBytes, ceilingSource))
	}
	// Record what this start actually launched, for the next start's decision.
	oomCapRecordStart(len(launchSettings), bootID, oomKills, time.Now())
	noteH3Candidates(launchSettings)
	proxySchedules, warmCount, renewableCount, coldCount := prioritizeAndScheduleProxies(launchSettings, proxySourceOf, currentNetworkId)
	tlog("🔥 [startup] proxy prioritization: %d total (warm: %d, renewable: %d, cold: %d)\n",
		len(launchSettings), warmCount, renewableCount, coldCount)

	// Report the earnings history so an operator can watch it fill in, and
	// so the ranking that will consume it can be judged against real data.
	if ranked, promoted, topAddr, topScore := earningsHistorySummary(allProxySettings, proxySourceOf, time.Now()); ranked == 0 {
		tlog("💰 [startup] earnings ranking: no history yet, launching by warmth and source only\n")
	} else {
		tlog("💰 [startup] earnings ranking: %d of %d proxies have earnings history, %d URL-sourced promoted to launch with the file list, top earner %s at %s\n",
			ranked, len(allProxySettings), promoted, topAddr, formatBytes(uint64(topScore)))
	}

	// Start the native [direct] connection as proxy[0] unless the operator
	// has explicitly disabled it. Precedence (highest to lowest):
	//   1. Runtime toggle file ~/.urnetwork/direct (set via `provider direct off|on`)
	//   2. DISABLE_DIRECT_IP=1 env var (startup-only default)
	// The toggle file always wins — `provider direct on` re-enables direct
	// even if the env var was set, and vice versa.
	noDirect := !isDirectEnabled()
	// Now that the slots this start launches are known, the expired-token exit
	// applies only when none of them has a usable stored client token. A saved
	// token for a removed, held or disabled slot must not keep the process up
	// while every launched slot parks.
	exitIfNothingCanRun(launchClientJWTKeys(launchSettings, noDirect))
	// The extender serving role is process-wide and ON by default. The manager
	// starts and stops it to match `urnet-tools extender on|off` and the direct
	// slot (only that slot's egress is this host's own address, which is the
	// address its carriers answer on). A failed start (a corrupt identity file,
	// say) disables the role and never the provider, and every state change is
	// announced in the log with its reason.
	globalExtenderManager.SetApiUrl(apiUrl)
	globalExtenderManager.Start(ctx, &wg)
	// Published to the reloader below so a `direct off` before any reload
	// has hot-toggled direct doesn't skip the bounded wait for this startup
	// goroutine (it would otherwise unregister proxy[0] out from under a
	// still-running direct transport).
	var directStartupDone chan struct{}
	if !noDirect {
		// ALWAYS start the native [direct] connection as proxy[0].
		// We run this exactly like a proxy so it registers in telemetry and earns bandwidth.
		wg.Add(1)
		proxyWorkerWG.Add(1)
		nativeCtx, nativeCancel := context.WithCancel(ctx)
		// Register nativeCancel in the reloader's cancelMap under the special
		// key "direct" so reload() can hot-toggle it via `provider direct off|on`.
		proxyCancelMu.Lock()
		proxyCancelMap[directProxyKey] = nativeCancel
		proxyCancelMu.Unlock()
		directStartupDone = make(chan struct{})
		go connect.HandleError(func() {
			defer close(directStartupDone) // first defer = runs last (LIFO)
			defer proxyWorkerWG.Done()
			defer wg.Done()
			defer nativeCancel()
			// Clean up cancelMap entry AFTER UnregisterProxy so stale-unregister
			// can't nuke a fresh direct's registration, and so the reloader's
			// running[] snapshot doesn't leave direct permanently "running" after
			// the goroutine exits.
			defer func() {
				proxyCancelMu.Lock()
				if cur, ok := proxyCancelMap[directProxyKey]; ok && reflect.ValueOf(cur).Pointer() == reflect.ValueOf(nativeCancel).Pointer() {
					delete(proxyCancelMap, directProxyKey)
				}
				proxyCancelMu.Unlock()
			}()
			defer connect.UnregisterProxy(0)

			// Register it early so it shows up in health reports immediately as [direct]
			connect.RegisterProxy(0, "direct", "direct")
			provideWithProxy(nativeCtx, nil, true, false)
		})
	} else {
		tlog("[no-direct] providing on direct/local IP is disabled; using proxy list only\n")
	}

	// Resolve IDs, register launched proxies, and persist the initial state
	// snapshot before releasing the lock or starting the reloader/heartbeat.
	if err := registerAndPersistStartupProxies(proxyState, launchSettings, proxySourceOf, proxyAuthKeys); err != nil {
		tlog("[proxy] warning: could not write proxy.state: %v\n", err)
	}
	releaseProxyLock()

	// Load persisted DoH server scores and start a warm-up probe so the
	// server-scorer (P2-2) has signal before real DNS traffic arrives.
	// Scores are saved periodically and on shutdown; the cache is closed
	// via deferred cleanup.
	_, closeDohCache := initPersistentDohCache(ctx)
	defer closeDohCache()

	// Load persisted slow-retry state so that a restart does not reset
	// the 14-day drop clock for proxies that were already failing.
	globalProxySlowRetryState = LoadProxySlowRetryState()
	globalProxySlowRetryState.adoptLegacy(allProxySettings)

	// Publish the denominator for systemd STATUS= now that the proxy list is
	// final (post prune/rebuild above).
	noteTrimSelection(len(allProxySettings))

	finishProxy := bannerPhase("Proxy load")
	if 0 < len(allProxySettings) {
		finishProxy(fmt.Sprintf("%d servers", len(allProxySettings)))

		for _, proxySettings := range launchSettings {
			fmt.Println(proxyStartupLine(proxySettings))
		}

		for _, sched := range proxySchedules {
			proxySettings := sched.Settings
			key := proxySettings.Key()
			proxyCtx, proxyCancel := context.WithCancel(ctx)
			proxyCancelMu.Lock()
			proxyCancelMap[key] = proxyCancel
			launchGen := beginProxyLaunch(key)
			proxyCtx = withProxyLaunchGen(proxyCtx, launchGen)
			proxyCancelMu.Unlock()

			stableID := proxySettings.Index
			isURLSourced := proxySourceOf[key] == "url"
			baseDelay := sched.Delay
			staggerDuration := sched.Stagger
			wg.Add(1)
			proxyWorkerWG.Add(1)
			go connect.HandleError(func() {
				defer proxyWorkerWG.Done()
				defer wg.Done()
				defer unregisterProxyIfCurrent(key, launchGen, stableID)
				defer proxyCancel()

				if !backoffPacerWithDelay(baseDelay, staggerDuration, proxyCtx) {
					return
				}
				// Log previously-dropped proxies on restart so the
				// operator gets visibility into persistent failures.
				// The continuous drop clock means this proxy will likely
				// be re-dropped on the first slow auth attempt.
				if !isURLSourced && proxySettings != nil && globalProxySlowRetryState.WasDropped(key) {
					dropAge := time.Since(globalProxySlowRetryState.DropTime(key))
					tlog("[proxy][slow-retry] proxy[%d] (%s) previously dropped %s ago; re-entering slow retry (will likely re-drop)\n",
						proxySettings.Index, redactedProxyAddress(proxySettings.Address), formatDuration(dropAge))
				}
				proxyLaunchCount.Add(1)

				provideWithProxy(proxyCtx, proxySettings, false, isURLSourced)
			})
		}
	} else {
		finishProxy("no proxies configured", "⚠")
	}

	logsHint := ""
	if os.Getenv("URNETWORK_RAMLOGS") == "1" {
		logsHint = " | logs: urnet-tools logs"
	}
	readyProfile := os.Getenv("URNETWORK_PROFILE")
	if readyProfile == "" {
		readyProfile = "default"
	}
	readyVersion := RequireVersion()
	if readyVersion == "" {
		readyVersion = "unknown"
	}
	tlog("✅ Ready — %s | profile=%s | proxies=%d%s\n", readyVersion, readyProfile, len(allProxySettings), logsHint)

	// Start the hot-reload watcher: it polls ~/.urnetwork/proxy.reload and applies
	// add/remove diffs to the running proxy set without restarting the provider.
	reloader := &ProxyReloader{
		cancelMap:       proxyCancelMap,
		cancelMapMu:     &proxyCancelMu,
		runningAuth:     make(map[string]*connect.ProxySettings),
		state:           proxyState,
		sourcePath:      proxyFile,
		parentCtx:       ctx,
		wg:              &wg,
		spawnProxy:      provideWithProxy,
		drainingProxies: make(map[string]context.CancelFunc),
		directDone:      directStartupDone,
		networkID:       currentNetworkId,
	}

	// Seed runningAuth with the STARTUP launch settings. The startup loop
	// above launched every proxy directly (before the reloader existed), so
	// without this the rotation branch in reload() would see no recorded
	// auth for boot-launched proxies, and re-pasting with new credentials
	// would silently keep the old auth (LA7 incident: 100 proxies pasted
	// with new creds, "added 100" printed, daemon kept dialing the old
	// user). Deliberately capture the same *connect.ProxySettings pointers
	// the goroutines below run against.
	reloader.seedRunningAuth(launchSettings)
	reloader.StartWatcher(ctx)
	// a proxy file replaces the saved list, so there is nothing to watch then
	if proxyFile == "" {
		if home, err := os.UserHomeDir(); err == nil {
			startProxyListWatch(ctx, filepath.Join(home, ".urnetwork", "proxy"), savedProxiesOff)
		}
	}
	go superviseLoop(ctx, "reload_watchdog", func() { reloader.RunReloadWatchdog(ctx, func() time.Time { return nowFn() }) }, nil)
	// Reconcile against the operator trim cap immediately at startup. The launch
	// loop above already holds back the worst-graded proxies above the cap
	// (startupTrimSelection); this reload confirms the cap, logs the result, and
	// would still shed if the source changed between the two.
	reloader.reload()

	go connect.HandleError(func() {
		runProxyURLFetcher(ctx, proxyURLs, proxyURLRefresh, proxyURLMax, apiProbeHost, apiProbePort, selfHealEnabled)
	})
	go connect.HandleError(func() { runURLProxyReaper(ctx, apiProbeHost, apiProbePort) })
	// Paid/file-list proxy grading: rides the reaper ticker cadence, grades
	// non-URL proxies read-only on the 1-3h stale sweep (design note).
	go connect.HandleError(func() { runPaidProxyGrader(ctx, apiProbeHost, apiProbePort) })
	// Direct-path (native local-IP) health grade: read-only visibility into the
	// box's own route, persisted to its own file so no consumer can act on it.
	go connect.HandleError(func() { runDirectGrader(ctx) })
	// Periodic A-F grade summary of the RUNNING proxy set (design 2026-08-09):
	// running/per-source/changes/scores lines (important + disk + grades.log)
	// and a ramlog-only next-probe countdown. Pure-read, never probes.
	go connect.HandleError(func() { runProxyGradeSummary(ctx) })
	go connect.HandleError(func() { pruneURLProxyBlacklist(ctx) })
	go connect.HandleError(func() { runProxyURLCleanup(ctx, cleanupScope, cleanupInterval, selfHealEnabled) })
	// Supervised: a panic restarts the loop with backoff instead of ending it for
	// good (and leaving the last pressure score, GOGC and memory budget in force).
	go superviseLoop(ctx, "pressure_monitor", func() { runPressureMonitor(ctx, selfHealEnabled) }, nil)
	// systemd watchdog feed: inert unless the unit sets WatchdogSec=. Pings only
	// while the pressure monitor keeps ticking, so a process that is alive but
	// stalled (a GC death spiral on a small box) is restarted by systemd.
	// Evidence capture: goroutine and heap profiles to ~/.urnetwork/incidents/ when
	// the build-up of a stall shows, while the process can still write them.
	go superviseLoop(ctx, "incident_capture", func() { runIncidentCapture(ctx) }, nil)
	go superviseLoop(ctx, "pool_controller", func() { runPoolController(ctx, proxyURLMax, selfHealEnabled) }, nil)
	// Thrash watchdog: senses swap-thrash independently of the pressure
	// score, holds the freeze-growth rung, and (gated on self-heal,
	// supervision, attribution and the anti-loop cap) restarts the
	// provider. onFail releases the freeze rung so a dead loop cannot
	// hold the pool flat forever.
	go superviseLoop(ctx, "thrash_watchdog", func() { runThrashWatchdog(ctx, selfHealEnabled) }, func() { thrashFreeze.Store(false) })
	go superviseLoop(ctx, "degraded_proxy_reaper", func() { runDegradedProxyReaper(ctx, proxyCancelMap, &proxyCancelMu) }, nil)
	// Proxy audit: parks proven-junk paid/file proxies when proxy audit is on
	// (`urnet-tools proxy audit on`), and only logs would-park otherwise. Also
	// started in a HotSwap candidate on purpose: its memory begins at its own
	// start and its earn tracker must warm up first, so it cannot act during the
	// short overlap with the parent, and skipping it would leave a swapped node
	// without an auditor until the next full restart.
	go connect.HandleError(func() { runProxyAudit(ctx, proxyCancelMap, &proxyCancelMu, proxyAuditEnabled) })
	go connect.HandleError(func() { runReloadReconciler(ctx) })

	if profileAddr := os.Getenv("URNETWORK_PPROF"); profileAddr != "" {
		tlog("[profile] enabling diagnostics on %s (loopback only): /debug/pprof/*, /metrics/pool, /metrics/errors, /metrics\n", profileAddr)
		if err := connect.EnableProfiling(profileAddr); err != nil {
			if isHotSwapCandidate && errors.Is(err, syscall.EADDRINUSE) {
				// The parent keeps the port through its stream drain; keep
				// trying so the promoted process is not left without
				// diagnostics for the rest of its life.
				tlog("[profile] %s is held by the hotswap parent; retrying until it exits\n", profileAddr)
				go connect.HandleError(func() {
					enableProfilingWithRetry(ctx, profileAddr, connect.EnableProfiling, 90*time.Second, time.Second, tlog)
				})
			} else {
				tlog("[profile] failed to enable diagnostics: %v\n", err)
			}
		}
	}
	// The loopback diagnostics listener is on by default; the control key `pprof`
	// turns it off or moves it.
	startDefaultPprof()
	startEnvMetrics(isHotSwapCandidate)
	// /metrics is on by default (see metricsEnabledByState): auto mode binds
	// loopback plus the box's Tailscale addresses and never a public interface.
	startDefaultMetrics(globalControlState, isHotSwapCandidate)
	if 0 < port {
		tlog("[startup] status server listening on :%d\n", port)
		statusServer := &http.Server{
			Addr:    fmt.Sprintf(":%d", port),
			Handler: &Status{},
			// Guards against Slowloris-style connection
			// exhaustion (dribbled headers, opened-and-idle connections).
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
		}

		go func() {
			for {
				err := statusServer.ListenAndServe()
				if errors.Is(err, http.ErrServerClosed) {
					return
				}
				if err != nil {
					tlog("[status] error: %v — retrying in 30s\n", err)
				}
				select {
				case <-time.After(30 * time.Second):
					continue
				case <-ctx.Done():
					return
				}
			}
		}()
	} else {
		tlog("[startup] status server (no port)\n")
	}

	printReadyUnlessCondensed()

	<-ctx.Done()
	quiesceForRun(ctx, reloader)
	wg.Wait()
	workersStopped()
	// A scan started over the control socket follows this context. Join it
	// before the final state flushes so its probe results are written while
	// the process is still alive. stopAndWait cancels and waits without
	// holding the runner lock the scan goroutine needs to finish.
	globalProxyScanRunner.stopAndWait()
	// When shutdown was triggered by a hotswap parent drain, let the drain
	// goroutine finish its final flushes and exit call before main() exits.
	waitForHotswapDrain(15 * time.Second)

	writeLastState(closeDohCache)
	// Stop the background STUN probe loop. Log-only, and it would die with the
	// process anyway, but the loop waits on a five-minute timer between cycles
	// and there is no reason to leave it running through shutdown.
	connect.StopStunProbe()
	if metricsServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		metricsServer.Shutdown(ctx)
	}
	// a kick just before the stop must survive the restart that follows
	settleClientLimitHolds(2 * time.Second)
	exitCode := shutdownExitCode()
	if exitCode == 0 {
		markCleanShutdown()
		if home, err := os.UserHomeDir(); err == nil {
			// a planned stop: the next start must not count toward a crash loop
			connect.NoteGovernCleanExit(filepath.Join(home, ".urnetwork", "govern_outage"))
		}
	}
	// Explicitly clean up the control socket before os.Exit since
	// Go defers do not run on os.Exit. Without this, provider.sock is
	// permanently orphaned on disk across every restart.
	if cleanupControlSocket != nil {
		cleanupControlSocket()
	}
	os.Exit(exitCode)
}

// containerIDRe matches a default Docker container hostname (12-char hex),
// so we can omit it from the dashboard label when it carries no useful meaning.
var containerIDRe = regexp.MustCompile("^[0-9a-f]{12}$")
var metricsServer *http.Server

// providerStatePath returns the absolute filesystem path of a named
// provider state file under ~/.urnetwork (alongside `jwt`). Does not
// create the directory.
func providerStatePath(name string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".urnetwork", name), nil
}

var (
	errProviderKeyInvalidSize   = errors.New("invalid client key size")
	errProviderTlsBundleInvalid = errors.New("invalid TLS certificate bundle")

	providerStateReadFile        = os.ReadFile
	providerIdentityRetryBackoff = []time.Duration{
		200 * time.Millisecond,
		500 * time.Millisecond,
		1 * time.Second,
		2 * time.Second,
		5 * time.Second,
	}
	providerIdentityRetryWait = func(ctx context.Context, d time.Duration) error {
		if d <= 0 {
			return ctx.Err()
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
	providerIdentityNow = time.Now
	// Serializes the stored TLS bundle read, validity re-check, move-aside and
	// write so a slot cannot move aside a fresh bundle another slot just saved.
	providerTlsBundleMu sync.Mutex
)

// loadProviderIdentityMaterial fills clientSettings from the stored provider
// client key and TLS certificate using a background context.
func loadProviderIdentityMaterial(clientSettings *connect.ClientSettings) error {
	return loadProviderIdentityMaterialContext(context.Background(), clientSettings)
}

// readProviderClientKeySeedWithRetry reads .provider.key and retries transient
// read errors with providerIdentityRetryBackoff. An invalid key size fails
// immediately so the stored file is never replaced.
func readProviderClientKeySeedWithRetry(ctx context.Context) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for attempt := 0; ; attempt++ {
		seed, err := readProviderClientKeySeed()
		if err == nil {
			return seed, nil
		}
		if errors.Is(err, errProviderKeyInvalidSize) {
			return nil, fmt.Errorf("stored client key unusable: %w", err)
		}
		if attempt >= len(providerIdentityRetryBackoff) {
			return nil, fmt.Errorf("stored client key unusable: %w", err)
		}
		if waitErr := providerIdentityRetryWait(ctx, providerIdentityRetryBackoff[attempt]); waitErr != nil {
			return nil, fmt.Errorf("stored client key unusable: %w", waitErr)
		}
	}
}

// loadProviderIdentityMaterialContext fills clientSettings from the stored
// provider client key and TLS certificate. A missing file is a fresh install
// and is not an error. A transient client key read error is retried with
// backoff inside the slot; an empty or wrong-size client key refuses the slot
// immediately so the stored file is never replaced. An invalid TLS bundle is
// moved aside with a timestamp and regenerated so the slot keeps serving.
func loadProviderIdentityMaterialContext(ctx context.Context, clientSettings *connect.ClientSettings) error {
	seed, err := readProviderClientKeySeedWithRetry(ctx)
	if err != nil {
		return err
	}
	if 0 < len(seed) {
		clientSettings.ClientKeySeed = seed
	}
	var certPem, keyPem []byte
	for attempt := 0; ; attempt++ {
		certPem, keyPem, err = readProviderTlsCertAndKey()
		if err == nil {
			break
		}
		if errors.Is(err, errProviderTlsBundleInvalid) {
			if backupPath, moveErr := moveAsideInvalidProviderTlsBundle(); moveErr == nil && backupPath != "" {
				tlog("⚠️ [provider] %v; moved aside to %s and will regenerate.\n", err, backupPath)
			} else if moveErr != nil && !errors.Is(moveErr, os.ErrNotExist) {
				tlog("⚠️ [provider] %v; could not move aside (%v); will regenerate.\n", err, moveErr)
			}
			certPem, keyPem = nil, nil
			break
		}
		if attempt >= len(providerIdentityRetryBackoff) {
			tlog("⚠️ [provider] stored TLS certificate unreadable (%v); continuing and will regenerate.\n", err)
			certPem, keyPem = nil, nil
			break
		}
		if waitErr := providerIdentityRetryWait(ctx, providerIdentityRetryBackoff[attempt]); waitErr != nil {
			return waitErr
		}
	}
	if 0 < len(certPem) && 0 < len(keyPem) {
		if clientSettings.EncryptionSettings == nil {
			clientSettings.EncryptionSettings = connect.DefaultEncryptionSettings()
		}
		clientSettings.EncryptionSettings.ProvideTlsCertificatePem = certPem
		clientSettings.EncryptionSettings.ProvideTlsPrivateKeyPem = keyPem
	}
	return nil
}

func moveAsideInvalidProviderTlsBundle() (string, error) {
	providerTlsBundleMu.Lock()
	defer providerTlsBundleMu.Unlock()
	p, err := providerStatePath(".provider.cert")
	if err != nil {
		return "", err
	}
	// Re-check under the lock after a stale invalid read: another slot may
	// already have moved the bad file aside and saved a good bundle.
	if _, _, err := readProviderTlsCertAndKeyLocked(); !errors.Is(err, errProviderTlsBundleInvalid) {
		if err != nil {
			return "", err
		}
		return "", nil
	}
	stamp := providerIdentityNow().UTC().Format("20060102T150405.000000000Z")
	dst := fmt.Sprintf("%s.bad.%s", p, stamp)
	if err := os.Rename(p, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// readProviderClientKeySeed loads the Ed25519 seed for the provider
// client's long-lived identity key from `~/.urnetwork/.provider.key`.
// Returns (nil, nil) when the file does not exist — a fresh install.
// The file is the raw 32-byte seed; no encoding.
//
// A file that exists but cannot be read, or does not hold a 32-byte seed, is
// an error: the caller must not read it as "no key yet", because the client
// would then mint a new key and the provider would write it over the stored
// one.
func readProviderClientKeySeed() ([]byte, error) {
	p, err := providerStatePath(".provider.key")
	if err != nil {
		return nil, err
	}
	b, err := providerStateReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(b) != ed25519.SeedSize {
		return nil, fmt.Errorf("%s holds %d bytes, want a %d-byte seed: %w", p, len(b), ed25519.SeedSize, errProviderKeyInvalidSize)
	}
	return b, nil
}

// writeProviderClientKeySeed persists the Ed25519 seed to
// `~/.urnetwork/.provider.key` with 0600 permissions (sensitive
// material — anyone with this file can impersonate the provider
// against the platform identity layer).
func writeProviderClientKeySeed(seed []byte) error {
	p, err := providerStatePath(".provider.key")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	// Skip the write when the stored key is already this one: the key is
	// written again on every proxy launch, and a needless rewrite is another
	// chance for a power cut to land mid-write.
	if existing, err := os.ReadFile(p); err == nil && bytes.Equal(existing, seed) {
		return nil
	}
	return atomicWriteFile(p, seed, 0600)
}

// enableProviderEncryption turns on the per-peer e2e encryption sessions
// (post-quantum key exchange) on a provider's serving client. The provider
// serves plaintext and encrypted peers seamlessly: a session only forms when
// an initiator starts the handshake, and every enabled provider increases
// the set of peers that post-quantum initiators can reach. Opportunistic
// (not Required) so older consumers that cannot establish a session are
// still served.
func enableProviderEncryption(clientSettings *connect.ClientSettings) {
	if clientSettings.EncryptionSettings == nil {
		clientSettings.EncryptionSettings = connect.DefaultEncryptionSettings()
	}
	clientSettings.EncryptionSettings.Mode = connect.EncryptionModeOpportunistic
}

// readProviderTlsCertAndKey loads the sequence-level TLS server cert
// chain and matching private key from `~/.urnetwork/.provider.cert`
// (PEM, leaf first, possibly chained) and the private key from the
// same file (the PEM blocks are concatenated: cert blocks first,
// then a single `PRIVATE KEY` block). Returns (nil, nil, nil) when
// the file does not exist.
func readProviderTlsCertAndKey() (certPem []byte, keyPem []byte, returnErr error) {
	providerTlsBundleMu.Lock()
	defer providerTlsBundleMu.Unlock()
	return readProviderTlsCertAndKeyLocked()
}

func readProviderTlsCertAndKeyLocked() (certPem []byte, keyPem []byte, returnErr error) {
	p, err := providerStatePath(".provider.cert")
	if err != nil {
		return nil, nil, err
	}
	b, err := providerStateReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	// Split into cert blocks and the private key block.
	rest := b
	for {
		block, next := pem.Decode(rest)
		if block == nil {
			break
		}
		// re-encode the block so the output is canonical PEM (one
		// trailing newline per block).
		blockPem := pem.EncodeToMemory(block)
		if block.Type == "CERTIFICATE" {
			certPem = append(certPem, blockPem...)
		} else {
			// First non-cert block (typically `PRIVATE KEY` or
			// `EC PRIVATE KEY`) is treated as the key. Stop after
			// the first key block.
			keyPem = blockPem
			break
		}
		rest = next
	}
	if len(certPem) == 0 || len(keyPem) == 0 {
		return nil, nil, fmt.Errorf("%s does not hold both a certificate and a private key: %w", p, errProviderTlsBundleInvalid)
	}
	if _, err := tls.X509KeyPair(certPem, keyPem); err != nil {
		return nil, nil, fmt.Errorf("%s holds a damaged certificate or key (%v): %w", p, err, errProviderTlsBundleInvalid)
	}
	return certPem, keyPem, nil
}

// writeProviderTlsCertAndKey persists the sequence-level TLS server
// cert and private key to `~/.urnetwork/.provider.cert` with 0600
// permissions. The cert blocks are written first, then the private
// key block, so the on-disk file is a self-contained PEM bundle.
func writeProviderTlsCertAndKey(certPem, keyPem []byte) error {
	providerTlsBundleMu.Lock()
	defer providerTlsBundleMu.Unlock()
	p, err := providerStatePath(".provider.cert")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	out := make([]byte, 0, len(certPem)+len(keyPem))
	out = append(out, certPem...)
	out = append(out, keyPem...)
	// Skip the write when the stored bundle is already this one.
	if existing, err := os.ReadFile(p); err == nil && bytes.Equal(existing, out) {
		return nil
	}
	return atomicWriteFile(p, out, 0600)
}

// proxyAuthRetryDelay picks the wait before the next auth retry. A 429 means
// the API is explicitly asking us to slow down, unlike a timeout (which is
// just as likely transient on our end), so it scales more aggressively with
// the attempt count than every other error — otherwise a batch of proxies
// that all hit 429s keeps hammering the API at the same rate.
//
// Non-429 errors still scale with attempt, just gentler (1s/attempt instead
// of 5s/attempt, capped at 15s instead of 60s): a proven proxy's 9th retry
// got the exact same 0.5-10.5s jitter as its 1st, giving a chronically
// flaky proxy no extra breathing room as its failure streak grew.
// proxyURLGiveUpRetryBase is the starting delay before a URL-sourced proxy
// that exhausted its auth attempts is automatically retried via a delayed
// reload trigger — a lightweight time.AfterFunc, not a per-proxy goroutine.
// proxyURLGiveUpRetryDelay doubles this on every subsequent give-up cycle
// for the same address, up to proxyURLGiveUpRetryCap, so a chronically dead
// address stops competing for an auth-rate-limiter slot as often as a fresh
// one.
const (
	proxyURLGiveUpRetryBase = 15 * time.Minute
	proxyURLGiveUpRetryCap  = 24 * time.Hour

	// proxyURLGiveUpEvictAfterCycles is the lifetime give-up count at which a
	// URL-sourced address is permanently evicted (see evictProxyURLAddress)
	// instead of requeued again. At 4 cycles the doubling backoff reaches 2h
	// (15min → 30min → 1h → 2h), so a dead proxy is evicted after roughly
	// 4 hours of wall time. The 24h blacklist cooldown then prevents re-entry;
	// the blacklist pruner removes it after 24h, and the next URL fetch cycle
	// re-probes it from scratch (must pass the dual-stage probe to re-enter).
	proxyURLGiveUpEvictAfterCycles = 4
)

// proxyURLGiveUpRetryDelay computes the requeue delay for a URL-sourced
// proxy's Nth give-up (giveUpCount is 1-indexed: this call is for the
// giveUpCount'th give-up, so giveUpCount=1 is the very first time this
// address gave up). Doubles proxyURLGiveUpRetryBase each cycle, capped at
// proxyURLGiveUpRetryCap, with up to 20% jitter so many addresses that gave
// up around the same time don't all retry in the same instant.
func proxyURLGiveUpRetryDelay(giveUpCount int) time.Duration {
	if giveUpCount < 1 {
		giveUpCount = 1
	}
	delay := proxyURLGiveUpRetryBase
	for i := 1; i < giveUpCount; i++ {
		delay *= 2
		if delay >= proxyURLGiveUpRetryCap {
			delay = proxyURLGiveUpRetryCap
			break
		}
	}
	jitter := time.Duration(mathrand.Int63n(int64(delay)/5 + 1)) // up to 20%
	return delay + jitter
}

// proxyAuthSlowRetryDelay is the backoff for an operator-curated proxy
// (file/internal/direct) that has exhausted its fast retries. Rather than give
// up, it keeps trying on a slow schedule:
//
//   - Attempts 1-3: 5m, 10m, 15m (original ramp — catches brief flapping)
//   - Attempt 4+:    24h (daily — one attempt per day until 14-day drop)
//
// Jitter spreads a large batch so they do not all re-hit the API on the
// same tick.
func proxyAuthSlowRetryDelay(slowAttempt int) time.Duration {
	if slowAttempt < 1 {
		slowAttempt = 1
	}
	var base time.Duration
	if slowAttempt <= slowRetryRampAttempts {
		base = time.Duration(slowAttempt) * 5 * time.Minute
	} else {
		base = slowRetryDailyInterval
	}
	return base + time.Duration(mathrand.Intn(30000))*time.Millisecond
}

func proxyAuthRetryDelay(err error, attempt int) time.Duration {
	if isRateLimitedError(err) {
		delay := time.Duration(attempt)*5*time.Second + time.Duration(mathrand.Intn(5000))*time.Millisecond
		if delay > 60*time.Second {
			delay = 60 * time.Second
		}
		return delay
	}
	delay := time.Duration(500+mathrand.Intn(3000)) * time.Millisecond
	if attempt > 1 {
		delay += time.Duration(attempt-1) * time.Second
	}
	if delay > 15*time.Second {
		delay = 15 * time.Second
	}
	return delay
}

// startupRenewalRetryDelay bounds the retry loop of a saved login whose
// startup renewal failed without a clear refusal. The first few attempts keep
// the short auth retry ramp so a brief glitch recovers quickly. After that the
// wait doubles from 30 seconds to a 10 minute ceiling, so a backend outage
// does not retry every slot every 15 seconds.
func startupRenewalRetryDelay(err error, attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt <= 3 {
		return proxyAuthRetryDelay(err, attempt)
	}
	base := 30 * time.Second << min(attempt-4, 5)
	if base > 10*time.Minute {
		base = 10 * time.Minute
	}
	if short := proxyAuthRetryDelay(err, attempt); short > base {
		base = short
	}
	return base + recoveryJitter(min(base/4, time.Minute))
}

// providerDescription builds the display-name string sent as the client
// description at mint AND renewal time: "Identity [Version]", where Identity
// is the node name (URNETWORK_NODE_NAME, else HOST_HOSTNAME, else hostname,
// then ~/.urnetwork/node_name override), optionally "Name @ RedactedIP" when
// the public IP is detected. Kept as ONE helper so mint (provideAuth) and
// in-process renewal (runProxyJWTWatcher) always agree — the server UPDATEs
// the row's description on renewal, so divergence would silently rename the
// device in the dashboard.
func providerDescription(nodeName string) string {
	// Check the runtime override file first — this is what
	// `urnet-tools set node-name` writes, and it can be changed
	// without restarting the provider.
	displayName := resolveNodeName(nodeName)

	// If the startup name was empty and no override file exists,
	// fall back to HOST_HOSTNAME then os.Hostname (same as before).
	if displayName == "" {
		hostname, _ := os.Hostname()
		if hostHostname := strings.TrimSpace(os.Getenv("HOST_HOSTNAME")); hostHostname != "" {
			displayName = hostHostname
		} else {
			displayName = hostname
		}
	}

	isContainerID := containerIDRe.MatchString(displayName)
	publicIP := resolvePublicIP()

	var dashboardLabel string
	if ip4 := net.ParseIP(publicIP).To4(); ip4 != nil {
		parts := strings.Split(ip4.String(), ".")
		redactedIP := fmt.Sprintf("%s.x.x.%s", parts[0], parts[3])
		if displayName == "" || isContainerID {
			dashboardLabel = redactedIP
		} else {
			dashboardLabel = fmt.Sprintf("%s @ %s", displayName, redactedIP)
		}
	} else {
		if displayName == "" || isContainerID {
			dashboardLabel = "provider"
		} else {
			dashboardLabel = displayName
		}
	}
	description := fmt.Sprintf("%s [%s]", dashboardLabel, RequireVersion())
	logDashboardLabel(description)
	return description
}

var (
	lastDashboardLabelMu sync.Mutex
	lastDashboardLabel   string
)

// logDashboardLabel reports the identity the node presents on the dashboard,
// the first time it resolves and on every change after that.
//
// providerDescription runs once per proxy per renewal, so logging every call
// would bury the log on a box with hundreds of proxies. Logging only on change
// is what makes `urnet-tools rename` and `urnet-tools show-ip` verifiable from
// the node's own log: both take effect at the next renewal rather than
// immediately, so without this an operator has no way to confirm from the logs
// that the provider picked the change up.
func logDashboardLabel(description string) {
	lastDashboardLabelMu.Lock()
	defer lastDashboardLabelMu.Unlock()
	if description == lastDashboardLabel {
		return
	}
	if lastDashboardLabel == "" {
		tlog("🏷️ [identity] dashboard label: %s\n", description)
	} else {
		tlog("🏷️ [identity] dashboard label changed: %s -> %s\n", lastDashboardLabel, description)
	}
	lastDashboardLabel = description
}

// ipDetectionDisabledPath returns ~/.urnetwork/disable_ip_autodetect, a file
// an operator can create to prevent the provider from fetching its public IP
// at startup/renewal. An empty file or missing file has no effect.
func ipDetectionDisabledPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".urnetwork", "disable_ip_autodetect"), nil
}

// ipDetectionDisabled checks whether the operator has created the disable file.
// Re-checked on every call so it can be toggled at runtime via:
//
//	urnet-tools ip-detect off   (creates the file)
//	urnet-tools ip-detect on    (removes the file)
//
// Binary users can also create/remove the file directly:
//
//	touch ~/.urnetwork/disable_ip_autodetect     # disable
//	rm ~/.urnetwork/disable_ip_autodetect         # re-enable
func ipDetectionDisabled() bool {
	path, err := ipDetectionDisabledPath()
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

// resolvePublicIP returns the public IP advertised by the provider for
// dashboard identity. Priority:
//  1. URNETWORK_PUBLIC_IP env var (operators running Docker/systemd can set
//     this). The IPv6 address is still looked up for the provider-local guard.
//  2. ~/.urnetwork/disable_ip_autodetect file exists (operator opted out) → ""
//  3. cached fetch from ip.me (5s timeout) — cached for 60s to avoid hammering
//     the external service when minting/renewing many proxy identities
func resolvePublicIP() string {
	if v := strings.TrimSpace(os.Getenv("URNETWORK_PUBLIC_IP")); v != "" {
		// Docker sets the variable to the IPv4 address on every start, so the
		// guard keeps a known IPv6 address beside it and learns it by lookup
		// unless lookups are turned off.
		publishOverrideWithIPv6(v)
		if !ipDetectionDisabled() {
			refreshPublicIPs(v)
		}
		return v
	}
	if ipDetectionDisabled() {
		return ""
	}
	if ip := getCachedPublicIP(); ip != "" {
		return ip
	}
	return ""
}

// getCachedPublicIP returns the cached public IP if still fresh (60s TTL).
// Otherwise, it kicks off a background refresh and returns the stale cache
// (or empty if no cache exists) immediately — the fetch must NEVER block the
// caller, because resolvePublicIP() runs on the proxy mint/renewal hot path
// (providerDescription) and serializing behind a blocking HTTP call to ip.me
// stalls every proxy identity operation on the provider for up to 5s.
var (
	// cachedIP is the public IPv4 address. It feeds the dashboard label and
	// the provider-local guard.
	cachedIP string
	// cachedIPv6 is the public IPv6 address. It feeds the provider-local
	// guard only, never the dashboard label.
	cachedIPv6   string
	cachedIPTime time.Time
	cachedIPMu   sync.Mutex
	// cachedIPRefresh is true while a background refresh is in flight.
	cachedIPRefresh bool
	ipCacheTTL      = 60 * time.Second

	fetchPublicIPFunc   = fetchPublicIP
	fetchPublicIPv6Func = fetchPublicIPv6

	// publishProviderObservedAddrs is connect.SetProviderObservedAddresses.
	// The setter replaces the whole set, so every caller passes every family
	// it knows. Tests replace it to record the set.
	publishProviderObservedAddrs = func(addrs []netip.Addr) {
		connect.SetProviderObservedAddresses(addrs)
	}
)

func getCachedPublicIP() string {
	return refreshPublicIPs("")
}

// refreshPublicIPs returns the cached IPv4 address and starts a background
// refresh when the cache is stale. With an operator override only the IPv6
// address is looked up, and the override stands in for the IPv4 one.
func refreshPublicIPs(override string) string {
	cachedIPMu.Lock()
	now := time.Now()
	fresh := now.Sub(cachedIPTime) < ipCacheTTL
	ip := cachedIP
	// Cache is stale or empty: return what we have immediately and refresh
	// in the background so the hot path is never blocked. Only the first
	// caller to observe a stale cache kicks off the fetch — cachedIPRefresh
	// makes every concurrent/later caller in the same refresh window skip
	// spawning its own goroutine, so a burst of callers (e.g. every proxy
	// on this provider hitting a cold or just-expired cache at once) issues
	// exactly one outbound request per family, not one per caller.
	shouldFetch := !fresh && !cachedIPRefresh
	// Capture the funcs here, under the lock, rather than reading the
	// package vars from inside the goroutine below. Tests swap them (also
	// under cachedIPMu — see ip_autodetect_test.go) to avoid hitting the
	// network; reading an unsynchronized var from a goroutine that can
	// easily outlive its triggering test is a real data race, not just a
	// theoretical one — an earlier test's in-flight background fetch and a
	// later test's swap have raced under -race in CI.
	var fetch4 func() string
	var fetch6 func() string
	var publish func([]netip.Addr)
	if shouldFetch {
		cachedIPRefresh = true
		fetch4 = fetchPublicIPFunc
		fetch6 = fetchPublicIPv6Func
		publish = publishProviderObservedAddrs
	}
	cachedIPMu.Unlock()

	if fresh {
		return ip
	}

	if shouldFetch {
		go func() {
			ip4 := ""
			if override == "" {
				ip4 = fetch4()
			}
			ip6 := fetch6()
			cachedIPMu.Lock()
			if ip4 != "" {
				cachedIP = ip4
			}
			if ip6 != "" {
				cachedIPv6 = ip6
			}
			// The attempt time moves even when a lookup fails, so a host
			// without an IPv6 route tries once per TTL, not once per
			// caller. A family that was known earlier stays known until
			// its own lookup returns a new value.
			cachedIPTime = time.Now()
			cachedIPRefresh = false
			// One call carries both families: the setter replaces the whole
			// set, so publishing them apart would drop the other one.
			own := cachedIP
			if override != "" {
				own = override
			}
			publish(observedPublicAddrs(own, cachedIPv6))
			cachedIPMu.Unlock()
			logObservedIPv6(ip6)
		}()
	}
	return ip
}

// publishOverrideWithIPv6 publishes the operator's address together with the
// IPv6 address known so far. It holds cachedIPMu so it cannot replace a newer
// set from a refresh with an older one.
func publishOverrideWithIPv6(override string) {
	cachedIPMu.Lock()
	defer cachedIPMu.Unlock()
	if addrs := observedPublicAddrs(override, cachedIPv6); len(addrs) > 0 {
		publishProviderObservedAddrs(addrs)
	}
}

// observedPublicAddrs returns the guard addresses for the public values this
// host knows, skipping empty and unparseable ones. Every published set is
// built this way so both families always travel together.
func observedPublicAddrs(values ...string) []netip.Addr {
	addrs := make([]netip.Addr, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		addr, err := netip.ParseAddr(value)
		if err != nil {
			continue
		}
		addrs = append(addrs, addr)
	}
	return addrs
}

// publishObservedPublicIP tells the provider-local guard which public address
// this host is reachable from, so a client-named destination that resolves to
// it — or to our own NAT gateway's address — is refused at dial (URN-01).
// A gateway address never appears on an interface, so this is the only way the
// guard learns it.
func publishObservedPublicIP(value string) {
	addrs := observedPublicAddrs(value)
	if len(addrs) == 0 {
		return
	}
	publishProviderObservedAddrs(addrs)
}

var (
	lastObservedIPv6Mu sync.Mutex
	lastObservedIPv6   string
)

// logObservedIPv6 reports the public IPv6 address the guard learned, once per
// value. It is a line of its own: the dashboard label stays IPv4. A host with
// no IPv6 passes "" and logs nothing however often the refresh runs. Reports
// whether it logged, so a test can hold the suppression to account.
func logObservedIPv6(ipv6 string) bool {
	if ipv6 == "" {
		return false
	}
	lastObservedIPv6Mu.Lock()
	defer lastObservedIPv6Mu.Unlock()
	if ipv6 == lastObservedIPv6 {
		return false
	}
	tlog("🛡️ [guard] observed public IPv6 %s\n", ipv6)
	lastObservedIPv6 = ipv6
	return true
}

// fetchPublicIPv6 retrieves the public IPv6 address from ip.me over IPv6 only.
// A host without an IPv6 route gets "" rather than an IPv4 answer, which is
// not an IPv6 egress. Uses the same 5 second timeout as fetchPublicIP.
func fetchPublicIPv6() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 5 * time.Second, Transport: newPublicIPv6Transport(publicIPv6DialContext)}
	return fetchPublicIPv6WithClient(ctx, client)
}

// fetchPublicIPv6WithClient performs the lookup. Split out so a test can stub
// the response instead of reaching the network.
func fetchPublicIPv6WithClient(ctx context.Context, client *http.Client) string {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://ip.me", nil)
	if err != nil {
		return ""
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return ""
	}
	return parsePublicIPv6(body)
}

// parsePublicIPv6 returns the trimmed address when the body holds an IPv6
// address, else "". An IPv4 body means the service answered over IPv4.
func parsePublicIPv6(body []byte) string {
	ip := strings.TrimSpace(string(body))
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() != nil {
		return ""
	}
	return parsed.String()
}

// newPublicIPv6Transport returns a transport that dials IPv6 only. It uses no
// proxy on purpose: a proxy would answer with its own address, not this host's
// egress.
func newPublicIPv6Transport(dialContext func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Transport {
	return &http.Transport{
		Proxy: nil,
		// Each lookup builds its own transport, so nothing would reuse or
		// close a kept connection.
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialContext(ctx, "tcp6", addr)
		},
	}
}

func publicIPv6DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	var dialer net.Dialer
	return dialer.DialContext(ctx, network, addr)
}

// fetchPublicIP retrieves the public IPv4 address from ip.me.
// Uses a 5-second timeout context to avoid hanging at startup.
func fetchPublicIP() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "https://ip.me", nil)
	if err != nil {
		return ""
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16))
	if err != nil {
		return ""
	}
	ip := strings.TrimSpace(string(body))
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return ""
	}
	// Only accept IPv4 — the provider's redaction logic (first.x.x.last)
	// assumes a 4-octet address. Ignore IPv6 responses.
	if parsed.To4() == nil {
		return ""
	}
	return ip
}

// newProviderAuthClientArgsForRenewal builds the AuthNetworkClientArgs used to
// RENEW an existing per-proxy client identity. Unlike the mint path
// (newProviderAuthClientArgs), it carries ClientId so the server updates the
// existing network_client row and signs a fresh JWT for the SAME
// client_id/device_id — preserving server-side reliability reputation.
// SourceClientId stays nil: proxies remain independent top-level clients.
func newProviderAuthClientArgsForRenewal(description string, clientId connect.Id) *connect.AuthNetworkClientArgs {
	return &connect.AuthNetworkClientArgs{
		ClientId:      &clientId,
		Description:   description,
		DeviceSpec:    "",
		ProvideIntent: provideIntentEnabled(),
	}
}

// renewalTransientError marks a renewal that failed before the platform gave a
// verdict on the identity: a dropped connection, a timeout, a 5xx/408/429 answer
// or a cancelled context. It says nothing about whether the client still exists,
// so the caller must retry rather than throw the identity away by minting a new
// one. Only the exact missing-client response can start confirmation.
type renewalTransientError struct{ err error }

func (e *renewalTransientError) Error() string { return e.err.Error() }
func (e *renewalTransientError) Unwrap() error { return e.err }

func isRenewalTransient(err error) bool {
	var transient *renewalTransientError
	return errors.As(err, &transient)
}

// renewClientJWT renews the per-proxy client JWT for an existing client
// identity, using the account JWT as the Bearer credential. Returns the fresh
// client JWT (same client_id claim), or an error. It mirrors the auth-client
// call in provideAuth but with ClientId set — the renewal path.
//
// clientStrategy MUST be the proxy's own strategy (the one carrying
// ProxySettings): the mint path dials the API through the proxy, and renewal
// must egress the same way or it fails on any box that reaches the API only
// via its proxy, and would correlate the whole fleet to one host IP.
func renewClientJWT(ctx context.Context, apiUrl, byJwt string, clientId connect.Id, description string, clientStrategy *connect.ClientStrategy) (string, error) {
	if clientStrategy == nil {
		clientStrategy = newProviderPlatformStrategy(ctx, apiUrl)
	}
	api := connect.NewBringYourApi(ctx, clientStrategy, apiUrl)
	api.SetByJwt(byJwt)

	callback, channel := connect.NewBlockingApiCallback[*connect.AuthNetworkClientResult](ctx)
	api.AuthNetworkClient(newProviderAuthClientArgsForRenewal(description, clientId), callback)

	var result connect.ApiCallbackResult[*connect.AuthNetworkClientResult]
	select {
	case <-ctx.Done():
		return "", &renewalTransientError{ctx.Err()}
	case result = <-channel:
	}
	if result.Error != nil {
		apiErr := fmt.Errorf("auth-client renewal api error: %w", result.Error)
		if renewalHTTPRefusal(result.Error) {
			// the platform answered with a permanent refusal (4xx other than
			// 408/429): that is a verdict, not an outage
			return "", apiErr
		}
		return "", &renewalTransientError{apiErr}
	}
	if result.Result == nil {
		return "", fmt.Errorf("empty result from auth-client renewal API")
	}
	if result.Result.Error != nil {
		return "", renewalRejection(result.Result)
	}
	if result.Result.ByClientJwt == "" {
		return "", fmt.Errorf("empty by_client_jwt in renewal response")
	}
	if !jwtContainsClientId(result.Result.ByClientJwt) {
		return "", fmt.Errorf("regression guard: renewal returned a JWT without client_id claim")
	}
	// The whole "true renewal" premise rests on the server honoring the
	// supplied ClientId. If it returns a valid JWT for a DIFFERENT client
	// (row deleted, revoked, future server mints new), hot-swapping it would
	// split the running client's identity and poison the store forever.
	if got := jwtClientId(result.Result.ByClientJwt); got != clientId.String() {
		return "", fmt.Errorf("renewal returned client_id %q, want %q — refusing to swap", got, clientId.String())
	}
	return result.Result.ByClientJwt, nil
}

// renewalHTTPRefusal reports whether err is a non-200 HTTP answer that is a
// permanent refusal: a 4xx other than 408 (request timeout) and 429 (rate
// limited), which say "try again" rather than "no". Transport errors and 5xx
// carry no verdict. The status is read from the "<code> <text>: <body>" prefix
// that httpErrorFromResponse puts on every non-200 answer.
func renewalHTTPRefusal(err error) bool {
	// During an outage a 4xx cannot be trusted: a degraded backend or the gateway
	// in front of it says no to good tokens, and minting a fresh identity off that
	// answer loses the old one.
	if renewalBackendDegraded() {
		return false
	}
	msg := err.Error()
	if len(msg) < 4 || msg[3] != ' ' {
		return false
	}
	code, convErr := strconv.Atoi(msg[:3])
	if convErr != nil {
		return false
	}
	// 499 is a load balancer's "client closed request", not an answer about the token
	return 400 <= code && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests && code != 499
}

// renewalBackendDegraded reports whether the backend is failing right now. A
// variable so tests can force either answer.
var renewalBackendDegraded = connect.BackendDegraded

// renewClientJWTFn is the injectable renewal entry point. It defaults to the
// real network-backed renewClientJWT but can be overridden in tests to exercise
// the renew-on-expiry branch of provideAuth deterministically.
var renewClientJWTFn = renewClientJWT

// storedRenewalError types a rejected account sign-in for an operator child,
// so the supervisor sets the token aside and signs in again.
func storedRenewalError(opts docopt.Opts, bearer string, err error) error {
	if operatorChild, _ := opts.Bool("--operator-child"); operatorChild {
		return networkCredentialRejection(err, bearer)
	}
	return err
}

func provideAuth(ctx context.Context, clientStrategy *connect.ClientStrategy, apiUrl string, opts docopt.Opts, nodeName string, identityKey string) (byClientJwt string, clientId connect.Id, reused bool, returnErr error) {
	outcome := authError
	defer func() {
		if returnErr == nil {
			outcome = authOK
		} else {
			connect.RecordError(connect.ErrorAuth, "provider authentication failed")
		}
		authOutcomeCounts[outcome].Add(1)
	}()
	missingKey := missingClientRenewalKey(identityKey)
	defer func() {
		if returnErr == nil {
			clearMissingClientAnswers(missingKey)
		}
	}()
	home, err := os.UserHomeDir()
	if err != nil {
		// No HOME: no persisted JWT possible. Surface as a normal error, not
		// a panic (the old panic killed --version and one-shot commands in
		// bare environments; shakedown finding 2026-08-15).
		returnErr = fmt.Errorf("could not determine home directory: %w", err)
		return
	}
	jwtPath := filepath.Join(home, ".urnetwork", "jwt")

	if _, err := os.Stat(jwtPath); errors.Is(err, os.ErrNotExist) {
		// jwt does not exist
		returnErr = fmt.Errorf("Jwt does not exist at %s", jwtPath)
		return
	}

	byJwtBytes, err := os.ReadFile(jwtPath)
	if err != nil {
		returnErr = err
		return
	}
	byJwt := strings.TrimSpace(string(byJwtBytes))

	// Layer 1: local pre-validation — avoids a network round-trip for an already-expired token.
	// A stored client token that is still valid needs no server call, so the
	// slot keeps serving on it. Everything else (renewal, mint) needs a valid
	// account token.
	if err := validateJWTExpiry(byJwt); err != nil {
		if hotRestartEnabled() {
			if entry, ok := globalClientJWTStore.Get(identityKey); ok {
				if parsedId, usable := usableClientEntry(entry, byJwt); usable {
					logAccountTokenExpired()
					globalClientJWTStore.Touch(identityKey)
					return entry.ByClientJWT, parsedId, true, nil
				}
			}
		}
		returnErr = err
		return
	}

	// A stored client JWT is only safe to reuse under the network identity
	// that minted it — otherwise switching accounts (USER_AUTH change, new
	// ~/.urnetwork/jwt) would silently keep providing under the previous
	// account. An unscoped network_id claim on either side is treated as a
	// mismatch (mint fresh) rather than a match, since that's the safer
	// default for credential reuse.
	//
	// Hot restart (reuse of persisted client JWTs across process restarts)
	// has been ON by default since v3.23.0-fix.26 (URNETWORK_HOT_RESTART
	// != "0"). Explicitly set URNETWORK_HOT_RESTART=0 to disable.
	//
	// Legacy entries (stored with NetworkID="") may lack the network_id
	// field because they predate the field being added, or because the
	// account JWT at the time of storage had no network_id claim. These
	// are treated as compatible when the current account JWT DOES carry
	// a network_id (assumed same network, minted under the same account).
	// If the current JWT has no network_id claim, we always mint fresh
	// since we can't verify safe reuse. The first successful reuse or
	// renewal stamps the current NetworkID into the store, so subsequent
	// restarts get a clean match and any later account/network swap is
	// detected by the mismatch guard above rather than silently reusing
	// a stale identity.
	// Compute description early — needed for both the renewal fallback path
	// (reuse an expired stored identity) and the fresh-mint path below.
	description := providerDescription(nodeName)

	currentNetworkId, haveCurrentNetworkId := jwtNetworkId(byJwt)
	displayKey := proxyKeyDisplay(identityKey)
	if hotRestartEnabled() {
		if entry, ok, loadErr := globalClientJWTStore.login(identityKey); loadErr != nil {
			return "", connect.Id{}, false, &storedRenewalFailure{loadErr}
		} else if ok {
			// If the account JWT has no network_id claim, fill it in from the stored entry
			// to reuse/renew the existing client ID instead of minting a fresh one.
			if !haveCurrentNetworkId && entry.NetworkID != "" {
				currentNetworkId = entry.NetworkID
				haveCurrentNetworkId = true
			}
			// Fall back: if still missing, check if any entry in the store has a known network_id
			if !haveCurrentNetworkId {
				if knownNet := currentProviderNetworkID(); knownNet != "" {
					currentNetworkId = knownNet
					haveCurrentNetworkId = true
				}
			}
			if !haveCurrentNetworkId || (entry.NetworkID != "" && entry.NetworkID != currentNetworkId) {
				tlog("🔥 [identity] %s: network_id mismatch (stored=%q current=%q have_current=%v), minting fresh\n", displayKey, entry.NetworkID, currentNetworkId, haveCurrentNetworkId)
			} else if network := accountNetworkId(entry.ByClientJWT); network != "" && network != currentNetworkId {
				return "", connect.Id{}, false, &storedRenewalFailure{errors.New("saved token belongs to a different network")}
			} else {
				parsedId, parseErr := connect.ParseId(entry.ClientID)
				claim := jwtClientId(entry.ByClientJWT)
				if parseErr != nil || parsedId == (connect.Id{}) {
					// A damaged index can still have an intact login for this network.
					parsedId, parseErr = connect.ParseId(claim)
					if parseErr != nil || parsedId == (connect.Id{}) || accountNetworkId(entry.ByClientJWT) != currentNetworkId {
						return "", connect.Id{}, false, &damagedStoredIdentity{Entry: entry, Reason: "unreadable saved client ID"}
					}
					original := entry
					entry.ClientID = parsedId.String()
					if err := globalClientJWTStore.repairLogin(identityKey, original, entry); err != nil {
						return "", connect.Id{}, false, &storedRenewalFailure{err}
					}
				}
				if validateJWTExpiry(entry.ByClientJWT) != nil || claim != entry.ClientID || parseJWTExpiryTime(entry.ByClientJWT) == nil {
					renewedJwt, renewErr := renewClientJWTFn(ctx, apiUrl, byJwt, parsedId, description, clientStrategy)
					if retryAfter, ok := renewalRefusal(renewErr); ok {
						recordRecoveryHold(byJwt, retryAfter, time.Now())
					}
					if renewErr == nil {
						if err := validateRenewedLogin(renewedJwt, parsedId, currentNetworkId, time.Now()); err != nil {
							return "", connect.Id{}, false, &storedRenewalFailure{err}
						}
						if putErr := globalClientJWTStore.rotateSameIdentity(identityKey, clientJWTEntry{
							ByClientJWT: renewedJwt, ClientID: entry.ClientID, NetworkID: currentNetworkId, MintedAt: time.Now(),
						}, func() bool { return ctx == nil || identityCurrent(ctx, identityKey) }); putErr != nil {
							if errors.Is(putErr, errIdentityOwnershipChanged) {
								// Another writer now owns this slot: the renewed
								// token must not become the slot's credential.
								tlog("🔥 [identity] %s: renewal of identity %s was refused by the store: %v\n", displayKey, parsedId, putErr)
								return "", connect.Id{}, false, &storedRenewalFailure{storedRenewalError(opts, byJwt, fmt.Errorf("renewal of %s refused by the client store: %w", parsedId, putErr))}
							}
							tlog("⚠️ [identity] failed to persist renewed client JWT for %s: %v\n", displayKey, putErr)
						}
						return renewedJwt, parsedId, true, nil
					}
					if errors.Is(renewErr, errClientMissing) {
						// Only an owning account sign-in (no client claim) can
						// establish that the platform no longer has this
						// client. A client bearer for a sibling can receive
						// the same missing answer while the client is alive,
						// so it never proves loss and stays deferred.
						owning := ""
						if parsedId != (connect.Id{}) {
							owning = recoveryNetwork(byJwt, entry.ByClientJWT, parsedId, time.Now())
						}
						if claim == entry.ClientID && accountNetworkId(entry.ByClientJWT) == currentNetworkId {
							if owning == "" {
								globalClientJWTStore.Touch(identityKey)
								return "", connect.Id{}, false, &storedRenewalFailure{storedRenewalError(opts, byJwt, errClientMissing)}
							}
							// The first answer keeps the saved login on doubt;
							// a repeated answer for the same client reaches the
							// confirmation path instead of deferring forever.
							if noteMissingClientAnswer(missingKey, entry.ClientID, owning) < 2 {
								globalClientJWTStore.Touch(identityKey)
								return "", connect.Id{}, false, &storedRenewalFailure{storedRenewalError(opts, byJwt, errClientMissing)}
							}
							return "", connect.Id{}, false, &damagedStoredIdentity{Entry: entry, Reason: "saved client is gone and its renewal answered missing again", Account: byJwt, Confirm: true}
						}
						return "", connect.Id{}, false, &damagedStoredIdentity{Entry: entry, Reason: "saved client is gone and its token lacks matching claims", Account: byJwt, Confirm: true}
					}
					return "", connect.Id{}, false, &storedRenewalFailure{storedRenewalError(opts, byJwt, renewErr)}
				}
				reused = true
				// Self-heal: stamp the current network_id onto legacy
				// entries (stored with NetworkID="") so a future
				// account/network swap is detected by the mismatch guard
				// above instead of silently reusing a stale identity. Only
				// fires for entries whose NetworkID differs from the
				// current one — after the first reuse they match, so this
				// is a one-time write per proxy at startup, not per-auth.
				if entry.NetworkID != currentNetworkId {
					if putErr := globalClientJWTStore.rotateSameIdentity(identityKey, clientJWTEntry{
						ByClientJWT: entry.ByClientJWT,
						ClientID:    entry.ClientID,
						NetworkID:   currentNetworkId,
						MintedAt:    entry.MintedAt,
					}, func() bool { return ctx == nil || identityCurrent(ctx, identityKey) }); putErr != nil {
						tlog("⚠️ [identity] failed to self-heal network_id for %s: %v\n", displayKey, putErr)
					}
				}
				// Stamp the reuse (in memory, throttled to once a day) so an entry
				// that is in use never looks idle to the prune.
				globalClientJWTStore.Touch(identityKey)
				return entry.ByClientJWT, parsedId, true, nil
			}
		}
	}

	// A refusal pauses creates across the account. Same-ID renewals above
	// remain available during the hold.
	if path := recoveryBudgetPath(currentNetworkId); path != "" {
		now := time.Now()
		b, err := readRecoveryBudgetFile(path, now)
		if err != nil {
			return "", connect.Id{}, false, &storedRenewalFailure{err}
		}
		if b.HoldUntil.After(now) {
			return "", connect.Id{}, false, &storedRenewalFailure{errIdentityLimit}
		}
	}
	api := connect.NewBringYourApi(connect.WithSinglePostAttempt(ctx), clientStrategy, apiUrl)

	api.SetByJwt(byJwt)

	authClientCallback, authClientChannel := connect.NewBlockingApiCallback[*connect.AuthNetworkClientResult](ctx)

	// Final Description: "Identity [Version]" — computed by the shared helper
	// so mint (here) and in-process renewal (runProxyJWTWatcher) always send
	// the same string; the server UPDATEs the row's description on renewal.

	authClientArgs := &connect.AuthNetworkClientArgs{
		Description:   description,
		DeviceSpec:    "",
		ProvideIntent: provideIntentEnabled(),
	}

	api.AuthNetworkClient(authClientArgs, authClientCallback)

	var authClientResult connect.ApiCallbackResult[*connect.AuthNetworkClientResult]
	select {
	case <-ctx.Done():
		tlog("[auth] exiting: signal received during auth-client request\n")
		returnErr = ctx.Err()
		return
	case authClientResult = <-authClientChannel:
	}

	if authClientResult.Error != nil {
		if retryAfter, ok := recoveryRefusal(authClientResult.Error); ok {
			recordRecoveryHold(byJwt, retryAfter, time.Now())
		}
		if strings.HasPrefix(authClientResult.Error.Error(), "429 ") {
			outcome = authRateLimited
		}
		// Only an operator child of provide --all-operators re-types a 401:
		// its supervisor sets the token aside and signs in again. A plain
		// node keeps the original error text, which its scripts match on.
		returnErr = authClientResult.Error
		if operatorChild, _ := opts.Bool("--operator-child"); operatorChild {
			returnErr = networkCredentialRejection(returnErr, byJwt)
		}
		return
	}
	if authClientResult.Result == nil {
		returnErr = fmt.Errorf("auth response missing result")
		return
	}
	if authClientResult.Result.Error != nil {
		outcome = authRejected
		if authClientResult.Result.Error.ClientLimitExceeded {
			recordRecoveryHold(byJwt, 0, time.Now())
			returnErr = fmt.Errorf("client limit exceeded: %s", authClientResult.Result.Error.Message)
			return
		}
		// Do NOT wrap in ErrTokenInvalid: that sentinel parks the slot until
		// the account token on disk changes. Auth-client rejections (bad
		// device spec, unrecognized description, temporary server error) should
		// retry via the normal backoff path.
		returnErr = fmt.Errorf("auth-client rejected: %s", authClientResult.Result.Error.Message)
		return
	}

	byClientJwt = authClientResult.Result.ByClientJwt

	// parse the clientId
	parser := gojwt.NewParser()
	token, _, err := parser.ParseUnverified(byClientJwt, gojwt.MapClaims{})
	if err != nil {
		returnErr = fmt.Errorf("failed to parse client JWT from API response: %w", err)
		return
	}

	claims, ok := token.Claims.(gojwt.MapClaims)
	if !ok {
		returnErr = fmt.Errorf("unexpected claims type in client JWT")
		return
	}

	clientIdStr, ok := claims["client_id"].(string)
	if !ok {
		returnErr = fmt.Errorf("client_id claim missing or not a string in client JWT")
		return
	}

	clientId, err = connect.ParseId(clientIdStr)
	if err != nil {
		returnErr = fmt.Errorf("invalid client_id in JWT claims: %w", err)
		return
	}

	// Always persist client JWTs so the store is ready the moment hot-restart
	// is enabled — no warmup or re-auth cycle needed. The read/reuse path
	// remains gated on URNETWORK_HOT_RESTART=1.
	if putErr := globalClientJWTStore.Put(identityKey, clientJWTEntry{
		ByClientJWT: byClientJwt,
		ClientID:    clientIdStr,
		NetworkID:   currentNetworkId,
		MintedAt:    time.Now(),
	}); putErr != nil {
		tlog("⚠️ [identity] failed to persist client JWT for %s: %v\n", displayKey, putErr)
	}
	resetRecoveryRefusals(byJwt, time.Now())

	return
}

// Transport failures can trigger same-ID renewal only.
const revokedIdentityAuthFailureThreshold = 5

type Status struct {
}

func (self *Status) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	type WarpStatusResult struct {
		Version       string `json:"version,omitempty"`
		ConfigVersion string `json:"config_version,omitempty"`
		Status        string `json:"status"`
		ClientAddress string `json:"client_address,omitempty"`
		Host          string `json:"host"`
	}

	result := &WarpStatusResult{
		Version: RequireVersion(),
		// ConfigVersion: RequireConfigVersion(),
		Status: "ok",
		Host:   RequireHost(),
	}

	responseJson, err := json.Marshal(result)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(responseJson)
}

func Host() (string, error) {
	host := os.Getenv("WARP_HOST")
	if host != "" {
		return host, nil
	}
	host, err := os.Hostname()
	if err == nil {
		return host, nil
	}
	return "", errors.New("WARP_HOST not set")
}

func RequireHost() string {
	host, err := Host()
	if err != nil {
		panic(err)
	}
	return host
}

func RequireVersion() string {
	return Version
}

// exitOnProxyError ends a proxy command whose change was not made. The message
// goes to stderr and the exit status tells a script that nothing was saved.
func exitOnProxyError(command string, err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", command, err)
		os.Exit(1)
	}
}

// parseMaxMemoryOption returns --max-memory, or 0 when it is absent.
func parseMaxMemoryOption(opts docopt.Opts) (connect.ByteCount, error) {
	humanReadable, err := opts.String("--max-memory")
	if err != nil {
		return 0, nil
	}
	maxMemory, err := connect.ParseByteCount(humanReadable)
	if err != nil {
		return 0, fmt.Errorf("--max-memory=%s is not a memory size. Use a number with a unit, for example 512mib or 2gib", humanReadable)
	}
	return maxMemory, nil
}

// userAuthPassword returns --password, or asks for it when it is absent or
// empty. docopt stores an absent option as nil, which String reports as an
// error, so both cases must prompt.
func userAuthPassword(opts docopt.Opts, readHidden func() ([]byte, error)) (string, error) {
	if password, err := opts.String("--password"); err == nil && password != "" {
		return password, nil
	}
	fmt.Print("Enter password: ")
	password, err := readHidden()
	fmt.Println()
	if err != nil {
		return "", fmt.Errorf("could not read the password: %w. Run the command in a terminal, or pass --password=<password>", err)
	}
	return string(password), nil
}

func proxyAuthAdd(opts docopt.Opts) error {
	key, _ := opts.String("<key>")
	user, _ := opts.String("<proxy_user>")
	password, _ := opts.String("<proxy_password>")

	// The prompt runs before the proxy lock is taken, because the operator can
	// take any time to answer. The change is then made on a fresh read.
	stored, err := loadProxyConfigForEdit()
	if err != nil {
		return err
	}
	overwrite, _ := opts.Bool("-f")
	if _, ok := stored.Auths[key]; ok && !overwrite {
		fmt.Printf("auth key \"%s\" exists. Overwrite? [yN]\n", key)

		reader := bufio.NewReader(os.Stdin)
		confirm, _ := reader.ReadString('\n')
		if strings.ToLower(strings.TrimSpace(confirm)) != "y" {
			return nil
		}
		overwrite = true
	}

	return updateProxyConfig(func(proxyConfig *ProxyConfig) error {
		if _, ok := proxyConfig.Auths[key]; ok && !overwrite {
			return fmt.Errorf("another command added this auth key at the same time. Nothing was changed. Run the command again")
		}
		if proxyConfig.Auths == nil {
			proxyConfig.Auths = map[string]*ProxyAuth{}
		}
		proxyConfig.Auths[key] = &ProxyAuth{
			User:     user,
			Password: password,
		}
		return nil
	})
}

func proxyAuthRemove(opts docopt.Opts) error {
	all, _ := opts.Bool("--all")
	key, _ := opts.String("<key>")
	return updateProxyConfig(func(proxyConfig *ProxyConfig) error {
		if all {
			clear(proxyConfig.Auths)
		} else {
			delete(proxyConfig.Auths, key)
		}
		return nil
	})
}

// expandPath expands leading ~/ or ~\ to the user's home directory.
func expandPath(p string) string {
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func splitProxyAddKey(value string) (string, string) {
	if i := strings.Index(value, "@"); i >= 0 && !strings.Contains(value[:i], ":") {
		return value[:i], value[i+1:]
	}
	return "", value
}

func proxyAdd(opts docopt.Opts) error {
	// File-backed providers (Workflow A: --proxy_file=<X>) load their proxies
	// from that external file on every reload; writes to the internal config
	// are discarded. So additions must be appended to the source file itself
	// (then reloaded), not the internal config. Delegate and return.
	if state, err := readProxyState(); err == nil && state.Source != "" {
		return proxyAddFileBacked(state.Source, opts)
	}

	stored, err := loadProxyConfigForEdit()
	if err != nil {
		return err
	}
	if err := checkProxyAuths(stored); err != nil {
		return err
	}
	collected, urls, err := proxyAddCollectAddresses(opts)
	if err != nil {
		return err
	}
	var allKeyAddress []string
	for _, keyAddress := range collected {
		_, proxyAddress := splitProxyAddKey(keyAddress)
		if address, _, _ := parseProxyAddress(proxyAddress); !validProxyHostPort(address) {
			// Never print the entry: it may hold credentials.
			fmt.Fprintf(os.Stderr, "proxy add: rejected entry: invalid_address (expected host:port[:user:pass])\n")
			continue
		}
		allKeyAddress = append(allKeyAddress, keyAddress)
	}

	// The prompts run on a throwaway copy before the proxy lock is taken,
	// because the operator can take any time to answer. The change is then made
	// on a fresh read, with the answers already given.
	force, _ := opts.Bool("-f")
	confirmed := map[string]bool{}
	if !force {
		_, declined := applyProxyAdd(stored, allKeyAddress, func(proxyAddress, address, user, password string) bool {
			fmt.Printf(
				"server %s (%s/%s) exists with different key. Change key? [yN]\n",
				address,
				obfuscateUser(user),
				obfuscatePassword(password),
			)

			reader := bufio.NewReader(os.Stdin)
			confirm, _ := reader.ReadString('\n')
			confirmed[proxyAddress] = strings.ToLower(strings.TrimSpace(confirm)) == "y"
			return confirmed[proxyAddress]
		})
		if declined {
			return nil
		}
	}

	// Printed after the save, so a failed write never reads as a success.
	var changes []string
	if err := updateProxyConfig(func(proxyConfig *ProxyConfig) error {
		if err := checkProxyAuths(proxyConfig); err != nil {
			return err
		}
		var conflict bool
		changes, conflict = applyProxyAdd(proxyConfig, allKeyAddress, func(proxyAddress, _, _, _ string) bool {
			return force || confirmed[proxyAddress]
		})
		if conflict {
			return fmt.Errorf("another command changed one of these servers at the same time. Nothing was changed. Run the command again")
		}
		return nil
	}); err != nil {
		return err
	}
	for _, change := range changes {
		fmt.Println(change)
	}
	addProxySources(urls)
	return nil
}

// applyProxyAdd adds each entry to proxyConfig and returns the lines that
// announce the changes, for the caller to print once they are saved.
// confirmChange is asked before a server moves to a different key. Declining
// abandons the whole add.
func applyProxyAdd(proxyConfig *ProxyConfig, allKeyAddress []string, confirmChange func(proxyAddress, address, user, password string) bool) (changes []string, declined bool) {
	if proxyConfig.Servers == nil {
		proxyConfig.Servers = map[string]string{}
	}
	for _, keyAddress := range allKeyAddress {
		key, proxyAddress := splitProxyAddKey(keyAddress)
		address, user, password := parseProxyAddress(proxyAddress)
		if proxyAuth := proxyConfig.Auths[key]; proxyAuth != nil {
			user = proxyAuth.User
			password = proxyAuth.Password
		}

		if currentKey, ok := proxyConfig.Servers[proxyAddress]; ok && currentKey != key {
			if !confirmChange(proxyAddress, address, user, password) {
				return nil, true
			}
		}

		keepExisting, stale := planInternalAdd(proxyConfig, proxyAddress, address, user, password)
		for _, existing := range stale {
			delete(proxyConfig.Servers, existing)
			if keepExisting {
				changes = append(changes, fmt.Sprintf("removed stale duplicate entry for server %s", address))
			} else {
				changes = append(changes, fmt.Sprintf("rotated credentials for server %s", address))
			}
		}
		if keepExisting {
			continue
		}

		changes = append(changes, fmt.Sprintf(
			"added server %s (%s/%s)",
			address,
			obfuscateUser(user),
			obfuscatePassword(password),
		))

		proxyConfig.Servers[proxyAddress] = key
	}
	return changes, false
}

// addProxySources stores and fetches the URL sources of a `proxy add`. It runs
// after the addresses are saved and with the proxy lock free, because the
// source store and the fetch each take that lock.
func addProxySources(urls []string) {
	for _, url := range urls {
		proxyAddSource(docopt.Opts{"<url>": url})
	}
}

// planInternalAdd decides what adding proxyAddress (parsed as address/user/
// password) means for the existing internal-config entries at the same host:port.
//
// A proxy's identity is address+user (ProxySettings.Key(); the password is not
// part of it), so:
//   - same user, same password: already present (keepExisting), and any other
//     entry of the SAME identity is a stale duplicate to purge;
//   - same user, different password: a credential ROTATION of that identity,
//     the old entry is purged so the new credentials take effect (LA7 incident
//     2026-09-18: a re-paste with new creds was a silent no-op);
//   - different user: a DIFFERENT account at a shared gateway. It is left
//     alone, purging it would delete a live proxy the operator still wants.
//
// Purged entries come back sorted so the output is stable despite map order.
func planInternalAdd(proxyConfig *ProxyConfig, proxyAddress, address, user, password string) (keepExisting bool, stale []string) {
	for existing, existingKey := range proxyConfig.Servers {
		existingAddress, existingUser, existingPassword := parseProxyAddress(existing)
		if existingAddress != address || existing == proxyAddress {
			continue
		}
		if proxyConfig.Auths != nil {
			if existingAuth := proxyConfig.Auths[existingKey]; existingAuth != nil {
				existingUser = existingAuth.User
				existingPassword = existingAuth.Password
			}
		}
		if existingUser != user {
			continue // another account at this gateway: not ours to touch
		}
		if existingPassword == password {
			keepExisting = true
			continue
		}
		stale = append(stale, existing)
	}
	sort.Strings(stale)
	return keepExisting, stale
}

// proxyAddCollectAddresses gathers what `proxy add` was asked for: the
// addresses, with file arguments expanded inline (a path positional or
// --proxy_file/--file whose contents are read line-by-line), and the URL
// sources (--url or a positional URL). It changes nothing, so an unreadable
// file or source list fails the command before anything is saved. Shared by the
// internal-config and the file-backed add paths so both accept the same inputs.
func proxyAddCollectAddresses(opts docopt.Opts) (allKeyAddress []string, urls []string, err error) {
	if allKeyAddressAny, ok := opts["<key_address>"]; ok {
		allKeyAddress = append(allKeyAddress, allKeyAddressAny.([]string)...)
	}

	urls = proxyURLOptions(opts, "--url", "--URL")

	proxyPath, _ := opts.String("--proxy_file")
	if proxyPath == "" {
		proxyPath, _ = opts.String("--file")
	}

	var remainingKeyAddress []string
	for _, item := range allKeyAddress {
		if strings.HasPrefix(item, "http://") || strings.HasPrefix(item, "https://") {
			urls = append(urls, item)
			continue
		}
		candidate := expandPath(item)
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			b, err := os.ReadFile(candidate)
			if err != nil {
				return nil, nil, fmt.Errorf("could not read the proxy file: %w", err)
			}
			for _, line := range strings.Split(string(b), "\n") {
				line = strings.TrimSpace(line)
				if line != "" && line[0] != '#' {
					remainingKeyAddress = append(remainingKeyAddress, line)
				}
			}
			continue
		}
		remainingKeyAddress = append(remainingKeyAddress, item)
	}
	allKeyAddress = remainingKeyAddress

	if proxyPath != "" {
		proxyPath = expandPath(proxyPath)
		b, err := os.ReadFile(proxyPath)
		if err != nil {
			return nil, nil, fmt.Errorf("could not read the proxy file: %w", err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && line[0] != '#' {
				allKeyAddress = append(allKeyAddress, line)
			}
		}
	}

	if 0 < len(urls) {
		if _, err := readProxyURLState(); err != nil {
			return nil, nil, fmt.Errorf("could not read proxy_url.json: %w", err)
		}
	}
	return allKeyAddress, urls, nil
}

// proxyAddFileBacked appends new proxy addresses to a Workflow A source file
// (the --proxy_file=... the running provider reads on every reload) instead
// of the internal config, which a file-backed reload discards. Lines already
// present in the file are skipped (dedup by full line, matching add-time
// semantics); the file is written atomically and a reload trigger is fired so
// the additions take effect without a restart. URL sources are additive and
// work alongside a file source, so they are stored after the file is written.
func proxyAddFileBacked(sourcePath string, opts docopt.Opts) error {
	allKeyAddress, urls, err := proxyAddCollectAddresses(opts)
	if err != nil {
		return err
	}
	if err := appendProxySourceFile(sourcePath, allKeyAddress); err != nil {
		return err
	}
	addProxySources(urls)
	return nil
}

func appendProxySourceFile(sourcePath string, allKeyAddress []string) error {
	release, err := acquireProxyLockWithRetry()
	if err != nil {
		return fmt.Errorf("could not acquire proxy lock: %w", err)
	}
	defer release()

	// Keep an existing source's permissions when replacing it. New sources
	// contain credentials and must not be made world-readable.
	perm := os.FileMode(0600)
	var owner *fileOwner
	if info, err := os.Stat(sourcePath); err == nil {
		perm = info.Mode().Perm()
		owner, _ = sourceOwnerOf(info)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("could not stat %s: %w", sourcePath, err)
	}

	// Read existing file content, preserving comments/blank lines, and track
	// which normalized proxy lines are already present.
	existing := map[string]bool{}
	var out []string
	if b, err := os.ReadFile(sourcePath); err == nil {
		s := strings.TrimSuffix(string(b), "\n")
		s = strings.TrimSuffix(s, "\r")
		if len(s) > 0 {
			for _, line := range strings.Split(s, "\n") {
				line = strings.TrimSuffix(line, "\r")
				trimmed := strings.TrimSpace(line)
				if trimmed == "" || strings.HasPrefix(trimmed, "#") {
					out = append(out, line)
					continue
				}
				existing[trimmed] = true
				out = append(out, line)
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("could not read %s: %w", sourcePath, err)
	}

	// Printed after the write, so a failed write never reads as a success.
	var added []string
	for _, keyAddress := range allKeyAddress {
		// Strip a key@ prefix; the source file stores bare host:port:user:pass.
		_, proxyAddress := splitProxyAddKey(keyAddress)
		trimmed := strings.TrimSpace(proxyAddress)
		parsed, reason := classifyProxySourceLine(trimmed)
		if parsed == nil {
			if reason == "" {
				reason = "invalid_fields"
			}
			fmt.Fprintf(os.Stderr, "proxy add: rejected entry: %s (expected host:port:user:pass)\n", reason)
			continue
		}
		if existing[trimmed] {
			fmt.Printf("server %s already present in %s\n", parsed.Address, sourcePath)
			continue
		}
		existing[trimmed] = true
		out = append(out, trimmed)
		address, user, password := parseProxyAddress(trimmed)
		added = append(added, fmt.Sprintf("added server %s (%s/%s)", address, obfuscateUser(user), obfuscatePassword(password)))
	}

	if len(added) == 0 {
		fmt.Println("no new proxies to add")
		return nil
	}

	content := strings.Join(out, "\n") + "\n"
	if err := atomicWriteFileOwned(sourcePath, []byte(content), perm, owner); err != nil {
		return fmt.Errorf("could not write %s: %w", sourcePath, err)
	}
	for _, line := range added {
		fmt.Println(line)
	}
	fmt.Printf("appended %d proxy(ies) to %s\n", len(added), sourcePath)

	// Apply immediately without restarting: file-backed reloads re-read the
	// source file, so a reload trigger is all that's needed (paste does the
	// same).
	reloadPath, err := proxyReloadPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "proxy refresh failed: %v\n", err)
	} else if err := writeReloadTrigger(reloadPath); err != nil {
		fmt.Fprintf(os.Stderr, "proxy refresh failed: %v\n", err)
	}
	return nil
}

func proxyRemove(opts docopt.Opts) error {
	if pattern, _ := opts.String("--match"); pattern != "" {
		return proxyRemoveMatch(pattern, opts)
	}

	if all, _ := opts.Bool("--all"); all {
		// after the lock is released, and also after a partial reset: a running
		// provider must apply what did change
		defer triggerProxyReload()
		return clearProxyStores()
	}

	allKeyAddress := []string{}
	if allKeyAddressAny, ok := opts["<key_address>"]; ok {
		allKeyAddress = append(allKeyAddress, allKeyAddressAny.([]string)...)
	}
	return updateProxyConfig(func(proxyConfig *ProxyConfig) error {
		for _, keyAddress := range allKeyAddress {
			key, address, ok := strings.Cut(keyAddress, "@")
			if !ok {
				key, address = "", keyAddress
			}
			if key == "" || proxyConfig.Servers[address] == key {
				delete(proxyConfig.Servers, address)
			}
		}
		return nil
	})
}

func proxyRemoveMatch(pattern string, opts docopt.Opts) error {
	autoYes, _ := opts.Bool("--yes")
	preview, _ := opts.Bool("--preview")

	proxyConfig, err := loadProxyConfig()
	if err != nil {
		return err
	}

	// state and urlState are optional: the provider may never have run,
	// or there may be no URL sources. Missing stores just mean fewer
	// places to search.
	var stateProxies map[string]ProxyEntry
	var stateSource string
	state, stateErr := readProxyState()
	if stateErr == nil {
		stateProxies = state.Proxies
		stateSource = state.Source
	} else {
		state = &ProxyState{}
	}
	urlState, urlErr := readProxyURLState()
	if urlErr != nil {
		urlState = &ProxyURLState{}
	}

	_, display := collectMatchingProxies(
		pattern, proxyConfig, stateProxies, stateSource, urlState.Cache)

	if len(display) == 0 {
		fmt.Printf("no proxies matched %q — nothing to do\n", pattern)
		return nil
	}

	const sampleMax = 10
	fmt.Printf("%d proxies match %q:\n", len(display), pattern)
	for i, d := range display {
		if i == sampleMax {
			fmt.Printf("    ... and %d more\n", len(display)-sampleMax)
			break
		}
		fmt.Printf("    %s\n", d)
	}

	if preview {
		fmt.Println("=== PREVIEW (no changes will be made) ===")
		return nil
	}

	if !autoYes && !confirm(fmt.Sprintf("Remove %d proxies and exclude %q from future URL fetches?", len(display), pattern)) {
		fmt.Println("Aborted.")
		return nil
	}

	removed, err := removeMatchingProxies(pattern)
	if err != nil {
		return fmt.Errorf("removal failed: %w", err)
	}

	fmt.Printf("Removed %d proxies matching %q. Pattern excluded from future URL fetches.\n", removed, pattern)
	fmt.Println("The running provider will apply the change via hot reload (no restart).")
	return nil
}

// proxyExclude manages the URL-fetch exclude patterns:
//
//	proxy exclude                    list active patterns
//	proxy exclude <pattern>          add a pattern
//	proxy exclude <pattern> --remove delete a pattern
func proxyExclude(opts docopt.Opts) {
	pattern, _ := opts.String("<pattern>")
	removeFlag, _ := opts.Bool("--remove")

	urlState, err := readProxyURLState()
	if err != nil {
		fmt.Printf("could not read proxy_url.json: %v\n", err)
		return
	}

	if pattern == "" {
		if removeFlag {
			fmt.Println("usage: proxy exclude <pattern> --remove")
			return
		}
		if len(urlState.ExcludePatterns) == 0 {
			fmt.Println("no exclude patterns set")
			return
		}
		fmt.Printf("%d exclude patterns (URL fetches skip matching hosts):\n", len(urlState.ExcludePatterns))
		for _, p := range urlState.ExcludePatterns {
			fmt.Printf("    %s\n", p)
		}
		return
	}

	if removeFlag {
		if !removeExcludePattern(urlState, pattern) {
			fmt.Printf("pattern %q is not in the exclude list\n", pattern)
			if len(urlState.ExcludePatterns) > 0 {
				fmt.Printf("current patterns: %s\n", strings.Join(urlState.ExcludePatterns, ", "))
			}
			return
		}
		if err := writeProxyURLState(urlState); err != nil {
			fmt.Printf("could not write proxy_url.json: %v\n", err)
			return
		}
		fmt.Printf("removed exclude pattern %q — matching proxies may return on the next URL fetch\n", pattern)
		return
	}

	if !addExcludePattern(urlState, pattern) {
		fmt.Printf("pattern %q is already excluded\n", pattern)
		return
	}
	if err := writeProxyURLState(urlState); err != nil {
		fmt.Printf("could not write proxy_url.json: %v\n", err)
		return
	}
	fmt.Printf("added exclude pattern %q — future URL fetches will skip matching hosts\n", pattern)
	fmt.Println("note: already-cached/running proxies are not removed; use 'proxy remove --match' for that")
}

type ProxyConfig struct {
	Auths map[string]*ProxyAuth `json:"auths"`
	// TODO is there a use case for multiple keys to the same address?
	// address -> key
	Servers map[string]string `json:"servers"`

	// unknownField is set when the file holds a field that a save would drop.
	unknownField bool
}

type ProxyAuth struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// internalServerSettings resolves one internal-config server entry
// (Servers[proxyAddress] = authKey) to its ProxySettings: credentials embedded
// in the address form first, then overridden by the Auths entry named by
// authKey. Shared by the reader and the removal path so both derive the same
// identity (ProxySettings.Key()) for an entry.
func internalServerSettings(proxyConfig *ProxyConfig, proxyAddress, authKey string) *connect.ProxySettings {
	address, user, password := parseProxyAddress(proxyAddress)
	proxySettings := &connect.ProxySettings{
		Network: "tcp",
		Address: address,
	}
	if user != "" || password != "" {
		proxySettings.Auth = &proxy.Auth{
			User:     user,
			Password: password,
		}
	}
	if proxyConfig.Auths != nil {
		if proxyAuth, ok := proxyConfig.Auths[authKey]; ok && proxyAuth != nil {
			proxySettings.Auth = &proxy.Auth{
				User:     proxyAuth.User,
				Password: proxyAuth.Password,
			}
		}
	}
	return proxySettings
}

// loadProxySettings returns the internal config's proxies. An error means the
// list is unknown, never that it is empty: a caller that compares it with the
// running proxies must skip, or it would stop every one of them.
func loadProxySettings() ([]*connect.ProxySettings, error) {
	settings, _, err := loadInternalProxies(nil)
	return settings, err
}

// loadInternalProxies is resolveInternalProxies on the saved config.
func loadInternalProxies(kept map[serverAuthRef]*connect.ProxySettings) ([]*connect.ProxySettings, map[string][]string, error) {
	proxyConfig, err := loadProxyConfig()
	if err != nil {
		return nil, nil, err
	}
	if err := checkProxyAuths(proxyConfig); err != nil {
		// One bad entry must not stop the healthy proxies, so this is a
		// warning here. Only the commands that would change the entry refuse.
		tlog("[proxy] warning: %v\n", err)
	}
	settings, authKeys := resolveInternalProxies(proxyConfig, kept)
	return settings, authKeys, nil
}

// readProxySettingsFromFile reads proxy settings directly from an external file
// where each non-blank, non-comment line is host:port:user:pass. Entries missing
// credentials are rejected (Workflow A requires authenticated proxies).
// Returns an error only if the file itself cannot be read. A rejected line owns
// nothing and does not stop the others. Each rejection is reported once per
// change of the file, by line number and reason only, never the line itself.
func readProxySettingsFromFile(path string) ([]*connect.ProxySettings, error) {
	all, _, err := readClassifiedProxySource(path)
	return all, err
}

// readSHMLog reads the RAM log file. If n > 0, returns only the last n lines.
// Returns an error if the file does not exist.
func readSHMLog(path string, n int) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if n <= 0 {
		return string(b), nil
	}
	s := strings.TrimRight(string(b), "\n")
	lines := strings.Split(s, "\n")
	if n > len(lines) {
		n = len(lines)
	}
	return strings.Join(lines[len(lines)-n:], "\n") + "\n", nil
}

// ramLogReadFailure explains why the RAM log could not be read. Only a missing
// file means that RAM logs may be off.
func ramLogReadFailure(path string, err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Sprintf("no ramlogs found at %s. Is URNETWORK_RAMLOGS=1 set?", path)
	case errors.Is(err, os.ErrPermission):
		return fmt.Sprintf("could not read the RAM log: %v. Run the command as the user that runs the provider, or as root", err)
	default:
		return fmt.Sprintf("could not read the RAM log: %v", err)
	}
}

func providerLogs(opts docopt.Opts) {
	n, _ := opts.Int("-n")
	out, err := readSHMLog(shmLogPath, n)
	if err != nil {
		shmLogFatal(40, "%s", ramLogReadFailure(shmLogPath, err))
	}
	fmt.Print(out)

	// Tail: follow the file from current position.
	f, err := os.Open(shmLogPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: could not open log for tailing: %v\n", err)
		return
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		f.Close()
		fmt.Fprintf(os.Stderr, "error: seek failed: %v\n", err)
		return
	}

	buf := make([]byte, 4096)
	for {
		nr, readErr := f.Read(buf)
		if nr > 0 {
			os.Stdout.Write(buf[:nr])
		}
		if readErr != nil && readErr != io.EOF {
			f.Close()
			fmt.Fprintf(os.Stderr, "error: read failed: %v\n", readErr)
			return
		}
		if readErr == io.EOF {
			// Detect ramlogs wrap: if the file shrunk behind our position, reopen from start.
			if pos, _ := f.Seek(0, io.SeekCurrent); pos > 0 {
				if fi, statErr := f.Stat(); statErr == nil && fi.Size() < pos {
					f.Close()
					newF, openErr := os.Open(shmLogPath)
					if openErr != nil {
						fmt.Fprintf(os.Stderr, "error: could not reopen log after wrap: %v\n", openErr)
						return
					}
					f = newF
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
}

// proxyAddressWithCredentials matches host:port:user:password for IPv4 and
// hostnames. It is compiled once: parseProxyAddress runs for every proxy on
// every reload, and compiling per call was ~6% of a busy node's allocations
// (alloc profile, 2026-10-15).
var proxyAddressWithCredentials = regexp.MustCompile("^(.*:\\d*):([^:]*):([^:]*)$")

// parseProxyAddress splits a proxy line into address, user and password.
// Accepted forms: host:port, host:port:user:password, the same two with an
// IPv6 host in brackets ([2001:db8::1]:1080, [2001:db8::1]:1080:user:password),
// and a proxy URL that carries its credentials as userinfo in front of the
// address (user:password@host:port), with or without a scheme. A bare,
// unbracketed IPv6 address cannot be told apart from host:port, so it is not
// supported; anything that does not match comes back whole as the address,
// unless it still holds a credential after every form has been tried. Such a
// line is rejected (every field empty) rather than kept as an address, because
// the dial error on an address is printed as it is.
func parseProxyAddress(proxyAddress string) (address string, user string, password string) {
	address, user, password = splitProxyAddress(proxyAddress)
	if strings.Contains(address, "@") {
		return "", "", ""
	}
	return
}

// splitProxyAddress reads the forms parseProxyAddress accepts: host:port,
// host:port:user:password, the same two with an IPv6 host in brackets, and a
// proxy URL in front of the address. A line that opens with host:port: is read
// as the trailing-credential form first, because a password may carry an '@'
// and a host:port of its own and the userinfo forms would split that password
// at its '@' and move the address. Every other line is offered to the userinfo
// forms first.
func splitProxyAddress(proxyAddress string) (address string, user string, password string) {
	if !opensWithHostPort(proxyAddress) {
		if rest, urlUser, urlPassword, ok := splitProxyURLUserinfo(proxyAddress); ok {
			proxyAddress, user, password = rest, urlUser, urlPassword
		}
	}
	if strings.HasPrefix(proxyAddress, "[") {
		if end := strings.Index(proxyAddress, "]"); end > 0 {
			rest := proxyAddress[end+1:]
			if strings.HasPrefix(rest, ":") {
				fields := strings.Split(rest[1:], ":")
				if isDigits(fields[0]) {
					switch len(fields) {
					case 1:
						return proxyAddress, user, password
					case 3:
						return proxyAddress[:end+1] + ":" + fields[0], fields[1], fields[2]
					}
				}
			}
		}
		// malformed bracketed form: keep it whole, as an unparsable line always was
		return proxyAddress, user, password
	}
	groups := proxyAddressWithCredentials.FindStringSubmatch(proxyAddress)
	if groups != nil {
		address = groups[1]
		user = groups[2]
		password = groups[3]
		return
	}
	if trailingAddress, trailingUser, trailingPassword, ok := splitTrailingAtSignCredential(proxyAddress); ok {
		return trailingAddress, trailingUser, trailingPassword
	}
	// assume host:port
	address = proxyAddress
	return
}

// opensWithHostPort reports whether the line starts with a plain host:port
// followed by another colon, which is the host:port:user:password form. The
// second colon is the one that ends the address, so the prefix it cuts is the
// address the trailing-credential reading would use.
func opensWithHostPort(line string) bool {
	_, _, _, ok := splitTrailingAtSignCredential(line)
	if ok {
		return true
	}
	// the same shape without an '@' after it: host:port:user:password
	first := strings.IndexByte(line, ':')
	if first < 0 {
		return false
	}
	rest := line[first+1:]
	second := strings.IndexByte(rest, ':')
	if second < 0 {
		return false
	}
	return plainHostPort(line[:first+1+second])
}

// splitTrailingAtSignCredential reads host:port:user:password for a password
// that carries an '@' and a host:port of its own. That password puts more
// colons behind the address than the last-two-colons reading can hold, so the
// fields are cut at the first two colons behind the address instead. The shape
// is claimed only when the line opens with a plain host:port and carries an
// '@'; without one the last-two-colons reading stays the whole rule.
func splitTrailingAtSignCredential(line string) (address string, user string, password string, ok bool) {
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
	if !plainHostPort(hostPort) {
		return "", "", "", false
	}
	fields := line[first+1+second+1:]
	colon := strings.IndexByte(fields, ':')
	if colon < 0 {
		return "", "", "", false
	}
	return hostPort, fields[:colon], fields[colon+1:], true
}

// splitProxyURLUserinfo separates a proxy URL's credentials from its address.
// The address is what follows the last '@' of the authority, because a password
// may carry one. A scheme is dropped: the dialer takes the proxy kind from the
// provider's own setting, not from the string, and a bare host:port is what the
// stores and the socket calls expect. The line counts as userinfo only when both
// halves are well formed, so an unparsable line is left to the other forms and
// reaches the caller whole.
func splitProxyURLUserinfo(line string) (address string, user string, password string, ok bool) {
	at := strings.LastIndexByte(line, '@')
	if at < 0 {
		return "", "", "", false
	}
	userinfo, hostPort := line[:at], line[at+1:]
	if scheme := strings.LastIndex(userinfo, "://"); 0 <= scheme {
		userinfo = userinfo[scheme+3:]
	}
	if !plainHostPort(hostPort) {
		return "", "", "", false
	}
	user, password, _ = strings.Cut(userinfo, ":")
	if user == "" || strings.ContainsAny(user, " \t/") {
		return "", "", "", false
	}
	return hostPort, user, password, true
}

// isDigits reports whether s is empty or all ASCII digits (the old pattern
// allowed an empty port).
func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func obfuscateUser(user string) string {
	if user == "" {
		return "<no user>"
	}
	return "***"
}

// proxyStartupLine is the startup list line for one proxy: the slot, the address
// it dials and whether it carries a user and a password, never the values.
func proxyStartupLine(proxySettings *connect.ProxySettings) string {
	var user string
	var password string
	if proxySettings.Auth != nil {
		user = proxySettings.Auth.User
		password = proxySettings.Auth.Password
	}
	return fmt.Sprintf("  proxy[%d] %s (%s/%s)",
		proxySettings.Index,
		redactedProxyAddress(proxySettings.Address),
		obfuscateUser(user),
		obfuscatePassword(password),
	)
}

func obfuscatePassword(password string) string {
	if password == "" {
		return "<no password>"
	}
	return "***"
}

// resolveDuration returns the --flag value if set and parseable, else the
// env var if set and parseable, else def. Used for settings that must work
// identically whether passed as a provide() flag or a Docker env var.
func resolveDuration(opts docopt.Opts, flag, envVar string, def time.Duration) time.Duration {
	if v, _ := opts.String(flag); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
		tlog("[proxy][url] warning: invalid duration %q for %s; using default %s\n", v, flag, def)
		return def
	}
	if v := os.Getenv(envVar); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
		tlog("[proxy][url] warning: invalid duration %q for %s; using default %s\n", v, envVar, def)
	}
	return def
}

// resolveInt is resolveDuration's integer counterpart.
func resolveInt(opts docopt.Opts, flag, envVar string, def int) int {
	if v, _ := opts.String(flag); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
		tlog("[proxy][url] warning: invalid integer %q for %s; using default %d\n", v, flag, def)
		return def
	}
	if v := os.Getenv(envVar); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
		tlog("[proxy][url] warning: invalid integer %q for %s; using default %d\n", v, envVar, def)
	}
	return def
}

// resolveString is resolveDuration's plain-string counterpart.
func resolveString(opts docopt.Opts, flag, envVar, def string) string {
	if v, _ := opts.String(flag); v != "" {
		return v
	}
	if v := os.Getenv(envVar); v != "" {
		return v
	}
	return def
}

// proxyURLOptions collects the values of the given URL options. An option that
// can be repeated in any command is a list in all of them, which opts.String
// does not read.
func proxyURLOptions(opts docopt.Opts, flags ...string) []string {
	var urls []string
	for _, flag := range flags {
		switch value := opts[flag].(type) {
		case []string:
			urls = append(urls, value...)
		case string:
			if value != "" {
				urls = append(urls, value)
			}
		}
	}
	return urls
}

// resolveProxyURLs collects --proxy_url flag values, PROXY_URL env var
// values (comma-separated), and persisted sources from proxy_url.json
// (added via `proxy add-source`), deduplicated, in that priority order.
func resolveProxyURLs(opts docopt.Opts) []string {
	urls := proxyURLOptions(opts, "--proxy_url", "--url", "--URL")

	if envURLs := os.Getenv("PROXY_URL"); envURLs != "" {
		for _, u := range strings.Split(envURLs, ",") {
			if u = strings.TrimSpace(u); u != "" {
				urls = append(urls, u)
			}
		}
	}

	if urlState, err := readProxyURLState(); err != nil {
		tlog("[proxy][url] warning: could not read proxy_url.json: %v\n", err)
	} else {
		urls = append(urls, urlState.Sources...)
	}

	seen := map[string]bool{}
	deduped := make([]string, 0, len(urls))
	for _, u := range urls {
		if !seen[u] {
			seen[u] = true
			deduped = append(deduped, u)
		}
	}
	return deduped
}

// refreshRemoval is a tracked proxy that `proxy refresh` would remove: its
// proxy.state identity key and last-known entry.
type refreshRemoval struct {
	key   string
	entry ProxyEntry
}

// planProxyRefresh diffs the desired proxy list against proxy.state by proxy
// identity (ProxySettings.Key(): address, or address+user), the same key reload
// tracks proxies by. Diffing by bare address listed every credentialed proxy as
// both removed (its identity key is not an address) and added. Results are
// sorted by key so the operator prompt is stable despite map iteration order.
func planProxyRefresh(desired []*connect.ProxySettings, current map[string]ProxyEntry) (added []string, removed []refreshRemoval) {
	desiredSet := map[string]bool{}
	for _, s := range desired {
		desiredSet[s.Key()] = true
	}
	addedSet := map[string]bool{}
	for _, s := range desired {
		if _, ok := current[s.Key()]; !ok && !addedSet[s.Key()] {
			addedSet[s.Key()] = true
			added = append(added, s.Key())
		}
	}
	for key, e := range current {
		if !desiredSet[key] {
			e.Health = classifyHealth(e)
			removed = append(removed, refreshRemoval{key: key, entry: e})
		}
	}
	sort.Strings(added)
	sort.Slice(removed, func(i, j int) bool { return removed[i].key < removed[j].key })
	return added, removed
}

func proxyRefresh(opts docopt.Opts) {
	force, _ := opts.Bool("--force")

	state, err := readProxyState()
	if err != nil {
		shmLogFatal(50, "could not read proxy.state (use 'provider proxy add/remove' to edit the proxy list for next startup)")
	}

	if state.StartedAt.IsZero() {
		shmLogFatal(51, "provider does not appear to be running (use 'provider proxy add/remove' to edit the proxy list for next startup)")
	}

	uptime := time.Since(state.StartedAt)

	const warmupThreshold = 8 * time.Hour
	if uptime < warmupThreshold && !force {
		shmLogFatal(52, "provider has only been running %s — proxies need 8-12h to warm up; use --force to override", formatDuration(uptime))
	}

	release, err := acquireProxyLock()
	if err != nil {
		shmLogFatal(53, "could not acquire proxy lock: %v", err)
	}
	defer release()

	// The reloader's own desired-set builder (primary source, then the URL
	// cache), so this preview cannot list a removal the reload will not make.
	// Diff by proxy identity (proxy.state keys are identity keys).
	currentSet := state.Proxies
	added, removed, err := planProxyRefreshFromState(state)
	if err != nil {
		shmLogFatal(54, "could not read proxy file %s: %v", state.Source, err)
	}

	if len(added) == 0 && len(removed) == 0 {
		fmt.Println("proxy list is already up to date. Nothing to do.")
		return
	}

	// Warn if all proxies would be removed — the provider exits when the last proxy goroutine stops.
	if len(removed) == len(currentSet) && len(added) == 0 {
		fmt.Printf("WARNING: This will remove ALL proxies. The provider process will exit once the\n")
		fmt.Printf("last proxy goroutine stops. Restart with a proxy list to resume providing.\n\n")
	}

	// Print diff
	fmt.Printf("proxy refresh: %d proxies will be removed, %d will be added.\n\n", len(removed), len(added))
	if len(removed) > 0 {
		fmt.Println("  Removing:")
		for _, rp := range removed {
			fmt.Printf("    proxy[%d]  %s   — %s\n", rp.entry.ID, proxyKeyDisplay(rp.key), rp.entry.Health)
		}
	}
	if len(added) > 0 {
		fmt.Println("\n  Adding:")
		for _, key := range added {
			fmt.Printf("    %s\n", proxyKeyDisplay(key))
		}
	}

	// Check for high-risk removals: up, recently_offline, offline, long_offline all have
	// significant warm state. dead and inactive are low-risk (single confirmation).
	highRisk := false
	for _, rp := range removed {
		switch rp.entry.Health {
		case "up", "recently_offline", "offline", "long_offline":
			highRisk = true
		}
		if highRisk {
			break
		}
	}

	if highRisk {
		fmt.Printf("\nWARNING: One or more proxies being removed are online or have recent warm state.\n")
		if !confirm("Remove them anyway?") {
			fmt.Println("Aborted.")
			return
		}
		if !confirm("Are you sure? This may interrupt live traffic.") {
			fmt.Println("Aborted.")
			return
		}
	} else {
		if !confirm("Proceed?") {
			fmt.Println("Aborted.")
			return
		}
	}

	reloadPath, err := proxyReloadPath()
	if err != nil {
		shmLogFatal(55, "could not determine reload path: %v", err)
	}

	if err := writeReloadTrigger(reloadPath); err != nil {
		shmLogFatal(56, "could not write reload trigger: %v", err)
	}

	fmt.Println("Reload triggered. Provider will apply changes within 2 seconds.")
}

func proxyAddSource(opts docopt.Opts) {
	url, _ := opts.String("<url>")
	url = strings.TrimSpace(url)
	if url == "" {
		shmLogFatal(70, "no URL provided")
	}

	release, err := acquireProxyLockWithRetry()
	if err != nil {
		shmLogFatal(71, "could not acquire proxy lock: %v", err)
	}

	state, err := readProxyURLState()
	if err != nil {
		release()
		shmLogFatal(72, "could not read proxy_url.json: %v", err)
	}
	for _, existing := range state.Sources {
		if existing == url {
			release()
			fmt.Printf("source already added: %s\n", sourceURLForDisplay(url))
			return
		}
	}
	state.Sources = append(state.Sources, url)
	if err := writeProxyURLState(state); err != nil {
		release()
		shmLogFatal(73, "could not write proxy_url.json: %v", err)
	}
	release()

	fmt.Printf("added source: %s\nfetching now...\n", sourceURLForDisplay(url))
	// maxTotal=0 here: the cap configured for the running provide() process
	// (--proxy_url_max) applies to its own background fetcher, not to this
	// one-shot CLI fetch. The next scheduled fetch will resume honoring it.
	// M6: probe the chosen network's API, not a hardcoded main-network host.
	probeHost, probePort := resolveAPIProbeHostPort()
	fetchAndMergeProxyURLs(context.Background(), []string{url}, 0, probeHost, probePort)
	fmt.Println("done.")
}

func proxyRemoveSource(opts docopt.Opts) {
	url, _ := opts.String("<url>")
	url = strings.TrimSpace(url)

	release, err := acquireProxyLock()
	if err != nil {
		// 83, not 75: 75 is the supervisor's planned-restart and rejected
		// sign-in code, which systemd, OpenRC, the container start scripts
		// and provide --all-operators read.
		shmLogFatal(83, "could not acquire proxy lock: %v", err)
	}
	defer release()

	state, err := readProxyURLState()
	if err != nil {
		shmLogFatal(76, "could not read proxy_url.json: %v", err)
	}

	kept := make([]string, 0, len(state.Sources))
	found := false
	for _, existing := range state.Sources {
		if existing == url {
			found = true
			continue
		}
		kept = append(kept, existing)
	}
	if !found {
		fmt.Printf("source not found: %s\n", sourceURLForDisplay(url))
		return
	}

	state.Sources = kept
	if err := writeProxyURLState(state); err != nil {
		shmLogFatal(74, "could not write proxy_url.json: %v", err)
	}
	fmt.Printf("removed source: %s\n", sourceURLForDisplay(url))
	fmt.Println("note: previously fetched proxies from this source remain running; use 'proxy remove-dead' to prune any that go dead.")
}

func proxyActivity() {
	shmLog := os.Getenv("URNETWORK_SHM_LOG")
	if shmLog == "" {
		shmLog = "/dev/shm/urnetwork.log"
	}

	statePath, err := proxyStatePath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: could not determine state path: %v\n", err)
		return
	}

	_ = statePath
	_ = shmLog

	fmt.Println("Proxy Activity Monitor")
	fmt.Println("Press Ctrl+C to exit")
	fmt.Println()

	// Use terminal directly for live updates
	oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		// Non-interactive: just take one snapshot
		activitySnapshot(shmLog)
		return
	}
	defer term.Restore(int(os.Stdin.Fd()), oldState)

	reader := bufio.NewReader(os.Stdin)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	done := make(chan struct{})
	go func() {
		for {
			b, _ := reader.ReadByte()
			if b == 'q' || b == 0x03 {
				close(done)
				return
			}
		}
	}()

	fmt.Print("\033[?25l")       // hide cursor
	defer fmt.Print("\033[?25h") // show cursor

	// Scroll window tracking recent contract events
	const maxEvents = 20
	var recentContracts []string
	var contractMu sync.Mutex

	// Goroutine to tail the log for contract events
	go func() {
		f, err := os.Open(shmLog)
		if err != nil {
			return
		}
		defer f.Close()

		// Seek to end
		_, _ = f.Seek(0, io.SeekEnd)

		buf := make([]byte, 4096)
		for {
			select {
			case <-done:
				return
			default:
			}
			n, err := f.Read(buf)
			if err != nil || n == 0 {
				time.Sleep(200 * time.Millisecond)
				continue
			}
			lines := strings.Split(string(buf[:n]), "\n")
			for _, line := range lines {
				if strings.Contains(line, "[contract] acquired") || strings.Contains(line, "[contract] denied") {
					// Extract timestamp and message
					if idx := strings.Index(line, "[contract]"); idx >= 0 {
						ts := ""
						if len(line) > 19 {
							ts = strings.TrimSpace(line[:19])
						}
						contractMu.Lock()
						recentContracts = append(recentContracts, fmt.Sprintf("%s %s", ts, line[idx:]))
						if len(recentContracts) > maxEvents {
							recentContracts = recentContracts[1:]
						}
						contractMu.Unlock()
					}
				}
			}
		}
	}()

	for {
		select {
		case <-done:
			return
		case <-ticker.C:
		}

		counts, startedAt, countsErr := liveProxyCounts()
		healthDir, ok := proxyHealthDir()

		var active []trafficRow
		var written time.Time
		current := false
		// without a provider the traffic table is left over from an earlier run
		if ok && countsErr == nil {
			if data, err := os.ReadFile(filepath.Join(healthDir, "proxy_traffic.state")); err == nil {
				active, written, current = activeProxiesFromTable(string(data), startedAt)
			}
		}

		// Build output
		var out strings.Builder

		// Header
		out.WriteString("\033[H\033[J") // clear screen
		now := time.Now()
		out.WriteString(fmt.Sprintf("Proxy Activity — %s (refreshing every 1s)\n", now.Format(time.RFC3339)))
		out.WriteString(proxyActivityCounts(counts, countsErr) + "\n")
		if current {
			out.WriteString(fmt.Sprintf("Active proxies with clients: %d (as of %s)\n", len(active), written.Local().Format("15:04:05")))
		} else if countsErr == nil {
			out.WriteString("Active proxies with clients: n/a (no traffic table from this run yet)\n")
		}
		out.WriteString("\n")

		// Active proxies table
		if len(active) > 0 {
			out.WriteString(fmt.Sprintf("%-18s %-22s %9s %9s %5s  %s\n", "PROXY", "ADDRESS", "RX", "TX", "CLI", "AGE"))
			out.WriteString(strings.Repeat("-", 70) + "\n")
			for _, p := range active {
				out.WriteString(fmt.Sprintf("%-18s %-22s %9s %9s %5d  %s\n",
					p.id, p.addr, p.total, p.total, p.clients, p.age))
			}
		} else if current {
			out.WriteString("No proxies with active clients.\n")
		}

		// Recent contracts
		contractMu.Lock()
		if ok {
			// the quiet log level keeps "acquired" lines out of the log
			if data, err := os.ReadFile(filepath.Join(healthDir, contractEventsFileName)); err == nil {
				recentContracts = mergeContractEvents(recentContracts, string(data), maxEvents, time.Now())
			}
		}
		if len(recentContracts) > 0 {
			out.WriteString(fmt.Sprintf("\nRecent Contracts:\n"))
			start := len(recentContracts) - 10
			if start < 0 {
				start = 0
			}
			for _, c := range recentContracts[start:] {
				out.WriteString("  " + c + "\n")
			}
		}
		contractMu.Unlock()

		out.WriteString("\n[q] quit\n")
		fmt.Print(out.String())
	}
}

// mergeContractEvents adds the events of the state file that the view does not
// show yet and keeps the newest limit lines, in time order. The lines carry no
// year, so now decides it.
func mergeContractEvents(recent []string, data string, limit int, now time.Time) []string {
	seen := map[string]bool{}
	for _, line := range recent {
		seen[line] = true
	}
	added := false
	for _, line := range strings.Split(data, "\n") {
		if line != "" && !seen[line] {
			recent = append(recent, line)
			added = true
		}
	}
	if added {
		sort.SliceStable(recent, func(i int, j int) bool {
			return contractEventTime(recent[i], now).Before(contractEventTime(recent[j], now))
		})
	}
	if limit < len(recent) {
		recent = recent[len(recent)-limit:]
	}
	return recent
}

// contractEventTime reads the "MMDD hh:mm:ss" time of a contract line and gives
// it the year that puts it nearest to now, so December sorts before January. A
// line without a time sorts first.
func contractEventTime(line string, now time.Time) time.Time {
	// glog lines lead with a severity letter before the same MMDD time
	line = strings.TrimLeft(line, "IWE")
	const layout = "0102 15:04:05"
	if len(line) < len(layout) {
		return time.Time{}
	}
	at, err := time.Parse(layout, line[:len(layout)])
	if err != nil {
		return time.Time{}
	}
	var nearest time.Time
	for year := now.Year() - 1; year <= now.Year()+1; year++ {
		t := time.Date(year, at.Month(), at.Day(), at.Hour(), at.Minute(), at.Second(), 0, now.Location())
		if nearest.IsZero() || t.Sub(now).Abs() < nearest.Sub(now).Abs() {
			nearest = t
		}
	}
	return nearest
}

func activitySnapshot(shmLog string) {
	// Single snapshot for non-interactive use
	healthDir, ok := proxyHealthDir()
	if !ok {
		return
	}

	counts, startedAt, countsErr := liveProxyCounts()
	fmt.Println(proxyActivityCounts(counts, countsErr))

	if data, err := os.ReadFile(filepath.Join(healthDir, "proxy_traffic.state")); err == nil {
		if _, _, current := activeProxiesFromTable(string(data), startedAt); countsErr != nil || !current {
			fmt.Println("The table below is the last one the provider wrote. It may be old.")
		}
		fmt.Println(string(data))
	}
}

func proxySummary() {
	state, _ := readProxyState()

	fileCount := 0
	urlCount := 0
	internalCount := 0
	if state != nil {
		for _, e := range state.Proxies {
			switch e.Source {
			case "url":
				urlCount++
			case "file":
				fileCount++
			case "internal":
				internalCount++
			default:
				if state.Source != "" {
					fileCount++
				} else {
					internalCount++
				}
			}
		}
	}

	urlState, _ := readProxyURLState()
	urlSources := 0
	urlCached := 0
	urlBlacklisted := 0
	if urlState != nil {
		urlSources = len(urlState.Sources)
		urlCached = len(urlState.Cache)
		urlBlacklisted = len(urlState.Blacklist)
	}

	healthDir, _ := proxyHealthDir()

	fmt.Println("=========================================================================")
	fmt.Println(" PROXY SUMMARY")
	fmt.Printf(" Updated: %s\n", time.Now().UTC().Format(time.RFC3339))
	fmt.Println("=========================================================================")
	fmt.Println()
	pool, _, poolErr := liveProxyCounts()
	fmt.Print(proxySummaryCounts(pool, poolErr))
	fmt.Println()
	fmt.Println(" --- Sources ---")
	fileSource := "(internal)"
	if state != nil && state.Source != "" {
		fileSource = state.Source
	}
	fmt.Printf("  File proxies:       %d  (%s)\n", fileCount, fileSource)
	if state != nil && state.Source != "" {
		if _, rejected, err := readClassifiedProxySource(state.Source); err == nil {
			fmt.Printf("  Rejected lines:     %d\n", rejected)
		}
	}
	fmt.Printf("  URL proxies:        %d\n", urlCount)
	fmt.Printf("  Internal proxies:   %d\n", internalCount)
	fmt.Println()
	fmt.Println(" --- URL Sources ---")
	fmt.Printf("  Source URLs:        %d\n", urlSources)
	fmt.Printf("  Cached addresses:   %d\n", urlCached)
	fmt.Printf("  Blacklisted:        %d\n", urlBlacklisted)
	if len(urlState.ExcludePatterns) > 0 {
		fmt.Printf("  Exclude patterns:   %s\n", strings.Join(urlState.ExcludePatterns, ", "))
	}
	if urlSources > 0 {
		fmt.Println()
		for _, s := range urlState.Sources {
			fmt.Printf("    %s\n", sourceURLForDisplay(s))
		}
	}
	fmt.Println()
	if state != nil {
		fmt.Printf("  Provider started:   %s\n", state.StartedAt.Format(time.RFC3339))
	}
	if state != nil {
		if p, err := proxyStatePath(); err == nil {
			fmt.Printf("  Proxy state file:   %s\n", p)
		}
	}
	fmt.Printf("  Health state:       %s/proxy_health.state\n", healthDir)
	if p, err := proxyURLStatePath(); err == nil {
		fmt.Printf("  URL state:          %s\n", p)
	}

	totalAcquired, totalDenied := globalContractMetrics.totals()
	a15, d15 := globalContractMetrics.windowTotals(15 * time.Minute)
	a60, d60 := globalContractMetrics.windowTotals(60 * time.Minute)
	a1440, d1440 := globalContractMetrics.windowTotals(1440 * time.Minute)

	fmt.Println()
	fmt.Println(" --- Contract Stats ---")
	cTotal := totalAcquired + totalDenied
	winRate := 0.0
	if cTotal > 0 {
		winRate = float64(totalAcquired) / float64(cTotal) * 100
	}
	fmt.Printf("  Acquired:           %d\n", totalAcquired)
	fmt.Printf("  Denied:             %d\n", totalDenied)
	fmt.Printf("  Win rate:           %.1f%%\n", winRate)
	fmt.Printf("  15m:  %d acquired / %d denied\n", a15, d15)
	fmt.Printf("  1h:   %d acquired / %d denied\n", a60, d60)
	fmt.Printf("  24h:  %d acquired / %d denied\n", a1440, d1440)
	fmt.Println("=========================================================================")
}

// removedProxy is one proxy the remove-dead command selected as a removal
// candidate, carrying its proxy.state identity key (field name kept: addr) and
// state entry.
type removedProxy struct {
	addr  string
	entry ProxyEntry
}

// formatRemovedProxyLine renders one remove-dead candidate for the operator.
// rp.addr is a proxy.state identity KEY, so it goes through proxyKeyDisplay:
// the raw key embeds a \x1f separator that must never reach the terminal.
func formatRemovedProxyLine(rp removedProxy) string {
	ts := ""
	if rp.entry.DownSince != "" {
		if t, err := time.Parse(time.RFC3339, rp.entry.DownSince); err == nil {
			ts = fmt.Sprintf(" down_since=%s", formatDuration(time.Since(t).Truncate(time.Second)))
		}
	}
	af := ""
	if rp.entry.AuthFailures > 0 {
		af = fmt.Sprintf(" auth_errors=%d", rp.entry.AuthFailures)
	}
	return fmt.Sprintf("proxy[%d]  %s%s%s", rp.entry.ID, proxyKeyDisplay(rp.addr), ts, af)
}

// removeDeadOptions captures the parsed remove-dead flags that drive which
// proxies are selected for removal: the source filter ("" = all), the degraded
// offline threshold (0 = disabled), and the minimum auth-failures/day (0 =
// disabled) that qualifies a proxy as auth-failing.
type removeDeadOptions struct {
	sourceFilter string
	degradedDur  time.Duration
	authFailMin  int64
}

// collectRemoveDeadCandidates is the pure decision core of the `proxy
// remove-dead` command: given the provider state, the parsed options, and the
// provider uptime, it returns the proxies to be removed, split into categories
// (dead / inactive / degraded / authFailing). It is extracted from
// proxyRemoveDead so this removal-selection logic — historically the site of
// the most regressions — can be unit-tested without docopt, interactive
// prompts, or a live provider that has been running past the 65-minute uptime
// gate (a proxy is only "confirmed dead" after the health system has settled;
// tests feed a state with a backdated StartedAt + explicit Health verdicts).
func collectRemoveDeadCandidates(state *ProxyState, o removeDeadOptions, uptime time.Duration) (dead, inactive, degraded, authFailing []removedProxy) {
	for addr, e := range state.Proxies {
		if e.Health == "held" {
			continue
		}
		// Resolve the effective source for untagged entries (pre-source-tagging).
		effectiveSource := e.Source
		if effectiveSource == "" {
			if state.Source != "" {
				effectiveSource = "file"
			} else {
				effectiveSource = "internal"
			}
		}
		if o.sourceFilter != "" && effectiveSource != o.sourceFilter {
			continue
		}

		switch e.Health {
		case "dead":
			dead = append(dead, removedProxy{addr: addr, entry: e})
		case "inactive":
			inactive = append(inactive, removedProxy{addr: addr, entry: e})
		case "recently_offline", "offline", "long_offline":
			// Degraded removal requires an explicit --degraded threshold:
			// without it (degradedDur==0) offline proxies are NOT collected
			// here (matches runProxyURLCleanupOnce), so a plain `proxy
			// remove-dead` does not silently prune every offline proxy.
			// This block uses `break` (exits the switch only), NOT `continue`
			// (which inside a switch targets the ENCLOSING for loop and would
			// skip the auth-fail check below). Deliberate: offline proxies
			// remain auth-fail eligible regardless of degraded status/age —
			// auth failures are an independent, actionable signal and
			// dropping it would hide removals.
			if o.degradedDur > 0 {
				ds, err := time.Parse(time.RFC3339, e.DownSince)
				if err != nil || time.Since(ds) < o.degradedDur {
					break
				}
				degraded = append(degraded, removedProxy{addr: addr, entry: e})
			}
		}
		// A proxy can land in BOTH a category (dead/inactive/degraded) AND
		// authFailing — a deliberate, pre-existing overlap. At removal
		// removeDeadProxies de-dupes by source bucket and each per-source
		// removal is idempotent, so the overlap has no removal-correctness
		// impact (it only double-prints in the confirmation prompt).
		// A parked proxy is resting, not failing: proxy audit stopped it,
		// and its cumulative AuthFailures can be high from before. It is not
		// "up", so without this it would be collected here (and --degraded turns
		// this check on by default) and removed from the operator's proxy file.
		if o.authFailMin > 0 && e.Health != "up" && e.Health != proxyHealthParked {
			days := int64(max(1, int(uptime.Hours())/24))
			if e.AuthFailures >= o.authFailMin*days {
				authFailing = append(authFailing, removedProxy{addr: addr, entry: e})
			}
		}
	}
	return dead, inactive, degraded, authFailing
}

func proxyRemoveDead(opts docopt.Opts) {
	state, err := readProxyState()
	if err != nil || state.StartedAt.IsZero() {
		shmLogFatal(60, "provider does not appear to be running")
	}

	uptime := time.Since(state.StartedAt)
	const deadConfirmDelay = 65 * time.Minute
	if uptime < deadConfirmDelay {
		shmLogFatal(61, "provider has only been running %s — need %s uptime before dead status is confirmed", formatDuration(uptime), formatDuration(deadConfirmDelay))
	}

	// Parse options
	autoYes, _ := opts.Bool("--yes")
	preview, _ := opts.Bool("--preview")

	degradedDur := time.Duration(0)
	degradedFlag, _ := opts.Bool("--degraded")
	degVal, _ := opts.String("--degraded")
	if degradedFlag || degVal != "" {
		if degVal == "" || degVal == "true" {
			degradedDur = 24 * time.Hour // default: remove degraded > 24h
		} else {
			if d, err := time.ParseDuration(degVal); err == nil {
				degradedDur = d
			} else {
				fmt.Printf("invalid duration %q for --degraded (e.g. --degraded=24h)\n", degVal)
				return
			}
		}
	}

	var sourceFilter string
	if s, _ := opts.String("--source"); s != "" {
		if s != "url" && s != "file" && s != "internal" {
			fmt.Printf("invalid source %q (use 'url', 'file', or 'internal')\n", s)
			return
		}
		sourceFilter = s
	}

	authFailMin := int64(0)
	if af, _ := opts.Int("--auth-failures"); af > 0 {
		authFailMin = int64(af)
	} else if degradedDur > 0 {
		authFailMin = 250
	}

	// Collect candidates by category. The pure decision core lives in
	// collectRemoveDeadCandidates so the removal-selection logic (the area
	// that has seen the most regressions) is unit-testable.
	dead, inactive, degraded, authFailing := collectRemoveDeadCandidates(state, removeDeadOptions{
		sourceFilter: sourceFilter,
		degradedDur:  degradedDur,
		authFailMin:  authFailMin,
	}, uptime)

	if len(dead) == 0 && len(inactive) == 0 && len(degraded) == 0 && len(authFailing) == 0 {
		fmt.Println("Nothing to remove.")
		return
	}

	printCategory := func(label string, items []removedProxy) {
		if len(items) == 0 {
			return
		}
		sourceStr := ""
		if sourceFilter != "" {
			sourceStr = fmt.Sprintf(" [source=%s]", sourceFilter)
		}
		fmt.Printf("  %d %s%s:\n", len(items), label, sourceStr)
		for _, rp := range items {
			fmt.Printf("    %s\n", formatRemovedProxyLine(rp))
		}
		fmt.Println()
	}

	if preview {
		fmt.Println("=== PREVIEW (no changes will be made) ===")
		printCategory("dead", dead)
		printCategory("inactive", inactive)
		printCategory(fmt.Sprintf("degraded (offline > %s)", formatDuration(degradedDur)), degraded)
		if authFailMin > 0 {
			printCategory(fmt.Sprintf("auth-failing (>= %d/day)", authFailMin), authFailing)
		}
		total := len(dead) + len(inactive) + len(degraded) + len(authFailing)
		fmt.Printf("Would remove %d proxies total.\n", total)
		return
	}

	var toRemove []removedProxy

	if len(dead) > 0 {
		printCategory("dead", dead)
		if autoYes || confirm(fmt.Sprintf("Remove %d dead proxies?", len(dead))) {
			toRemove = append(toRemove, dead...)
		}
	}

	if len(inactive) > 0 {
		printCategory("inactive", inactive)
		if autoYes || confirm(fmt.Sprintf("Remove %d inactive proxies?", len(inactive))) {
			toRemove = append(toRemove, inactive...)
		}
	}

	if len(degraded) > 0 {
		printCategory(fmt.Sprintf("degraded (offline > %s)", formatDuration(degradedDur)), degraded)
		if autoYes || confirm(fmt.Sprintf("Remove %d degraded proxies?", len(degraded))) {
			toRemove = append(toRemove, degraded...)
		}
	}

	if len(authFailing) > 0 {
		printCategory(fmt.Sprintf("auth-failing (>= %d/day)", authFailMin), authFailing)
		if autoYes || confirm(fmt.Sprintf("Remove %d auth-failing proxies?", len(authFailing))) {
			toRemove = append(toRemove, authFailing...)
		}
	}

	if len(toRemove) == 0 {
		fmt.Println("Nothing to remove.")
		return
	}

	addrsBySource := map[string][]string{}
	for _, rp := range toRemove {
		source := rp.entry.Source
		if source == "" {
			if state.Source != "" {
				source = "file"
			} else {
				source = "internal"
			}
		}
		addrsBySource[source] = append(addrsBySource[source], rp.addr)
	}

	if err := removeDeadProxies(state, addrsBySource); err != nil {
		shmLogFatal(62, "%v", err)
	}

	removed := countProxyRemovalCandidates(addrsBySource)
	if removed == 0 {
		fmt.Println("Nothing to remove after checking platform holds.")
		return
	}
	fmt.Printf("Removed %d proxies. Reload triggered.\n", removed)
}

// removeKeysFromFile deletes the lines of a --proxy_file source whose proxy
// identity (ProxySettings.Key(): address, or address+user) is in keys. Matching
// on identity, not address, is what keeps two accounts at one shared gateway
// apart: removing one must never remove the other.
func removeKeysFromFile(path string, keys []string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	removeSet := map[string]bool{}
	for _, k := range keys {
		removeSet[k] = true
	}
	var kept []string
	for _, line := range strings.Split(string(b), "\n") {
		settings, _ := classifyProxySourceLine(line)
		var lineKey string
		if settings != nil {
			lineKey = settings.Key()
		} else if trimmed := strings.TrimSpace(line); trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			// A rejected line can still be removed by its address, so an
			// operator can clean bad lines out of the file.
			addr, user, _ := parseProxyAddress(trimmed)
			lineKey = (&connect.ProxySettings{Address: addr, Auth: &proxy.Auth{User: user}}).Key()
		}
		if lineKey == "" || !removeSet[lineKey] {
			kept = append(kept, line)
		}
	}
	content := strings.Join(kept, "\n")
	if len(b) > 0 && b[len(b)-1] == '\n' && (len(content) == 0 || content[len(content)-1] != '\n') {
		content += "\n"
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func confirm(prompt string) bool {
	fmt.Printf("%s [y/N] ", prompt)
	scanner := bufio.NewScanner(os.Stdin)
	if scanner.Scan() {
		resp := scanner.Text()
		return strings.ToLower(strings.TrimSpace(resp)) == "y"
	}
	return false
}

func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return "<1s"
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if h == 0 {
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%dh %dm", h, m)
}

// formatSeconds renders a sub-minute duration with second-level precision.
// A dial attempt can be a few hundred milliseconds, where the whole-second
// formatDuration would read "0s"; the whole point of that line is to
// distinguish a slow dial from a quick failure.
func formatSeconds(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return formatDuration(d)
}

func classifyHealth(e ProxyEntry) string {
	if e.Health != "" {
		return e.Health
	}
	return "starting"
}

// loadProxyConfig reads this provider's internal proxy config.
func loadProxyConfig() (*ProxyConfig, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("could not find user home directory: %w", err)
	}
	return readProxyConfigAt(filepath.Join(home, ".urnetwork", "proxy"))
}

// proxyConfigDecodeError names the damaged file and the position. It leaves the
// decoder's own text out: that text can quote the file, which holds passwords.
func proxyConfigDecodeError(proxyPath string, err error) error {
	position := ""
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) {
		position = fmt.Sprintf(" near byte %d", syntaxErr.Offset)
	} else if errors.As(err, &typeErr) {
		position = fmt.Sprintf(" near byte %d", typeErr.Offset)
	}
	return proxyConfigDamagedError(proxyPath, position)
}

// checkProxyAuths refuses an auth key stored without credentials (a JSON null).
// Its proxies would be used without a login. The key is named only when it
// cannot be a pasted user:password.
func checkProxyAuths(proxyConfig *ProxyConfig) error {
	keys := make([]string, 0, len(proxyConfig.Auths))
	for key, auth := range proxyConfig.Auths {
		if auth == nil {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	name := "an auth key"
	if !strings.Contains(keys[0], ":") {
		name = fmt.Sprintf("the auth key %q", keys[0])
	}
	return fmt.Errorf("%s in the proxy config has no credentials. Set them with 'proxy auth add <key> <proxy_user> <proxy_password> -f', or delete the key with 'proxy auth remove <key>'", name)
}

// saveProxyConfig replaces the internal proxy config atomically and signals a
// running provider. On an error the previous file is still in place.
func saveProxyConfig(proxyConfig *ProxyConfig) error {
	home, err := os.UserHomeDir()
	if err != nil {
		// No HOME: nowhere to persist the proxy config. The old panic killed
		// one-shot commands in bare environments (shakedown finding 2026-08-15).
		return fmt.Errorf("could not find user home directory: %w", err)
	}
	urNetworkDir := filepath.Join(home, ".urnetwork")
	proxyPath := filepath.Join(urNetworkDir, "proxy")

	if _, err := os.Stat(urNetworkDir); os.IsNotExist(err) {
		err = os.MkdirAll(urNetworkDir, 0700)
		if err != nil {
			// Same graceful handling as the HOME path above: never panic on
			// a one-shot command.
			return fmt.Errorf("could not create %s: %w", urNetworkDir, err)
		}
	}

	b, err := json.Marshal(proxyConfig)
	if err != nil {
		return fmt.Errorf("could not marshal proxy config: %w", err)
	}

	err = atomicWriteFile(proxyPath, b, 0600)
	if err != nil {
		return fmt.Errorf("could not write proxy config at %s: %w", proxyPath, err)
	}

	// Automatically trigger a hot-reload so running providers pick up the changes
	if reloadPath, err := proxyReloadPath(); err == nil {
		if err := writeReloadTrigger(reloadPath); err != nil {
			tlog("[proxy] warn: failed to signal proxy reload after warmup (write .reload): %v\n", err)
		}
	}
	return nil
}

// usesSlowRetrySemaphore reports whether this auth attempt must take a slot on
// the shared slow-retry semaphore, which caps how many failing paid or file
// proxies sit in the auth pipeline at once. The direct connection (the
// provider's own identity) and URL-sourced proxies never queue behind it. A
// proxy qualifies once its first ladder is exhausted (authFailures at the
// ceiling), while it is in the slow retry ramp, and after any genuine give-up:
// the genuine give-up pins authFailures one below the ceiling and zeroes
// slowRetryCycles, so genuineRetryCycles is what keeps every later ramp and
// daily attempt on the semaphore.
func usesSlowRetrySemaphore(hasProxy, isURLSourced bool, authFailures, maxAuthFailures, slowRetryCycles, genuineRetryCycles int) bool {
	if !hasProxy || isURLSourced {
		return false
	}
	return authFailures >= maxAuthFailures || 0 < slowRetryCycles || 0 < genuineRetryCycles
}

// mainUsage is the provider docopt usage. It is a function so that tests can
// check every command the docs name still exists in the CLI (see
// cli_command_refs_test.go). The %s verbs are the default API and connect URLs.
func mainUsage() string {
	return `Connect provider.

The default URLs are:
    api_url: %s
    connect_url: %s

Usage:
    provider auth ([<auth_code>] | --user_auth=<user_auth> [--password=<password>]) [-f]
    	[--api_url=<api_url>]
    	[--max-memory=<mem>]
    	[-v...]
    provider auth --operator=<domain> ([<auth_code>] | --user_auth=<user_auth> [--password=<password>] | --hotkey_seed_file=<file>) [-f]
        [--operators-url=<url>]
        [-v...]
    provider provide --all-operators [--operators-url=<url>] [--operators-refresh=<duration>]
        [--auto-register --hotkey_seed_file=<file> | --hotkey_seed_file=<file>]
        [--port=<port>] [--max-memory=<mem>] [--allow-client-registration]
        [--no-port-mapping]
        [--no-fleet-auto-sign]
        [--api_url=<api_url>]
        [-v...]
    provider provide [--port=<port>]
        [--api_url=<api_url>]
        [--connect_url=<connect_url>]
        [--wallet=<coldkey_ss58> [--legacy-network-wallet]]
        [--max-memory=<mem>]
        [--allow-client-registration]
        [--quarantine-rejected-sign-in]
        [--operator-child]
        [--no-port-mapping]
        [--no-fleet-auto-sign]
        [--proxy_file=<proxy_file>]
        [--file=<file>]
        [--proxy_url=<proxy_url>...]
        [--url=<url>...]
        [--URL=<URL>...]
        [--proxy_url_refresh=<proxy_url_refresh>]
        [--proxy_url_max=<proxy_url_max>]
        [--proxy_dead_cleanup_scope=<proxy_dead_cleanup_scope>]
        [--proxy_dead_cleanup_interval=<proxy_dead_cleanup_interval>]
        [-v...]
    provider auth-provide ([<auth_code>] | --user_auth=<user_auth> [--password=<password>]) [-f]
    	[--port=<port>]
        [--api_url=<api_url>]
        [--connect_url=<connect_url>]
        [--wallet=<coldkey_ss58> [--legacy-network-wallet]]
        [--max-memory=<mem>]
        [--allow-client-registration]
        [--no-port-mapping]
        [--no-fleet-auto-sign]
        [--proxy_file=<proxy_file>]
        [--file=<file>]
        [--proxy_url=<proxy_url>...]
        [--url=<url>...]
        [--URL=<URL>...]
        [-v...]
    provider wallet set <coldkey_ss58> [--coldkey_seed_file=<path> | --message=<text> --signature=<hex>]
        [--wallet-from-epoch=<epoch>] [--wallet-through-epoch=<epoch>] [--legacy-network-wallet]
        [--api_url=<api_url>]
        [-v...]
    provider wallet challenge <coldkey_ss58>
        [--wallet-from-epoch=<epoch>] [--wallet-through-epoch=<epoch>]
        [--api_url=<api_url>]
        [-v...]
    provider wallet status
        [--api_url=<api_url>]
        [-v...]
    provider wallet sign [<coldkey_ss58>]
        [--wallet-from-epoch=<epoch>] [--wallet-through-epoch=<epoch>]
        [--port=<port>] [--no-open]
        [--api_url=<api_url>]
        [-v...]
    provider wallet hotkey challenge <coldkey_ss58> --hotkey_seed_file=<path>
        [--wallet-from-epoch=<epoch>] [--wallet-through-epoch=<epoch>] [--operators-url=<url>]
        [-v...]
    provider wallet hotkey set <coldkey_ss58> --hotkey_seed_file=<path>
        [--coldkey_seed_file=<path> | --message=<text> --signature=<hex>]
        [--wallet-from-epoch=<epoch>] [--wallet-through-epoch=<epoch>] [--operators-url=<url>]
        [-v...]
    provider wallet hotkey status [--hotkey_seed_file=<path>] [--operators-url=<url>] [-v...]
    provider sn-status [--json]
        [--api_url=<api_url>]
        [-v...]
    provider claim [--store-client=<key> | --provider-jwt=<path> | --legacy-coldkey=<coldkey_ss58>] [--epoch=<epoch>] [--rpc=<rpc_url>]... [--key_file=<key_file>] [--dry-run]
        [--api_url=<api_url>]
        [-v...]
    provider claim-daemon --config=<path>
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider claim-daemon-v2 --config=<path> [--v1-config=<path>] [--threshold-rao=<rao>] [--claim-now]
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider operators [--operators-url=<url>] [-v...]
    provider bind-head --manifest=<file> --hotkey_seed_file=<file> --valid_from_epoch=<n> --valid_to_epoch=<n> [--client_id=<hex16>] [--client_seed_file=<file>] [--rpc=<rpc_url>]... [--key_file=<key_file>] [--dry-run]
        [-v...]
    provider unbind-head --manifest=<file> --effective_epoch=<n> [--client_id=<hex16>] [--client_seed_file=<file>] [--rpc=<rpc_url>]... [--key_file=<key_file>] [--dry-run]
        [-v...]
    provider fleet leave [--api_url=<api_url>]
        [-v...]
    provider fleet reset
        [-v...]
    provider fleet storage request --mount_path=<path> --filesystem_uuid=<uuid> --filesystem_type=<type>
        --former-writers-stopped --no-previous-owner-state --evidence=<text>
        [-v...]
    provider fleet storage plan --request=<path> --request-sha256=<hash>
        [-v...]
    provider fleet storage apply --plan=<path> --plan-sha256=<hash>
        [-v...]
    provider fleet init --chain_id=<n> --coordinator=<0xhex> --hotkey=<hotkey> [--netuid=<n>] [--fleet_id=<0xhex>] [--generation=<n>] [--client_seed_file=<path>] [--client_id=<hex>] [--member=<client_id>:<client_key>]...
        [-v...]
    provider fleet manifest --manifest=<path>
        [-v...]
    provider fleet register --manifest=<path> --hotkey_seed_file=<path> --coldkey_seed_file=<path> --substrate=<ws_url>...
        [--burn_limit_rao=<n>] [--fee_limit_rao=<n>] [--apply | --dry-run]
        [--provisional-runtime-compatibility=<profile> --runtime-observation-dir=<path>]
        [--mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex>]
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider fleet publish --manifest=<path> --substrate=<ws_url>... --hotkey_seed_file=<path>
        [--provisional-runtime-compatibility=<profile> --runtime-observation-dir=<path>]
        [--mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex>]
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider fleet bind --manifest=<path> --client_id=<hex> --client_seed_file=<path> --hotkey_seed_file=<path> --valid_from_epoch=<e> --valid_to_epoch=<e> --rpc=<rpc_url>... --relayer_key_file=<path> [--dry-run]
        [--mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex>]
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider fleet sign --manifest=<path> [--client_id=<hex>] [--client_seed_file=<path>] [--hotkey_seed_file=<path>] --valid_from_epoch=<e> --valid_to_epoch=<e>
        [-v...]
    provider fleet status --manifest=<path> --client_id=<hex> --substrate=<ws_url>... --rpc=<rpc_url>...
        [--provisional-runtime-compatibility=<profile> --runtime-observation-dir=<path>]
        [--mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex>]
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider fleet revoke --manifest=<path> --client_id=<hex> --client_seed_file=<path> --effective_epoch=<e> --rpc=<rpc_url>... --relayer_key_file=<path> [--dry-run]
        [--mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex>]
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider head-status [--manifest=<path>] [--client_id=<hex>] [--substrate=<url>...] [--rpc=<url>...] [--json]
        [--provisional-runtime-compatibility=<profile> --runtime-observation-dir=<path>]
        [--mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex>]
        [-v...]
    provider proxy auth add [<key>] <proxy_user> <proxy_password> [-f]
    provider proxy auth remove [<key>] [--all]
    provider proxy add [<key_address>...] [--proxy_file=<proxy_file>] [--file=<file>] [--url=<url>] [--URL=<URL>] [-f]
    provider proxy remove [<key_address>...] [--all]
    provider proxy remove --match=<pattern> [--yes] [--preview]
    provider proxy remove-dead [--degraded[=<duration>]] [--auth-failures=<N>] [--source=<source>] [--yes] [--preview]
    provider proxy activity
    provider proxy refresh [--force]
    provider proxy add-source <url>
    provider proxy remove-source <url>
    provider proxy exclude [<pattern>] [--remove]
    provider proxy summary
    provider proxy trim <count> [--preview]
    provider direct [<state>]
    provider proxy paste [--file=<file>]
    provider logs [-n <lines>]
    provider print-network-id <file>
    provider choose_network <api_url> [<connect_url>]
    provider choose_network --reset
    provider choose_network --show
    provider snclaim <snclaim_args>...

Options:
    -h --help                        Show this help and exit.
    --version                        Show version.
    -v...                            Enable verbose mode. -v implies verbose level 1,
    				                 -vv implies level 2... etc.
    --json                           Output in JSON format for automated tooling.
    -f                               Force overwrite the JWT token store file or proxy value, if exists.
                                     By default, existing values will not be overwritten.
    --no-open                        wallet sign: do not open the browser; print the address only.
    --api_url=<api_url>              Specify a custom API URL to use.
    --connect_url=<connect_url>      Specify a custom connect URL to use.
    --all-operators                  provide: run one provider per operator in the operator list, each in its
                                     own state directory operators/<domain> below the provider state directory.
                                     Excludes --api_url, --connect_url, and the wallet flags.
    --operators-url=<url>            Operator list URL. Defaults to the published list. Only a list signed by
                                     the subnet owner's key is taken, never one older than the list held. The
                                     last good copy is kept in the state directory and each operator's endpoints
                                     are pinned at first use.
    --operators-refresh=<duration>   How often to refresh the operator list; at least 1m. Default: 1h.
    --operator=<domain>              auth: sign in to this listed operator and write its jwt below its directory.
    --auto-register                  Provide --all-operators: sign in with the hotkey for every operator that
                                     has no jwt yet. Needs --hotkey_seed_file.
    --allow-client-registration      With provide --all-operators: allow a new operator's provider to create its
                                     client identity when that operator's state directory has no .provider.key
                                     yet. A signed-in operator directory with no client history registers by itself;
                                     the flag is needed for any other new directory. Plain provide is unchanged.
    --no-port-mapping                Don't ask the router (UPnP, NAT-PMP or PCP) to forward the extender's
                                     TCP 443, UDP 443 and UDP 4053 to this host, which the extender does by
                                     default behind a router. The same as URNETWORK_PORT_MAPPING=0.
    --no-fleet-auto-sign             provide: this device never signs a Top 200 fleet binding by itself, and
                                     never asks for one. It stays in the pool. Without it, a device signs only
                                     a binding of its own client id and key, under a hotkey its network's
                                     coldkey authorized. The same as URNETWORK_FLEET_AUTO_SIGN=0, which a
                                     service needs in its environment. provider fleet leave ends a binding the
                                     device already signed.
    --quarantine-rejected-sign-in    Internal: a rejected network sign-in is set aside and the process exits so
                                     its supervisor can sign in again.
    --operator-child                 Internal: this process is one operator child of provide --all-operators.
                                     A missing .provider.key is refused instead of created.
    <api_url>                        API URL to save as the chosen network (http:// or https://),
                                     or a preset: main | beta.
    <connect_url>                    Connect URL to save as the chosen network (ws:// or wss://).
    --reset                          With choose_network, clear the saved network and revert to the main network.
    --show                           With choose_network, print the network currently in effect and exit.
    <snclaim_args>                   snclaim: everything after "snclaim" goes to the on-chain submission tool unchanged
                                     (submit, status, withdraw, v2 status|claim|check). Run: provider snclaim --help
    --user_auth=<user_auth>	         Login with a username.
    --password=<password>            Login with a password. If --user_auth is used, you will be prompted for your
    				                 password anyways, if you don't specify it using this option.
    -p --port=<port>                 Status server port [default: 0].
    --max-memory=<mem>               Set the maximum amount of memory in bytes, or the suffixes b, kib, mib, gib may be used [This is a soft limit].
    --wallet=<coldkey_ss58>          Also set the subnet claim wallet at startup, same as provider wallet set.
                                     A failure is logged and does not block providing.
    --coldkey_seed_file=<path>       Prove the coldkey by signing the server challenge with this 32-byte
                                     sr25519 seed (raw, or 64 hex characters). The seed never leaves the host
                                     and is never logged. Use it on a workstation, not on a fleet node.
                                     The file must be mode 600 and is never created.
    --message=<text>                 Prove the coldkey with a challenge signed elsewhere: the exact message
                                     printed by provider wallet challenge, or its one-line form with a
                                     literal \n per line break. Goes with --signature.
    --signature=<hex>                The coldkey's 64-byte sr25519 signature over --message, hex, 0x optional.
    --wallet-from-epoch=<epoch>      First epoch the wallet mapping applies to. Goes with --wallet-through-epoch.
    --wallet-through-epoch=<epoch>   Last epoch the wallet mapping applies to; at most 65536 epochs apart.
    --legacy-network-wallet          Send the unsigned network wallet request (provider wallet set, provide --wallet).
                                     Without it an unsigned request is refused: sign it with
                                     --coldkey_seed_file (or --message with --signature), or set the wallet in
                                     the URnetwork app or web account.
    <coldkey_ss58>                   Subnet claim wallet: an ss58 coldkey address (prefix 42).
    --store-client=<key>             claim: use the client token of this identity from the store
                                     (~/.urnetwork/.client_jwts.json; the key is a proxy address or "direct").
                                     A bare address also finds the one credentialed identity there.
                                     Pick a client that served traffic.
    --provider-jwt=<path>            claim: use the client token in this file.
    --legacy-coldkey=<coldkey_ss58>  claim: network token plus this coldkey, only for an epoch without a provider artifact.
    --epoch=<epoch>                  Epoch to fetch the subnet pool claim for. Defaults to the last
                                     finalized epoch, which is the epoch before the current one.
    --rpc=<rpc_url>                  EVM json-rpc endpoint used to check the payout root on-chain.
                                     May be repeated; endpoints are tried in order until one answers.
    --key_file=<key_file>            EVM private key file. When given, claim/bind-head/unbind-head sign
                                     and submit the transaction (via --rpc); without it, the ready-to-submit
                                     calldata is printed for the offline/air-gapped snclaim path.
    --durable-volumes=<path>         Exact external storage declaration; fleet writes require the owner-local schema,
                                     which provider fleet storage prepares.
    --durable-volumes-sha256=<hash>  Reviewed sha256: digest; claim daemons require the daemon-volume schema.
    --mount_path=<path>              fleet storage request: the exact mount point of the filesystem holding the
                                     state directory. Fleet storage preparation runs on Linux only.
    --filesystem_uuid=<uuid>         fleet storage request: that filesystem's uuid, in lowercase.
    --filesystem_type=<type>         fleet storage request: ext4, xfs or btrfs. APFS is not supported.
    --former-writers-stopped         fleet storage request: you state that nothing else writes these journal
                                     directories and no other machine signs with this fleet's keys.
    --no-previous-owner-state        fleet storage request: you state that these signers have no earlier mainnet
                                     fleet journal anywhere. A retained journal can't be prepared as new.
    --evidence=<text>                fleet storage request: what you checked to say both; kept in the request files.
    --request=<path>                 fleet storage plan: the request file fleet storage request printed.
    --request-sha256=<hash>          fleet storage plan: its sha256: digest, as printed.
    --plan=<path>                    fleet storage apply: the plan file fleet storage plan printed.
    --plan-sha256=<hash>             fleet storage apply: its sha256: digest, as printed.
    --dry-run                        Build and sign the extrinsic but do not submit.
    --manifest=<file>                Fleet manifest JSON (schema/chain_id/netuid/coordinator/fleet_id/
                                     hotkey/generation/members). Required by bind-head and unbind-head;
                                     the manifest is the single source for the fleet identity.
    --hotkey_seed_file=<file>        sr25519 hotkey seed file (raw or hex 32 bytes). Required by
                                     bind-head: the fleet binding is dual-signed, and this key must
                                     match the manifest hotkey. With provide --all-operators and --auto-register
                                     it signs in to each listed operator; with auth --operator it signs in
                                     to that operator. The file is never created and never logged.
    --client_id=<hex16>              The provider's 16-byte client_id (hex). Defaults to the client_id in
                                     the provider's client JWT store (the "direct" entry).
    --client_seed_file=<file>        Ed25519 client seed file (raw or hex 32 bytes) overriding the
                                     provider's own client key for the binding/revoke signature.
    --valid_from_epoch=<n>           First epoch the fleet binding is valid (bind-head).
    --valid_to_epoch=<n>             Last epoch the fleet binding is valid (bind-head).
    --effective_epoch=<n>            Epoch at which the fleet revoke takes effect (unbind-head).
    <key>                            Authentication key
    <proxy_user>                     SOCKS5 user
    <proxy_password>                 SOCKS5 password
    <key_address>                    SOCKS5 server as host:port, host:port:user:pass, host:port::, or key@host:port
    --proxy_file=<proxy_file>        A path to a file where each line contains on entry as host:port, host:port:user:pass, host:port::, or key@host:port
    --proxy_url=<proxy_url>          A live proxy list URL. Repeatable. Additive with --proxy_file / internal config. Also settable via PROXY_URL (comma-separated for multiple).
    --url=<url>                      Alias for --proxy_url.
    --URL=<URL>                      Alias for --proxy_url.
    --proxy_url_refresh=<dur>        How often to re-fetch --proxy_url sources and add new entries. Also settable via PROXY_URL_REFRESH.
    --proxy_url_max=<n>              Cap on total proxies sourced from --proxy_url. 0 = unlimited, defaults to 500. Also settable via PROXY_URL_MAX.
    --proxy_dead_cleanup_scope=<s>   Automatic dead-proxy cleanup scope: none, url, or all. Defaults to url (URL-sourced only). Also settable via PROXY_DEAD_CLEANUP_SCOPE.
    --proxy_dead_cleanup_interval=<dur>  How often automatic cleanup runs, when scope isn't none. Also settable via PROXY_DEAD_CLEANUP_INTERVAL.
    <url>                            A proxy list URL.
    --match=<pattern>                Case-insensitive substring matched against proxy hosts (never port or
                                     credentials). Removes matches from the proxy list, proxy file, and URL
                                     cache, and excludes the pattern from future URL fetches. See 'proxy exclude'.
    <pattern>                        Host substring for 'proxy exclude' (add). With --remove, deletes the pattern.
                                     With no pattern, 'proxy exclude' lists active patterns.
    --file=<file>                    A path to a proxy file (alias for --proxy_file, or input for 'proxy paste').
    <state>                          Direct IP providing state: on | off | status. If omitted, reports current state.
    <count>                          Max number of running proxies to keep. The A-F worst-graded above it are shed. 0/off clears the cap.
    --force                          Bypass the 8-hour warmup protection gate.
    -n <lines>                       Number of lines to show from the end of the log [default: 0].`
}
