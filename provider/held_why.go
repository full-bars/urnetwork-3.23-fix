package main

// Why the platform holds a client at the client limit. A client the limit
// closed can ask GET /network/provider-status with its own token, also while
// it is not connected. The answer says whether its last network check trial
// failed, on what, and when the next one may start.
//
// Only held clients are asked about, one request at a time, and each at most
// once in 5 minutes. A server that sends no check_trial adds no output at all.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

const (
	heldWhyFileName = "held_why.json"

	heldWhyGap            = 2 * time.Second
	heldWhyReask          = 5 * time.Minute
	heldWhyAnswerTTL      = 6 * time.Hour
	heldWhyRequestTimeout = 10 * time.Second
	heldWhyThrottleWait   = 15 * time.Minute
	heldWhyBackoffMin     = time.Minute
	heldWhyBackoffMax     = 30 * time.Minute
	heldWhyErrorsInARow   = 3
	// the file is written at most this often, and at least every
	// heldWhyWriteEvery while clients are held, so a reader can tell a live
	// file from a left over one
	heldWhyWriteGap   = 10 * time.Second
	heldWhyWriteEvery = time.Minute
	heldWhyLogEvery   = 5 * time.Minute

	heldCauseNetworkChecks = "network_checks"
	heldCauseReliability   = "reliability"
	heldCauseUnknown       = "unknown"
)

// SnapshotHeldWhy is the held clients per cause, for status and top. The
// counts are the proxies. Direct is the cause of a held direct connection,
// empty while direct is not held.
type SnapshotHeldWhy struct {
	NetworkChecks int    `json:"network_checks,omitempty"`
	Reliability   int    `json:"reliability,omitempty"`
	Unknown       int    `json:"unknown,omitempty"`
	Direct        string `json:"direct,omitempty"`
}

// heldWhyFile is held_why.json, read by `urnet-tools proxy doctor`. It holds
// no token, client id or proxy login.
type heldWhyFile struct {
	Updated string          `json:"updated"`
	Clients []heldWhyClient `json:"clients"`
}

type heldWhyClient struct {
	Proxy         string `json:"proxy"` // host:port, or "direct"
	ProxyId       int    `json:"proxy_id,omitempty"`
	Cause         string `json:"cause"`
	CheckStatus   string `json:"check_status,omitempty"`
	NextTrialTime string `json:"next_trial_time,omitempty"`
	CheckedAt     string `json:"checked_at,omitempty"`
}

// heldWhySource is one running slot that can be held.
type heldWhySource struct {
	// done when the slot's session ends
	ctx      context.Context
	clientId string
	proxyKey string
	proxyId  int
	backoff  *connect.ClientLimitBackoff
	// the slot's own strategy, so a proxy identity asks through its proxy
	strategy *connect.ClientStrategy
}

type heldWhyRecord struct {
	askedAt    time.Time
	answeredAt time.Time
	cause      string
	status     string
	nextTrial  time.Time
}

type heldWhyTracker struct {
	now  func() time.Time
	path func() (string, error)
	get  func(ctx context.Context, strategy *connect.ClientStrategy, requestUrl, byJwt string) ([]byte, error)
	jwt  func(proxyKey, clientId string) (string, bool)

	mu      sync.Mutex
	sources map[*heldWhySource]struct{}
	records map[string]*heldWhyRecord
	// supported turns true with the first check_trial the server sends
	supported   bool
	lastRequest time.Time
	notBefore   time.Time
	errorsInRow int
	backoff     time.Duration
	lastLog     time.Time
	lastWrite   time.Time
	written     []heldWhyClient
}

func newHeldWhyTracker() *heldWhyTracker {
	return &heldWhyTracker{
		now: time.Now,
		get: connect.HttpGetWithStrategyRaw,
		path: func() (string, error) {
			dir, err := oomCapDir()
			if err != nil {
				return "", err
			}
			return filepath.Join(dir, heldWhyFileName), nil
		},
		jwt: func(proxyKey, clientId string) (string, bool) {
			entry, ok := globalClientJWTStore.Get(proxyKey)
			if !ok || entry.ByClientJWT == "" || !strings.EqualFold(entry.ClientID, clientId) {
				return "", false
			}
			return entry.ByClientJWT, true
		},
		sources: map[*heldWhySource]struct{}{},
		records: map[string]*heldWhyRecord{},
	}
}

var globalHeldWhy = newHeldWhyTracker()

// watch registers a slot until ctx ends.
func (t *heldWhyTracker) watch(ctx context.Context, clientId, proxyKey string, proxyId int, backoff *connect.ClientLimitBackoff, strategy *connect.ClientStrategy) {
	source := &heldWhySource{ctx: ctx, clientId: clientId, proxyKey: proxyKey, proxyId: proxyId, backoff: backoff, strategy: strategy}
	t.mu.Lock()
	t.sources[source] = struct{}{}
	t.mu.Unlock()
}

// forgetEnded drops the ended slots, and the records of clients that no slot
// runs any more once asking about them again is allowed. It keeps the memory
// bounded by the running slots.
func (t *heldWhyTracker) forgetEnded() {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	live := make(map[string]bool, len(t.sources))
	for source := range t.sources {
		if source.ctx.Err() != nil {
			delete(t.sources, source)
			continue
		}
		live[source.clientId] = true
	}
	for clientId, record := range t.records {
		if !live[clientId] && now.Sub(record.askedAt) >= heldWhyReask {
			delete(t.records, clientId)
		}
	}
}

// heldLocked is the held clients, one source per client id. The hold clears
// Exceeded itself when it ends.
func (t *heldWhyTracker) heldLocked() map[string]*heldWhySource {
	held := map[string]*heldWhySource{}
	for source := range t.sources {
		if source.ctx.Err() == nil && source.backoff.Status().Exceeded {
			held[source.clientId] = source
		}
	}
	return held
}

// answerLocked is the record of a client, when its answer is still worth
// showing.
func (t *heldWhyTracker) answerLocked(clientId string, now time.Time) *heldWhyRecord {
	record := t.records[clientId]
	if record == nil || record.answeredAt.IsZero() || now.Sub(record.answeredAt) > heldWhyAnswerTTL {
		return nil
	}
	return record
}

func (t *heldWhyTracker) causeLocked(clientId string, now time.Time) string {
	if record := t.answerLocked(clientId, now); record != nil && record.cause != "" {
		return record.cause
	}
	return heldCauseUnknown
}

// counts is nil while nothing is held or the server says nothing about checks.
func (t *heldWhyTracker) counts() *SnapshotHeldWhy {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.supported {
		return nil
	}
	now := t.now()
	held := t.heldLocked()
	if len(held) == 0 {
		return nil
	}
	why := &SnapshotHeldWhy{}
	for clientId, source := range held {
		cause := t.causeLocked(clientId, now)
		switch {
		case source.proxyKey == directProxyKey:
			why.Direct = cause
		case cause == heldCauseNetworkChecks:
			why.NetworkChecks++
		case cause == heldCauseReliability:
			why.Reliability++
		default:
			why.Unknown++
		}
	}
	return why
}

// logLine is the held summary, at most once in heldWhyLogEvery and empty
// otherwise.
func (t *heldWhyTracker) logLine() string {
	why := t.counts()
	if why == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	// the slack keeps a caller that ticks every 5 minutes from skipping a turn
	if !t.lastLog.IsZero() && now.Sub(t.lastLog) < heldWhyLogEvery-5*time.Second {
		return ""
	}
	t.lastLog = now
	switch why.Direct {
	case heldCauseNetworkChecks:
		why.NetworkChecks++
	case heldCauseReliability:
		why.Reliability++
	case heldCauseUnknown:
		why.Unknown++
	}
	var parts []string
	add := func(n int, label string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, label))
		}
	}
	add(why.NetworkChecks, "network checks")
	add(why.Reliability, "reliability")
	add(why.Unknown, "unknown")
	total := why.NetworkChecks + why.Reliability + why.Unknown
	return fmt.Sprintf("❤️ [health] Held by the client limit: %s, why: %s ('urnet-tools proxy doctor' lists them)",
		pluralCount(total, "client", "clients"), strings.Join(parts, ", "))
}

// step makes at most one request and then saves what is known.
func (t *heldWhyTracker) step(ctx context.Context, apiUrl string) {
	t.forgetEnded()
	if source := t.next(); source != nil {
		t.ask(ctx, apiUrl, source)
	}
	t.save()
}

// next picks the held client that has waited longest to be asked, and marks it
// asked. It is nil when it is not yet time to ask anything.
func (t *heldWhyTracker) next() *heldWhySource {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if now.Before(t.notBefore) || (!t.lastRequest.IsZero() && now.Sub(t.lastRequest) < heldWhyGap) {
		return nil
	}
	var pick *heldWhySource
	var pickAsked time.Time
	for clientId, source := range t.heldLocked() {
		var asked time.Time
		if record := t.records[clientId]; record != nil {
			asked = record.askedAt
		}
		if !asked.IsZero() && now.Sub(asked) < heldWhyReask {
			continue
		}
		if pick == nil || asked.Before(pickAsked) || (asked.Equal(pickAsked) && clientId < pick.clientId) {
			pick, pickAsked = source, asked
		}
	}
	if pick == nil {
		return nil
	}
	record := t.records[pick.clientId]
	if record == nil {
		record = &heldWhyRecord{}
		t.records[pick.clientId] = record
	}
	record.askedAt = now
	t.lastRequest = now
	return pick
}

type heldWhyResponse struct {
	Providers []struct {
		ClientId   string `json:"client_id"`
		CheckTrial *struct {
			Status        string     `json:"status"`
			Cause         string     `json:"cause"`
			NextTrialTime *time.Time `json:"next_trial_time"`
		} `json:"check_trial"`
	} `json:"providers"`
}

// ask reads one client's status. Errors are never logged: the summary stays
// "unknown" and the next request waits.
func (t *heldWhyTracker) ask(ctx context.Context, apiUrl string, source *heldWhySource) {
	byJwt, ok := t.jwt(source.proxyKey, source.clientId)
	if !ok {
		return
	}
	requestCtx, cancel := context.WithTimeout(ctx, heldWhyRequestTimeout)
	defer cancel()
	endpoint := strings.TrimRight(apiUrl, "/") + "/network/provider-status?" +
		url.Values{"client_id": {source.clientId}, "format": {"compact"}}.Encode()
	body, err := t.get(requestCtx, source.strategy, endpoint, byJwt)
	if ctx.Err() != nil {
		return
	}
	var response heldWhyResponse
	if err == nil {
		err = json.Unmarshal(body, &response)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if err != nil {
		t.failedLocked(now, err)
		return
	}
	t.errorsInRow, t.backoff = 0, 0
	record := t.records[source.clientId]
	if record == nil || len(response.Providers) != 1 || !strings.EqualFold(response.Providers[0].ClientId, source.clientId) {
		return
	}
	record.answeredAt = now
	record.cause, record.status, record.nextTrial = "", "", time.Time{}
	trial := response.Providers[0].CheckTrial
	if trial == nil {
		return
	}
	t.supported = true
	// only known words are kept: the text reaches the terminal
	switch trial.Status {
	case "running", "passed":
		record.status = trial.Status
	case "failed":
		record.status = trial.Status
		if trial.Cause == heldCauseNetworkChecks || trial.Cause == heldCauseReliability {
			record.cause = trial.Cause
		}
		if trial.NextTrialTime != nil {
			record.nextTrial = *trial.NextTrialTime
		}
	}
}

func (t *heldWhyTracker) failedLocked(now time.Time, err error) {
	var statusErr *connect.HttpStatusError
	if errors.As(err, &statusErr) && (statusErr.StatusCode == http.StatusTooManyRequests ||
		(statusErr.StatusCode == http.StatusServiceUnavailable && statusErr.RetryAfter > 0)) {
		wait := statusErr.RetryAfter
		if wait <= 0 {
			wait = heldWhyThrottleWait
		}
		t.notBefore = now.Add(wait)
		return
	}
	t.errorsInRow++
	if t.errorsInRow < heldWhyErrorsInARow {
		return
	}
	t.backoff = min(max(2*t.backoff, heldWhyBackoffMin), heldWhyBackoffMax)
	t.notBefore = now.Add(t.backoff)
}

// clientsLocked lists the held clients for the state file.
func (t *heldWhyTracker) clientsLocked(now time.Time) []heldWhyClient {
	var clients []heldWhyClient
	for clientId, source := range t.heldLocked() {
		address, _ := connect.SplitProxyKey(source.proxyKey)
		client := heldWhyClient{
			Proxy:   redactedProxyAddress(address),
			ProxyId: source.proxyId,
			Cause:   t.causeLocked(clientId, now),
		}
		if record := t.answerLocked(clientId, now); record != nil {
			client.CheckStatus = record.status
			client.CheckedAt = record.answeredAt.UTC().Format(time.RFC3339)
			if !record.nextTrial.IsZero() {
				client.NextTrialTime = record.nextTrial.UTC().Format(time.RFC3339)
			}
		}
		clients = append(clients, client)
	}
	slices.SortFunc(clients, func(a, b heldWhyClient) int {
		if a.ProxyId != b.ProxyId {
			return a.ProxyId - b.ProxyId
		}
		return strings.Compare(a.Proxy, b.Proxy)
	})
	return clients
}

// pending is the list to write now, ok false when the file needs no change.
func (t *heldWhyTracker) pending() (clients []heldWhyClient, now time.Time, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now = t.now()
	if !t.supported || (!t.lastWrite.IsZero() && now.Sub(t.lastWrite) < heldWhyWriteGap) {
		return nil, now, false
	}
	clients = t.clientsLocked(now)
	if len(clients) == 0 {
		return nil, now, t.written != nil
	}
	if reflect.DeepEqual(clients, t.written) && now.Sub(t.lastWrite) < heldWhyWriteEvery {
		return nil, now, false
	}
	return clients, now, true
}

// save writes held_why.json while clients are held and removes it after. A
// failed write is silent: the file only feeds a report. The file is written
// without the lock, so a slow disk delays no slot, snapshot or log line. Only
// the tracker's own goroutine calls it.
func (t *heldWhyTracker) save() {
	clients, now, ok := t.pending()
	if !ok {
		return
	}
	path, err := t.path()
	if err != nil {
		return
	}
	if len(clients) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return
		}
		if err := oomWriteJSON(path, heldWhyFile{Updated: now.UTC().Format(time.RFC3339), Clients: clients}); err != nil {
			return
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.written, t.lastWrite = clients, now
}

// runHeldWhy asks about held clients until ctx ends. Nothing waits for it.
func runHeldWhy(ctx context.Context, apiUrl string) {
	ticker := time.NewTicker(heldWhyGap)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			globalHeldWhy.step(ctx, apiUrl)
		}
	}
}
