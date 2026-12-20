package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

const (
	httpProxyConfirmTimeout       = 5 * time.Second
	httpProxyConfirmMaxReadBytes  = 256
	httpProxyConfirmMaxPerRun     = 20
	httpProxyConfirmMaxConcurrent = 3
)

// httpProxyConfirmDialFunc dials a raw TCP connection to a proxy endpoint,
// respecting the provider's source address, IPv4/IPv6, and socket binding rules.
type httpProxyConfirmDialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// httpProxyConfirmTargetHostPort extracts host:port from apiUrl, falling back
// to DefaultApiUrl so the CONNECT probe always targets the provider's API host.
func httpProxyConfirmTargetHostPort(apiUrl string) string {
	for _, raw := range []string{strings.TrimSpace(apiUrl), DefaultApiUrl} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			continue
		}
		if _, _, splitErr := net.SplitHostPort(u.Host); splitErr == nil {
			return u.Host
		}
		port := "443"
		if strings.EqualFold(u.Scheme, "http") {
			port = "80"
		}
		return net.JoinHostPort(u.Host, port)
	}
	return ""
}

// buildHTTPProxyConnectRequest constructs a minimal HTTP/1.1 CONNECT request
// to targetHostPort with optional Basic Proxy-Authorization credentials.
func buildHTTPProxyConnectRequest(targetHostPort string, ps *connect.ProxySettings) []byte {
	var b strings.Builder
	b.WriteString("CONNECT ")
	b.WriteString(targetHostPort)
	b.WriteString(" HTTP/1.1\r\nHost: ")
	b.WriteString(targetHostPort)
	b.WriteString("\r\n")
	if ps != nil && ps.Auth != nil && (ps.Auth.User != "" || ps.Auth.Password != "") {
		token := base64.StdEncoding.EncodeToString([]byte(ps.Auth.User + ":" + ps.Auth.Password))
		b.WriteString("Proxy-Authorization: Basic ")
		b.WriteString(token)
		b.WriteString("\r\n")
	}
	b.WriteString("\r\n")
	return []byte(b.String())
}

// isHTTPProxyConfirmReply reports whether the first bytes of a CONNECT reply
// start with "HTTP/1." (any status code: 200, 400, 403, 407, and so on).
func isHTTPProxyConfirmReply(reply []byte) bool {
	return bytes.HasPrefix(reply, []byte("HTTP/1."))
}

// probeHTTPProxyConnect opens one new TCP connection to ps, sends a single
// HTTP CONNECT request for targetHostPort, reads at most 256 bytes, and closes
// the connection at once without sending any further data. It never logs the
// request, the reply body, the credentials, or the proxy address.
func probeHTTPProxyConnect(
	ctx context.Context,
	ps *connect.ProxySettings,
	targetHostPort string,
	timeout time.Duration,
	dialFn httpProxyConfirmDialFunc,
) bool {
	if ps == nil || ps.Address == "" || targetHostPort == "" {
		return false
	}
	if timeout <= 0 {
		timeout = httpProxyConfirmTimeout
	}
	if dialFn == nil {
		d := &net.Dialer{Timeout: timeout}
		dialFn = d.DialContext
	}
	network := ps.Network
	if network == "" {
		network = "tcp"
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	conn, err := dialFn(probeCtx, network, ps.Address)
	if err != nil {
		return false
	}
	defer conn.Close()

	if deadline, ok := probeCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}

	req := buildHTTPProxyConnectRequest(targetHostPort, ps)
	if _, err := conn.Write(req); err != nil {
		return false
	}

	buf := make([]byte, httpProxyConfirmMaxReadBytes)
	n, err := conn.Read(buf)
	// Close immediately before inspecting the reply so a 200 tunnel never
	// stays open or receives any additional bytes.
	_ = conn.Close()
	if n == 0 && err != nil && err != io.EOF {
		return false
	}
	return isHTTPProxyConfirmReply(buf[:n])
}

type httpProxyConfirmJob struct {
	ctx            context.Context
	ps             *connect.ProxySettings
	key            string
	index          int
	safeLabel      string
	targetHostPort string
	dialFn         httpProxyConfirmDialFunc
}

// httpProxyConfirmer runs bounded background HTTP CONNECT confirmations for
// proxies whose SOCKS5 greeting got no reply, an empty close, or a non-SOCKS
// first byte. It enforces:
//   - at most one confirmation per proxy key per run
//   - at most maxPerRun confirmations per run (default 20), picked in list order
//   - at most maxConcurrent confirmations in flight at once (default 3)
//   - bounded total timeout per probe (default 5s)
type httpProxyConfirmer struct {
	mu            sync.Mutex
	maxPerRun     int
	maxConcurrent int
	timeout       time.Duration
	probeFn       func(ctx context.Context, ps *connect.ProxySettings, targetHostPort string, timeout time.Duration, dialFn httpProxyConfirmDialFunc) bool
	onResult      func(job httpProxyConfirmJob, confirmed bool)

	attempted map[string]bool
	started   int
	active    int
	pending   []httpProxyConfirmJob
	wg        sync.WaitGroup
}

func newHTTPProxyConfirmer(onResult func(job httpProxyConfirmJob, confirmed bool)) *httpProxyConfirmer {
	return &httpProxyConfirmer{
		maxPerRun:     httpProxyConfirmMaxPerRun,
		maxConcurrent: httpProxyConfirmMaxConcurrent,
		timeout:       httpProxyConfirmTimeout,
		probeFn:       probeHTTPProxyConnect,
		onResult:      onResult,
		attempted:     make(map[string]bool),
	}
}

// Reset clears the per-run confirmation tracking (used on list reload or tests).
func (c *httpProxyConfirmer) Reset() {
	c.mu.Lock()
	c.attempted = make(map[string]bool)
	c.started = 0
	c.pending = nil
	c.mu.Unlock()
}

// ClearKey forgets the confirmation attempt for a single proxy key so a list
// reload that changes that entry can probe it fresh.
func (c *httpProxyConfirmer) ClearKey(key string) {
	if key == "" {
		return
	}
	c.mu.Lock()
	delete(c.attempted, key)
	c.mu.Unlock()
}

// Schedule queues a proxy for background CONNECT confirmation if it has not
// been attempted yet and the per-run cap has not been reached. It never blocks.
func (c *httpProxyConfirmer) Schedule(
	ctx context.Context,
	ps *connect.ProxySettings,
	apiUrl string,
	dialFn httpProxyConfirmDialFunc,
) bool {
	if ps == nil || ps.Address == "" {
		return false
	}
	key := ps.Key()
	if key == "" {
		return false
	}
	target := httpProxyConfirmTargetHostPort(apiUrl)
	if target == "" {
		return false
	}

	c.mu.Lock()
	if c.attempted[key] {
		c.mu.Unlock()
		return false
	}
	if c.started+len(c.pending) >= c.maxPerRun {
		// If this proxy has an earlier list index than the highest-index
		// queued job, let it take that slot so the first proxies in list order
		// are preferred.
		if len(c.pending) == 0 || ps.Index >= c.pending[len(c.pending)-1].index {
			c.mu.Unlock()
			return false
		}
		evicted := c.pending[len(c.pending)-1]
		delete(c.attempted, evicted.key)
		c.pending = c.pending[:len(c.pending)-1]
	}

	c.attempted[key] = true
	job := httpProxyConfirmJob{
		ctx:            ctx,
		ps:             ps,
		key:            key,
		index:          ps.Index,
		safeLabel:      redactedProxyAddress(ps.Address),
		targetHostPort: target,
		dialFn:         dialFn,
	}
	c.pending = append(c.pending, job)
	sort.Slice(c.pending, func(i, j int) bool {
		return c.pending[i].index < c.pending[j].index
	})
	c.dispatchLocked()
	c.mu.Unlock()
	return true
}

func (c *httpProxyConfirmer) dispatchLocked() {
	for c.active < c.maxConcurrent && len(c.pending) > 0 && c.started < c.maxPerRun {
		job := c.pending[0]
		c.pending = c.pending[1:]
		c.active++
		c.started++
		c.wg.Add(1)
		go c.runJob(job)
	}
}

func (c *httpProxyConfirmer) runJob(job httpProxyConfirmJob) {
	defer c.wg.Done()
	confirmed := false
	if job.ctx == nil || job.ctx.Err() == nil {
		ctx := job.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		confirmed = c.probeFn(ctx, job.ps, job.targetHostPort, c.timeout, job.dialFn)
	}
	if c.onResult != nil {
		c.onResult(job, confirmed)
	}
	c.mu.Lock()
	c.active--
	c.dispatchLocked()
	c.mu.Unlock()
}

// Wait blocks until all currently queued and running confirmations finish.
func (c *httpProxyConfirmer) Wait() {
	c.wg.Wait()
}

// makeHTTPProxyConfirmDialFunc builds a raw TCP dialer from cs that uses the
// same source address, socket options, resolver, and IPv4/IPv6 rules as real
// provider traffic, without going through SOCKS5.
func makeHTTPProxyConfirmDialFunc(cs *connect.ConnectSettings) httpProxyConfirmDialFunc {
	if cs == nil {
		return nil
	}
	directCS := *cs
	directCS.ProxySettings = nil
	directCS.DialContextSettings = nil
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return directCS.DialContext(ctx, network, addr)
	}
}

var globalHTTPProxyConfirmer = newHTTPProxyConfirmer(func(job httpProxyConfirmJob, confirmed bool) {
	if !confirmed {
		return
	}
	lines := globalHTTPProxyTracker.RecordConfirmedHTTP(job.index, job.key, job.safeLabel)
	for _, line := range lines {
		importantLogf("%s\n", line)
	}
	if job.ps != nil {
		connect.SetProxyHealthLastError(job.ps.Index, fmt.Sprintf("proxy %d is an HTTP proxy. URnetwork needs SOCKS5.", job.index))
	}
})
