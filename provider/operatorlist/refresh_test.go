package operatorlist

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testListTwo = testListOne + `  - domain: operator-two.example
    api_url: https://api.operator-two.example
    connect_url: wss://connect.operator-two.example
`

// Serves whatever the test last set; each request reports itself.
type testPublisher struct {
	stateLock sync.Mutex
	status    int
	body      string
}

func (self *testPublisher) set(status int, body string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.status, self.body = status, body
}

func (self *testPublisher) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	self.stateLock.Lock()
	status, body := self.status, self.body
	self.stateLock.Unlock()
	writer.WriteHeader(status)
	_, _ = writer.Write([]byte(body))
}

// Starts a refresher whose completed refreshes are delivered on a channel, so
// tests wait on actual fetch outcomes instead of time.
func startTestRefresher(t *testing.T, settings RefreshSettings) (*Refresher, chan error) {
	t.Helper()
	refreshes := make(chan error, 16)
	refresher, err := newRefresher(t.Context(), settings, refresherHooks{afterRefresh: func(err error) { refreshes <- err }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(refresher.Close)
	return refresher, refreshes
}

func nextRefresh(t *testing.T, refreshes chan error) error {
	t.Helper()
	select {
	case err := <-refreshes:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("refresh did not complete")
		return nil
	}
}

func TestRefresherPublishesChangesAndKeepsTheLastGoodList(t *testing.T) {
	signer := newTestSigner(t)
	listOne, listTwo := signer.sign(t, testListOne, 1), signer.sign(t, testListTwo, 2)
	publisher := &testPublisher{}
	publisher.set(http.StatusOK, listOne)
	server := httptest.NewServer(publisher)
	defer server.Close()
	cachePath := filepath.Join(t.TempDir(), "operators.yml")
	refresher, refreshes := startTestRefresher(t, RefreshSettings{Url: server.URL, Interval: time.Hour, CachePath: cachePath, Signer: signer.address})
	if err := nextRefresh(t, refreshes); err != nil {
		t.Fatal(err)
	}
	first, update := refresher.Snapshot()
	if first == nil || first.Cached || len(first.List.Operators) != 1 || !first.Signed || first.Serial != 1 {
		t.Fatalf("first fetch not published: %+v", first)
	}
	if raw, err := os.ReadFile(cachePath); err != nil || string(raw) != listOne {
		t.Fatalf("first fetch not cached: %q %v", raw, err)
	}

	publisher.set(http.StatusServiceUnavailable, "unavailable")
	refresher.trigger <- struct{}{}
	if err := nextRefresh(t, refreshes); err == nil || refresher.LastError() == nil {
		t.Fatal("unavailable publisher reported success")
	}
	publisher.set(http.StatusOK, "schema: urnetwork-operators-v1\noperators: []\n")
	refresher.trigger <- struct{}{}
	if err := nextRefresh(t, refreshes); err == nil {
		t.Fatal("invalid publication reported success")
	}
	if current, _ := refresher.Snapshot(); current != first {
		t.Fatal("a failed refresh replaced the last good list")
	}
	select {
	case <-update:
		t.Fatal("a failed refresh notified consumers")
	default:
	}

	publisher.set(http.StatusOK, listOne)
	refresher.trigger <- struct{}{}
	if err := nextRefresh(t, refreshes); err != nil || refresher.LastError() != nil {
		t.Fatal("recovered publisher still failing", err)
	}
	if current, _ := refresher.Snapshot(); current != first {
		t.Fatal("unchanged bytes republished the list")
	}

	publisher.set(http.StatusOK, listTwo)
	refresher.trigger <- struct{}{}
	if err := nextRefresh(t, refreshes); err != nil {
		t.Fatal(err)
	}
	<-update
	second, _ := refresher.Snapshot()
	if second == first || len(second.List.Operators) != 2 || second.Serial != 2 {
		t.Fatalf("changed list not published: %+v", second)
	}
	if raw, err := os.ReadFile(cachePath); err != nil || string(raw) != listTwo {
		t.Fatalf("changed list not cached: %q %v", raw, err)
	}
	if info, err := os.Stat(cachePath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("cache is not private: %v %v", info, err)
	}
}

func TestRefresherResumesFromCacheWhenThePublisherIsUnavailable(t *testing.T) {
	signer := newTestSigner(t)
	listTwo := signer.sign(t, testListTwo, 2)
	publisher := &testPublisher{}
	publisher.set(http.StatusServiceUnavailable, "unavailable")
	server := httptest.NewServer(publisher)
	defer server.Close()
	cachePath := filepath.Join(t.TempDir(), "operators.yml")
	if err := os.WriteFile(cachePath, []byte(listTwo), 0600); err != nil {
		t.Fatal(err)
	}
	refresher, refreshes := startTestRefresher(t, RefreshSettings{Url: server.URL, Interval: time.Hour, CachePath: cachePath, Signer: signer.address})
	snapshot, err := refresher.Wait(t.Context())
	if err != nil || !snapshot.Cached || len(snapshot.List.Operators) != 2 || !snapshot.Signed || snapshot.Serial != 2 {
		t.Fatalf("cached list not resumed: %+v %v", snapshot, err)
	}
	if err := nextRefresh(t, refreshes); err == nil {
		t.Fatal("unavailable publisher reported success")
	}
	publisher.set(http.StatusOK, listTwo)
	refresher.trigger <- struct{}{}
	if err := nextRefresh(t, refreshes); err != nil {
		t.Fatal(err)
	}
	if confirmed, _ := refresher.Snapshot(); confirmed.Cached || confirmed.Sha256 != snapshot.Sha256 {
		t.Fatalf("matching fetch did not confirm the cached list: %+v", confirmed)
	}
}

func TestRefresherIgnoresAnInvalidCache(t *testing.T) {
	publisher := &testPublisher{}
	publisher.set(http.StatusServiceUnavailable, "unavailable")
	server := httptest.NewServer(publisher)
	defer server.Close()
	cachePath := filepath.Join(t.TempDir(), "operators.yml")
	if err := os.WriteFile(cachePath, []byte("not: a list\n"), 0600); err != nil {
		t.Fatal(err)
	}
	refresher, refreshes := startTestRefresher(t, RefreshSettings{Url: server.URL, Interval: time.Hour, CachePath: cachePath})
	if err := nextRefresh(t, refreshes); err == nil {
		t.Fatal("unavailable publisher reported success")
	}
	if snapshot, _ := refresher.Snapshot(); snapshot != nil {
		t.Fatalf("invalid cache published: %+v", snapshot)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := refresher.Wait(ctx); err == nil {
		t.Fatal("wait returned without a list")
	}
}

func TestRefresherRefusesOversizedPublications(t *testing.T) {
	publisher := &testPublisher{}
	signer := newTestSigner(t)
	publisher.set(http.StatusOK, signer.sign(t, testListOne, 1)+"# "+strings.Repeat("x", MaximumBytes)+"\n")
	server := httptest.NewServer(publisher)
	defer server.Close()
	refresher, refreshes := startTestRefresher(t, RefreshSettings{Url: server.URL, Interval: time.Hour, Signer: signer.address})
	if err := nextRefresh(t, refreshes); err == nil {
		t.Fatal("oversized publication admitted")
	}
	if snapshot, _ := refresher.Snapshot(); snapshot != nil {
		t.Fatal("oversized publication published")
	}
}

func TestLoadFallsBackToTheCache(t *testing.T) {
	signer := newTestSigner(t)
	publisher := &testPublisher{}
	publisher.set(http.StatusOK, signer.sign(t, testListOne, 1))
	server := httptest.NewServer(publisher)
	defer server.Close()
	cachePath := filepath.Join(t.TempDir(), "operators.yml")
	settings := RefreshSettings{Url: server.URL, CachePath: cachePath, Signer: signer.address}
	fetched, err := Load(t.Context(), settings)
	if err != nil || fetched.Cached || len(fetched.List.Operators) != 1 {
		t.Fatalf("load did not fetch: %+v %v", fetched, err)
	}
	publisher.set(http.StatusBadGateway, "down")
	cached, err := Load(t.Context(), settings)
	if err != nil || !cached.Cached || cached.Sha256 != fetched.Sha256 {
		t.Fatalf("load did not fall back to the cache: %+v %v", cached, err)
	}
	if _, err := Load(t.Context(), RefreshSettings{Url: server.URL, Signer: signer.address}); err == nil {
		t.Fatal("load without a cache hid the fetch failure")
	}
}

func TestRefresherRefusesUnsafeSettings(t *testing.T) {
	for _, settings := range []RefreshSettings{
		{Url: "http://ur.example/operators.yml", Interval: time.Hour},
		{Url: "https://user:secret@ur.example/operators.yml", Interval: time.Hour},
		{Url: "ftp://ur.example/operators.yml", Interval: time.Hour},
		{Url: "https://ur.example/operators.yml", Interval: time.Second},
	} {
		if refresher, err := NewRefresher(t.Context(), settings); err == nil {
			refresher.Close()
			t.Errorf("unsafe settings admitted: %+v", settings)
		}
	}
}

func TestDomainStateDirSeparatesOperators(t *testing.T) {
	if got := DomainStateDir("/var/lib/miner", "operator-one.example"); got != filepath.Join("/var/lib/miner", "operators", "operator-one.example") {
		t.Fatalf("unexpected operator state directory %q", got)
	}
}

// Collects what a refresher or Load logs.
type testLog struct {
	stateLock sync.Mutex
	lines     []string
}

func (self *testLog) log(line string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lines = append(self.lines, line)
}

func (self *testLog) all() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]string(nil), self.lines...)
}

// Miners send an operator's credentials to the endpoints the list names, so a
// list that anyone who can change ur.xyz could write is not taken: an
// unsigned list is refused, and with no list held there is none to use.
func TestLoadRefusesAnUnsignedList(t *testing.T) {
	publisher := &testPublisher{}
	publisher.set(http.StatusOK, testListOne)
	server := httptest.NewServer(publisher)
	defer server.Close()
	if snapshot, err := Load(t.Context(), RefreshSettings{Url: server.URL, CachePath: filepath.Join(t.TempDir(), "operators.yml")}); err == nil {
		t.Fatalf("an unsigned list was taken: %+v", snapshot)
	}
}

// Unsigned, tampered, foreign-signed, older and conflicting lists are each
// refused and logged once, and the last good list stays in use and in the
// cache. A later serial is taken.
func TestRefresherRefusesListsItCannotTrustAndKeepsTheLastGood(t *testing.T) {
	signer := newTestSigner(t)
	listOne, listTwo := signer.sign(t, testListOne, 1), signer.sign(t, testListTwo, 2)
	publisher := &testPublisher{}
	publisher.set(http.StatusOK, listTwo)
	server := httptest.NewServer(publisher)
	defer server.Close()
	cachePath := filepath.Join(t.TempDir(), "operators.yml")
	log := &testLog{}
	refresher, refreshes := startTestRefresher(t, RefreshSettings{Url: server.URL, Interval: time.Hour, CachePath: cachePath, Signer: signer.address, Log: log.log})
	if err := nextRefresh(t, refreshes); err != nil {
		t.Fatal(err)
	}
	held, _ := refresher.Snapshot()
	for name, raw := range map[string]string{
		"unsigned":       testListTwo,
		"tampered":       strings.Replace(listTwo, "https://api.operator-two.example", "https://api2.operator-two.example", 1),
		"another key":    newTestSigner(t).sign(t, testListTwo, 3),
		"older serial":   listOne,
		"same serial":    signer.sign(t, testListOne, 2),
		"another serial": strings.Replace(listTwo, "# serial: 2", "# serial: 3", 1),
	} {
		publisher.set(http.StatusOK, raw)
		for range 2 {
			refresher.trigger <- struct{}{}
			err := nextRefresh(t, refreshes)
			var refusal *RefusedError
			if !errors.As(err, &refusal) {
				t.Fatalf("%s: not refused: %v", name, err)
			}
		}
		if current, _ := refresher.Snapshot(); current != held {
			t.Fatalf("%s: replaced the list held", name)
		}
		if cached, err := os.ReadFile(cachePath); err != nil || string(cached) != listTwo {
			t.Fatalf("%s: replaced the cache: %v", name, err)
		}
	}
	lines := log.all()
	if len(lines) != 6 {
		t.Fatalf("each refusal must log once, got %d lines:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	for _, line := range lines {
		if !strings.Contains(line, "refused") || !strings.Contains(line, "Keeping the list held: serial 2") {
			t.Fatalf("refusal line does not say what is kept: %s", line)
		}
	}
	listThree := signer.sign(t, testListOne, 3)
	publisher.set(http.StatusOK, listThree)
	refresher.trigger <- struct{}{}
	if err := nextRefresh(t, refreshes); err != nil {
		t.Fatal(err)
	}
	if current, _ := refresher.Snapshot(); current.Serial != 3 || len(current.List.Operators) != 1 {
		t.Fatalf("a later serial was not taken: %+v", current)
	}
}

// A miner that updates from a release before signed lists holds an unsigned
// cache. It keeps serving those operators, takes no unsigned list from the
// network, and moves to the first signed list.
func TestRefresherKeepsAnUnsignedCacheUntilASignedListArrives(t *testing.T) {
	signer := newTestSigner(t)
	publisher := &testPublisher{}
	publisher.set(http.StatusOK, testListTwo)
	server := httptest.NewServer(publisher)
	defer server.Close()
	cachePath := filepath.Join(t.TempDir(), "operators.yml")
	if err := os.WriteFile(cachePath, []byte(testListOne), 0600); err != nil {
		t.Fatal(err)
	}
	log := &testLog{}
	refresher, refreshes := startTestRefresher(t, RefreshSettings{Url: server.URL, Interval: time.Hour, CachePath: cachePath, Signer: signer.address, Log: log.log})
	cached, err := refresher.Wait(t.Context())
	if err != nil || cached.Signed || len(cached.List.Operators) != 1 {
		t.Fatalf("the unsigned cache was not kept: %+v %v", cached, err)
	}
	if err := nextRefresh(t, refreshes); err == nil {
		t.Fatal("an unsigned list was taken from the network")
	}
	if current, _ := refresher.Snapshot(); current != cached {
		t.Fatal("an unsigned list replaced the cache")
	}
	signed := signer.sign(t, testListTwo, 1)
	publisher.set(http.StatusOK, signed)
	refresher.trigger <- struct{}{}
	if err := nextRefresh(t, refreshes); err != nil {
		t.Fatal(err)
	}
	if current, _ := refresher.Snapshot(); !current.Signed || len(current.List.Operators) != 2 {
		t.Fatalf("the signed list was not taken: %+v", current)
	}
	if raw, err := os.ReadFile(cachePath); err != nil || string(raw) != signed {
		t.Fatalf("the signed list was not cached: %v", err)
	}
	if lines := log.all(); len(lines) != 2 || !strings.Contains(lines[0], "is unsigned") || !strings.Contains(lines[1], "unsigned list cached before lists were signed") {
		t.Fatalf("log: %q", lines)
	}
}

func TestRefresherIgnoresACacheSignedByAnotherKey(t *testing.T) {
	signer := newTestSigner(t)
	publisher := &testPublisher{}
	publisher.set(http.StatusServiceUnavailable, "unavailable")
	server := httptest.NewServer(publisher)
	defer server.Close()
	cachePath := filepath.Join(t.TempDir(), "operators.yml")
	if err := os.WriteFile(cachePath, []byte(newTestSigner(t).sign(t, testListOne, 5)), 0600); err != nil {
		t.Fatal(err)
	}
	refresher, refreshes := startTestRefresher(t, RefreshSettings{Url: server.URL, Interval: time.Hour, CachePath: cachePath, Signer: signer.address})
	if err := nextRefresh(t, refreshes); err == nil {
		t.Fatal("unavailable publisher reported success")
	}
	if snapshot, _ := refresher.Snapshot(); snapshot != nil {
		t.Fatalf("a cache signed by another key was published: %+v", snapshot)
	}
}

func TestLoadRefusesAnOlderListAndUsesTheCache(t *testing.T) {
	signer := newTestSigner(t)
	publisher := &testPublisher{}
	publisher.set(http.StatusOK, signer.sign(t, testListTwo, 2))
	server := httptest.NewServer(publisher)
	defer server.Close()
	log := &testLog{}
	settings := RefreshSettings{Url: server.URL, CachePath: filepath.Join(t.TempDir(), "operators.yml"), Signer: signer.address, Log: log.log}
	if _, err := Load(t.Context(), settings); err != nil {
		t.Fatal(err)
	}
	publisher.set(http.StatusOK, signer.sign(t, testListOne, 1))
	snapshot, err := Load(t.Context(), settings)
	if err != nil || !snapshot.Cached || snapshot.Serial != 2 || len(snapshot.List.Operators) != 2 {
		t.Fatalf("an older list replaced the cache: %+v %v", snapshot, err)
	}
	if lines := log.all(); len(lines) != 1 || !strings.Contains(lines[0], "older than the serial 2") {
		t.Fatalf("log: %q", lines)
	}
}
