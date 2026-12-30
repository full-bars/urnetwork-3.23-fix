package main

// Why the platform holds a client at the client limit. A client the limit
// closed can ask GET /network/provider-status with its own token, also while
// it is not connected. The answer says whether its last network check trial
// failed, on what, and when the next one may start.
//
// Only held clients are asked about, one request at a time. Each answer sets
// when that client is asked again: at least 5 minutes later, not before a next
// trial that is under an hour away, and at most an hour later. A connection
// error backs off that client alone. A server that sends no check_trial adds no
// output at all and is asked once an hour.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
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

	heldWhyGap = 2 * time.Second
	// the shortest wait between two requests about one client
	heldWhyReask = 5 * time.Minute
	// about one turn of the hold: the wait when the answer may change at the
	// client's next connection
	heldWhyCycle = 15 * time.Minute
	// the longest wait between two requests about one held client
	heldWhyCeiling = time.Hour
	// spreads the requests of clients and providers that started together
	heldWhyJitter = 5 * time.Minute
	// an answer lives through one missed refresh
	heldWhyAnswerTTL = 2 * heldWhyCeiling
	// this many answers without check_trial mean the server does not send it
	heldWhyUnsupportedAnswers = 3
	heldWhyRequestTimeout     = 10 * time.Second
	heldWhyThrottleWait       = 15 * time.Minute
	heldWhyBackoffMin         = time.Minute
	heldWhyBackoffMax         = 30 * time.Minute
	heldWhyErrorsInARow       = 3
	// the file is written at most this often, and at least every
	// heldWhyWriteEvery while clients are held, so a reader can tell a live
	// file from a left over one
	heldWhyWriteGap   = 10 * time.Second
	heldWhyWriteEvery = time.Minute
	heldWhyLogEvery   = 5 * time.Minute

	heldCauseNetworkChecks = "network_checks"
	heldCauseReliability   = "reliability"
	heldCauseUnknown       = "unknown"

	// the platform's reason for a client the limit holds. A cause is only
	// kept with it: a trial can be old and say nothing about this hold.
	heldReasonClientLimit = "client_limit"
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
	Reason        string `json:"reason,omitempty"`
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
	askedAt time.Time
	// not asked again before this
	askAfter time.Time
	// the wait after the latest connection error, 0 after an answer
	errorWait  time.Duration
	answeredAt time.Time
	cause      string
	status     string
	reason     string
	nextTrial  time.Time
}

type heldWhyTracker struct {
	now func() time.Time
	// a random wait in [0, max)
	jitter func(max time.Duration) time.Duration
	path   func() (string, error)
	get    func(ctx context.Context, strategy *connect.ClientStrategy, requestUrl, byJwt string) ([]byte, error)
	jwt    func(proxyKey, clientId string) (string, bool)

	mu      sync.Mutex
	sources map[*heldWhySource]struct{}
	records map[string]*heldWhyRecord
	// supported turns true with the first check_trial the server sends
	supported   bool
	unsupported int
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
		now:    time.Now,
		jitter: mathrand.N[time.Duration],
		get:    connect.HttpGetWithStrategyRaw,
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
// bounded by the slots that ran in the last hour.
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
		if !live[clientId] && !now.Before(record.askAfter) {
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
			if now.Before(record.askAfter) {
				continue
			}
			asked = record.askedAt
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
	// what holds when nothing is learned; ask replaces it
	record.askAfter = now.Add(heldWhyReask)
	t.lastRequest = now
	return pick
}

type heldWhyResponse struct {
	Providers []struct {
		ClientId   string `json:"client_id"`
		Reason     string `json:"reason"`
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
	record := t.records[source.clientId]
	if record == nil {
		return
	}
	if err != nil {
		t.failedLocked(now, record, err)
		return
	}
	t.errorsInRow, t.backoff, record.errorWait = 0, 0, 0
	if len(response.Providers) != 1 || !strings.EqualFold(response.Providers[0].ClientId, source.clientId) {
		record.askAfter = now.Add(t.spread(heldWhyCycle))
		return
	}
	record.answeredAt = now
	record.cause, record.status, record.nextTrial = "", "", time.Time{}
	record.reason = heldWhyReason(response.Providers[0].Reason)
	trial := response.Providers[0].CheckTrial
	if trial == nil {
		t.withoutTrialLocked(now, record)
		return
	}
	t.supported, t.unsupported = true, 0
	if record.reason != heldReasonClientLimit {
		record.askAfter = now.Add(t.spread(heldWhyCycle))
		return
	}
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
	record.askAfter = now.Add(t.nextWait(record, now))
}

// heldWhyReason keeps a reason only when it looks like one of the platform's
// words, because the text reaches the terminal.
func heldWhyReason(reason string) string {
	if len(reason) > 40 || strings.Trim(reason, "abcdefghijklmnopqrstuvwxyz_") != "" {
		return ""
	}
	return reason
}

// nextWait is how long an answer with a trial stays the answer.
func (t *heldWhyTracker) nextWait(record *heldWhyRecord, now time.Time) time.Duration {
	switch {
	case record.status == "running":
		return t.spread(heldWhyReask)
	case record.nextTrial.After(now):
		// only a failed trial has one, and the answer cannot change before it
		return t.spread(record.nextTrial.Sub(now))
	default:
		return t.spread(heldWhyCycle)
	}
}

// spread adds jitter to a wait and holds it to the ceiling. A shorter wait is
// never cut. A wait at or past the ceiling ends up to the jitter before it, so
// those spread too.
func (t *heldWhyTracker) spread(wait time.Duration) time.Duration {
	jitter := t.jitter(heldWhyJitter)
	if wait >= heldWhyCeiling {
		return heldWhyCeiling - jitter
	}
	return min(wait+jitter, heldWhyCeiling)
}

// withoutTrialLocked handles an answer that has no check_trial. Until one has
// been seen, the server may be an older one, which is asked once an hour.
func (t *heldWhyTracker) withoutTrialLocked(now time.Time, record *heldWhyRecord) {
	if t.supported {
		record.askAfter = now.Add(t.spread(heldWhyCycle))
		return
	}
	record.askAfter = now.Add(heldWhyCeiling)
	t.unsupported++
	if t.unsupported >= heldWhyUnsupportedAnswers {
		t.notBefore = now.Add(heldWhyCeiling)
	}
}

// failedLocked waits after a request that failed. A 429 and a server error are
// about the platform and pause every request. Anything else is likely the
// client's own proxy or token, so only that client waits.
func (t *heldWhyTracker) failedLocked(now time.Time, record *heldWhyRecord, err error) {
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
	if statusErr == nil || statusErr.StatusCode < http.StatusInternalServerError {
		record.errorWait = min(max(2*record.errorWait, heldWhyReask), heldWhyCeiling)
		record.askAfter = now.Add(t.spread(record.errorWait))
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
			client.Reason = record.reason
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
