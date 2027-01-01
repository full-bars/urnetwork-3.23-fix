package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/gossip"
	"github.com/urnetwork/connect/provider/cpuwindow"
)

// controlSocketPath returns ~/.urnetwork/provider.sock — the Unix domain
// socket urnet-tools talks to instead of writing override files directly.
// The provider is the only writer of its own settings (see controlState);
// this socket is how another process (urnet-tools) asks it to change one.
func controlSocketPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".urnetwork", "provider.sock"), nil
}

// controlRequest is one line of the socket protocol: newline-delimited JSON,
// one request per line, one response per line, in order.
type controlRequest struct {
	Cmd     string `json:"cmd"` // "set", "clear", "get", "status", "history", "version", "snapshot", "traffic", "internals", "goroutines", "trim_preview", "ledger", "diag", "extender", "shutdown", "audit", or "proxy_scan"
	Key     string `json:"key"`
	Value   string `json:"value,omitempty"`
	Limit   int    `json:"limit,omitempty"`   // for "history" command
	Cursor  string `json:"cursor,omitempty"`  // for "history" command
	V       int    `json:"v,omitempty"`       // protocol version; 0 = legacy
	Action  string `json:"action,omitempty"`  // for "audit" command: "status", "on", "off", "release"
	Address string `json:"address,omitempty"` // for "audit" release action
	Profile bool   `json:"profile,omitempty"` // for "diag": true asks for the deep capture (forced GC plus CPU profile). Absent is the light default, so an older tool still gets a working light bundle.
}

// settingInfo is the per-key detail returned by the "status" command.
type settingInfo struct {
	Value  string     `json:"value"`
	Source string     `json:"source"`
	SetAt  *time.Time `json:"set_at,omitempty"`
}

var cpuWindowRead = cpuwindow.NewCollector(0).Get

type vitalsHistory struct {
	Version int                 `json:"version"`
	Fine    []vitalsSample      `json:"fine"`
	Coarse  []vitalsCoarseEntry `json:"coarse"`
}

type controlResponse struct {
	CPUWindow    *cpuwindow.Reply       `json:"cpu_window,omitempty"`
	Vitals       *vitalsHistory         `json:"vitals,omitempty"`
	OK           bool                   `json:"ok"`
	Value        string                 `json:"value,omitempty"`
	Found        bool                   `json:"found,omitempty"`
	Error        string                 `json:"error,omitempty"`
	NeedsRestart bool                   `json:"needs_restart,omitempty"`
	Entries      []CommandAudit         `json:"entries,omitempty"`
	NextCursor   string                 `json:"next_cursor,omitempty"`
	Settings     map[string]settingInfo `json:"settings,omitempty"`
	// StartupValues maps restart-required keys to the values the running
	// process actually started with (from env vars set by
	// seedEnvFromControlState). The dashboard compares these against the
	// current control-state values to decide whether a restart banner is
	// warranted — only a VALUE CHANGE since startup, not mere presence,
	// should trigger the warning.
	StartupValues map[string]string `json:"startup_values,omitempty"`
	Version       int               `json:"v,omitempty"` // protocol version echoed back
	// BuildVersion is the provider's own release version, answered by the
	// "version" command. Distinct from Version, which is the control
	// protocol's version, not the binary's.
	BuildVersion string `json:"build_version,omitempty"`
	// InstanceID identifies this process image (fresh per start, also
	// across an in-place execve), answered by "version" so update
	// verification can tell a HotSwap successor from the parent it
	// replaced — no peer credentials or PID comparison needed.
	InstanceID string `json:"instance_id,omitempty"`
	// PID is this process's pid, answered by "version" alongside
	// InstanceID.
	PID int `json:"pid,omitempty"`
	// TookOverHotSwap is true when this process took over from a HotSwap
	// handoff and bound its own control socket as the successor.
	TookOverHotSwap bool `json:"took_over_hotswap,omitempty"`
	// TakeoverAt is when that takeover completed (the socket bind).
	TakeoverAt time.Time `json:"takeover_at,omitzero"`
	// MetricsAddrs are the addresses /metrics is listening on, answered by
	// "status". Empty when metrics is off.
	MetricsAddrs []string `json:"metrics_addrs,omitempty"`
	// Snapshot is the live node picture, answered by "snapshot". An older
	// provider replies "unknown command" instead.
	Snapshot *NodeSnapshot `json:"snapshot,omitempty"`
	// Traffic is the light live-counter reply, answered by "traffic". It is
	// what urnet-tools top polls at 100ms instead of a full snapshot.
	Traffic *LiveTraffic `json:"traffic,omitempty"`
	// Internals and Goroutines are the runtime views urnet-tools top draws,
	// answered by "internals" and "goroutines".
	Internals        *NodeInternals    `json:"internals,omitempty"`
	Goroutines       *GoroutineGroups  `json:"goroutines,omitempty"`
	IdentityRecovery map[string]uint64 `json:"identity_recovery,omitempty"`
	// ProxyAudit is the proxy audit engine's last completed tick, answered by
	// "status" and "audit". Nil before its first tick or on a provider that predates it.
	ProxyAudit *proxyAuditStatus `json:"proxy_audit,omitempty"`
	// ProxyCells is the compact per-proxy grid payload for top's heatmap,
	// answered by "proxy_cells". 4 packed bytes per proxy, base64 by JSON.
	ProxyCells   []byte `json:"proxy_cells,omitempty"`
	ProxyCellsV2 []byte `json:"proxy_cells_v2,omitempty"`
	// ProxyCellDetail is the full per-proxy record for the heatmap popup,
	// answered by "proxy_cell_detail". Not polled; fetched on hover/click.
	ProxyCellDetail []proxyCellDetail `json:"proxy_cell_detail,omitempty"`
	// Extender is the extender's whole picture, answered by the "extender"
	// command (extender_status.go).
	Extender     *extenderControlReading `json:"extender,omitempty"`
	GossipEvents []gossip.Event          `json:"gossip_events,omitempty"`
	Audit        *proxyAuditStatus       `json:"audit,omitempty"`
}

// errControlSocketLive reports that another process still holds a live
// listener on the control socket path.
var errControlSocketLive = errors.New("live listener")

// controlSocketRetryInterval is how often an unbound provider retries the bind,
// and controlSocketHealthInterval is how often a bound one checks that its own
// socket still answers. Vars so tests can shorten them.
var (
	controlSocketRetryInterval  = time.Second
	controlSocketHealthInterval = 30 * time.Second
	controlSocketDialTimeout    = time.Second
)

// controlSocketBinder owns the control socket of one provider process. It binds
// the socket, serves it, and keeps it bound: a restart can start the new
// provider while the old one is still tearing down and holding the socket, and
// a takeover can leave a socket file with nothing behind it. Both used to leave
// the provider without a control socket until the next restart.
type controlSocketBinder struct {
	state *controlState
	path  string

	// hold and afterBind are optional. A bind that happens after startup
	// (the old holder let go, or the socket vanished) must do what the startup
	// bind does: keep socket mutations back until the override queue has been
	// merged, because commands sent while no socket answered were queued and
	// would otherwise wait for the next restart. hold is called before every
	// bind attempt and returns the release. afterBind runs once a bind
	// succeeded, before the release.
	hold      func() (release func())
	afterBind func()

	mu       sync.Mutex
	ln       net.Listener
	closed   bool
	attempts int // failed binds since the last success, for log pacing
}

// bindControlSocket removes a stale socket file and listens on path with
// owner-only access. It returns an error wrapping errControlSocketLive while
// another process holds the socket.
func bindControlSocket(path string) (net.Listener, error) {
	if err := secureControlSocketDirectory(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("control socket directory: %w", err)
	}
	if err := removeStaleSocket(path); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("control socket listen: %w", err)
	}
	// Unix sockets inherit umask at creation time rather than an explicit
	// mode argument to Listen, so lock it down explicitly: owner-only, no
	// group/other access. Anyone who can reach this socket can change
	// provider settings.
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, fmt.Errorf("control socket chmod: %w", err)
	}
	// On Windows, os.Chmod 0600 does not set NTFS permissions — any local
	// user could connect. Apply platform-specific ACL restrictions after
	// creation so only the current user can reach the socket.
	if err := restrictSocketACL(path); err != nil {
		ln.Close()
		return nil, fmt.Errorf("control socket ACL: %w", err)
	}
	return ln, nil
}

// serveControlListener accepts connections on ln until it is closed.
func serveControlListener(ln net.Listener, state *controlState) {
	var acceptBackoff time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if acceptLoopShouldStop(err) {
				// The listener is genuinely gone: ctx.Done() closed it
				// above, or cleanup did.
				return
			}
			// Anything else is transient. Descriptor exhaustion during a
			// connection spike is the realistic one on a node carrying
			// thousands of proxies, and returning here would leave the
			// socket file on disk with nothing listening, locking the
			// operator out of every live setting until a restart.
			if acceptBackoff == 0 {
				acceptBackoff = 5 * time.Millisecond
			} else if acceptBackoff < time.Second {
				acceptBackoff *= 2
			}
			tlog("⚠️ [control] accept failed, retrying in %s: %v\n", acceptBackoff, err)
			time.Sleep(acceptBackoff)
			continue
		}
		acceptBackoff = 0
		// a panic in a command handler ends that connection, not the provider
		go connect.HandleError(func() { handleControlConn(conn, state) })
	}
}

// controlSocketAnswers reports whether something accepts connections at path.
func controlSocketAnswers(path string) bool {
	conn, err := net.DialTimeout("unix", path, controlSocketDialTimeout)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// step does one round of upkeep. Unbound, it tries to bind. Bound, it checks
// that the socket still answers and rebinds if it does not. It is a no-op once
// the binder is closed. The supervising goroutine calls it on a timer, and tests
// call it directly.
func (b *controlSocketBinder) step() {
	b.mu.Lock()
	closed, ln := b.closed, b.ln
	b.mu.Unlock()
	if closed {
		return
	}
	// Dial outside the lock: cleanup runs at the hotswap commit point and must
	// not wait on a slow dial.
	if ln != nil {
		if controlSocketAnswers(b.path) {
			return
		}
		tlog("⚠️ [control] socket %s does not answer, binding it again\n", b.path)
	}

	// Socket mutations wait from before the bind until the queue merge is done,
	// the same order as the startup bind. Taken outside b.mu so cleanup never
	// waits on it.
	if b.hold != nil {
		defer b.hold()()
	}
	if b.rebind(ln) && b.afterBind != nil {
		b.afterBind()
	}
}

// rebind replaces old (nil when unbound) with a fresh listener. It reports
// whether a new socket is now serving.
func (b *controlSocketBinder) rebind(old net.Listener) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.ln != old {
		return false
	}
	if old != nil {
		// The old listener's path is already gone or dead. Closing it must not
		// unlink whatever sits at the path now: another process may have bound
		// a socket there since the check.
		if ul, ok := old.(*net.UnixListener); ok {
			ul.SetUnlinkOnClose(false)
		}
		old.Close()
		b.ln = nil
	}
	fresh, err := bindControlSocket(b.path)
	if err != nil {
		b.attempts++
		if errors.Is(err, errControlSocketLive) {
			if b.attempts == 1 || b.attempts%60 == 0 {
				tlog("⚠️ [control] %v; urnet-tools cannot reach this provider yet, trying again every %s\n", err, controlSocketRetryInterval)
			}
		} else if b.attempts == 1 || b.attempts%60 == 0 {
			tlog("⚠️ [control] failed to bind the control socket, trying again every %s: %v\n", controlSocketRetryInterval, err)
		}
		return false
	}
	b.ln = fresh
	go serveControlListener(fresh, b.state)
	if b.attempts > 0 {
		tlog("[control] control socket bound after %d failed attempts\n", b.attempts)
	}
	b.attempts = 0
	return true
}

// close stops the binder and closes the listener. It reports whether this
// binder had a bound socket, so the caller removes only a file it owns.
func (b *controlSocketBinder) close() (hadSocket bool) {
	b.mu.Lock()
	b.closed = true
	ln := b.ln
	b.ln = nil
	b.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
	return ln != nil
}

// newControlSocketBinder makes the first bind attempt. It returns a binder with
// the socket up, or one that still has to retry when another process holds the
// socket (the old provider of a restart, still shutting down). A failure that
// retrying cannot fix, such as no home directory, is returned.
func newControlSocketBinder(state *controlState) (*controlSocketBinder, error) {
	path, err := controlSocketPath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	b := &controlSocketBinder{state: state, path: path}
	ln, err := bindControlSocket(path)
	switch {
	case err == nil:
		b.ln = ln
		go serveControlListener(ln, state)
	case errors.Is(err, errControlSocketLive):
		b.attempts = 1
		tlog("⚠️ [control] %v; urnet-tools cannot reach this provider yet, trying again every %s\n", err, controlSocketRetryInterval)
	default:
		return nil, err
	}
	return b, nil
}

// supervise runs step on a timer until ctx is canceled, then closes the socket.
func (b *controlSocketBinder) supervise(ctx context.Context) {
	for {
		wait := controlSocketHealthInterval
		b.mu.Lock()
		if b.ln == nil {
			wait = controlSocketRetryInterval
		}
		b.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			b.close()
			return
		case <-timer.C:
			b.step()
		}
	}
}

// startControlSocket opens the control socket and serves it until ctx is
// canceled. Returns once the first bind attempt is done, with the socket up or
// with a background retry running. Serving and upkeep happen on background
// goroutines. The returned cleanup func closes the listener and removes the
// socket file, and stops the retries. Call it (or just let ctx cancellation do
// the equivalent) on shutdown.
func startControlSocket(ctx context.Context, state *controlState) (func(), error) {
	return startControlSocketHooked(ctx, state, nil, nil)
}

// startControlSocketHooked is startControlSocket with the hooks a later bind
// needs (see controlSocketBinder). The hooks do not run for the first bind: the
// caller orders that one itself.
func startControlSocketHooked(ctx context.Context, state *controlState, hold func() func(), afterBind func()) (func(), error) {
	// Background work this socket starts follows the provider's lifetime,
	// so a clean shutdown cancels it instead of leaving it to process exit.
	state.setLifetimeContext(ctx)
	b, err := newControlSocketBinder(state)
	if err != nil {
		return nil, err
	}
	b.hold, b.afterBind = hold, afterBind
	return b.startSupervision(ctx), nil
}

func (b *controlSocketBinder) startSupervision(ctx context.Context) func() {
	go b.supervise(ctx)

	// cleanup is idempotent: the hotswap commit point quiesces this socket
	// and a later graceful-exit path may call it again. A second call must
	// not os.Remove(path) — by then the successor may have bound its own
	// socket at the same path. A binder that never got the socket must not
	// remove the file either: it belongs to the process that holds it.
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			if b.close() {
				os.Remove(b.path)
			}
		})
	}
	return cleanup
}

// removeStaleSocket removes path if nothing is actually listening on it —
// i.e. it's a leftover from a previous process that didn't shut down
// cleanly. If a live process IS listening (this provider is somehow already
// running), it leaves the file alone and returns an error instead of
// stealing the socket out from under a running instance.
func removeStaleSocket(path string) error {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil // nothing to clean up
		}
		return err
	}

	conn, err := net.Dial("unix", path)
	if err == nil {
		conn.Close()
		return fmt.Errorf("control socket %s already has a live listener (%w); is another provider instance running?", path, errControlSocketLive)
	}
	// ECONNREFUSED (or similar): the file exists but nothing is listening —
	// a previous process left it behind. Safe to remove and re-bind.
	return os.Remove(path)
}

// handleControlConn serves one client connection: one JSON request per
// line, one JSON response per line, until the client disconnects.
// acceptLoopShouldStop reports whether an Accept error means the listener is
// gone for good. Only a closed listener ends the loop; every other error is
// treated as transient and retried with backoff.
func acceptLoopShouldStop(err error) bool {
	return errors.Is(err, net.ErrClosed)
}

func handleControlConn(conn net.Conn, state *controlState) {
	defer conn.Close()

	// 1. Read deadline: 5 seconds per line — prevents slowloris-style
	//    connections that hold the socket open without sending data.
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	// SetReadDeadline does not cover writes. Without this, a client that
	// sends a request and then stops reading blocks the response write
	// forever, leaking a goroutine and a descriptor per connection.
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))

	// 2. Peer credential check (Linux): verify connecting process UID
	//    matches the provider UID, or is root. Root can always manage
	//    any provider (filesystem access + signal ability). Defense-in-depth
	//    alongside 0600 perms.
	if uc, ok := conn.(*net.UnixConn); ok {
		if err := verifyPeerCredentials(uc); err != nil {
			// Send a structured error so the CLI prints a real
			// message instead of "connection reset by peer".
			conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_ = json.NewEncoder(conn).Encode(controlResponse{OK: false, Error: err.Error()})
			tlog("🔒 [control] rejected connection: %s\n", err)
			return
		}
	}

	scanner := bufio.NewScanner(conn)
	// 3. Max request size: 64 KiB per line. The largest legitimate
	//    request is a history query with a long cursor — well under 1 KiB.
	scanner.Buffer(make([]byte, 0, 4*1024), 64*1024)
	enc := json.NewEncoder(conn)
	for scanner.Scan() {
		// Reset deadline for each line on a keep-alive connection.
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))

		raw := scanner.Bytes()
		// 4. Max value size: 4 KiB for the value field alone.
		if len(raw) > 64*1024 {
			enc.Encode(controlResponse{OK: false, Error: "request too large (max 64 KiB)"})
			continue
		}

		var req controlRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			enc.Encode(controlResponse{OK: false, Error: "invalid request: " + err.Error()})
			continue
		}
		// 5. Max value size: 4 KiB for set values.
		if req.Cmd == "set" && len(req.Value) > maxControlSetValue {
			enc.Encode(controlResponse{OK: false, Error: "value too large (max 4 KiB)"})
			continue
		}

		// 6. Version negotiation: v=1 is current; v=0 is legacy (accepted).
		if req.V > 1 {
			enc.Encode(controlResponse{
				OK:      false,
				Error:   "unsupported_version",
				Version: 1,
			})
			continue
		}

		resp := handleControlRequest(state, req)
		noteControlAction(req, resp)
		// A slow handler (diag runs for about 40 seconds) has used up the
		// deadlines set above. Without a fresh write deadline its reply would
		// fail on a connection that is perfectly healthy.
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		// 7. Echo version in response for v>=1 requests.
		if req.V >= 1 {
			resp.Version = 1
		}
		enc.Encode(resp)
	}
}

// formerValue renders the previous value of a control key for the log line,
// distinguishing "was empty" from "was never set".
func formerValue(old string, had bool) string {
	if !had {
		return "unset"
	}
	if old == "" {
		return `""`
	}
	return old
}

// liveEffectKeys tracks which control keys can be applied at runtime
// without a restart. When a new key gets a live-apply case (either in
// applyLiveSideEffect or via a resolve* function that reads
// globalControlState on every call), it should be added here.
//
// Keys NOT in this set: profile (initGlog/SHMLogger is one-shot at startup),
// ramlogs (stdout/stderr redirect is irreversible mid-process), smart_dialer
// (the probe loop that feeds the measurement is created once per identity when
// it starts, so a runtime enable would flip selection onto a measurement stream
// nothing is feeding; the persisted value is replayed at startup instead).
var liveEffectKeys = map[string]bool{
	// Runtime tuning via debug.Set* — immediate effect.
	"gomemlimit": true,
	"gogc":       true,
	// resolve* functions read globalControlState on every call — already live.
	"fast_auth":                   true,
	"h3":                          true,
	"p2p_source_binding":          true,
	"p2p_forged_source_drop":      true,
	"send_window_growth":          true,
	"send_window_peer_limit":      true,
	"h3_datagram":                 true,
	"h3_datagram_send":            true,
	"tls_hello":                   true,
	"platform_auth":               true,
	"dns_servers":                 true,
	"dns_backup":                  true,
	"connection_region":           true,
	"connection_recovery":         true,
	"ip_version":                  true,
	"h1_plus":                     true,
	"baseline":                    true,
	"proxy_self_heal":             true,
	"proxy_audit":                 true,
	"udp_probe":                   true,
	"proxy_udp_ipv6":              true,
	"identity_self_heal":          true,
	"proxy_dualstack":             true,
	"pprof":                       true,
	"oom_cap":                     true,
	"proxy_url_refresh":           true,
	"proxy_url_max":               true,
	"metrics_proxy_series":        true,
	"metrics_cache_seconds":       true,
	"mem_shed":                    true,
	"proxy_dead_cleanup_scope":    true,
	"proxy_dead_cleanup_interval": true,
	"node_name":                   true,
	"hot_restart":                 true,
	"metrics":                     true,
	"metrics_listen":              true,
	"extender":                    true,
	"extender_discovery":          true,
	"extender_tcp443":             true,
	"extender_udp443":             true,
	"extender_udp4053":            true,
	"extender_udp53":              true,
	"extender_camouflage":         true,
	"extender_seed_mirrors":       true,
	"proxy_target_family":         true,
	"proxy_ipv6_probe":            true,
	"log_level":                   true,
}

// needsRestart returns true if setting this key requires a provider restart
// to take effect. Any key NOT in liveEffectKeys needs a restart.
func needsRestart(key string) bool {
	return !liveEffectKeys[key]
}

// maxControlSetValue is the largest accepted "set" value. The same bound
// applies to a value read from the queued overrides, so a value that could not
// be set over the socket cannot land through the queue either.
const maxControlSetValue = 4 * 1024

// validateControlValue validates a value server-side before persisting.
// Mirrors the client-side validation in internal/urnettools/control_client.go
// so raw socket clients can't persist invalid values that silently break
// on next restart.
func validateControlValue(key, value string) error {
	// Normalize to lowercase so ON/TRUE/YES are accepted — matches
	// client-side behavior in internal/urnettools/control_client.go.
	valLower := strings.ToLower(value)
	switch key {
	case "extender_seed_mirrors":
		if _, err := parseExtenderSeedMirrors(value); err != nil {
			return fmt.Errorf("extender_seed_mirrors: %w", err)
		}
	case "extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53", "extender_camouflage":
		if valLower != "on" && valLower != "off" {
			return fmt.Errorf("%s: must be on or off (got %q)", key, value)
		}
	case "dns_servers":
		if _, err := connect.ParseDnsServers(value); err != nil {
			return fmt.Errorf("dns_servers: %w", err)
		}
	case "dns_backup":
		if valLower != "on" && valLower != "off" {
			return fmt.Errorf("dns_backup: must be on or off (got %q)", value)
		}
	case "connection_recovery":
		if valLower != "on" && valLower != "off" {
			return fmt.Errorf("connection_recovery: must be on or off (got %q)", value)
		}
	case "connection_region":
		if strings.TrimSpace(value) == "" {
			return errors.New("connection_region: specify a country or off")
		}
		if _, err := connect.ParseIngressCountryCode(value); err != nil {
			return err
		}
	case "platform_auth":
		if _, ok := canonicalPlatformAuthValue(value); !ok {
			return fmt.Errorf("platform_auth: must be default, on or off (got %q)", value)
		}
	case "tls_hello":
		if _, ok := canonicalTlsHelloValue(value); !ok {
			return fmt.Errorf("tls_hello: must be go or chrome (on and off also work: on is chrome, off is go), got %q", value)
		}
	case "log_level":
		if _, ok := parseLogLevel(value); !ok {
			return fmt.Errorf("log_level: must be quiet or normal (got %q)", value)
		}
	case "extender_discovery":
		if !validExtenderDiscoveryMode(value) {
			return fmt.Errorf("extender_discovery: must be off, on or feed-only (got %q)", value)
		}
	case "pprof":
		if !validPprofValue(value) {
			return fmt.Errorf("pprof: must be on, off or a loopback host:port such as 127.0.0.1:6060 (got %q)", value)
		}
	case "proxy_url_refresh", "proxy_dead_cleanup_interval":
		d, err := time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("%s: invalid duration %q (use e.g. 30s, 5m, 1h)", key, value)
		}
		min := 10 * time.Second
		if key == "proxy_dead_cleanup_interval" {
			min = time.Minute
		}
		if d < min {
			return fmt.Errorf("%s: %s is below the minimum %s", key, value, min)
		}
	case "proxy_url_max":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return fmt.Errorf("%s: must be a non-negative integer (got %q)", key, value)
		}
	case "metrics_cache_seconds":
		if n, err := strconv.Atoi(value); err != nil || n < 0 || n > 3600 {
			return fmt.Errorf("%s: must be a number of seconds from 0 (off) to 3600 (got %q)", key, value)
		}
	case "metrics_proxy_series":
		if value != "all" {
			if n, err := strconv.Atoi(value); err != nil || n < 0 {
				return fmt.Errorf("%s: must be all or a non-negative integer (got %q)", key, value)
			}
		}
	case "mem_shed":
		if _, ok := parseMemShedMode(value); !ok {
			return fmt.Errorf("%s: must be off, shadow, or on (got %q)", key, value)
		}
	case "proxy_dead_cleanup_scope":
		switch value {
		case "none", "url", "all":
		default:
			return fmt.Errorf("%s: must be none, url, or all (got %q)", key, value)
		}
	case "ip_version":
		if _, err := connect.ParseFamilyStackMode(value); err != nil {
			return err
		}
	case "proxy_target_family":
		if _, err := connect.ParseProxyTargetFamily(value); err != nil {
			return err
		}
	case "p2p_source_binding":
		switch valLower {
		case "off", "count", "drop":
		default:
			return fmt.Errorf("%s: must be off, count or drop (got %q)", key, value)
		}
	case "send_window_growth", "send_window_peer_limit", "p2p_forged_source_drop", "fast_auth", "proxy_self_heal", "proxy_audit", "udp_probe", "identity_self_heal", "proxy_dualstack", "proxy_udp_ipv6", "smart_dialer", "baseline", "h3_datagram", "h3_datagram_send", "h1_plus", "proxy_ipv6_probe":
		switch valLower {
		case "on", "off":
		default:
			return fmt.Errorf("%s: must be on or off (got %q)", key, value)
		}
	case "h3":
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("h3: must be off, direct, on, a positive proxy count, or all (got an empty value)")
		}
		if _, err := parseH3Mode(value); err != nil {
			return err
		}
	case "oom_cap":
		switch valLower {
		case "on", "off", "shadow":
		default:
			return fmt.Errorf("oom_cap: must be on, off, or shadow (got %q)", value)
		}
	case "hot_restart":
		switch valLower {
		case "on", "off", "1", "0", "true", "false", "yes", "no":
		default:
			return fmt.Errorf("hot_restart: must be on or off (got %q)", value)
		}
	case "ramlogs":
		switch valLower {
		case "on", "off", "1", "0", "true", "false":
		default:
			return fmt.Errorf("ramlogs: must be on or off (got %q)", value)
		}
	case "profile":
		switch valLower {
		case "auto", "eco", "lowmem", "turbo-v4", "turbo-v8", "v4", "v8":
		default:
			return fmt.Errorf("profile: must be auto, eco, lowmem, turbo-v4, turbo-v8, v4, or v8 (got %q)", value)
		}
	case "gomemlimit":
		if _, err := connect.ParseByteCount(value); err != nil {
			return fmt.Errorf("gomemlimit: invalid byte count %q: %w", value, err)
		}
	case "gogc":
		// "off" clears the override, the same as every other tuning key.
		// "disabled" is the explicit value that turns collection off, kept
		// distinct so the dangerous reading is never what a plain "off"
		// does.
		if valLower != "off" && valLower != "disabled" {
			n, err := strconv.Atoi(value)
			if err != nil {
				return fmt.Errorf("gogc: must be an integer percentage, 'off' to clear, or 'disabled' to turn collection off (got %q)", value)
			}
			if n < 0 {
				return fmt.Errorf("gogc: must be a non-negative percentage, 'off' to clear, or 'disabled' to turn collection off (got %q)", value)
			}
		}
	case "metrics":
		switch valLower {
		case "on", "off":
		default:
			return fmt.Errorf("metrics: must be on or off (got %q)", value)
		}
	case "extender":
		switch valLower {
		case "on", "off":
		default:
			return fmt.Errorf("extender: must be on or off (got %q)", value)
		}
	case "metrics_listen":
		return validateMetricsListen(value)
	case "node_name":
		if value == "" {
			return fmt.Errorf("node_name: must not be empty")
		}
		for _, c := range value {
			if c < 32 || c > 126 {
				return fmt.Errorf("node_name: must be printable ASCII (got 0x%02x)", c)
			}
		}
	}
	return nil
}

// liveDefaults maps live-applied keys to their Go runtime defaults.
// Used when clearing a key to reapply the default immediately.
var liveDefaults = map[string]string{
	// Zero here would be a zero-byte limit, not unlimited. The apply
	// path maps any non-positive value to math.MaxInt64, which is what the
	// runtime treats as unlimited.
	"gomemlimit": "0",
	"gogc":       "100",
	// The extender role is on unless an operator turned it off.
	"extender": "on",
	// Clearing an explicit address goes back to auto, rebinding a running
	// listener on loopback plus Tailscale.
	"metrics_listen": "auto",
	// Clearing audit reapplies the runtime default (off = observe mode),
	// releasing the live override so the persisted value rules.
	"proxy_audit":        "off",
	"extender_discovery": "on",
	"extender_tcp443":    "on",
	"extender_udp443":    "on",
	"extender_udp4053":   "on",
	"extender_udp53":     "on",
	// Clearing extender_camouflage returns to the default: on.
	"extender_camouflage": "on",
	"pprof":               "on",
	// Clearing ip_version hands the families back to the default: dual stack.
	"ip_version": "dual",
	// Clearing proxy_target_family goes back to resolving the target here and
	// sending the proxy an IPv4 literal, which is what every release before the
	// key did.
	"proxy_target_family": proxyTargetFamilyDefault,
	// Clearing the DNS keys names no server and turns the backups on.
	"dns_servers": "off",
	"dns_backup":  "on",
	// Clearing connection_region picks no country.
	"connection_region": "off",
	// Clearing connection_recovery withdraws the permission.
	"connection_recovery": "off",
	"proxy_ipv6_probe":    "on",
	// Clearing h1_plus restores the default: H1+ upgrades allowed.
	"p2p_source_binding":     connect.P2PSourceBindingDefault,
	"p2p_forged_source_drop": "on",
	"send_window_growth":     "off",
	// The peer window clamp is on by default: clearing its key restores the
	// default, not off.
	"send_window_peer_limit": "on",
	"h1_plus":                "on",
	// Clearing h3_datagram_send returns to the default: on, as upstream.
	"h3_datagram_send": "on",
	// Clearing h3_datagram returns to the default: offering DATAGRAM is on, as
	// upstream.
	"h3_datagram": "on",
	// Clearing the baseline key re-enables the recorder. Its default is ON,
	// because a free upgrade baseline is the point: leaving it off after an
	// operator cleared it would mean the file silently stops growing and
	// nobody notices until they need it.
	"baseline": "on",
	// Clearing the OOM cap key returns to the safe default: decide and log only.
	"oom_cap": "shadow",
	// Clearing the memory shed key returns to the safe default: shadow mode.
	"mem_shed": "shadow",
}

// applyLiveDefault reapplies the runtime default for a live-applied key.
func applyLiveDefault(key string, scoped ...*controlState) error {
	state := globalControlState
	if len(scoped) != 0 && scoped[0] != nil {
		state = scoped[0]
	}
	if key == "h3" {
		// Clearing the key hands the decision back to URNETWORK_H3, which is
		// what a restart would use, so the live state matches the persisted one.
		return applyLiveSideEffect(key, h3DefaultModeName())
	}
	if key == "log_level" {
		// Clearing hands the decision back to URNETWORK_LOG_LEVEL.
		return applyLiveSideEffect(key, resolveLogLevel(state))
	}
	if key == "extender" {
		// Clearing hands the decision back to URNETWORK_EXTENDER (or the on
		// default), which is what a restart would use.
		return applyLiveSideEffect(key, extenderEnvDefaultName())
	}
	if key == "tls_hello" {
		// The same for the client hello: clearing hands the decision back to
		// URNETWORK_TLS_HELLO, so `set tls_hello off` on a box whose env says on
		// is the only way to keep the parrot off across a restart, and a clear
		// is the way to follow the environment again.
		return applyLiveSideEffect(key, resolveTlsHelloName(state))
	}
	if key == "platform_auth" {
		// Clearing hands the decision back to URNETWORK_PLATFORM_AUTH, or the
		// default.
		return applyLiveSideEffect(key, resolvePlatformAuth(state))
	}
	if key == "proxy_ipv6_probe" {
		// Clearing hands the decision back to URNETWORK_PROXY_IPV6_PROBE (or the
		// on default), which is what a restart would use. The key is already
		// cleared in state here.
		return applyLiveSideEffect(key, proxyIPv6ProbeReplayValue(state))
	}
	if key == "metrics" {
		// A clear must land on what a start with no override would do, and
		// that is ON: the endpoint is on unless URNETWORK_METRICS turns it off
		// (see metricsEnabledByState). A flat "off" here stopped the listener
		// for a node whose next start would bring it back, while the CLI
		// reported the change as the default.
		value := "on"
		if metricsDisabledByEnv() {
			value = "off"
		}
		return applyLiveSideEffect(key, value)
	}
	def, ok := liveDefaults[key]
	if !ok {
		return nil
	}
	return applyLiveSideEffect(key, def)
}

func handleControlRequest(state *controlState, req controlRequest) (response controlResponse) {
	// Key check moved to individual cases — status and history don't need a key.

	IncrControlCmd(req.Cmd)

	switch req.Cmd {
	case "cpu_window":
		reply := cpuWindowRead()
		return controlResponse{OK: true, CPUWindow: &reply}
	case "extender":
		// Read-only. Turning the extender on or off is the persisted `set
		// extender on|off`, so there is one way to change it and it survives a
		// restart.
		if req.Action == "events" {
			return controlResponse{OK: true, GossipEvents: currentExtenderGossipEvents()}
		}
		reading := globalExtenderManager.Reading()
		return controlResponse{OK: true, Extender: &reading}
	case "extender_events", "gossip_events":
		return controlResponse{OK: true, GossipEvents: currentExtenderGossipEvents()}
	case "version":
		// The provider answering for itself. Every other way to learn a
		// running provider's version infers it from the filesystem: read
		// the binary's buildinfo (empty on -trimpath releases), or exec
		// something at a path (which an update swaps out from under you,
		// and which a local user can substitute). Asking the process skips
		// all of that — it reports what it IS, not what is on disk under
		// its name.
		v := Version
		if v == "" {
			// A binary built without -ldflags (local `go build`, some CI
			// paths). Say so rather than returning an empty string a
			// caller would have to guess the meaning of.
			v = "dev"
		}
		// Report who is answering alongside the version: this process
		// image's instance and pid, and whether it took over from a
		// HotSwap handoff (and when). Update verification uses these to
		// confirm a triggered handoff landed — including a same-version
		// swap and a same-PID in-place execve — without peer credentials.
		tookOver, takeoverAt := hotSwapTakeover()
		return controlResponse{
			OK:              true,
			BuildVersion:    v,
			InstanceID:      processInstanceID,
			PID:             os.Getpid(),
			TookOverHotSwap: tookOver,
			TakeoverAt:      takeoverAt,
		}

	case "snapshot":
		return controlResponse{OK: true, Snapshot: nodeSnapshots.Get()}

	case "reset_lifetime_traffic":
		if req.Value != "RESET" {
			return controlResponse{OK: false, Error: "confirmation required"}
		}
		if err := lifetimeStore.ResetTraffic(); err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		recordAndPersist(CommandAudit{
			Timestamp: time.Now(),
			Cmd:       req.Cmd,
			OK:        true,
		})
		return controlResponse{OK: true}

	case "reset_unique_clients":
		if req.Value != "RESET" {
			return controlResponse{OK: false, Error: "confirmation required"}
		}
		if err := resetUniqueClients(); err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		recordAndPersist(CommandAudit{
			Timestamp: time.Now(),
			Cmd:       req.Cmd,
			OK:        true,
		})
		return controlResponse{OK: true}

	case "traffic":
		// One aggregate call for the whole reply: it reads each proxy's base
		// and IPv6 counters as one pair, so the IPv4 figure the client derives
		// cannot come from two different moments.
		return controlResponse{OK: true, Traffic: liveTrafficSample(time.Now(), connect.ProxyBandwidthTrafficTotals)}

	case "vitals":
		if r := activeVitals.Load(); r != nil {
			fine, coarse := r.history()
			return controlResponse{OK: true, Vitals: &vitalsHistory{Version: vitalsVersion, Fine: fine, Coarse: coarse}}
		}
		return controlResponse{OK: false, Error: "vitals unavailable"}

	case "internals":
		return controlResponse{OK: true, Internals: nodeInternals.Get(time.Now())}

	case "goroutines":
		return controlResponse{OK: true, Goroutines: nodeGoroutines.Get(time.Now())}

	case "proxy_cells":
		// Compact per-proxy grid cells for urnet-tools top's proxy heatmap.
		// Packed and base64 by the JSON encoder; cached for a second so a
		// 4400-proxy node does not pay for the registry scan per frame.
		return getProxyCellStore().gridReply(time.Now())

	case "proxy_cell_detail":
		// The full per-proxy record for the heatmap's hover/click popup:
		// address, state, clients, interval bytes, age. Shares the grid's
		// one-second sample so the popup describes what the grid shows.
		detail := getProxyCellStore().Detail(time.Now())
		return controlResponse{OK: true, ProxyCellDetail: detail}

	case "mark":
		// An operator annotation on the baseline timeline. It goes through the
		// socket so the provider stays the only writer: a second writer would be
		// a second process appending to the same file during a hot swap, which
		// is the case the append's inter-process lock exists for.
		label := strings.TrimSpace(req.Value)
		if label == "" {
			// An unlabelled mark is a line a reader cannot act on and compare
			// cannot use as a boundary, so it is refused rather than written.
			return controlResponse{OK: false, Error: "mark: a label is required"}
		}
		ts, err := baselineMark(label)
		if err != nil {
			return controlResponse{OK: false, Error: fmt.Sprintf("mark: %v", err)}
		}
		// Report the timestamp actually recorded, so the operator can correlate
		// it with their own notes rather than guessing when the mark landed.
		return controlResponse{OK: true, Value: ts.UTC().Format(time.RFC3339)}

	case "ledger":
		// The capacity-decision timeline (~/.urnetwork/autopilot.jsonl): the
		// newest Limit entries (default 20, at most 200) as a JSON array in Value.
		n := req.Limit
		if n <= 0 {
			n = 20
		}
		if n > 200 {
			n = 200
		}
		dir, err := oomCapDir()
		if err != nil {
			return controlResponse{OK: false, Error: fmt.Sprintf("ledger: %v", err)}
		}
		entries, err := ledgerTail(filepath.Join(dir, ledgerFileName), n)
		if err != nil {
			return controlResponse{OK: false, Error: fmt.Sprintf("ledger: %v", err)}
		}
		if entries == nil {
			entries = []ledgerEntry{}
		}
		b, err := json.Marshal(entries)
		if err != nil {
			return controlResponse{OK: false, Error: fmt.Sprintf("ledger: %v", err)}
		}
		return controlResponse{OK: true, Value: string(b)}

	case "diag":
		// Writes a profile bundle to <state dir>/diag/ from inside this process.
		// No listener is opened; this socket is the only way in. The reply is
		// held until the capture ends: about a second for the light default,
		// or the CPU window for a deep capture (Profile set).
		dir, err := oomCapDir()
		if err != nil {
			return controlResponse{OK: false, Error: fmt.Sprintf("diag: cannot find the state directory: %v", err)}
		}
		res, err := diagRunner(dir, req.Profile)
		if err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		b, err := json.Marshal(res)
		if err != nil {
			return controlResponse{OK: false, Error: fmt.Sprintf("diag: %v", err)}
		}
		return controlResponse{OK: true, Value: string(b)}

	case "trim_preview":
		// Value is the target count. Computed here, in the provider, because
		// only this process knows which proxies are running.
		n, err := strconv.Atoi(strings.TrimSpace(req.Value))
		if err != nil || n <= 0 {
			return controlResponse{OK: false, Error: fmt.Sprintf("trim_preview: invalid count %q (want a positive number)", req.Value)}
		}
		text, err := livePreviewText(n)
		if err != nil {
			return controlResponse{OK: false, Error: fmt.Sprintf("trim_preview: %v", err)}
		}
		return controlResponse{OK: true, Value: text}

	case "get":
		if req.Key == "" {
			return controlResponse{OK: false, Error: "key is required"}
		}
		// A tool must not read a preflight snapshot or a tentative off
		// that a failed persist will roll back.
		if req.Key == connectionRegionKey {
			state.beginMutation()
			defer state.endMutation()
			if state.handoff {
				return controlResponse{Error: "takeover in progress"}
			}
			state.txMu.Lock()
			defer state.txMu.Unlock()
		}
		value, found := state.get(req.Key)
		if !controlKeys[req.Key] {
			return controlResponse{OK: false, Error: fmt.Sprintf("unknown control key %q", req.Key)}
		}
		return controlResponse{OK: true, Value: value, Found: found}

	case "set":
		if req.Key == "" {
			return controlResponse{OK: false, Error: "key is required"}
		}
		if !controlKeys[req.Key] {
			tlog("❌ [control] set %s=%s rejected: unknown control key\n", req.Key, req.Value)
			return controlResponse{OK: false, Error: fmt.Sprintf("unknown control key %q", req.Key)}
		}
		// Validate before touching state — reject bad values at the
		// socket so the operator sees the error immediately, rather
		// than persisting garbage that breaks on next restart.
		if err := validateControlValue(req.Key, req.Value); err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		// tls_hello is stored as on|off whatever the spelling (chrome is on, go is
		// off), so the state file and older readers see one vocabulary.
		if req.Key == "tls_hello" {
			req.Value, _ = canonicalTlsHelloValue(req.Value)
		}
		if req.Key == "platform_auth" {
			req.Value, _ = canonicalPlatformAuthValue(req.Value)
		}
		// Canonicalize profile aliases — v4/v8 pass validation but must
		// be stored as turbo-v4/turbo-v8 so startup code understands them.
		if req.Key == "profile" {
			switch strings.ToLower(req.Value) {
			case "v4":
				req.Value = "turbo-v4"
			case "v8":
				req.Value = "turbo-v8"
			}
		}
		// Persist-then-commit would be safer in the abstract, but persist()
		// needs the full snapshot including this change, so: apply, try to
		// persist, and roll back the in-memory change if persisting fails —
		// keeping memory and disk from disagreeing about what's "set". Hold
		// txMu across the whole get-old -> set -> persist -> rollback unit so
		// concurrent connections can't interleave (see controlState.txMu).
		// beginMutation also keeps this out of a listen-time merge, which
		// would otherwise overwrite this acknowledged write with an older
		// queued op.
		state.beginMutation()
		defer state.endMutation()
		if state.handoff {
			return controlResponse{Error: "takeover in progress, retry on the new provider"}
		}
		// Drain the queued backlog under the queue lock before this write, and
		// keep the lock through the persist: a queued value is then always
		// older than the value this command acknowledges. The drain's live
		// effects run in plan order, outside txMu, and before this command's
		// own, so a drained value can never take effect over the newer one.
		drain, err := state.beginQueueDrain(map[string]bool{req.Key: true})
		if err != nil {
			tlog("❌ [control] set %s=%s refused: %s\n", req.Key, controlLogValue(req.Key, req.Value), err)
			drain.refuse(state)
			return controlResponse{OK: false, Error: err.Error()}
		}
		defer drain.finish()
		applyMergedOverrideEffects(state, drain.Effects)
		state.txMu.Lock()
		supersededBefore := state.supersededSnapshot()
		drain.supersede(state, req.Key)
		restartCarrier := false
		persistFailed := false
		defer func() {
			state.txMu.Unlock()
			if restartCarrier {
				var err error
				if persistFailed {
					err = globalExtenderManager.restartCarriersIfChanged()
				} else {
					err = globalExtenderManager.RestartCarriers()
				}
				if err != nil {
					tlog("⚠️ [control] carrier live apply failed: %s\n", err)
					if !persistFailed {
						response = controlResponse{OK: false, Error: "persisted, but failed to apply carrier settings live: " + err.Error()}
					} else {
						response.Error += "; failed to restore carrier settings live: " + err.Error()
					}
				}
			}
		}()
		oldValue, oldMeta, hadOld := state.getWithMeta(req.Key)
		if err := state.set(req.Key, req.Value); err != nil {
			tlog("❌ [control] set %s=%s rejected: %s\n", req.Key, controlLogValue(req.Key, req.Value), err)
			return controlResponse{OK: false, Error: err.Error()}
		}
		if isExtenderCarrierKey(req.Key) {
			restartCarrier = carrierChangeOnSet(req.Key, req.Value, oldValue, hadOld)
		}
		if err := state.persist(); err != nil {
			persistFailed = true
			// The supersession records must not outlive a value nobody wrote:
			// a later persist would drop the queued op with no replacement.
			// The fresh queue rewrite is undone for the same reason: the
			// queued value it removed is still the operator's newest.
			state.restoreSuperseded(supersededBefore)
			restoreErr := drain.restoreFreshQueue()
			// Restore both value and meta to preserve provenance.
			state.mu.Lock()
			if hadOld {
				state.values[req.Key] = oldValue
				state.meta[req.Key] = oldMeta
			} else {
				delete(state.values, req.Key)
				delete(state.meta, req.Key)
			}
			state.mu.Unlock()
			tlog("❌ [control] set %s=%s failed to persist, rolled back: %s\n", req.Key, controlLogValue(req.Key, req.Value), err)
			return controlResponse{OK: false, Error: "set applied in memory but failed to persist: " + err.Error() + restoreFailureNote(restoreErr)}
		}
		// The write is durable, so the queue lock has done its job. Release it
		// before the live apply and the carrier restart: a role restart listens
		// on tcp and udp and can take seconds, and a second mutation would wait
		// on the queue lock for that whole time. The ordering the lock
		// protects, that this value is newer than every queued one, is already
		// on disk.
		drain.finish()
		// Only a key classified live may take effect in this process. A
		// restart-required key must not be half-applied here: the response
		// below tells the operator the change waits for a restart, so an
		// immediate effect for it would contradict that and, for smart_dialer,
		// flip selection onto a measurement stream no probe loop is feeding.
		if liveEffectKeys[req.Key] {
			if err := applyLiveSideEffect(req.Key, req.Value); err != nil && !extenderDiscoverySavedForStart(req.Key, req.Value, err) {
				// Persisted fine — it'll take effect on the next restart — but
				// the immediate, no-restart-needed part of it failed. Surface
				// that distinction rather than claiming full success.
				tlog("⚠️ [control] set %s=%s (was %s) persisted but live apply failed, takes effect on restart: %s\n",
					req.Key, controlLogValue(req.Key, req.Value), formerValue(controlLogValue(req.Key, oldValue), hadOld), err)
				return controlResponse{OK: false, Error: "persisted, but failed to apply live: " + err.Error()}
			}
		}
		// The operator's confirmation that the setting actually reached the
		// running provider: without this, `urnet-tools set` succeeding is
		// only visible in the CLI, and nothing in the provider's own log
		// shows the change was registered.
		tlog("⚙️ [control] set %s=%s (was %s)\n", req.Key, controlLogValue(req.Key, req.Value), formerValue(controlLogValue(req.Key, oldValue), hadOld))
		// Record audit entry
		recordAndPersist(CommandAudit{
			Timestamp: time.Now(),
			Cmd:       req.Cmd,
			Key:       req.Key,
			Value:     controlLogValue(req.Key, req.Value),
			OK:        true,
		})
		return controlResponse{OK: true, NeedsRestart: needsRestart(req.Key)}

	case "clear":
		if req.Key == "" {
			return controlResponse{OK: false, Error: "key is required"}
		}
		state.beginMutation()
		defer state.endMutation()
		if state.handoff {
			return controlResponse{Error: "takeover in progress, retry on the new provider"}
		}
		// Same drain as "set": the queued backlog lands under this lock before
		// the clear, so a queued value cannot be replayed over it on the next
		// start.
		drain, err := state.beginQueueDrain(map[string]bool{req.Key: true})
		if err != nil {
			tlog("❌ [control] clear %s refused: %s\n", req.Key, err)
			drain.refuse(state)
			return controlResponse{OK: false, Error: err.Error()}
		}
		defer drain.finish()
		applyMergedOverrideEffects(state, drain.Effects)
		state.txMu.Lock()
		supersededBefore := state.supersededSnapshot()
		drain.supersede(state, req.Key)
		restartCarrier := false
		persistFailed := false
		defer func() {
			state.txMu.Unlock()
			if restartCarrier {
				var err error
				if persistFailed {
					err = globalExtenderManager.restartCarriersIfChanged()
				} else {
					err = globalExtenderManager.RestartCarriers()
				}
				if err != nil {
					tlog("⚠️ [control] carrier live apply failed: %s\n", err)
					if !persistFailed {
						response = controlResponse{OK: false, Error: "persisted, but failed to apply carrier settings live: " + err.Error()}
					} else {
						response.Error += "; failed to restore carrier settings live: " + err.Error()
					}
				}
			}
		}()
		oldValue, oldMeta, hadOld := state.getWithMeta(req.Key)
		if err := state.clear(req.Key); err != nil {
			tlog("❌ [control] clear %s rejected: %s\n", req.Key, err)
			return controlResponse{OK: false, Error: err.Error()}
		}
		if isExtenderCarrierKey(req.Key) {
			restartCarrier = carrierChangeOnClear(req.Key, oldValue, hadOld)
		}
		if err := state.persist(); err != nil {
			persistFailed = true
			state.restoreSuperseded(supersededBefore)
			restoreErr := drain.restoreFreshQueue()
			// Restore both value and meta to preserve provenance.
			if hadOld {
				state.mu.Lock()
				state.values[req.Key] = oldValue
				state.meta[req.Key] = oldMeta
				state.mu.Unlock()
			}
			tlog("❌ [control] clear %s failed to persist, rolled back: %s\n", req.Key, err)
			return controlResponse{OK: false, Error: "clear applied in memory but failed to persist: " + err.Error() + restoreFailureNote(restoreErr)}
		}
		// Same as "set": the write is durable, so release the queue lock before
		// the live default apply or the carrier restart can hold it for
		// seconds.
		drain.finish()
		// For live-applied keys, reapply the runtime default immediately
		// instead of requiring a restart. For non-live keys, the cleared
		// value takes effect on next restart.
		liveCleared := liveEffectKeys[req.Key]
		if liveCleared {
			if err := applyLiveDefault(req.Key, state); err != nil && !extenderDiscoverySavedForStart(req.Key, liveDefaults[req.Key], err) {
				tlog("⚠️ [control] clear %s persisted but live default apply failed: %s\n", req.Key, err)
				// The key is cleared but the running process did not adopt
				// the default, so the persisted state and the live process
				// disagree. Reporting OK here made callers that check OK
				// print success for a half-applied change.
				return controlResponse{OK: false, NeedsRestart: true, Error: "cleared, but failed to reapply live default: " + err.Error()}
			}
		}
		tlog("⚙️ [control] cleared %s (was %s)\n", req.Key, formerValue(controlLogValue(req.Key, oldValue), hadOld))
		// Record audit entry
		recordAndPersist(CommandAudit{
			Timestamp: time.Now(),
			Cmd:       req.Cmd,
			Key:       req.Key,
			Value:     controlLogValue(req.Key, oldValue),
			OK:        true,
		})
		return controlResponse{OK: true, NeedsRestart: !liveCleared}

	case "status":
		raw := state.statusSnapshot()
		settings := make(map[string]settingInfo, len(raw))
		for k, v := range raw {
			si := settingInfo{Value: v.Value, Source: string(v.Meta.Source)}
			if !v.Meta.SetAt.IsZero() {
				si.SetAt = &v.Meta.SetAt
			}
			settings[k] = si
		}
		snap := proxyAuditStatusSnapshot()
		return controlResponse{OK: true, IdentityRecovery: identityRecoveryStatus(), Settings: settings, StartupValues: startupValues(), MetricsAddrs: metricsServedAddrs(), ProxyAudit: snap, Audit: snap}

	case "audit":
		switch req.Action {
		case "status", "":
			snap := proxyAuditStatusSnapshot()
			return controlResponse{OK: true, ProxyAudit: snap, Audit: snap}

		case "on", "off":
			val := "off"
			if req.Action == "on" {
				val = "on"
			}
			// Same persist-then-commit transaction as "set": apply, persist,
			// roll back memory on failure so disk and memory never disagree
			// about whether audit is on. The in-memory override alone made
			// `proxy audit on` revert to observe mode on every restart, and
			// the mutation mark holds it against a listen-time merge.
			state.beginMutation()
			defer state.endMutation()
			if state.handoff {
				return controlResponse{Error: "takeover in progress, retry on the new provider"}
			}
			// Same drain as "set": the audit switch is a mutation, and a queued
			// value it does not drain would be replayed over it on the next
			// start.
			drain, err := state.beginQueueDrain(map[string]bool{"proxy_audit": true})
			if err != nil {
				tlog("❌ [control] audit %s refused: %s\n", req.Action, err)
				drain.refuse(state)
				return controlResponse{OK: false, Error: err.Error()}
			}
			defer drain.finish()
			applyMergedOverrideEffects(state, drain.Effects)
			state.txMu.Lock()
			defer state.txMu.Unlock()
			supersededBefore := state.supersededSnapshot()
			drain.supersede(state, "proxy_audit")
			oldValue, oldMeta, hadOld := state.getWithMeta("proxy_audit")
			if err := state.set("proxy_audit", val); err != nil {
				tlog("❌ [control] audit %s rejected: %s\n", req.Action, err)
				return controlResponse{OK: false, Error: err.Error()}
			}
			if err := state.persist(); err != nil {
				state.restoreSuperseded(supersededBefore)
				restoreErr := drain.restoreFreshQueue()
				state.mu.Lock()
				if hadOld {
					state.values["proxy_audit"] = oldValue
					state.meta["proxy_audit"] = oldMeta
				} else {
					delete(state.values, "proxy_audit")
					delete(state.meta, "proxy_audit")
				}
				state.mu.Unlock()
				tlog("❌ [control] audit %s failed to persist, rolled back: %s\n", req.Action, err)
				return controlResponse{OK: false, Error: "audit applied in memory but failed to persist: " + err.Error() + restoreFailureNote(restoreErr)}
			}
			// The audit switch is durable, so the queue lock can go before the
			// live apply starts or stops the auditor.
			drain.finish()
			if err := applyLiveSideEffect("proxy_audit", val); err != nil {
				tlog("⚠️ [control] audit %s persisted but live apply failed: %s\n", req.Action, err)
				return controlResponse{OK: false, Error: "persisted, but failed to apply live: " + err.Error()}
			}
			tlog("✓ [proxy][audit] proxy audit %s via control socket (was %s)\n", req.Action, formerValue(oldValue, hadOld))
			recordAndPersist(CommandAudit{
				Timestamp: time.Now(),
				Cmd:       "audit",
				Key:       "proxy_audit",
				Value:     val,
				OK:        true,
			})
			return controlResponse{OK: true, Value: val}

		case "release":
			a := currentProxyAuditor.Load()
			if a == nil {
				return controlResponse{OK: false, Error: "proxy auditor not active"}
			}
			// Serialize with the ticker: release mutates the same park and
			// backoff state a running tick is reading and rewriting.
			a.mu.Lock()
			if req.Address == "" {
				a.mu.Unlock()
				return controlResponse{OK: false, Error: "proxy audit release requires an address or --all"}
			}
			if req.Address == "--all" {
				released := a.st.releaseAll()
				for _, addr := range released {
					a.releaseBackoff(addr)
				}
				a.publish(a.env.now(), a.env.act(), proxyAuditResult{})
				a.mu.Unlock()
				tlog("✓ [proxy][audit] released all %d parked proxies via control socket\n", len(released))
				return controlResponse{OK: true, Value: fmt.Sprintf("released %d proxies", len(released))}
			}
			known := a.st.parkedAddrs()
			if globalProxyFailureHistory != nil {
				known = append(known, globalProxyFailureHistory.Keys()...)
			}
			keys := resolveAuditReleaseKeys(req.Address, known)
			wasParked := false
			for _, key := range keys {
				if a.st.isParked(key) {
					wasParked = true
					a.st.release(key)
				}
				a.releaseBackoff(key)
				if globalProxyFailureHistory != nil {
					globalProxyFailureHistory.Reset(key)
				}
			}
			a.publish(a.env.now(), a.env.act(), proxyAuditResult{})
			a.mu.Unlock()
			// Name what was released by address (never the raw identity key, whose
			// \x1f separator must not reach a log line); several accounts at one
			// gateway are reported as a count.
			label := proxyKeyDisplay(keys[0])
			if len(keys) > 1 {
				label = fmt.Sprintf("%s (%d accounts)", redactedProxyAddress(req.Address), len(keys))
			}
			if wasParked {
				tlog("✓ [proxy][audit] released parked proxy %s via control socket\n", label)
				return controlResponse{OK: true, Value: fmt.Sprintf("released proxy %s", label)}
			}
			tlog("✓ [proxy][audit] cleared backoff for proxy %s via control socket (was not parked)\n", label)
			return controlResponse{OK: true, Value: fmt.Sprintf("cleared backoff for proxy %s", label)}

		default:
			return controlResponse{OK: false, Error: fmt.Sprintf("unknown audit action %q (status|on|off|release)", req.Action)}
		}

	case "history":
		if globalAuditRing == nil {
			return controlResponse{OK: false, Error: "audit ring not initialized"}
		}
		limit := req.Limit
		if limit <= 0 {
			limit = 50
		}
		if limit > 100 {
			limit = 100
		}
		entries, nextCursor := globalAuditRing.Entries(limit, req.Cursor)
		return controlResponse{OK: true, Entries: entries, NextCursor: nextCursor}

	case "proxy_scan":
		started, reason := startProxyScanFromControl(state)
		entry := CommandAudit{
			Timestamp: time.Now(),
			Cmd:       "proxy_scan",
			Source:    "control-socket",
			OK:        started,
		}
		if started {
			entry.Value = reason
		} else {
			entry.Error = reason
		}
		recordAndPersist(entry)
		if !started {
			return controlResponse{OK: false, Error: reason}
		}
		return controlResponse{OK: true, Value: reason}

	case "extender_secrets_reload":
		// Re-read the operator's shared-secret files and restart the role
		// when the set changed. `urnet-tools extender secrets` and
		// `urnet-tools extender private` send this after a file change.
		if err := globalExtenderManager.ReloadSecrets(); err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		return controlResponse{OK: true}

	case "extender_private_reload":
		if err := globalPrivateExtenders.Reload(); err != nil {
			return controlResponse{OK: false, Error: err.Error()}
		}
		return controlResponse{OK: true}

	case "shutdown":
		// Record the operator's remote stop in the audit ring.
		recordAndPersist(CommandAudit{
			Timestamp: time.Now(),
			Cmd:       "shutdown",
			Source:    "control-socket",
			OK:        true,
		})
		// Trigger the same graceful shutdown path as SIGTERM: cancel
		// the main context so all goroutines drain, then the deferred
		// flushRetentionEvents / cleanupControlSocket run.
		if state.shutdownFn == nil {
			return controlResponse{OK: false, Error: "shutdown not available (no shutdown function configured)"}
		}
		tlog("🛑 [control] shutdown requested via control socket\n")
		// The connection will close when the response is written; the
		// cancel runs asynchronously so the client gets its ACK first.
		// Small delay ensures the HTTP/JSON response is flushed over
		// the socket before os.Exit(0) terminates the process.
		go func() {
			time.Sleep(50 * time.Millisecond)
			state.shutdownFn()
			// Once the lifetime context is canceled, drain a scan started
			// over this socket so its state writes land before exit.
			if lifetime := state.lifetimeContext(); lifetime != nil && lifetime.Err() != nil {
				globalProxyScanRunner.stopAndWait()
			}
		}()
		return controlResponse{OK: true, Value: "shutting down"}

	case "hotswap":
		hotSwap := getHotSwapTrigger()
		if hotSwap == nil {
			return controlResponse{OK: false, Error: "hotswap trigger not available"}
		}
		go func() {
			if err := hotSwap(); err != nil {
				tlog("[hotswap] background handoff failed: %v\n", err)
			}
		}()
		resp := controlResponse{OK: true}
		resp.Value = "hotswap triggered"
		return resp

	default:
		return controlResponse{OK: false, Error: fmt.Sprintf("unknown command %q", req.Cmd)}
	}
}

// diagRunner is the capture the "diag" command runs; a variable so a test can
// stand in a slow one without waiting out a real 30 second CPU window. The
// bool is the deep capture ask (Profile on the control request).
var diagRunner = handleDiagRequestMode

// dialControlSocket is a small client helper for urnet-tools (PR 3) and for
// tests here: send one request, read one response, close the connection.
// errNoProvider distinguishes "provider isn't running" (caller should fall
// back to the pending-queue file) from an actual protocol/application error.
var errNoProvider = errors.New("no provider listening on control socket")

func dialControlSocket(req controlRequest) (controlResponse, error) {
	return dialControlSocketTimeout(req, 0)
}

// dialControlSocketTimeout is dialControlSocket with the whole exchange bounded
// by timeout. Zero means no bound.
func dialControlSocketTimeout(req controlRequest, timeout time.Duration) (controlResponse, error) {
	path, err := controlSocketPath()
	if err != nil {
		return controlResponse{}, err
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
			return controlResponse{}, errNoProvider
		}
		return controlResponse{}, err
	}
	defer conn.Close()
	if timeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return controlResponse{}, err
	}
	var resp controlResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return controlResponse{}, err
	}
	return resp, nil
}

// applyLiveSideEffect runs the immediate, no-restart-needed part of a
// socket `set`, for the handful of keys where the underlying knob is a Go
// runtime setting safely changeable at any time via runtime/debug. Every
// other key has no live side effect here: the persisted value alone is
// enough, because the resolve*/*Enabled function that consumes it re-reads
// controlState on its own next call (see auth_rate_limiter.go, proxy_url_source.go). Not called on `clear` — there
// is no well-defined "revert to" value to apply live, so clearing one of
// these two keys only affects the NEXT restart's baseline, same as before
// this feature existed.
// controlApplyLog reports what a live side effect actually put into the
// runtime. It is separate from the "set"/"cleared" transition lines, which
// say what changed but not what the process now holds: an operator whose
// node wedged after a clear had nothing tying the symptom to the setting.
var controlApplyLog = func(format string, args ...any) { tlog(format, args...) }

// A var rather than a func so the listen-time queue apply can be proven to run
// exactly what a socket set runs, with the value it stored.
var applyLiveSideEffect = func(key, value string) error {
	switch key {
	case "p2p_source_binding":
		return connect.SetP2PSourceBinding(value)
	case "send_window_growth":
		connect.SetSendWindowGrowth(strings.EqualFold(value, "on"))
	case "send_window_peer_limit":
		connect.SetSendWindowPeerLimit(strings.EqualFold(value, "on"))
	case "p2p_forged_source_drop":
		connect.SetP2PForgedSourceDrop(strings.EqualFold(value, "on"))
	case "gomemlimit":
		limit, err := connect.ParseByteCount(value)
		if err != nil {
			return fmt.Errorf("gomemlimit: %w", err)
		}
		// Zero is not "unlimited" to the Go runtime, it is a zero-byte soft
		// limit: every allocation then reads as over budget and the runtime
		// GCs continuously, pegging the CPU until the process is killed.
		// math.MaxInt64 is the value that means unlimited, and it is what
		// clearing the key must restore. Applied to any non-positive value,
		// not just the default, so an operator who sets it to 0 by hand does
		// not wedge the node either.
		if limit <= 0 {
			limit = math.MaxInt64
		}
		debug.SetMemoryLimit(limit)
		if limit == math.MaxInt64 {
			controlApplyLog("⚙️ [control] applied gomemlimit=unlimited (no soft memory limit)\n")
		} else {
			controlApplyLog("⚙️ [control] applied gomemlimit=%s\n", value)
		}
	case "gogc":
		// Only "disabled" turns collection off. "off" is the clear value
		// for every tuning key, so a set that arrives carrying it (a raw
		// socket client, or any casing the CLI does not rewrite to a clear)
		// restores the runtime default instead of an unbounded heap.
		if strings.EqualFold(value, "disabled") {
			debug.SetGCPercent(-1)
			controlApplyLog("⚙️ [control] applied gogc=disabled (garbage collection off; heap grows unbounded)\n")
		} else if strings.EqualFold(value, "off") {
			debug.SetGCPercent(100)
			controlApplyLog("⚙️ [control] applied gogc=100 (off restores the default)\n")
		} else {
			percent, err := strconv.Atoi(value)
			if err != nil {
				return fmt.Errorf("gogc: %w", err)
			}
			if percent < 0 {
				return fmt.Errorf("gogc: must be a non-negative percentage (got %d)", percent)
			}
			debug.SetGCPercent(percent)
		}
	case "extender_discovery":
		extenderDiscoveryApplyMu.Lock()
		defer extenderDiscoveryApplyMu.Unlock()
		return applyExtenderDiscoveryMode(value)
	case "proxy_audit":
		enabled := strings.EqualFold(value, "on")
		setProxyAuditOverride(enabled)
		if enabled {
			tlog("✓ [proxy][audit] proxy audit enabled via control socket\n")
		} else {
			tlog("✓ [proxy][audit] proxy audit disabled via control socket\n")
		}
		if a := currentProxyAuditor.Load(); a != nil {
			spawnRunOnce(a)
		}
		return nil
	case "oom_cap":
		// Read on every reload by effectiveTrimCap, so this is live; log an
		// acknowledgement so the operator sees the command was received. The
		// value just persisted may not be what actually governs: the
		// mode combines the URNETWORK_OOM_CAP env var with the persisted control
		// value ("off" from either source wins, then "on" from either source
		// beats "shadow"; see oomCapMode), so a control-socket "shadow" on a box
		// with the env var set to "on" can silently keep enforcing. Log the
		// EFFECTIVE mode, and call out the mismatch when the requested value did
		// not actually take.
		requested := strings.ToLower(value)
		// Use the value this op landed under, not the live state: a queue is
		// merged whole before its effects run, so the state already holds the
		// last op and an earlier off would read the later on as its own mode.
		effectiveMode := oomCapModeWithValue(value)
		effective := oomCapModeName(effectiveMode)
		if effective == requested {
			importantLogf("✓ [oomcap] mode set to %s via control socket (the automatic cap applies on the next reload)\n", requested)
		} else {
			importantLogf("✓ [oomcap] mode set to %s via control socket, but URNETWORK_OOM_CAP env overrides it: effective mode is %s (the automatic cap applies on the next reload)\n", requested, effective)
		}
		// Say what the new mode MEANS for this pool, not just that the value
		// landed. A mode switch that silently starts shedding a third of the
		// pool reads as a mystery a day later; this names the cap in force and
		// how many running proxies it would drop right now, so the operator can
		// see the consequence before it happens.
		if effective == oomCapModeName(oomCapOff) {
			// "off" has to forget the standing cap, not just stop enforcing it,
			// or the next "on" resumes a cap set days ago (see oomCapResetOnOff).
			for _, line := range oomCapResetOnOff() {
				importantLogf("%s\n", line)
			}
		} else if effectiveMode == oomCapOn {
			if cap, source, err := effectiveTrimCapSourceFor(effectiveMode); err == nil && (source == trimCapOOM || source == trimCapThrash) {
				running := runningProxyCountForPressure()
				shed := max(0, running-cap)
				importantLogf("[oomcap] mode on: automatic cap %d (%s) would shed about %d of %d running proxies on the next reload if this mode is still in force\n",
					cap, source, shed, running)
			} else if autoCap, autoSource := automaticTrimCapSourceFor(effectiveMode); autoCap > 0 {
				// An operator cap tighter than the automatic one masks it in
				// the effective source, but the automatic cap still stands;
				// claiming none is standing here would be false.
				importantLogf("[oomcap] mode on: automatic cap %d (%s) is standing, but the operator trim cap is the effective limit\n", autoCap, autoSource)
			} else {
				importantLogf("[oomcap] mode on: no automatic cap is standing, so the pool is not trimmed by it until an OOM kill sets one\n")
			}
		}
		// The kill switch must act NOW: with no poke, a quiescent node could
		// keep enforcing a stale cap until some other event triggers a reload
		// (hours later). Reload drops or admits proxies per the new mode.
		triggerProxyReload()
		return nil
	case "mem_shed":
		triggerProxyReload()
		return nil
	case "metrics":
		return applyMetricsLive(value)
	case "extender":
		return applyExtenderLive(value)
	case "pprof":
		return applyPprofMode(value)
	case "log_level":
		return applyLogLevel(value)
	case "metrics_listen":
		return applyMetricsListenLive()
	case "h3":
		// Revoke displaced proxy carriers immediately. Relaunch identities
		// that need a different set of transports.
		setting, err := parseH3Mode(value)
		if err != nil {
			return err
		}
		previous, relaunch := applyH3Mode(setting)
		tlog("⚙️ [control] applied h3=%s (was %s)\n", setting, previous)
		if relaunch {
			go connect.HandleError(restartDirectIdentity)
		}
		if previous != setting {
			go connect.HandleError(func() { relaunchH3ProxiesNow(setting) })
		}
	case "h3_datagram":
		// The offer is made when H3 dials, so a change closes the live H3
		// connection and it reconnects with the new setting. It does nothing
		// while h3 itself is off. See connect.SetH3DatagramsEnabled.
		enabled := strings.EqualFold(value, "on")
		previous := connect.SetH3DatagramsEnabled(enabled)
		tlog("⚙️ [control] applied h3_datagram=%s (was %s)\n", value, onOff(previous))
	case "dns_servers":
		return applyDnsServers(value)
	case "connection_region":
		applyConnectionRegion(value)
	case "connection_recovery":
		applyConnectionRecovery(value)
	case "dns_backup":
		enabled := dnsBackupEnabledValue(value)
		previous := connect.SetDohBackupEnabled(enabled)
		tlog("⚙️ [control] applied dns_backup=%s (was %s)\n", onOff(enabled), onOff(previous))
	case "tls_hello":
		// The hello is chosen when a connection is dialed (see
		// connect.SetTlsClientHelloChrome), so a change applies to every new
		// connection and touches nothing that is already open: an open session
		// keeps the handshake it made and follows the switch when it next
		// dials.
		chrome := strings.EqualFold(value, "on")
		previous := connect.SetTlsClientHelloChrome(chrome)
		// say what the switch changes, not only that it changed
		consequence := "use Go's hello"
		if chrome {
			consequence = "present the Chrome hello"
		}
		tlog("⚙️ [control] applied tls_hello=%s (was %s) — new connections %s; open ones keep theirs\n", onOff(chrome), onOff(previous), consequence)
	case "platform_auth":
		// read at each dial, so open connections keep going until they dial
		// again; on also makes those that did not pass the check dial again
		canonical, ok := canonicalPlatformAuthValue(value)
		if !ok {
			canonical = resolvePlatformAuth(nil)
		}
		if check := globalPlatformAuth.Load(); check != nil {
			check.setValue(canonical)
			consequence := "new connections; open ones keep going until they reconnect"
			if canonical == platformAuthOn {
				consequence = "connections that did not pass the check are closed and dialed again, and refused while they fail it; claim daemons read the setting at start, so restart claim daemons"
			}
			tlog("⚙️ [control] applied platform_auth=%s (%s)\n", canonical, consequence)
		}
	case "ip_version":
		return applyIpVersion(value)
	case "proxy_target_family":
		// Read inside every proxied dial (see connect/proxy_target_family.go), so
		// the next dial follows it. Nothing is relaunched and no open session is
		// touched, which keeps flipping it back a complete rollback.
		return applyProxyTargetFamily(value)
	case "h1_plus":
		// Read at each dial: new connections try (on) or skip (off) the H1+
		// upgrade; live connections keep their carrier until they reconnect.
		enabled := strings.EqualFold(value, "on")
		connect.SetH1PlusDisabled(!enabled)
		tlog("⚙️ [control] applied h1_plus=%s (takes effect on the next connect)\n", onOff(enabled))
	case "proxy_ipv6_probe":
		enabled := strings.EqualFold(value, "on")
		tlog("⚙️ [control] applied proxy_ipv6_probe=%s\n", onOff(enabled))
	case "h3_datagram_send":
		// Read per message, so this takes effect at once with no reconnect. It
		// only matters on an H3 connection where the server accepted DATAGRAM
		// (h3_datagram), and the stream carries everything while it is off.
		// See connect.SetH3DatagramSendEnabled.
		enabled := strings.EqualFold(value, "on")
		previous := connect.SetH3DatagramSendEnabled(enabled)
		tlog("⚙️ [control] applied h3_datagram_send=%s (was %s)\n", value, onOff(previous))
	case "baseline":
		// Sampling is a goroutine that checks the flag each tick, so turning it
		// off takes effect on the next tick and needs no restart and no signal.
		// The file is deliberately left alone: it is the only copy of this
		// box's pre-upgrade behaviour.
		enabled := strings.EqualFold(value, "on")
		was := "off"
		if baselineIsEnabled() {
			was = "on"
		}
		baselineEnabled.Store(enabled)
		tlog("⚙️ [control] applied baseline=%s (was %s); the existing %s is kept\n",
			value, was, baselineFileName)
	}
	return nil
}

// applyMetricsLive starts or stops the Prometheus /metrics listener.
func applyMetricsLive(value string) error {
	enabled := strings.EqualFold(value, "on")
	if enabled && metricsServer == nil {
		// Bind before reporting success: a port that cannot be bound is an
		// error the caller sees, not a log line from a goroutine after the
		// command already returned OK.
		ln, err := listenMetrics(0)
		if err != nil {
			return fmt.Errorf("metrics on: %w", err)
		}
		if ln == nil {
			return fmt.Errorf("metrics on: disabled by URNETWORK_METRICS")
		}
		serveMetrics(ln)
	} else if !enabled && metricsServer != nil {
		if err := stopMetrics(); err != nil {
			return fmt.Errorf("metrics off: %w", err)
		}
		tlog("[metrics] stopped Prometheus /metrics\n")
	}
	return nil
}

// metricsUnregCloser removes the running listener from the HotSwap
// coordinator closers; nil when no listener is registered.
var metricsUnregCloser func()

// metricsListener is the socket metricsServer serves on. stopMetrics closes
// it directly: Shutdown alone does not free the port when it returns if
// Serve has not registered the listener yet, and a HotSwap candidate needs
// the port released by the time the parent has yielded.
var metricsListener net.Listener

// metricsHandoffPending is true while this process is a HotSwap candidate
// that has not taken over yet. The parent holds the metrics port until it
// yields, so a listener started earlier either fails to bind or lands on a
// different port. startMetricsAfterTakeover clears it.
var metricsHandoffPending atomic.Bool

// serveMetrics serves /metrics on ln and registers the listener with the
// HotSwap coordinator closers, so a parent releases the port when it yields
// and the promoted candidate can bind the same address.
func serveMetrics(ln net.Listener) {
	connect.SetExtraMetricsProvider(providerExtraMetrics)
	connect.SetProxySeriesLimitFunc(metricsProxySeriesLimit)
	connect.SetMetricsCacheTTLFunc(metricsCacheTTL)
	connect.SetPersistentErrorFunc(IncrPersistentError)
	server := &http.Server{
		Handler:           withMetricsProbe(connect.PrometheusHandler()),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	metricsServer = server
	metricsListener = ln
	go func() {
		if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			tlog("[metrics] listener failed: %v\n", err)
		}
	}()
	if metricsUnregCloser != nil {
		metricsUnregCloser()
	}
	metricsUnregCloser = RegisterCoordinatorCloser(func() {
		if err := stopMetrics(); err != nil {
			tlog("[metrics] releasing /metrics for hotswap: %v\n", err)
		}
	})
	tlog("[metrics] started Prometheus /metrics on %s\n", ln.Addr())
}

// stopMetrics shuts the /metrics listener down, unregisters its HotSwap
// closer and forgets it. Safe to call when nothing is running.
func stopMetrics() error {
	if metricsUnregCloser != nil {
		metricsUnregCloser()
		metricsUnregCloser = nil
	}
	if metricsServer == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := metricsServer.Shutdown(ctx)
	if metricsListener != nil {
		// Already closed by Shutdown in the common case; closing again just
		// returns net.ErrClosed.
		_ = metricsListener.Close()
		metricsListener = nil
	}
	metricsServer = nil
	return err
}

// startMetricsAfterTakeover starts /metrics in a promoted HotSwap candidate,
// once the parent has yielded. The parent's closers run in no fixed order,
// so its metrics port can still be held for a moment after the control
// socket is released; wait briefly for the same address instead of moving
// to another port.
func startMetricsAfterTakeover(state *controlState) {
	metricsHandoffPending.Store(false)
	if metricsServer != nil {
		return
	}
	enabled := os.Getenv("URNETWORK_METRICS") != "" || metricsEnabledByState(state)
	if !enabled {
		return
	}
	ln, err := listenMetrics(5 * time.Second)
	if err != nil {
		tlog("[metrics] could not bind /metrics after hotswap takeover: %v\n", err)
		return
	}
	if ln != nil {
		serveMetrics(ln)
	}
}

// metricsNetListen is replaceable in tests to observe every bind attempt.
var metricsNetListen = net.Listen

// listenOrWait binds addr, retrying until wait elapses. wait of zero tries
// once.
func listenOrWait(addr string, wait time.Duration) (net.Listener, error) {
	deadline := time.Now().Add(wait)
	for {
		ln, err := metricsNetListen("tcp", addr)
		if err == nil || !time.Now().Before(deadline) {
			return ln, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// applyPersistedRuntimeTuning re-applies gomemlimit, gogc and (when
// URNETWORK_METRICS is unset) metrics from state via
// applyLiveSideEffect. Unlike every other control key, these two have no
// other startup-time consumer (profile/ramlogs are seeded into env vars by
// seedEnvFromControlState/this package's init(), before main() even runs;
// everything else is read live by its own resolve*/*Enabled function on
// each call) — a value that reached state via mergePendingOverrides, or a
// reload, does not take effect until something calls applyLiveSideEffect
// for it. Called once after ordinary startup's mergePendingOverrides, and
// again after a HotSwap candidate's post-takeover reload+merge — the
// parent's own gomemlimit/gogc runtime.debug calls apply only to the
// parent's process, not the newly promoted candidate's.
// hotSwapTrigger is set during provider startup (cmdProvide) to a closure
// that calls runHotSwapParentHandoff with the live ctx/cancel/opts. The
// control socket's "hotswap" command calls this instead of duplicating the
// startup scope. Nil when not set (e.g. tests that don't wire the full
// startup path). Guarded by hotSwapTriggerMu: the promoted candidate's ack
// path can re-arm it after takeover while other goroutines read it.
var (
	hotSwapTriggerMu sync.RWMutex
	hotSwapTrigger   func() error
)

// setHotSwapTrigger stores the hot-swap trigger function, safe for concurrent use.
func setHotSwapTrigger(fn func() error) {
	hotSwapTriggerMu.Lock()
	defer hotSwapTriggerMu.Unlock()
	hotSwapTrigger = fn
}

// getHotSwapTrigger returns the current hot-swap trigger function (nil if unset).
func getHotSwapTrigger() func() error {
	hotSwapTriggerMu.RLock()
	defer hotSwapTriggerMu.RUnlock()
	return hotSwapTrigger
}

// metricsEnabledByState reports whether /metrics should run according to the
// persisted `metrics` setting. It defaults to ON: a node whose operator never
// switched it on went dark (a fleet node had no listener and no one noticed).
// The listener in "auto" mode binds loopback plus the box's Tailscale
// addresses (inside a container, 0.0.0.0 with only published ports reachable)
// and never a public interface, and rendering costs nothing until something
// scrapes it. An explicit `urnet-tools metrics off` is persisted and wins.
func metricsEnabledByState(state *controlState) bool {
	v, ok := state.get("metrics")
	if !ok || strings.TrimSpace(v) == "" {
		return true
	}
	return !strings.EqualFold(strings.TrimSpace(v), "off")
}

// startEnvMetrics applies an explicit environment setting at startup.
func startEnvMetrics(hotSwapCandidate bool) {
	addr := os.Getenv("URNETWORK_METRICS")
	if addr == "" {
		return
	}
	if metricsDisabledByEnv() {
		tlog("[metrics] disabled by URNETWORK_METRICS\n")
		return
	}
	if hotSwapCandidate {
		return
	}
	if metricsServer != nil {
		// A queued clear applied by the listen-time merge starts the listener
		// before this runs. With "auto" a second bind would take the next free
		// port, and serveMetrics would overwrite the ownership pointers, leaving
		// the first listener serving with nothing left to stop it; with an
		// explicit address the bind would just fail. The running listener
		// already uses the address this env asks for, so keep it.
		return
	}
	tlog("[metrics] enabling Prometheus /metrics on %s\n", addr)
	ln, err := listenMetrics(0)
	if err != nil {
		tlog("[metrics] listener failed: %v\n", err)
		return
	}
	if ln != nil {
		serveMetrics(ln)
	}
}

// startDefaultMetrics starts /metrics at provider startup for a node that did
// not choose: URNETWORK_METRICS (startEnvMetrics handles it), a persisted
// `metrics on` (applyPersistedRuntimeTuning) and a persisted `metrics off` all
// take precedence. A HotSwap candidate skips it; startMetricsAfterTakeover binds
// after takeover. A start failure is logged and never stops the provider.
func startDefaultMetrics(state *controlState, hotSwapCandidate bool) {
	if hotSwapCandidate || os.Getenv("URNETWORK_METRICS") != "" || !metricsEnabledByState(state) {
		return
	}
	if err := applyMetricsLive("on"); err != nil {
		tlog("[metrics] default /metrics could not start: %v\n", err)
	}
}

func applyPersistedRuntimeTuning(state *controlState) {
	applyStartupSettings(state, false)
}

// applyStartupSettings is the replay. shared is true in a hot swap candidate,
// which does not own the connection settings yet.
func applyStartupSettings(state *controlState, shared bool) {
	// first, so the settings below log at the chosen level
	if err := applyLiveSideEffect("log_level", resolveLogLevel(state)); err != nil {
		tlog("[control] failed to apply log_level: %s\n", err)
	}
	for _, key := range []string{"p2p_source_binding", "p2p_forged_source_drop", "send_window_growth", "send_window_peer_limit"} {
		value, ok := state.get(key)
		if !ok {
			value = liveDefaults[key]
		}
		if err := applyLiveSideEffect(key, value); err != nil {
			tlog("[control] failed to apply %s: %s\n", key, err)
		}
	}
	if v, ok := state.get("gomemlimit"); ok && v != "" && !strings.EqualFold(v, "off") {
		if err := applyLiveSideEffect("gomemlimit", v); err != nil {
			tlog("[control] failed to apply persisted gomemlimit=%s: %s\n", v, err)
		}
	}
	if v, ok := state.get("gogc"); ok && v != "" && !strings.EqualFold(v, "off") {
		if err := applyLiveSideEffect("gogc", v); err != nil {
			tlog("[control] failed to apply persisted gogc=%s: %s\n", v, err)
		}
	}
	// main.go starts the listener only from URNETWORK_METRICS, so without
	// the env var a persisted "on" had no startup consumer and
	// `set metrics on` did not survive a restart. With the env var set,
	// main.go owns the listener and this stays out of its way.
	if v, ok := state.get("metrics"); ok && strings.EqualFold(v, "on") && os.Getenv("URNETWORK_METRICS") == "" && !metricsHandoffPending.Load() {
		if err := applyMetricsLive("on"); err != nil {
			tlog("[control] failed to apply persisted metrics=on: %s\n", err)
		}
	}
	// h3_datagram / h3_datagram_send have no environment default. They default on
	// everywhere, as upstream offers and sends datagrams by default. An explicit
	// persisted key (off included) still wins.
	res := currentProxyResolution()
	directOnly := datagramDefaultOn(res)
	datagramValue, datagramSet := state.get("h3_datagram")
	if !datagramSet && directOnly {
		datagramValue = "on"
	}
	if err := applyLiveSideEffect("h3_datagram", onOff(strings.EqualFold(datagramValue, "on"))); err != nil {
		tlog("[control] failed to apply h3_datagram: %s\n", err)
	}
	sendValue, sendSet := state.get("h3_datagram_send")
	if !sendSet && directOnly {
		sendValue = "on"
	}
	if err := applyLiveSideEffect("h3_datagram_send", onOff(strings.EqualFold(sendValue, "on"))); err != nil {
		tlog("[control] failed to apply h3_datagram_send: %s\n", err)
	}
	if v, ok := state.get("h1_plus"); ok {
		if err := applyLiveSideEffect("h1_plus", v); err != nil {
			tlog("[control] failed to apply persisted h1_plus=%s: %s\n", v, err)
		}
	}
	if v, ok := state.get("ip_version"); ok {
		if err := applyLiveSideEffect("ip_version", v); err != nil {
			tlog("[control] failed to apply persisted ip_version=%s: %s\n", v, err)
		}
	}
	// Replayed in both directions, including the default: an unset key must put
	// the dial path on v4 explicitly rather than leave it on whatever the
	// environment or a previous run left behind. URNETWORK_PROXY_TARGET_FAMILY is
	// the startup default the key overrides.
	if err := applyLiveSideEffect("proxy_target_family", resolveProxyTargetFamily(state)); err != nil {
		tlog("[control] failed to apply proxy_target_family: %s\n", err)
	}
	// h3 is replayed in BOTH directions, falling back to the startup default
	// when the key was never set: a persisted off must beat the env var and the
	// direct-only default, and an unset key must not leave the gate at its zero
	// value. On a settled direct-only node the default flips h3 ON — one
	// identity means one extra socket for a transport that falls back to H1
	// quietly — so a lean direct box gets H3 without the operator configuring
	// anything. A pooled node keeps the off default.
	if err := applyLiveSideEffect("h3", resolveH3Mode(state, currentProxyResolution()).String()); err != nil {
		tlog("[control] failed to apply h3: %s\n", err)
	}
	// tls_hello is replayed in BOTH directions, falling back to the startup
	// default (URNETWORK_TLS_HELLO) when the key was never set: a persisted off
	// must beat an environment that says on, and an unset key must not leave the
	// gate at whatever a previous run, another caller or the zero value left it
	// at. The hello itself is read per dial (connect.SetTlsClientHelloChrome),
	// so this is enough to make a restart's dials follow the setting.
	if err := applyLiveSideEffect("tls_hello", resolveTlsHelloName(state)); err != nil {
		tlog("[control] failed to apply tls_hello: %s\n", err)
	}
	// platform_auth is replayed in both directions too, from the state or
	// URNETWORK_PLATFORM_AUTH.
	if err := applyLiveSideEffect("platform_auth", resolvePlatformAuth(state)); err != nil {
		tlog("[control] failed to apply platform_auth: %s\n", err)
	}
	// The DNS keys are replayed in both directions, defaults included.
	if err := applyLiveSideEffect("dns_servers", dnsServersValue(state)); err != nil {
		// the parser names no entry: a url may carry a password
		tlog("[control] failed to apply dns_servers: %s\n", err)
	}
	if err := applyLiveSideEffect("dns_backup", dnsBackupValue(state)); err != nil {
		tlog("[control] failed to apply dns_backup: %s\n", err)
	}
	applyConnectionPolicy(state, shared)
	// smart_dialer is restart-required (it is not in liveEffectKeys), so this
	// startup replay is the only thing that hands the persisted value to the
	// dialer. A `set` on a running provider persists and reports needs_restart;
	// the preference it changed takes effect here, on the next start.
	applyPersistedSmartDialer(state)
	// Replay the baseline key in BOTH directions, and apply the DEFAULT when
	// there is no persisted value. Honouring only an explicit "on" would leave a
	// stale off in place across a restart; but doing nothing when the value is
	// absent would leave whatever the flag happened to be. The default has to be
	// applied explicitly, because an empty state carries no entry to replay.
	v, ok := state.get("baseline")
	if !ok {
		v = liveDefaults["baseline"]
	}
	if err := applyLiveSideEffect("baseline", v); err != nil {
		tlog("[control] failed to apply baseline=%s: %s\n", v, err)
	}
	v6ProbeVal := proxyIPv6ProbeReplayValue(state)
	if err := applyLiveSideEffect("proxy_ipv6_probe", v6ProbeVal); err != nil {
		tlog("[control] failed to apply proxy_ipv6_probe=%s: %s\n", v6ProbeVal, err)
	}
}

// proxyIPv6ProbeReplayValue is the value the startup replay applies for
// proxy_ipv6_probe. The sweep reads the setting through proxyIPv6ProbeEnabled
// (persisted value, then the environment, then the default), so the replay uses
// the same answer. A raw env value such as "true" or "1" would log as off
// otherwise, because the side effect recognizes only "on".
func proxyIPv6ProbeReplayValue(state *controlState) string {
	return onOff(proxyIPv6ProbeEnabled(state))
}

// persistedRuntimeTuningActive reports whether the operator has an explicit,
// persisted control-socket value for key ("gomemlimit" or "gogc") — i.e. a
// value other than "" (never set) or "off" (explicitly cleared).
//
// This exists because applyPersistedRuntimeTuning above only runs once at
// startup (and once more after a HotSwap takeover), but provideWithProxy /
// applyTurboSettings / applyEcoSettings run again on EVERY proxy add, and
// each only checked the GOMEMLIMIT/GOGC environment variables before
// overwriting the runtime setting with the profile default — so a persisted
// value applied at startup got silently clobbered back to the turbo/eco
// default the next time a proxy connected.
//
// Precedence for gomemlimit/gogc (highest wins), enforced by checking each
// gate in this order at every site that would otherwise apply a default:
//  1. GOMEMLIMIT/GOGC environment variable — operator-explicit, checked
//     first by every call site already.
//  2. A persisted control-socket value (`urnet-tools set gomemlimit|gogc`)
//     — also operator-explicit; this is what call sites were missing.
//  3. The active profile's default (turbo/eco).
//  4. ensureMemoryLimit's generic RAM-percentage fallback (gomemlimit only;
//     gogc has no generic fallback below the profile default).
func persistedRuntimeTuningActive(key string) bool {
	v, ok := globalControlState.get(key)
	return ok && v != "" && v != "off"
}

// waitForControlSocketRelease blocks until the running provider's control
// socket at ~/.urnetwork/provider.sock is no longer accepting connections — the
// parent has released it — or timeoutMillis elapses, whichever comes first.
// Used by a HotSwap candidate right after it ACKs takeover: the candidate must
// not reload provider_state.json or bind its own socket until the parent has
// stopped listening, otherwise a `set` that lands on the not-yet-closed parent
// socket after the candidate's snapshot is dropped, and removeStaleSocket would
// (correctly) refuse to steal a still-live listener — leaving the promoted
// candidate with no control socket. A false "still listening" (parent between
// CLOSE and unlink) only delays briefly; the caller treats a timeout as
// proceed-anyway (the merge below is best-effort like all control reloads).
func waitForControlSocketRelease(timeout time.Duration) {
	path, err := controlSocketPath()
	if err != nil {
		return
	}
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.Dial("unix", path)
		if err != nil {
			// ENOENT / EINVAL / ECONNREFUSED: not listening anymore, or gone.
			return
		}
		conn.Close()
		if time.Now().After(deadline) {
			tlog("[control] timed out waiting for parent to release control socket after takeover; proceeding anyway\n")
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// restoreFailureNote is the part of a failed mutation's reply that says the
// queued override the mutation had superseded could not be put back. It is empty
// when the restore worked or was not needed.
func restoreFailureNote(err error) string {
	if err == nil {
		return ""
	}
	return ". The queued override could not be restored: " + err.Error()
}
