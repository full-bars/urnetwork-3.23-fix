package connect

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	dohFakeSilent = iota
	dohFakeAnswer
	dohFakeNxdomain
	dohFakeFail
)

// In-memory DoH servers that record when each host was asked. A host with no
// mode is silent.
type dohFakeNet struct {
	mu    sync.Mutex
	start time.Time
	modes map[string]int
	asked []string
}

func (self *dohFakeNet) reset(modes map[string]int) {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.start = time.Now()
	self.modes = modes
	self.asked = nil
}

// "host@offset" of every request since reset, in order.
func (self *dohFakeNet) log() []string {
	self.mu.Lock()
	defer self.mu.Unlock()
	return slices.Clone(self.asked)
}

func (self *dohFakeNet) client() *http.Client {
	return &http.Client{Transport: dohRoundTripper(func(r *http.Request) (*http.Response, error) {
		host := r.URL.Hostname()
		self.mu.Lock()
		self.asked = append(self.asked, fmt.Sprintf("%s@%s", host, time.Since(self.start)))
		mode := self.modes[host]
		self.mu.Unlock()
		if mode == dohFakeSilent {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		if mode == dohFakeFail {
			return nil, errors.New("refused")
		}
		wire, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if err != nil {
			return nil, err
		}
		var message dnsmessage.Message
		if err := message.Unpack(wire); err != nil {
			return nil, err
		}
		message.Header.Response = true
		if mode == dohFakeNxdomain {
			message.Header.RCode = dnsmessage.RCodeNameError
		} else {
			message.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: message.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
				Body:   &dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}},
			}}
		}
		out, err := message.Pack()
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: io.NopCloser(bytes.NewReader(out))}, nil
	})}
}

func dohFakeHosts(asked []string) []string {
	hosts := []string{}
	for _, entry := range asked {
		host, _, _ := strings.Cut(entry, "@")
		hosts = append(hosts, host)
	}
	return hosts
}

func dohDownSettings() *DohSettings {
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.IpVersion = 4
	wire := func(hosts ...string) []DohServer {
		servers := []DohServer{}
		for _, host := range hosts {
			servers = append(servers, DohServer{Url: "https://" + host + "/dns-query", Format: DohFormatWire})
		}
		return servers
	}
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:      true,
		RemoteDohServersIpv4: wire("d1", "d2", "d3", "d4"),
		BackupDohServersIpv4: wire("b1", "b2"),
	}
	return settings
}

// Runs body against a cache whose primaries are marked down.
func dohDownTest(t *testing.T, settings func() *DohSettings, body func(*testing.T, *DohCache, *dohFakeNet)) {
	synctest.Test(t, func(t *testing.T) {
		cache := NewDohCache(settings())
		defer cache.Close()
		fake := &dohFakeNet{}
		cache.httpClient = fake.client()
		cache.primaryState.observe(time.Now(), false, true)
		body(t, cache, fake)
		synctest.Wait()
	})
}

func dohDownLookup(cache *DohCache, name string) (addrCount int, took time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := time.Now()
	addrs := cache.Query(ctx, "A", name)
	synctest.Wait()
	return len(addrs), time.Since(start)
}

// One default in turn, then the backups a second later.
func TestDohDownAsksOneRotatingDefaultThenBackups(t *testing.T) {
	dohDownTest(t, dohDownSettings, func(t *testing.T, cache *DohCache, fake *dohFakeNet) {
		probes := []string{}
		for i := range 4 {
			fake.reset(map[string]int{"b1": dohFakeAnswer, "b2": dohFakeAnswer})
			addrs, took := dohDownLookup(cache, fmt.Sprintf("n%d.example.com", i))
			asked := fake.log()
			if addrs != 1 || took != time.Second || len(asked) != 2 {
				t.Fatalf("lookup %d: %d addresses after %s, asked %v", i, addrs, took, asked)
			}
			hosts := dohFakeHosts(asked)
			if !strings.HasPrefix(hosts[0], "d") || !strings.HasPrefix(hosts[1], "b") {
				t.Fatalf("lookup %d: asked %v, want one default then a backup", i, asked)
			}
			probes = append(probes, hosts[0])
		}
		slices.Sort(probes)
		if !slices.Equal(probes, []string{"d1", "d2", "d3", "d4"}) {
			t.Fatalf("probed %v, want every default once", probes)
		}
	})
}

// Any response from a default clears the mark and keeps the backups out.
func TestDohDownDefaultResponseClearsTheMark(t *testing.T) {
	for _, mode := range []int{dohFakeAnswer, dohFakeNxdomain} {
		dohDownTest(t, dohDownSettings, func(t *testing.T, cache *DohCache, fake *dohFakeNet) {
			fake.reset(map[string]int{"d1": mode, "d2": mode, "d3": mode, "d4": mode, "b1": dohFakeAnswer, "b2": dohFakeAnswer})
			dohDownLookup(cache, "first.example.com")
			for _, host := range dohFakeHosts(fake.log()) {
				if strings.HasPrefix(host, "b") {
					t.Fatalf("mode %d: a backup was asked while a default responds: %v", mode, fake.log())
				}
			}
			if cache.primaryState.down() {
				t.Fatalf("mode %d: still marked down", mode)
			}
		})
	}
}

// The other defaults follow when the backups do not answer.
func TestDohDownOtherDefaultsFollowTheBackups(t *testing.T) {
	dohDownTest(t, dohDownSettings, func(t *testing.T, cache *DohCache, fake *dohFakeNet) {
		// the first probe is d1
		fake.reset(map[string]int{"d4": dohFakeAnswer})
		addrs, took := dohDownLookup(cache, "name.example.com")
		hosts := dohFakeHosts(fake.log())
		if addrs != 1 || took > 6*time.Second {
			t.Fatalf("%d addresses after %s, asked %v", addrs, took, fake.log())
		}
		if len(hosts) < 4 || !strings.HasPrefix(hosts[1], "b") || !strings.HasPrefix(hosts[2], "b") {
			t.Fatalf("asked %v, want both backups before the other defaults", fake.log())
		}
		if cache.primaryState.down() {
			t.Fatal("still marked down after a default answered")
		}
	})
}

// A backup's answer keeps the mark, past its first expiry.
func TestDohDownMarkLastsWhileBackupsAnswer(t *testing.T) {
	dohDownTest(t, dohDownSettings, func(t *testing.T, cache *DohCache, fake *dohFakeNet) {
		for i := range 3 {
			time.Sleep(dohPrimaryDownExpiration - time.Minute)
			fake.reset(map[string]int{"b1": dohFakeAnswer, "b2": dohFakeAnswer})
			if _, took := dohDownLookup(cache, fmt.Sprintf("n%d.example.com", i)); took != time.Second {
				t.Fatalf("lookup %d took %s, the mark was lost", i, took)
			}
		}
	})
}

// Slow but working defaults clear the down mark even when backups answer
// faster during the head start.
func TestDohDownSlowRecoveredDefaultsClearTheMark(t *testing.T) {
	scripts := dohScripts(dohScript{after: 1500 * time.Millisecond, say: "192.0.2.1"}, dohScript{after: 100 * time.Millisecond, say: "192.0.2.2"})
	dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
		for i := range 5 {
			time.Sleep(time.Minute)
			dohScriptQuery(cache, 15*time.Second, "A", string(rune('a'+i))+".example.com")
		}
		if cache.primaryState.down() {
			t.Error("working defaults stayed marked down")
		}
	})
}

// On a dual-stack cache, askWhileDown probes one IPv4 and one IPv6 default
// so an IPv4-only host does not waste probes on unreachable IPv6 defaults.
func TestDohDownDualStackProbesBothFamilies(t *testing.T) {
	settings := func() *DohSettings {
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.IpVersion = 0
		wire := func(hosts ...string) []DohServer {
			servers := []DohServer{}
			for _, host := range hosts {
				servers = append(servers, DohServer{Url: "https://" + host + "/dns-query", Format: DohFormatWire})
			}
			return servers
		}
		settings.DnsResolverSettings = &DnsResolverSettings{
			EnableRemoteDoh:      true,
			RemoteDohServersIpv4: wire("1.1.1.1", "8.8.8.8", "9.9.9.9", "208.67.222.222"),
			RemoteDohServersIpv6: wire("[2606:4700:4700::1111]", "[2001:4860:4860::8888]", "[2620:fe::fe]", "[2620:119:35::35]"),
			BackupDohServersIpv4: wire("86.54.11.100", "94.140.14.140"),
			BackupDohServersIpv6: wire("[2a13:1001::86:54:11:100]", "[2a10:50c0::1:ff]"),
		}
		return settings
	}
	dohDownTest(t, settings, func(t *testing.T, cache *DohCache, fake *dohFakeNet) {
		// IPv6 defaults fail immediately; IPv4 defaults answer; backups would answer if reached.
		modes := map[string]int{
			"1.1.1.1":                 dohFakeAnswer,
			"8.8.8.8":                 dohFakeAnswer,
			"9.9.9.9":                 dohFakeAnswer,
			"208.67.222.222":          dohFakeAnswer,
			"2606:4700:4700::1111":    dohFakeFail,
			"2001:4860:4860::8888":    dohFakeFail,
			"2620:fe::fe":             dohFakeFail,
			"2620:119:35::35":         dohFakeFail,
			"86.54.11.100":            dohFakeAnswer,
			"94.140.14.140":           dohFakeAnswer,
			"2a13:1001::86:54:11:100": dohFakeAnswer,
			"2a10:50c0::1:ff":         dohFakeAnswer,
		}
		for i := range 4 {
			cache.primaryState.observe(time.Now(), false, true)
			fake.reset(modes)
			addrs, _ := dohDownLookup(cache, fmt.Sprintf("dual%d.example.com", i))
			if addrs != 1 {
				t.Fatalf("lookup %d: got %d addresses", i, addrs)
			}
			for _, host := range dohFakeHosts(fake.log()) {
				if host == "86.54.11.100" || host == "94.140.14.140" || host == "2a13:1001::86:54:11:100" || host == "2a10:50c0::1:ff" {
					t.Fatalf("lookup %d: reached backup %s while IPv4 defaults worked: %v", i, host, fake.log())
				}
			}
		}
	})
}

// A server the owner named is still asked first, and at once.
func TestDohDownKeepsNamedServersFirst(t *testing.T) {
	settings := func() *DohSettings {
		settings := dohDownSettings()
		settings.NamedRemoteDohUrls = []string{"https://d3/dns-query"}
		return settings
	}
	dohDownTest(t, settings, func(t *testing.T, cache *DohCache, fake *dohFakeNet) {
		fake.reset(map[string]int{"b1": dohFakeAnswer, "b2": dohFakeAnswer})
		dohDownLookup(cache, "name.example.com")
		hosts := dohFakeHosts(fake.log())
		if len(hosts) != 3 || hosts[0] != "d3" || hosts[1] == "d3" || !strings.HasPrefix(hosts[1], "d") || !strings.HasPrefix(hosts[2], "b") {
			t.Fatalf("asked %v, want the named server, one default, a backup", fake.log())
		}
	})
}

// Names carried for others keep their own two backups.
func TestDohDownCarriedNamesKeepTheirBackups(t *testing.T) {
	settings := func() *DohSettings {
		settings := CarriedDohSettings()
		settings.Log = NewNoopLogger()
		settings.IpVersion = 4
		return settings
	}
	dohDownTest(t, settings, func(t *testing.T, cache *DohCache, fake *dohFakeNet) {
		allowed := []string{"1.1.1.1", "9.9.9.10", "1.0.0.1", "185.222.222.222", "45.11.45.11", "86.54.11.100", "94.140.14.140"}
		// every server silent, then the two backups answering
		for i, modes := range []map[string]int{{}, {"86.54.11.100": dohFakeAnswer, "94.140.14.140": dohFakeAnswer}} {
			cache.primaryState.observe(time.Now(), false, true)
			fake.reset(modes)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			start := time.Now()
			_, ok := cache.Forward(ctx, dnsmessage.TypeA, "carried.example.com")
			took := time.Since(start)
			cancel()
			synctest.Wait()
			for _, host := range dohFakeHosts(fake.log()) {
				if !slices.Contains(allowed, host) {
					t.Fatalf("a carried name reached %s", host)
				}
			}
			if i == 1 && (!ok || took != time.Second || len(fake.log()) != 2) {
				t.Fatalf("ok=%t after %s, asked %v", ok, took, fake.log())
			}
		}
	})
}

// With the backups off, every default is asked as before.
func TestDohDownWithBackupsOffAsksEveryDefault(t *testing.T) {
	defer SetDohBackupEnabled(SetDohBackupEnabled(false))
	dohDownTest(t, dohDownSettings, func(t *testing.T, cache *DohCache, fake *dohFakeNet) {
		fake.reset(map[string]int{})
		dohDownLookup(cache, "name.example.com")
		asked := fake.log()
		hosts := dohFakeHosts(asked)
		slices.Sort(hosts)
		if !slices.Equal(hosts, []string{"d1", "d2", "d3", "d4"}) || !strings.HasSuffix(asked[3], "@2.25s") {
			t.Fatalf("asked %v, want the four defaults one stagger apart", asked)
		}
	})
}

// Turning backups off while askWhileDown is waiting for the probe still asks
// the remaining defaults and does not contact a backup.
func TestDohDownBackupSwitchOffDuringLookupStillAsksRest(t *testing.T) {
	defer SetDohBackupEnabled(true)
	dohDownTest(t, dohDownSettings, func(t *testing.T, cache *DohCache, fake *dohFakeNet) {
		// d1 is silent, d4 answers, backups would answer if contacted
		fake.reset(map[string]int{"d4": dohFakeAnswer, "b1": dohFakeAnswer, "b2": dohFakeAnswer})
		go func() {
			time.Sleep(500 * time.Millisecond)
			SetDohBackupEnabled(false)
		}()
		addrs, _ := dohDownLookup(cache, "switch.example.com")
		if addrs != 1 {
			t.Fatalf("got %d addresses, want 1 from remaining defaults", addrs)
		}
		for _, host := range dohFakeHosts(fake.log()) {
			if strings.HasPrefix(host, "b") {
				t.Fatalf("contacted backup %s after switch was turned off: %v", host, fake.log())
			}
		}
	})
}

// A backup answer taken while defaults are marked down keeps the 60s fallback
// hard expiration.
func TestDohDownBackupAnswerKeepsFallbackCap(t *testing.T) {
	scripts := dohScripts(dohScript{}, dohScript{say: "192.0.2.2"})
	dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
		addrs, _, _ := dohScriptQuery(cache, 15*time.Second, "A", "cap.example.com")
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.2")}) {
			t.Fatalf("got %v, want backup address", addrs)
		}
		time.Sleep(cache.settings.fallbackExpiration() + time.Second)
		cache.httpClient = dohScriptClient(dohScripts(dohScript{say: "fail"}, dohScript{say: "fail"}))
		addrs, _, _ = dohScriptQuery(cache, 15*time.Second, "A", "cap.example.com")
		if len(addrs) != 0 {
			t.Errorf("got %v, backup answer outlived fallbackExpiration", addrs)
		}
	})
}

// Both families down while marked down reach the backups promptly without
// waiting on each other.
func TestDohDownBothFamiliesDownReachBackupsWithoutDeadlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wire := func(hosts ...string) []DohServer {
			servers := []DohServer{}
			for _, host := range hosts {
				servers = append(servers, DohServer{Url: "https://" + host + "/dns-query", Format: DohFormatWire})
			}
			return servers
		}
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.DnsResolverSettings = &DnsResolverSettings{
			EnableRemoteDoh:      true,
			RemoteDohServersIpv4: wire("1.1.1.1", "8.8.8.8"),
			RemoteDohServersIpv6: wire("[2606:4700:4700::1111]", "[2001:4860:4860::8888]"),
			BackupDohServersIpv4: wire("198.51.100.1", "198.51.100.2"),
			BackupDohServersIpv6: wire("[2001:db8:1::1]", "[2001:db8:1::2]"),
		}
		var states dohFamilyStates
		states.ipv4.observe(time.Now(), false, true)
		states.ipv6.observe(time.Now(), false, true)
		scripts := map[string]dohScript{
			"1.1.1.1":              {},
			"8.8.8.8":              {},
			"2606:4700:4700::1111": {},
			"2001:4860:4860::8888": {},
			"198.51.100.1":         {say: "192.0.2.1"},
			"198.51.100.2":         {say: "192.0.2.1"},
			"2001:db8:1::1":        {say: "2001:db8::1"},
			"2001:db8:1::2":        {say: "2001:db8::1"},
		}
		client := dohScriptClient(scripts)
		stages := newDohFamilyStages([]int{4, 6})
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		start := time.Now()
		var wg sync.WaitGroup
		var a4, a6 map[netip.Addr]int
		wg.Add(2)
		go func() {
			defer wg.Done()
			a4 = dohQueryAddrTtlsWithState(ctx, client, states.family(4), stages[0], 4, "A", settings, "bothdown.example.com")
		}()
		go func() {
			defer wg.Done()
			a6 = dohQueryAddrTtlsWithState(ctx, client, states.family(6), stages[1], 6, "AAAA", settings, "bothdown.example.com")
		}()
		wg.Wait()
		took := time.Since(start)
		synctest.Wait()
		if len(a4) != 1 || len(a6) != 1 || took > 2*time.Second {
			t.Fatalf("a4=%v a6=%v after %s, want both answered promptly", a4, a6, took)
		}
	})
}

// A lookup reserves its memory once, so a budget with room for one query does
// not hold the backups behind the silent default.
func TestDohDownFitsAOneQueryMemoryBudget(t *testing.T) {
	for _, forward := range []bool{false, true} {
		settings := func() *DohSettings {
			settings := dohDownSettings()
			settings.MemoryTarget = NewByteBudget(dohQueryReserveByteCount)
			return settings
		}
		dohDownTest(t, settings, func(t *testing.T, cache *DohCache, fake *dohFakeNet) {
			fake.reset(map[string]int{"b1": dohFakeAnswer, "b2": dohFakeAnswer})
			if forward {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				if _, ok := cache.Forward(ctx, dnsmessage.TypeA, "name.example.com"); !ok {
					t.Fatalf("forward: no answer, asked %v", fake.log())
				}
			} else if addrs, _ := dohDownLookup(cache, "name.example.com"); addrs != 1 {
				t.Fatalf("lookup: %d addresses, asked %v", addrs, fake.log())
			}
		})
	}
}
