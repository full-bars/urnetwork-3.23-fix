package connect

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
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
		cache.primaryState.observe(false, true)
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
		allowed := []string{"1.1.1.1", "8.8.8.8", "9.9.9.9", "208.67.222.222", "86.54.11.100", "94.140.14.140"}
		// every server silent, then the two backups answering
		for i, modes := range []map[string]int{{}, {"86.54.11.100": dohFakeAnswer, "94.140.14.140": dohFakeAnswer}} {
			cache.primaryState.observe(false, true)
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
