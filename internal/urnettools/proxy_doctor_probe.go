package urnettools

// Held-proxy tests for `urnet-tools proxy doctor` (owner rule, progress 26271
// and 26270). A held proxy is one a cap keeps from running or one the platform
// client limit holds. The doctor tests a bounded sample of them through the
// proxy itself: TCP connect, SOCKS5 handshake and auth, DNS through the proxy,
// then three small HTTP GETs with timing. It never writes provider state and
// never touches the running provider's control socket.

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

const (
	// 20 or fewer held proxies: test all. More than 20: 10%, at least 20 and
	// at most 50, picked at random across sources.
	doctorHeldTestAllThreshold = 20
	doctorHeldTestPercent      = 10
	doctorHeldTestMinSample    = 20
	doctorHeldTestMaxSample    = 50

	// Bounded so a run with 50 held proxies stays short and goes easy on the
	// box and the proxies.
	doctorHeldTestConcurrency     = 8
	doctorHeldTestTotalTimeout    = 2 * time.Minute
	doctorHeldTestTCPTimeout      = 4 * time.Second
	doctorHeldTestHandshakeTimout = 5 * time.Second
	doctorHeldTestDNSConnect      = 6 * time.Second
	doctorHeldTestFetchTimeout    = 10 * time.Second
	// keep the added proxy traffic small: only a few KB per proxy
	doctorHeldTestMaxResponseBytes = 16 * 1024

	// Step names in the JSON report.
	doctorHeldTestStepNameTCP       = "tcp"
	doctorHeldTestStepNameHandshake = "handshake_auth"
	doctorHeldTestStepNameDNS       = "dns"

	// Failed-at labels in the text report and JSON failed_at.
	doctorHeldTestStepTCP       = "tcp connect"
	doctorHeldTestStepHandshake = "proxy handshake and auth"
	doctorHeldTestStepDNS       = "dns through proxy"
	doctorHeldTestStepWeb       = "web fetch"
)

// doctorProbeSite is one small web fetch through the proxy.
type doctorProbeSite struct {
	Host string
	Path string
	Port uint16
}

// doctorHeldTestSites are three small HTTP endpoints on different hosts, so a
// proxy that only blocks one site still shows what works. The responses are
// about 1.3 KB (example.com), 0 bytes (generate_204) and 22 bytes
// (connecttest.txt), keeping the added data per proxy small.
var doctorHeldTestSites = []doctorProbeSite{
	{Host: "example.com", Path: "/", Port: 80},
	{Host: "cp.cloudflare.com", Path: "/generate_204", Port: 80},
	{Host: "www.msftconnecttest.com", Path: "/connecttest.txt", Port: 80},
}

// doctorHeldTestDNSSite is connected by hostname (SOCKS5 ATYP=domain), so the
// proxy itself must resolve it and reach it.
var doctorHeldTestDNSSite = doctorProbeSite{Host: "example.com", Path: "/", Port: 80}

type doctorProbeConfig struct {
	TCPTimeout       time.Duration
	HandshakeTimeout time.Duration
	DNSConnect       time.Duration
	FetchTimeout     time.Duration
	TotalTimeout     time.Duration
	Concurrency      int
	Sites            []doctorProbeSite
	DNSSite          doctorProbeSite
}

func defaultDoctorProbeConfig() doctorProbeConfig {
	return doctorProbeConfig{
		TCPTimeout:       doctorHeldTestTCPTimeout,
		HandshakeTimeout: doctorHeldTestHandshakeTimout,
		DNSConnect:       doctorHeldTestDNSConnect,
		FetchTimeout:     doctorHeldTestFetchTimeout,
		TotalTimeout:     doctorHeldTestTotalTimeout,
		Concurrency:      doctorHeldTestConcurrency,
		Sites:            doctorHeldTestSites,
		DNSSite:          doctorHeldTestDNSSite,
	}
}

func (c doctorProbeConfig) withDefaults() doctorProbeConfig {
	d := defaultDoctorProbeConfig()
	if c.TCPTimeout <= 0 {
		c.TCPTimeout = d.TCPTimeout
	}
	if c.HandshakeTimeout <= 0 {
		c.HandshakeTimeout = d.HandshakeTimeout
	}
	if c.DNSConnect <= 0 {
		c.DNSConnect = d.DNSConnect
	}
	if c.FetchTimeout <= 0 {
		c.FetchTimeout = d.FetchTimeout
	}
	if c.TotalTimeout <= 0 {
		c.TotalTimeout = d.TotalTimeout
	}
	if c.Concurrency <= 0 {
		c.Concurrency = d.Concurrency
	}
	if len(c.Sites) == 0 {
		c.Sites = d.Sites
	}
	if c.DNSSite.Host == "" {
		c.DNSSite = d.DNSSite
	}
	return c
}

// doctorHeldTarget is one held proxy the doctor may test. User and Password
// come from proxy_url.json, the saved proxy files (<state dir>/proxy and the
// --proxy_file list), or the user part of the proxy.state key; they are never
// printed or marshaled.
type doctorHeldTarget struct {
	Addr     string
	User     string
	Password string
	Source   string
	Why      string
}

// ProxyDoctorHeldTestStep is one connection step result.
type ProxyDoctorHeldTestStep struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	MS     int64  `json:"ms"`
	Detail string `json:"detail,omitempty"`
}

// ProxyDoctorHeldTestFetch is one web fetch through the proxy.
type ProxyDoctorHeldTestFetch struct {
	Host   string `json:"host"`
	OK     bool   `json:"ok"`
	Status int    `json:"status,omitempty"`
	MS     int64  `json:"ms"`
	Detail string `json:"detail,omitempty"`
}

// ProxyDoctorHeldProxyTest is the test result for one held proxy. FailedAt
// names the first step that failed, or "" when every step worked.
type ProxyDoctorHeldProxyTest struct {
	Address  string                     `json:"address"`
	Source   string                     `json:"source,omitempty"`
	Why      string                     `json:"why,omitempty"`
	Steps    []ProxyDoctorHeldTestStep  `json:"steps"`
	Fetches  []ProxyDoctorHeldTestFetch `json:"fetches"`
	FailedAt string                     `json:"failed_at,omitempty"`
	Bytes    int64                      `json:"bytes"`
}

// ProxyDoctorHeldTests is the held-proxy test section of the report.
type ProxyDoctorHeldTests struct {
	Total         int                        `json:"total"`
	Tested        int                        `json:"tested"`
	Sampled       bool                       `json:"sampled,omitempty"`
	BytesTotal    int64                      `json:"bytes_total,omitempty"`
	BytesPerProxy int64                      `json:"bytes_per_proxy,omitempty"`
	Note          string                     `json:"note,omitempty"`
	Results       []ProxyDoctorHeldProxyTest `json:"results,omitempty"`
}

type doctorHeldTestOptions struct {
	TestAll bool
	RNG     *rand.Rand
	Cfg     doctorProbeConfig
}

// doctorHeldTestRunner is the seam tests replace. It never runs in tests that
// do not set it (setupDoctorFixtureHome stubs it out).
var doctorHeldTestRunner = runDoctorHeldProxyTests

// doctorHeldSampleSize applies the approved rule: 20 or fewer held, test all;
// more than 20, 10 percent, minimum 20, maximum 50.
func doctorHeldSampleSize(total int) int {
	if total <= doctorHeldTestAllThreshold {
		return total
	}
	n := total * doctorHeldTestPercent / 100
	if n < doctorHeldTestMinSample {
		n = doctorHeldTestMinSample
	}
	if n > doctorHeldTestMaxSample {
		n = doctorHeldTestMaxSample
	}
	if n > total {
		n = total
	}
	return n
}

// selectDoctorHeldTargets picks the proxies to test. The sample is spread
// across proxy sources in proportion to each source's share, with at least one
// from every source when the sample is large enough, and the pick within each
// source is random.
func selectDoctorHeldTargets(targets []doctorHeldTarget, testAll bool, rng *rand.Rand) []doctorHeldTarget {
	all := append([]doctorHeldTarget(nil), targets...)
	sort.Slice(all, func(i, j int) bool { return all[i].Addr < all[j].Addr })
	total := len(all)
	n := doctorHeldSampleSize(total)
	if testAll {
		n = total
	}
	if n >= total {
		return all
	}
	if rng == nil {
		rng = rand.New(rand.NewSource(time.Now().UnixNano()))
	}

	groups := map[string][]int{}
	var names []string
	for i, t := range all {
		src := strings.TrimSpace(t.Source)
		if src == "" {
			src = "unknown"
		}
		if _, ok := groups[src]; !ok {
			names = append(names, src)
		}
		groups[src] = append(groups[src], i)
	}
	sort.Strings(names)

	quota := map[string]int{}
	remaining := n
	// One slot for every non-empty source first, so no source is hidden by a
	// larger one.
	for _, name := range names {
		if len(groups[name]) > 0 && remaining > 0 {
			quota[name] = 1
			remaining--
		}
	}
	// The rest in proportion to source size, largest remainder first.
	if remaining > 0 {
		type share struct {
			name string
			rem  float64
		}
		var shares []share
		capLeft := map[string]int{}
		totalLeft := 0
		for _, name := range names {
			left := len(groups[name]) - quota[name]
			if left < 0 {
				left = 0
			}
			capLeft[name] = left
			totalLeft += left
		}
		assigned := 0
		for _, name := range names {
			if totalLeft == 0 {
				break
			}
			exact := float64(remaining) * float64(capLeft[name]) / float64(totalLeft)
			base := int(exact)
			if base > capLeft[name] {
				base = capLeft[name]
			}
			quota[name] += base
			assigned += base
			shares = append(shares, share{name: name, rem: exact - float64(base)})
		}
		left := remaining - assigned
		sort.SliceStable(shares, func(i, j int) bool {
			if shares[i].rem != shares[j].rem {
				return shares[i].rem > shares[j].rem
			}
			return shares[i].name < shares[j].name
		})
		for left > 0 {
			progressed := false
			for _, s := range shares {
				if left <= 0 {
					break
				}
				if quota[s.name] < len(groups[s.name]) {
					quota[s.name]++
					left--
					progressed = true
				}
			}
			if !progressed {
				break
			}
		}
	}

	var picked []doctorHeldTarget
	for _, name := range names {
		idxs := groups[name]
		q := quota[name]
		if q > len(idxs) {
			q = len(idxs)
		}
		if q <= 0 {
			continue
		}
		for _, pos := range rng.Perm(len(idxs))[:q] {
			picked = append(picked, all[idxs[pos]])
		}
	}
	sort.Slice(picked, func(i, j int) bool { return picked[i].Addr < picked[j].Addr })
	return picked
}

// countingConn tracks every byte that crosses the tested connection, so the
// report can state the data added per tested proxy.
type countingConn struct {
	net.Conn
	read, written int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read += int64(n)
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.written += int64(n)
	return n, err
}

func (c *countingConn) bytes() int64 { return c.read + c.written }

func doctorProbeErrText(err error) string {
	if err == nil {
		return ""
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return "timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	text := connect.RedactProxyCredentials(err.Error())
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > 120 {
		text = text[:120] + "..."
	}
	return text
}

func doctorStepErrorDetail(err error) string {
	if errors.Is(err, errDoctorProxyAuthMissing) {
		return "the proxy requires a username and password, and none are stored for it"
	}
	if errors.Is(err, errDoctorProxyAuthRejected) {
		return "the proxy rejected the username and password"
	}
	return doctorProbeErrText(err)
}

var (
	errDoctorProxyAuthMissing  = errors.New("socks5 auth required without credentials")
	errDoctorProxyAuthRejected = errors.New("socks5 auth rejected")
)

// doctorSocks5Handshake completes the SOCKS5 greeting and, when the server
// selects username/password, the RFC 1929 sub-negotiation.
func doctorSocks5Handshake(conn net.Conn, user, password string) error {
	methods := []byte{0x00}
	if user != "" && password != "" {
		methods = []byte{0x00, 0x02}
	}
	greeting := append([]byte{0x05, byte(len(methods))}, methods...)
	if _, err := conn.Write(greeting); err != nil {
		return err
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return err
	}
	if resp[0] != 0x05 {
		return fmt.Errorf("not a SOCKS5 proxy (reply version 0x%02x)", resp[0])
	}
	switch resp[1] {
	case 0x00:
		return nil
	case 0x02:
		if user == "" || password == "" {
			return errDoctorProxyAuthMissing
		}
		if len(user) > 255 || len(password) > 255 {
			return errors.New("stored credentials are too long for SOCKS5")
		}
		auth := []byte{0x01, byte(len(user))}
		auth = append(auth, user...)
		auth = append(auth, byte(len(password)))
		auth = append(auth, password...)
		if _, err := conn.Write(auth); err != nil {
			return err
		}
		authResp := make([]byte, 2)
		if _, err := io.ReadFull(conn, authResp); err != nil {
			return err
		}
		if authResp[1] != 0x00 {
			return errDoctorProxyAuthRejected
		}
		return nil
	case 0xff:
		return errors.New("the proxy accepted none of the authentication methods offered")
	default:
		return fmt.Errorf("the proxy asked for unsupported auth method 0x%02x", resp[1])
	}
}

// doctorSocks5ConnectDomain asks the proxy to resolve host and connect to it
// (SOCKS5 ATYP=domain), which is how the doctor tests DNS through the proxy.
func doctorSocks5ConnectDomain(conn net.Conn, host string, port uint16) error {
	if host == "" || len(host) > 255 {
		return errors.New("bad destination host name")
	}
	frame := make([]byte, 0, 7+len(host))
	frame = append(frame, 0x05, 0x01, 0x00, 0x03, byte(len(host)))
	frame = append(frame, host...)
	frame = binary.BigEndian.AppendUint16(frame, port)
	if _, err := conn.Write(frame); err != nil {
		return err
	}
	header := make([]byte, 4)
	if _, err := io.ReadFull(conn, header); err != nil {
		return err
	}
	if header[0] != 0x05 {
		return fmt.Errorf("bad SOCKS5 connect reply version 0x%02x", header[0])
	}
	var addrLen int
	switch header[3] {
	case 0x01:
		addrLen = 4
	case 0x03:
		lb := make([]byte, 1)
		if _, err := io.ReadFull(conn, lb); err != nil {
			return err
		}
		addrLen = int(lb[0])
	case 0x04:
		addrLen = 16
	default:
		return fmt.Errorf("bad SOCKS5 reply address type 0x%02x", header[3])
	}
	if _, err := io.ReadFull(conn, make([]byte, addrLen+2)); err != nil {
		return err
	}
	if header[1] != 0x00 {
		switch header[1] {
		case 0x01:
			return errors.New("SOCKS5 reply 0x01 (general server failure)")
		case 0x02:
			return errors.New("SOCKS5 reply 0x02 (connections not allowed by ruleset)")
		case 0x03:
			return errors.New("SOCKS5 reply 0x03 (network unreachable)")
		case 0x04:
			return fmt.Errorf("SOCKS5 reply 0x04 (host %s unreachable or it did not resolve)", host)
		case 0x05:
			return errors.New("SOCKS5 reply 0x05 (connection refused)")
		case 0x06:
			return errors.New("SOCKS5 reply 0x06 (TTL expired)")
		case 0x07:
			return errors.New("SOCKS5 reply 0x07 (command not supported)")
		case 0x08:
			return errors.New("SOCKS5 reply 0x08 (address type not supported)")
		default:
			return fmt.Errorf("SOCKS5 reply 0x%02x", header[1])
		}
	}
	return nil
}

func doctorConnDeadline(ctx context.Context, timeout time.Duration) time.Time {
	dl := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(dl) {
		dl = d
	}
	return dl
}

// openDoctorSocks5Tunnel dials the proxy, completes the handshake, and opens a
// tunnel to host:port by name. Every byte on the connection is counted.
func openDoctorSocks5Tunnel(ctx context.Context, target doctorHeldTarget, cfg doctorProbeConfig, host string, port uint16) (*countingConn, error) {
	d := net.Dialer{Timeout: cfg.TCPTimeout}
	conn, err := d.DialContext(ctx, "tcp", target.Addr)
	if err != nil {
		return nil, err
	}
	cc := &countingConn{Conn: conn}
	if err := cc.SetDeadline(doctorConnDeadline(ctx, cfg.HandshakeTimeout)); err != nil {
		cc.Close()
		return nil, err
	}
	if err := doctorSocks5Handshake(cc, target.User, target.Password); err != nil {
		cc.Close()
		return nil, err
	}
	if err := cc.SetDeadline(doctorConnDeadline(ctx, cfg.DNSConnect)); err != nil {
		cc.Close()
		return nil, err
	}
	if err := doctorSocks5ConnectDomain(cc, host, port); err != nil {
		cc.Close()
		return nil, err
	}
	return cc, nil
}

func probeDoctorHeldProxy(ctx context.Context, target doctorHeldTarget, cfg doctorProbeConfig) (result ProxyDoctorHeldProxyTest) {
	result = ProxyDoctorHeldProxyTest{
		Address: doctorMaskedAddress(target.Addr),
		Source:  target.Source,
		Why:     target.Why,
	}
	var bytes int64
	defer func() { result.Bytes = bytes }()

	// Step 1 and 2 share one connection: TCP connect, then handshake and auth.
	stepStart := time.Now()
	d := net.Dialer{Timeout: cfg.TCPTimeout}
	conn, err := d.DialContext(ctx, "tcp", target.Addr)
	ms := time.Since(stepStart).Milliseconds()
	if err != nil {
		result.Steps = append(result.Steps, ProxyDoctorHeldTestStep{
			Name: doctorHeldTestStepNameTCP, OK: false, MS: ms, Detail: doctorProbeErrText(err),
		})
		result.FailedAt = doctorHeldTestStepTCP
		return result
	}
	cc := &countingConn{Conn: conn}
	result.Steps = append(result.Steps, ProxyDoctorHeldTestStep{
		Name: doctorHeldTestStepNameTCP, OK: true, MS: ms,
	})

	stepStart = time.Now()
	_ = cc.SetDeadline(doctorConnDeadline(ctx, cfg.HandshakeTimeout))
	err = doctorSocks5Handshake(cc, target.User, target.Password)
	ms = time.Since(stepStart).Milliseconds()
	if err != nil {
		result.Steps = append(result.Steps, ProxyDoctorHeldTestStep{
			Name: doctorHeldTestStepNameHandshake, OK: false, MS: ms, Detail: doctorStepErrorDetail(err),
		})
		result.FailedAt = doctorHeldTestStepHandshake
		bytes += cc.bytes()
		cc.Close()
		return result
	}
	result.Steps = append(result.Steps, ProxyDoctorHeldTestStep{
		Name: doctorHeldTestStepNameHandshake, OK: true, MS: ms,
	})
	bytes += cc.bytes()
	cc.Close()

	// Step 3: DNS through the proxy (a CONNECT by hostname).
	if ctx.Err() != nil {
		ms = 0
		detail := doctorProbeErrText(ctx.Err())
		result.Steps = append(result.Steps, ProxyDoctorHeldTestStep{
			Name: doctorHeldTestStepNameDNS, OK: false, MS: ms, Detail: detail,
		})
		if result.FailedAt == "" {
			result.FailedAt = doctorHeldTestStepDNS
		}
		return result
	}
	stepStart = time.Now()
	dnsConn, err := openDoctorSocks5Tunnel(ctx, target, cfg, cfg.DNSSite.Host, cfg.DNSSite.Port)
	ms = time.Since(stepStart).Milliseconds()
	if err != nil {
		result.Steps = append(result.Steps, ProxyDoctorHeldTestStep{
			Name: doctorHeldTestStepNameDNS, OK: false, MS: ms, Detail: doctorStepErrorDetail(err),
		})
		result.FailedAt = doctorHeldTestStepDNS
	} else {
		bytes += dnsConn.bytes()
		dnsConn.Close()
		result.Steps = append(result.Steps, ProxyDoctorHeldTestStep{
			Name: doctorHeldTestStepNameDNS, OK: true, MS: ms,
		})
	}

	// Step 4: a few small web fetches, each over a fresh tunnel.
	anyOK := false
	for _, site := range cfg.Sites {
		fetch := ProxyDoctorHeldTestFetch{Host: site.Host}
		start := time.Now()
		if ctx.Err() != nil {
			fetch.Detail = doctorProbeErrText(ctx.Err())
			fetch.MS = time.Since(start).Milliseconds()
			result.Fetches = append(result.Fetches, fetch)
			continue
		}
		c, err := openDoctorSocks5Tunnel(ctx, target, cfg, site.Host, site.Port)
		if err != nil {
			fetch.Detail = doctorStepErrorDetail(err)
			fetch.MS = time.Since(start).Milliseconds()
			result.Fetches = append(result.Fetches, fetch)
			continue
		}
		_ = c.SetDeadline(doctorConnDeadline(ctx, cfg.FetchTimeout))
		req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: urnet-tools-proxy-doctor\r\nConnection: close\r\n\r\n", site.Path, site.Host)
		_, werr := c.Write([]byte(req))
		var rerr error
		if werr == nil {
			limited := io.LimitReader(c, doctorHeldTestMaxResponseBytes)
			resp, err := http.ReadResponse(bufio.NewReader(limited), &http.Request{Method: "GET"})
			if err != nil {
				rerr = err
			} else {
				_, cerr := io.Copy(io.Discard, io.LimitReader(resp.Body, doctorHeldTestMaxResponseBytes))
				resp.Body.Close()
				if cerr != nil {
					rerr = cerr
				} else {
					fetch.Status = resp.StatusCode
					if resp.StatusCode >= 200 && resp.StatusCode < 400 {
						fetch.OK = true
						anyOK = true
					} else {
						fetch.Detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
					}
				}
			}
		} else {
			rerr = werr
		}
		if rerr != nil {
			fetch.Detail = doctorProbeErrText(rerr)
		}
		fetch.MS = time.Since(start).Milliseconds()
		bytes += c.bytes()
		c.Close()
		result.Fetches = append(result.Fetches, fetch)
	}
	if result.FailedAt == "" && len(result.Fetches) > 0 && !anyOK {
		result.FailedAt = doctorHeldTestStepWeb
	}
	return result
}

// runDoctorHeldProxyTests selects and tests held proxies with bounded
// concurrency and returns the report section.
func runDoctorHeldProxyTests(ctx context.Context, targets []doctorHeldTarget, opts doctorHeldTestOptions) *ProxyDoctorHeldTests {
	cfg := opts.Cfg.withDefaults()
	out := &ProxyDoctorHeldTests{Total: len(targets)}
	selected := selectDoctorHeldTargets(targets, opts.TestAll, opts.RNG)
	out.Tested = len(selected)
	out.Sampled = len(selected) < len(targets)
	if len(selected) == 0 {
		return out
	}
	runCtx, cancel := context.WithTimeout(ctx, cfg.TotalTimeout)
	defer cancel()

	results := make([]ProxyDoctorHeldProxyTest, len(selected))
	sem := make(chan struct{}, cfg.Concurrency)
	var wg sync.WaitGroup
	for i := range selected {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = probeDoctorHeldProxy(runCtx, selected[i], cfg)
		}(i)
	}
	wg.Wait()

	sort.Slice(results, func(i, j int) bool { return results[i].Address < results[j].Address })
	var totalBytes int64
	for _, r := range results {
		totalBytes += r.Bytes
	}
	out.Results = results
	out.BytesTotal = totalBytes
	if out.Tested > 0 {
		out.BytesPerProxy = totalBytes / int64(out.Tested)
	}
	return out
}

// formatDoctorHeldTestLine renders one proxy's test result for the text
// report: each step with its timing, and every fetch as ok or why it failed.
func formatDoctorHeldTestLine(r ProxyDoctorHeldProxyTest) string {
	var parts []string
	for _, s := range r.Steps {
		name := s.Name
		switch name {
		case doctorHeldTestStepNameTCP:
			name = "tcp"
		case doctorHeldTestStepNameHandshake:
			name = "handshake+auth"
		case doctorHeldTestStepNameDNS:
			name = "dns"
		}
		if s.OK {
			parts = append(parts, fmt.Sprintf("%s ok %dms", name, s.MS))
		} else {
			parts = append(parts, fmt.Sprintf("%s FAILED: %s", name, s.Detail))
		}
	}
	if len(r.Fetches) > 0 {
		okCount := 0
		var sites []string
		for _, f := range r.Fetches {
			if f.OK {
				okCount++
				sites = append(sites, fmt.Sprintf("%s ok %dms", f.Host, f.MS))
			} else if f.Detail != "" {
				sites = append(sites, fmt.Sprintf("%s failed: %s", f.Host, f.Detail))
			} else {
				sites = append(sites, fmt.Sprintf("%s failed", f.Host))
			}
		}
		parts = append(parts, fmt.Sprintf("web %d/%d (%s)", okCount, len(r.Fetches), strings.Join(sites, ", ")))
	}
	meta := ""
	var metaParts []string
	if r.Why != "" {
		metaParts = append(metaParts, r.Why)
	}
	if r.Source != "" {
		metaParts = append(metaParts, "source "+r.Source)
	}
	if len(metaParts) > 0 {
		meta = "  (" + strings.Join(metaParts, ", ") + ")"
	}
	return fmt.Sprintf("%s%s  %s", r.Address, meta, strings.Join(parts, " | "))
}

func writeProxyDoctorHeldTests(out io.Writer, ht *ProxyDoctorHeldTests) {
	if ht == nil || ht.Total == 0 {
		return
	}
	fmt.Fprintln(out)
	if ht.Note != "" {
		fmt.Fprintf(out, "Held proxy tests: tested 0 of %d held proxies (%s).\n", ht.Total, ht.Note)
		return
	}
	subject := "held proxies"
	if ht.Total == 1 {
		subject = "held proxy"
	}
	line := fmt.Sprintf("Held proxy tests: tested %d of %d %s", ht.Tested, ht.Total, subject)
	if ht.Sampled {
		line += " at random (10 percent, at least 20 and at most 50; pass --test-all to test every held proxy)"
	}
	fmt.Fprintln(out, line+".")
	for i, r := range ht.Results {
		if i == doctorTextListMax {
			fmt.Fprintf(out, "  ... and %d more ('urnet-tools proxy doctor --json' lists all)\n", len(ht.Results)-i)
			break
		}
		fmt.Fprintf(out, "  %s\n", formatDoctorHeldTestLine(r))
	}
	if ht.Tested > 0 {
		fmt.Fprintf(out, "  Test data: about %.1f KB per tested proxy (%d KB total; 3 small HTTP GETs, a SOCKS5 handshake check and one DNS check through the proxy).\n",
			float64(ht.BytesPerProxy)/1024, (ht.BytesTotal+512)/1024)
	}
}

// sanitizeDoctorSource keeps a source word to a short clean token for output.
func sanitizeDoctorSource(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
		if b.Len() >= 24 {
			break
		}
	}
	return strings.ToLower(b.String())
}

func doctorHeldTargetSource(addr string, stateEntry doctorProxyEntry, urlState *doctorProxyURLState) string {
	if s := sanitizeDoctorSource(stateEntry.Source); s != "" {
		return s
	}
	if urlState != nil {
		if _, ok := urlState.Cache[addr]; ok {
			return "url"
		}
		for key := range urlState.Cache {
			if a, _ := connect.SplitProxyKey(key); a == addr {
				return "url"
			}
		}
	}
	return "unknown"
}

// doctorHeldCreds resolves the stored login for a held proxy from every place
// the provider keeps one: proxy_url.json (for URL-sourced proxies), the saved
// proxy files (<state dir>/proxy and the --proxy_file list), and the user part
// of the proxy.state key (no password is stored there). Values are only ever
// handed to the SOCKS5 handshake.
type doctorHeldCreds struct {
	urlState *doctorProxyURLState
	state    *doctorProxyState
	file     *doctorProxyFileCreds
}

func (c doctorHeldCreds) lookup(addr, user string) (string, string) {
	if u, p, ok := c.urlCacheLookup(addr, user); ok {
		return u, p
	}
	if c.file != nil {
		if u, p, ok := c.file.lookup(addr, user); ok {
			return u, p
		}
	}
	if u := c.stateUserFor(addr, user); u != "" {
		return u, ""
	}
	return "", ""
}

// urlCacheLookup matches a proxy_url.json cache entry by address and, when
// known, by user, so an address shared by two accounts never yields the other
// account's login. An entry with no password falls through to the saved proxy
// files and proxy.state.
func (c doctorHeldCreds) urlCacheLookup(addr, user string) (string, string, bool) {
	if c.urlState == nil || len(c.urlState.Cache) == 0 {
		return "", "", false
	}
	keys := make([]string, 0, len(c.urlState.Cache))
	for key := range c.urlState.Cache {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	type login struct{ user, password string }
	var candidates []login
	for _, key := range keys {
		keyAddr, keyUser := connect.SplitProxyKey(key)
		if keyAddr != addr {
			continue
		}
		e := c.urlState.Cache[key]
		u := e.User
		if u == "" {
			u = keyUser
		}
		if user != "" && u != user && keyUser != user {
			continue
		}
		if u == "" && e.Password == "" {
			continue
		}
		candidates = append(candidates, login{u, e.Password})
	}
	if len(candidates) == 0 {
		return "", "", false
	}
	if user != "" {
		if candidates[0].password == "" {
			return "", "", false
		}
		return candidates[0].user, candidates[0].password, true
	}
	first := candidates[0]
	for _, cand := range candidates[1:] {
		if cand.user != first.user || cand.password != first.password {
			return "", "", false
		}
	}
	if first.password == "" {
		return "", "", false
	}
	return first.user, first.password, true
}

// stateUserFor returns the single user recorded on proxy.state keys for addr,
// matching user when known. proxy.state holds no password.
func (c doctorHeldCreds) stateUserFor(addr, user string) string {
	if c.state == nil || len(c.state.Proxies) == 0 {
		return ""
	}
	keys := make([]string, 0, len(c.state.Proxies))
	for key := range c.state.Proxies {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	seen := map[string]bool{}
	var users []string
	for _, key := range keys {
		keyAddr, keyUser := connect.SplitProxyKey(key)
		if keyAddr != addr || keyUser == "" {
			continue
		}
		if user != "" && keyUser != user {
			continue
		}
		if !seen[keyUser] {
			seen[keyUser] = true
			users = append(users, keyUser)
		}
	}
	if len(users) == 1 {
		return users[0]
	}
	return ""
}

// deriveUser finds a user hint for a held target when its source did not name
// one: a URL cache entry's user, the saved file's single login, or the single
// user in proxy.state.
func (c doctorHeldCreds) deriveUser(addr string) string {
	if c.urlState != nil {
		seen := map[string]bool{}
		var users []string
		for key, e := range c.urlState.Cache {
			keyAddr, keyUser := connect.SplitProxyKey(key)
			if keyAddr != addr {
				continue
			}
			u := e.User
			if u == "" {
				u = keyUser
			}
			if u != "" && !seen[u] {
				seen[u] = true
				users = append(users, u)
			}
		}
		if len(users) == 1 {
			return users[0]
		}
	}
	if c.file != nil {
		if u, _, ok := c.file.lookup(addr, ""); ok && u != "" {
			return u
		}
	}
	return c.stateUserFor(addr, "")
}

func addDoctorHeldTarget(list *[]doctorHeldTarget, t doctorHeldTarget, creds doctorHeldCreds) {
	addr, keyUser := connect.SplitProxyKey(t.Addr)
	if addr == "" || addr == "direct" {
		return
	}
	userHint := t.User
	if userHint == "" {
		userHint = keyUser
	}
	if userHint == "" {
		userHint = creds.deriveUser(addr)
	}
	user, password := creds.lookup(addr, userHint)
	if user == "" {
		user = userHint
	}
	t.Addr = addr
	t.User, t.Password = user, password
	t.Why = sanitizeDoctorSentence(t.Why)
	t.Why = strings.TrimSuffix(t.Why, ".")
	for _, existing := range *list {
		if existing.Addr == t.Addr && existing.User == t.User {
			return
		}
	}
	*list = append(*list, t)
}

// appendDoctorClientHeldTargets adds the proxies held by the platform client
// limit (held_why.json) to the test list, using the raw address held_why
// recorded, not the masked one the report shows.
func appendDoctorClientHeldTargets(report *ProxyDoctorReport, held []ProxyDoctorHeld) {
	if report == nil {
		return
	}
	for _, c := range held {
		addr := c.rawProxy
		if addr == "" {
			addr = c.Proxy
		}
		if addr == "" || addr == "direct" {
			continue
		}
		var entry doctorProxyEntry
		entryKey := ""
		found := false
		if report.state != nil {
			if c.ProxyID > 0 {
				for key, e := range report.state.Proxies {
					if e.ID == c.ProxyID {
						entry, entryKey, found = e, key, true
						break
					}
				}
			}
			if !found {
				if e, ok := report.state.Proxies[addr]; ok {
					entry, entryKey, found = e, addr, true
				} else {
					for key, e := range report.state.Proxies {
						if a, _ := connect.SplitProxyKey(key); a == addr {
							entry, entryKey, found = e, key, true
							break
						}
					}
				}
			}
		}
		entryUser := ""
		if found {
			_, entryUser = connect.SplitProxyKey(entryKey)
		}
		src := "unknown"
		if found {
			src = doctorHeldTargetSource(addr, entry, report.urlState)
		} else if s := doctorHeldTargetSource(addr, doctorProxyEntry{}, report.urlState); s != "" {
			src = s
		}
		addDoctorHeldTarget(&report.heldTargets, doctorHeldTarget{
			Addr:   addr,
			User:   entryUser,
			Source: src,
			Why:    "held by client limit",
		}, doctorHeldCreds{urlState: report.urlState, state: report.state, file: report.fileCreds})
	}
}

// runProxyDoctorHeldTests runs the held-proxy tests for a report, unless the
// run is a dry run. It returns nil when nothing is held.
func runProxyDoctorHeldTests(report *ProxyDoctorReport, dryRun, testAll bool) *ProxyDoctorHeldTests {
	if report == nil || len(report.heldTargets) == 0 {
		return nil
	}
	if dryRun {
		return &ProxyDoctorHeldTests{Total: len(report.heldTargets), Note: "skipped: --dry-run"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultDoctorProbeConfig().TotalTimeout)
	defer cancel()
	return doctorHeldTestRunner(ctx, report.heldTargets, doctorHeldTestOptions{TestAll: testAll})
}
