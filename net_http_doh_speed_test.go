package connect

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestDohServerWeightFavorsFaster(t *testing.T) {
	fast := dohServerWeight(4, 20, 20)
	slow := dohServerWeight(4, 200, 20)
	if fast <= slow {
		t.Fatalf("faster weight %v not above slower weight %v", fast, slow)
	}
	if math.Abs(slow-(dohServerWeightFloor+4*dohSpeedWeightFloor)) > 1e-9 {
		t.Fatalf("slower weight did not reach the speed floor: got %v", slow)
	}
	if slow < dohServerWeightFloor {
		t.Fatalf("slower weight %v fell below the exploration floor %v", slow, dohServerWeightFloor)
	}
	if clamped := dohServerWeight(4, 2000, 20); math.Abs(clamped-slow) > 1e-9 {
		t.Fatalf("speed discount not clamped at floor: got %v want %v", clamped, slow)
	}
	if untimed := dohServerWeight(4, 0, 20); math.Abs(untimed-fast) > 1e-9 {
		t.Fatalf("untimed weight %v changed from old weight %v", untimed, fast)
	}
	if untried := dohServerWeight(0, 5, 20); math.Abs(untried-dohServerWeightFloor) > 1e-9 {
		t.Fatalf("untried weight %v is not the exploration floor %v", untried, dohServerWeightFloor)
	}
}

func TestServerStatsFasterLeadsMoreOftenDeterministic(t *testing.T) {
	now := time.Unix(1000, 0)
	s := newServerStats()
	fast := "https://fast.example/dns-query"
	slow := "https://slow.example/dns-query"
	for i := 0; i < 4; i++ {
		s.recordTimedAt(fast, true, 20*time.Millisecond, s.timingGeneration(), now)
		s.recordTimedAt(slow, true, 200*time.Millisecond, s.timingGeneration(), now)
	}
	if s.scoreLocked(fast, now) != s.scoreLocked(slow, now) {
		t.Fatalf("test setup scores differ: fast %v slow %v", s.scoreLocked(fast, now), s.scoreLocked(slow, now))
	}

	// A fixed deterministic draw sequence makes the frequency exact across runs.
	state := uint64(1)
	next := func() float64 {
		state = state*6364136223846793005 + 1442695040888963407
		return float64(state>>11) / float64(uint64(1)<<53)
	}
	s.draw = func(string) float64 { return next() }
	const samples = 2000
	fastFirst, slowFirst := 0, 0
	for i := 0; i < samples; i++ {
		order := s.orderAt([]string{fast, slow}, now)
		switch order[0] {
		case fast:
			fastFirst++
		case slow:
			slowFirst++
		}
	}
	if fastFirst+slowFirst != samples {
		t.Fatalf("order returned another server: fast %d slow %d", fastFirst, slowFirst)
	}
	if fastFirst <= slowFirst {
		t.Fatalf("faster server not preferred: fast %d slow %d", fastFirst, slowFirst)
	}
	if fastFirst < samples*80/100 {
		t.Fatalf("faster server led only %d/%d draws", fastFirst, samples)
	}
	if slowFirst == 0 {
		t.Fatal("slower server never drawn; exploration floor or randomness is gone")
	}

	// Equal draws sort strictly by weight, so the faster server leads.
	s.draw = func(string) float64 { return 0.5 }
	if got := s.orderAt([]string{fast, slow}, now)[0]; got != fast {
		t.Fatalf("equal draw ordered %s first, want %s", got, fast)
	}
}

func TestServerStatsTimingEWMAAndAgeOut(t *testing.T) {
	now := time.Unix(1000, 0)
	s := newServerStats()
	u := "https://1.1.1.1/dns-query"
	s.recordTimedAt(u, true, 100*time.Millisecond, s.timingGeneration(), now)
	if got := s.speedsAt(now)[u]; math.Abs(got-100) > 1e-9 {
		t.Fatalf("first timing: got %v want 100", got)
	}
	s.recordTimedAt(u, true, 20*time.Millisecond, s.timingGeneration(), now.Add(time.Second))
	want := 100 + dohLatencyAlpha*(20-100)
	if got := s.speedsAt(now.Add(time.Second))[u]; math.Abs(got-want) > 1e-9 {
		t.Fatalf("EWMA timing: got %v want %v", got, want)
	}
	scoreBefore := s.scoreLocked(u, now.Add(time.Second))
	s.recordTimedAt(u, false, 5*time.Second, s.timingGeneration(), now.Add(2*time.Second))
	if got := s.speedsAt(now.Add(2 * time.Second))[u]; math.Abs(got-want) > 1e-9 {
		t.Fatalf("failure changed timing: got %v want %v", got, want)
	}
	if got := s.scoreLocked(u, now.Add(2*time.Second)); got != scoreBefore {
		t.Fatalf("failure changed score: got %v want %v", got, scoreBefore)
	}
	later := now.Add(time.Hour + 2*time.Minute)
	s.recordTimedAt(u, true, 30*time.Millisecond, s.timingGeneration(), later)
	if got := s.speedsAt(later)[u]; math.Abs(got-30) > 1e-9 {
		t.Fatalf("stale timing mixed instead of reset: got %v want 30", got)
	}
}

func TestServerStatsTimingResetGeneration(t *testing.T) {
	now := time.Unix(1000, 0)
	s := newServerStats()
	u := "https://1.1.1.1/dns-query"
	oldGen := s.timingGeneration()
	s.recordTimedAt(u, true, 50*time.Millisecond, oldGen, now)
	if got := s.speedsAt(now)[u]; math.Abs(got-50) > 1e-9 {
		t.Fatalf("recorded timing: got %v want 50", got)
	}
	s.resetTimings()
	if got := s.speedsAt(now); len(got) != 0 {
		t.Fatalf("timings survived reset: %v", got)
	}
	scoreBefore := s.scoreLocked(u, now)
	s.recordTimedAt(u, true, 500*time.Millisecond, oldGen, now)
	if got := s.speedsAt(now); len(got) != 0 {
		t.Fatalf("stale generation sample recorded timing: %v", got)
	}
	if s.scoreLocked(u, now) <= scoreBefore {
		t.Fatal("stale generation success was not counted as success")
	}
	s.recordTimedAt(u, true, 25*time.Millisecond, s.timingGeneration(), now)
	if got := s.speedsAt(now)[u]; math.Abs(got-25) > 1e-9 {
		t.Fatalf("fresh generation timing: got %v want 25", got)
	}
}

func TestServerStatsSeedSpeeds(t *testing.T) {
	now := time.Unix(1000, 0)
	s := newServerStats()
	fast := "https://fast.example/dns-query"
	slow := "https://slow.example/dns-query"
	s.recordTimedAt(fast, true, 0, s.timingGeneration(), now)
	s.recordTimedAt(slow, true, 0, s.timingGeneration(), now)
	s.seedSpeedsAt(map[string]float64{
		fast:               10,
		slow:               100,
		"https://zero":     0,
		"https://negative": -1,
		"https://nan":      math.NaN(),
		"https://inf":      math.Inf(1),
	}, now)
	got := s.speedsAt(now)
	if len(got) != 2 || math.Abs(got[fast]-10) > 1e-9 || math.Abs(got[slow]-100) > 1e-9 {
		t.Fatalf("seeded speeds = %v, want fast 10 and slow 100 only", got)
	}
}

func TestDohCacheCloseIdleConnectionsResetsTimings(t *testing.T) {
	cache := NewDohCache(DefaultDohSettings())
	defer cache.Close()
	u := "https://1.1.1.1/dns-query"
	now := time.Now()
	cache.stats.recordTimedAt(u, true, 40*time.Millisecond, cache.stats.timingGeneration(), now)
	if got := cache.ServerSpeeds(); math.Abs(got[u]-40) > 1e-9 {
		t.Fatalf("live timing: got %v want 40", got)
	}
	cache.CloseIdleConnections()
	if got := cache.ServerSpeeds(); len(got) != 0 {
		t.Fatalf("timings survived CloseIdleConnections: %v", got)
	}
}

func TestDohCacheServerSpeedsLive(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(DohResponse{
			Status: 0,
			Answer: []DohAnswer{{Name: r.URL.Query().Get("name"), Type: 1, TTL: 300, Data: "1.1.1.1"}},
		})
	}))
	defer server.Close()
	settings := DefaultDohSettings()
	settings.DnsResolverSettings.EnableRemoteDoh = true
	settings.DnsResolverSettings.EnableLocalDoh = false
	settings.DnsResolverSettings.EnableRemoteDns = false
	settings.DnsResolverSettings.EnableLocalDns = false
	settings.DnsResolverSettings.RemoteDohServersIpv4 = []DohServer{{Url: server.URL, Format: DohFormatJson}}
	cache := NewDohCache(settings)
	defer cache.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cache.Query(ctx, "A", "live-speed.bringyour.com")
	speeds := cache.ServerSpeeds()
	if speeds[server.URL] <= 0 {
		t.Fatalf("ServerSpeeds() missing successful server: %v", speeds)
	}
}

type dohCancelBlockTransport struct {
	started   chan struct{}
	startOnce sync.Once
}

func (self *dohCancelBlockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	self.startOnce.Do(func() { close(self.started) })
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestDohCancelledLookupIsNotRecorded(t *testing.T) {
	transport := &dohCancelBlockTransport{started: make(chan struct{})}
	client := &http.Client{Transport: transport}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	u := "https://slow.example/dns-query"
	resultCh := make(chan *dohQueryResult, 1)
	go func() {
		resultCh <- dohQueryJson(ctx, client, u, "A", "example.com")
	}()
	<-transport.started
	cancel()
	result := <-resultCh
	if result.Miss || len(result.AddrTtls) != 0 || len(result.Txts) != 0 || result.Responded || result.AnyResponded {
		t.Fatalf("cancelled lookup returned a scored result: %+v", result)
	}
	stats := newServerStats()
	now := time.Unix(1000, 0)
	ok := 0 < len(result.AddrTtls) || 0 < len(result.Txts) || result.Miss
	stats.recordTimedAt(u, ok, 5*time.Second, stats.timingGeneration(), now)
	if got := stats.scoreLocked(u, now); got != 0 {
		t.Fatalf("cancelled lookup earned score %v", got)
	}
	if got := stats.speedsAt(now); len(got) != 0 {
		t.Fatalf("cancelled lookup recorded timing: %v", got)
	}
}
