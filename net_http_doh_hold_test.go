package connect

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// What one in-memory DoH server does. The zero value is silent.
type dohScript struct {
	after time.Duration
	// an address, "nxdomain", "empty", "servfail", or "fail"
	say string
}

func dohScriptClient(scripts map[string]dohScript) *http.Client {
	return &http.Client{Transport: dohRoundTripper(func(r *http.Request) (*http.Response, error) {
		script := scripts[r.URL.Hostname()]
		if script.say == "" {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		select {
		case <-time.After(script.after):
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		if script.say == "fail" {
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
		question := message.Questions[0]
		switch script.say {
		case "nxdomain":
			message.Header.RCode = dnsmessage.RCodeNameError
			// a long negative ttl, which a stub would keep the miss for
			zone := dnsmessage.MustNewName("example.com.")
			message.Authorities = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: zone, Type: dnsmessage.TypeSOA, Class: dnsmessage.ClassINET, TTL: 3600},
				Body:   &dnsmessage.SOAResource{NS: zone, MBox: zone, MinTTL: 3600},
			}}
		case "servfail":
			message.Header.RCode = dnsmessage.RCodeServerFailure
		case "empty":
		default:
			addr := netip.MustParseAddr(script.say)
			header := dnsmessage.ResourceHeader{Name: question.Name, Type: question.Type, Class: dnsmessage.ClassINET, TTL: 60}
			if question.Type == dnsmessage.TypeA && addr.Is4() {
				message.Answers = []dnsmessage.Resource{{Header: header, Body: &dnsmessage.AResource{A: addr.As4()}}}
			} else if question.Type == dnsmessage.TypeAAAA && addr.Is6() {
				message.Answers = []dnsmessage.Resource{{Header: header, Body: &dnsmessage.AAAAResource{AAAA: addr.As16()}}}
			}
		}
		out, err := message.Pack()
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: io.NopCloser(bytes.NewReader(out))}, nil
	})}
}

// The scripts of the defaults d1..d4 and the backups b1, b2.
func dohScripts(defaults dohScript, backups dohScript) map[string]dohScript {
	return map[string]dohScript{
		"d1": defaults, "d2": defaults, "d3": defaults, "d4": defaults,
		"b1": backups, "b2": backups,
	}
}

func dohScriptTest(t *testing.T, down bool, scripts map[string]dohScript, body func(*testing.T, *DohCache)) {
	synctest.Test(t, func(t *testing.T) {
		cache := NewDohCache(dohDownSettings())
		defer cache.Close()
		cache.httpClient = dohScriptClient(scripts)
		cache.bootstrapLookupIP = func(context.Context, string, string) ([]net.IP, error) {
			return nil, errors.New("no system resolver")
		}
		if down {
			cache.primaryState.observe(time.Now(), false, true)
		}
		body(t, cache)
		synctest.Wait()
	})
}

func dohScriptQuery(cache *DohCache, timeout time.Duration, recordType string, name string) (addrs []netip.Addr, authoritative bool, took time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	addrs, authoritative = cache.QueryResult(ctx, recordType, name)
	took = time.Since(start)
	synctest.Wait()
	return
}

func dohCached(cache *DohCache, recordType string, name string) bool {
	cache.stateLock.Lock()
	defer cache.stateLock.Unlock()
	return cache.queryResultExpiration[NewDohKey(recordType, name)] != nil
}

// With d1 the probed default, each case has a later stage say "no address"
// while an earlier one can still answer.
func dohLaterStageCases(none string) map[string]map[string]dohScript {
	slow := dohScript{after: 3 * time.Second, say: "192.0.2.1"}
	no := dohScript{say: none}
	fail := dohScript{say: "fail"}
	// the backups answer first
	backup := dohScripts(dohScript{}, no)
	backup["d1"] = slow
	// the backups fail, then the other defaults answer first
	rest := dohScripts(no, fail)
	rest["d1"] = slow
	// the probe fails, and the other defaults answer before the backups
	restBeforeBackup := dohScripts(no, dohScript{after: 4 * time.Second, say: "192.0.2.1"})
	restBeforeBackup["d1"] = fail
	return map[string]map[string]dohScript{
		"backup":             backup,
		"rest":               rest,
		"rest before backup": restBeforeBackup,
	}
}

func TestDohDownLaterStageNoAddressKeepsEarlierStage(t *testing.T) {
	for _, none := range []string{"nxdomain", "empty"} {
		for name, scripts := range dohLaterStageCases(none) {
			dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
				addrs, _, took := dohScriptQuery(cache, 15*time.Second, "A", "name.example.com")
				if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) {
					t.Errorf("%s %s: got %v after %s", name, none, addrs, took)
				}
			})
			dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				response, ok := cache.Forward(ctx, dnsmessage.TypeA, "name.example.com")
				if !ok || len(parseDohWire(response, dnsmessage.TypeA).AddrTtls) != 1 {
					t.Errorf("forward %s %s: ok=%t, no address", name, none, ok)
				}
			})
		}
	}
}

// A SERVFAIL from the probed default after a held backup NXDOMAIN still
// waits for the remaining defaults, and prefers a held miss over SERVFAIL if
// the remaining defaults also fail.
func TestDohDownServfailAfterHeldBackupMissWaitsForRest(t *testing.T) {
	scripts := dohScripts(dohScript{say: "192.0.2.1"}, dohScript{say: "nxdomain"})
	scripts["d1"] = dohScript{after: 2 * time.Second, say: "servfail"}
	dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
		addrs, _, _ := dohScriptQuery(cache, 15*time.Second, "A", "name.example.com")
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) {
			t.Errorf("query: got %v, want the other defaults' answer", addrs)
		}
	})
	dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
		response, ok := cache.Forward(t.Context(), dnsmessage.TypeA, "name.example.com")
		if !ok || len(parseDohWire(response, dnsmessage.TypeA).AddrTtls) != 1 {
			t.Errorf("forward: ok=%t, want the other defaults' answer", ok)
		}
	})
	// When the other defaults also fail, the held backup NXDOMAIN beats SERVFAIL.
	allFail := dohScripts(dohScript{say: "fail"}, dohScript{say: "nxdomain"})
	allFail["d1"] = dohScript{after: 2 * time.Second, say: "servfail"}
	dohScriptTest(t, true, allFail, func(t *testing.T, cache *DohCache) {
		_, authoritative, _ := dohScriptQuery(cache, 15*time.Second, "A", "name.example.com")
		if !authoritative {
			t.Error("query: held backup NXDOMAIN was lost to SERVFAIL")
		}
	})
}

// A backup reply with no answer (SERVFAIL or NXDOMAIN) while defaults are
// marked down still asks the remaining defaults, and a silent probe with a
// backup SERVFAIL is bounded by the miss cap instead of waiting for the full
// request timeout.
func TestDohDownBackupNoAnswerAsksRemainingDefaults(t *testing.T) {
	for _, probe := range []struct {
		name   string
		script dohScript
	}{
		{"probe fail", dohScript{say: "fail"}},
		{"probe silent", dohScript{}},
	} {
		for _, backup := range []string{"servfail", "nxdomain"} {
			scripts := dohScripts(dohScript{say: "192.0.2.1"}, dohScript{say: backup})
			scripts["d1"] = probe.script
			dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
				addrs, _, took := dohScriptQuery(cache, 15*time.Second, "A", "name.example.com")
				if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) {
					t.Errorf("%s + backup %s query: got %v after %s, want remaining defaults' answer", probe.name, backup, addrs, took)
				}
			})
			dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				response, ok := cache.Forward(ctx, dnsmessage.TypeA, "name.example.com")
				if !ok || len(parseDohWire(response, dnsmessage.TypeA).AddrTtls) != 1 {
					t.Errorf("%s + backup %s forward: ok=%t, want remaining defaults' answer", probe.name, backup, ok)
				}
			})
		}
	}
	// When the probe is silent, backups return SERVFAIL, and the remaining
	// defaults fail, the lookup ends at the cap instead of waiting 15s.
	scripts := dohScripts(dohScript{say: "fail"}, dohScript{say: "servfail"})
	scripts["d1"] = dohScript{}
	dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
		addrs, authoritative, took := dohScriptQuery(cache, 15*time.Second, "A", "name.example.com")
		if len(addrs) != 0 || authoritative || took > dohMissHoldCap+3*time.Second {
			t.Errorf("silent probe + backup servfail: got %v authoritative=%t after %s, want bounded failure", addrs, authoritative, took)
		}
	})
}

// The negative TTL of a raw response's SOA record, as a stub reads it.
func dohNegativeTtl(t *testing.T, response []byte) time.Duration {
	var message dnsmessage.Message
	if err := message.Unpack(response); err != nil {
		t.Fatal(err)
	}
	for _, authority := range message.Authorities {
		if soa, ok := authority.Body.(*dnsmessage.SOAResource); ok {
			return time.Duration(min(authority.Header.TTL, soa.MinTTL)) * time.Second
		}
	}
	t.Fatal("no SOA record")
	return 0
}

// A "no address" is held for an earlier server only for dohMissHoldCap after
// it arrives, also when its own group still waits for a silent server. What the
// cap ended is kept briefly.
func TestDohDownHeldMissEndsAtTheCap(t *testing.T) {
	// the backups start after the head start
	allBackups := dohScripts(dohScript{}, dohScript{say: "nxdomain"})
	oneBackup := dohScripts(dohScript{}, dohScript{})
	oneBackup["b1"] = dohScript{say: "nxdomain"}
	for name, scripts := range map[string]map[string]dohScript{
		"every backup":                 allBackups,
		"one backup, the other silent": oneBackup,
	} {
		dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
			addrs, authoritative, took := dohScriptQuery(cache, 15*time.Second, "A", "name.example.com")
			if len(addrs) != 0 || !authoritative || took < dohMissHoldCap || dohMissHoldCap+2*time.Second < took {
				t.Errorf("%s: got %v authoritative=%t after %s", name, addrs, authoritative, took)
			}
			if !dohCached(cache, "A", "name.example.com") {
				t.Errorf("%s: not cached", name)
			}
			time.Sleep(cache.settings.MinCacheTtl + time.Second)
			public := dohScript{say: "192.0.2.1"}
			cache.httpClient = dohScriptClient(dohScripts(public, public))
			addrs, _, _ = dohScriptQuery(cache, 15*time.Second, "A", "name.example.com")
			if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) {
				t.Errorf("%s: got %v after the minimum ttl", name, addrs)
			}
		})
	}
	dohScriptTest(t, true, allBackups, func(t *testing.T, cache *DohCache) {
		start := time.Now()
		response, ok := cache.Forward(t.Context(), dnsmessage.TypeA, "name.example.com")
		took := time.Since(start)
		if !ok || !parseDohWire(response, dnsmessage.TypeA).Miss || took < dohMissHoldCap || dohMissHoldCap+2*time.Second < took {
			t.Fatalf("forward: ok=%t after %s, want the NXDOMAIN at the cap", ok, took)
		}
		if ttl := dohNegativeTtl(t, response); cache.settings.MinCacheTtl < ttl {
			t.Errorf("forward: negative ttl %s", ttl)
		}
	})
}

// A held miss that ends at a shorter DoH reserve deadline is still capped
// to MinCacheTtl, and Forward clamps its negative TTL.
func TestDohDownHeldMissAtReserveDeadlineIsBrief(t *testing.T) {
	scripts := dohScripts(dohScript{}, dohScript{say: "nxdomain"})
	dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
		cache.settings.BootstrapPlainDnsDomains = []string{"example.com"}
		dohScriptQuery(cache, 5*time.Second, "A", "name.example.com")
		time.Sleep(cache.settings.MinCacheTtl + time.Second)
		public := dohScript{say: "192.0.2.1"}
		cache.httpClient = dohScriptClient(dohScripts(public, public))
		addrs, _, _ := dohScriptQuery(cache, 15*time.Second, "A", "name.example.com")
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) {
			t.Errorf("got %v, held miss lasted past MinCacheTtl", addrs)
		}
	})
	slowBackup := dohScripts(dohScript{}, dohScript{after: 2 * time.Second, say: "nxdomain"})
	dohScriptTest(t, true, slowBackup, func(t *testing.T, cache *DohCache) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		response, ok := cache.Forward(ctx, dnsmessage.TypeA, "name.example.com")
		if !ok {
			t.Fatal("forward: expected held NXDOMAIN at deadline")
		}
		if ttl := dohNegativeTtl(t, response); cache.settings.MinCacheTtl < ttl {
			t.Errorf("forward: negative ttl %s, want <= %s", ttl, cache.settings.MinCacheTtl)
		}
	})
}

// A lookup shorter than the cap ends at its deadline, and nothing is cached.
func TestDohDownHeldMissEndsAtTheDeadline(t *testing.T) {
	scripts := dohScripts(dohScript{}, dohScript{say: "nxdomain"})
	dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
		addrs, authoritative, took := dohScriptQuery(cache, 2*time.Second, "A", "name.example.com")
		if len(addrs) != 0 || !authoritative || took != 2*time.Second {
			t.Errorf("got %v authoritative=%t after %s, want the miss at the deadline", addrs, authoritative, took)
		}
		if dohCached(cache, "A", "name.example.com") {
			t.Error("cached")
		}
	})
}

// A public address that arrives before the cap ends still wins.
func TestDohDownPublicAnswerWithinTheCapWins(t *testing.T) {
	scripts := dohScripts(dohScript{}, dohScript{say: "nxdomain"})
	// the backups answer after about a second
	scripts["d1"] = dohScript{after: dohMissHoldCap, say: "192.0.2.1"}
	dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
		addrs, _, took := dohScriptQuery(cache, 15*time.Second, "A", "name.example.com")
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) {
			t.Errorf("got %v after %s", addrs, took)
		}
	})
}

// A miss with no earlier stage left ends at once.
func TestDohDownMissEndsAtOnceAfterEarlierStages(t *testing.T) {
	scripts := dohScripts(dohScript{say: "fail"}, dohScript{say: "nxdomain"})
	dohScriptTest(t, true, scripts, func(t *testing.T, cache *DohCache) {
		_, authoritative, took := dohScriptQuery(cache, 15*time.Second, "A", "name.example.com")
		// the backups run one stagger apart, then the remaining three defaults
		// fail one stagger apart, ending before dohMissHoldCap
		if !authoritative || took != 3*cache.settings.DohServerStagger {
			t.Errorf("authoritative=%t after %s", authoritative, took)
		}
		// no cap ended this one, so it keeps the fallback lifetime (60s)
		time.Sleep(cache.settings.MinCacheTtl + time.Second)
		if _, authoritative, took = dohScriptQuery(cache, 15*time.Second, "A", "name.example.com"); !authoritative || took != 0 {
			t.Errorf("not cached: authoritative=%t after %s", authoritative, took)
		}
	})
}

const dohPlatformTestName = "api.bringyour.com"

var dohPrivateTestAddrs = map[string]string{"A": "10.0.0.1", "AAAA": "fd00::1"}

// A private answer is used when no server gives a public one, without waiting
// out the stagger or a silent server.
func TestDohPlatformNamePrivateAnswerIsTheLastResort(t *testing.T) {
	for recordType, private := range dohPrivateTestAddrs {
		answer := dohScript{after: 10 * time.Millisecond, say: private}
		nxdomain := dohScript{after: 10 * time.Millisecond, say: "nxdomain"}
		oneDefault := dohScripts(nxdomain, nxdomain)
		oneDefault["d3"] = answer
		oneBackup := dohScripts(dohScript{}, dohScript{})
		oneBackup["b2"] = answer
		for _, test := range []struct {
			name    string
			scripts map[string]dohScript
			limit   time.Duration
		}{
			{"every server", dohScripts(answer, answer), time.Second},
			{"defaults only", dohScripts(answer, nxdomain), time.Second},
			// the private one may be launched last, three staggers in
			{"one default, others say no", oneDefault, 3 * time.Second},
			{"defaults, silent backups", dohScripts(answer, dohScript{}), 2 * time.Second},
			{"one backup, others silent", oneBackup, 6 * time.Second},
		} {
			for _, down := range []bool{false, true} {
				// silent defaults not yet marked down use the whole deadline
				if !down && test.name == "one backup, others silent" {
					continue
				}
				dohScriptTest(t, down, test.scripts, func(t *testing.T, cache *DohCache) {
					addrs, authoritative, took := dohScriptQuery(cache, 15*time.Second, recordType, dohPlatformTestName)
					if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr(private)}) || !authoritative || test.limit < took {
						t.Errorf("%s %s down=%t: got %v authoritative=%t after %s", recordType, test.name, down, addrs, authoritative, took)
					}
				})
			}
		}
	}
}

// A public address from any server wins over private ones.
func TestDohPlatformNamePublicAnswerBeatsPrivate(t *testing.T) {
	private := dohScript{after: 10 * time.Millisecond, say: "10.0.0.1"}
	public := dohScript{after: 500 * time.Millisecond, say: "192.0.2.1"}
	oneDefault := dohScripts(private, private)
	oneDefault["d4"] = public
	oneBackup := dohScripts(private, private)
	oneBackup["b2"] = public
	for name, scripts := range map[string]map[string]dohScript{
		"one default": oneDefault,
		"one backup":  oneBackup,
		"backups":     dohScripts(private, public),
	} {
		for _, down := range []bool{false, true} {
			dohScriptTest(t, down, scripts, func(t *testing.T, cache *DohCache) {
				addrs, _, took := dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
				if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) || 3*time.Second < took {
					t.Errorf("%s down=%t: got %v after %s", name, down, addrs, took)
				}
			})
		}
	}
}

// A sinkholed lookup does not replace a public address the cache still holds.
func TestDohPlatformNameStalePublicBeatsPrivate(t *testing.T) {
	scripts := dohScripts(dohScript{say: "192.0.2.1"}, dohScript{say: "fail"})
	dohScriptTest(t, false, scripts, func(t *testing.T, cache *DohCache) {
		dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
		time.Sleep(2 * time.Minute)
		cache.httpClient = dohScriptClient(dohScripts(dohScript{say: "10.0.0.1"}, dohScript{say: "10.0.0.1"}))
		addrs, _, _ := dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) {
			t.Errorf("got %v, want the stale public address", addrs)
		}
	})
}

// The system resolver step still runs for a platform name: its public address
// wins, and a silent one is not waited for.
func TestDohPlatformNamePrivateAnswerAndSystemResolver(t *testing.T) {
	private := dohScript{say: "10.0.0.1"}
	for _, test := range []struct {
		name   string
		system string
		want   string
	}{
		{"public", "192.0.2.1", "192.0.2.1"},
		{"silent", "", "10.0.0.1"},
	} {
		dohScriptTest(t, false, dohScripts(private, private), func(t *testing.T, cache *DohCache) {
			cache.settings.BootstrapPlainDnsDomains = []string{"bringyour.com"}
			cache.bootstrapLookupIP = func(ctx context.Context, _ string, _ string) ([]net.IP, error) {
				if test.system == "" {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return []net.IP{net.ParseIP(test.system)}, nil
			}
			addrs, authoritative, took := dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
			if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr(test.want)}) || !authoritative || 2*time.Second < took {
				t.Errorf("%s: got %v authoritative=%t after %s", test.name, addrs, authoritative, took)
			}
		})
	}
}

// The last resort is asked again soon, so a sinkhole does not stick for its TTL.
func TestDohPlatformNamePrivateAnswerIsKeptBriefly(t *testing.T) {
	private := dohScript{say: "10.0.0.1"}
	dohScriptTest(t, false, dohScripts(private, private), func(t *testing.T, cache *DohCache) {
		dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
		time.Sleep(cache.settings.MinCacheTtl + time.Second)
		public := dohScript{say: "192.0.2.1"}
		cache.httpClient = dohScriptClient(dohScripts(public, public))
		addrs, _, _ := dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) {
			t.Errorf("got %v, want the public address", addrs)
		}
	})
}

// One-shot lookups, which the extender bootstrap uses, keep the last resort.
func TestDohOneShotKeepsPrivatePlatformAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		answer := dohScript{say: "10.0.0.1"}
		addrs := DohQueryWithClient(t.Context(), dohScriptClient(dohScripts(answer, answer)), 4, "A", dohDownSettings(), dohPlatformTestName)
		if _, ok := addrs[netip.MustParseAddr("10.0.0.1")]; !ok || len(addrs) != 1 {
			t.Errorf("got %v", addrs)
		}
		synctest.Wait()
	})
}
