package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/urnetwork/connect"
)

const (
	// Replacement pacing per account and state directory.
	recoverySpacing       = 5 * time.Second
	recoverySpacingJitter = time.Second
	recoverySlotCooldown  = 24 * time.Hour
	recoveryRefusalHold   = 5 * time.Minute
	recoveryRefusalMax    = time.Hour
	recoveryLostFirst     = time.Hour
	recoveryRecheckAfter  = 10 * time.Minute
	// recoveryPoll bounds a wait for a recovery turn, so an account switch
	// is rediscovered at the poll interval rather than at the cooldown end.
	recoveryPoll = 5 * time.Minute
)

var (
	errClientMissing  = errors.New("requested client does not exist")
	errIdentityLimit  = errors.New("client limit exceeded")
	identityHandoff   sync.RWMutex
	identityMint      = make(chan struct{}, 1)
	recoveryConfirmed atomic.Uint64
	recoveryDeferred  atomic.Uint64
	recoveryAttempted atomic.Uint64
	recoveryReplaced  atomic.Uint64
	recoveryRejected  atomic.Uint64
)

func identityRecoveryStatus() map[string]uint64 {
	return map[string]uint64{
		"confirmed": recoveryConfirmed.Load(),
		"deferred":  recoveryDeferred.Load(),
		"attempted": recoveryAttempted.Load(),
		"replaced":  recoveryReplaced.Load(),
		"rejected":  recoveryRejected.Load(),
	}
}

func identityRecoveryEnabled() bool {
	if os.Getenv("URNETWORK_IDENTITY_SELF_HEAL") == "0" {
		return false
	}
	if globalControlState != nil {
		if v, ok := globalControlState.get("identity_self_heal"); ok {
			return v == "on"
		}
	}
	return true
}

func renewalRejection(r *connect.AuthNetworkClientResult) error {
	if r.Error.ClientLimitExceeded {
		return errIdentityLimit
	}
	if r.ByClientJwt == "" && r.Error.Message == "Client does not exist." {
		return errClientMissing
	}
	return errors.New("auth-client renewal refused")
}

// missingClientRenewals counts consecutive missing-client renewal answers for
// one saved login. A client bearer can get the same answer for an active
// sibling, so only an owning account sign-in makes the answer evidence of
// loss. The first answer keeps the saved login; a repeated answer for the same
// client reaches the startup confirmation path instead of deferring forever.
var missingClientRenewals struct {
	mu   sync.Mutex
	seen map[string]missingClientRenewal
}

type missingClientRenewal struct {
	clientID string
	network  string
	count    int
}

func missingClientRenewalKey(identityKey string) string {
	path := ""
	if store := globalClientJWTStore; store != nil {
		path = store.path
	}
	return path + "\x00" + identityKey
}

func noteMissingClientAnswer(key, clientID, network string) int {
	missingClientRenewals.mu.Lock()
	defer missingClientRenewals.mu.Unlock()
	if missingClientRenewals.seen == nil {
		missingClientRenewals.seen = make(map[string]missingClientRenewal)
	}
	answer := missingClientRenewals.seen[key]
	if answer.clientID != clientID || answer.network != network {
		answer = missingClientRenewal{clientID: clientID, network: network}
	}
	answer.count++
	missingClientRenewals.seen[key] = answer
	return answer.count
}

func clearMissingClientAnswers(key string) {
	missingClientRenewals.mu.Lock()
	delete(missingClientRenewals.seen, key)
	missingClientRenewals.mu.Unlock()
}

// A client bearer can receive the same missing-row response for an active
// sibling. Only an account bearer for this slot's network can establish loss.
func recoveryNetwork(account, token string, id connect.Id, now time.Time) string {
	network := recoveryAccountNetwork(account, now)
	if network == "" || id == (connect.Id{}) || accountNetworkId(token) != network || jwtClientId(token) != id.String() {
		return ""
	}
	return network
}

// recoveryAccountNetwork validates the account token alone. A damaged saved
// entry has no usable client token, so its replacement can be authorized by
// the account token and the durable entry it replaces.
func recoveryAccountNetwork(account string, now time.Time) string {
	claims := gojwt.MapClaims{}
	if _, _, err := gojwt.NewParser().ParseUnverified(account, claims); err != nil {
		return ""
	}
	network, _ := claims["network_id"].(string)
	if netID, err := connect.ParseId(network); err != nil || netID == (connect.Id{}) || claims["client_id"] != nil {
		return ""
	}
	if exp := parseJWTExpiryTime(account); exp == nil || !exp.After(now) {
		return ""
	}
	return network
}

func identityCurrent(ctx context.Context, key string) bool {
	if ctx.Err() != nil {
		return false
	}
	if gen, ok := ctx.Value(proxyLaunchGenKey{}).(uint64); ok && !proxyLaunchIsCurrent(key, gen) {
		return false
	}
	return key != "direct" || isDirectEnabled()
}

// Reserve before dispatch. A lost reply, crash or failed store commit
// consumes the slot's allowance too. Never persist proxy keys or credentials.
type recoveryBudget struct {
	Next      time.Time            `json:"next"`
	HoldUntil time.Time            `json:"hold_until"`
	Refusals  int                  `json:"refusals,omitempty"`
	Slots     map[string]time.Time `json:"slots"`
	Lost      map[string]int       `json:"lost,omitempty"`
}

func recoverySlotName(key string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func recoveryBudgetPath(network string) string {
	if globalClientJWTStore.path == "" {
		return ""
	}
	return globalClientJWTStore.path + ".recovery-" + network
}

func readRecoveryBudgetLocked(path string, now time.Time) (recoveryBudget, error) {
	b, err := readRecoveryBudgetFile(path, now)
	if err != nil {
		return b, err
	}
	for slot, until := range b.Slots {
		if !now.Before(until) {
			delete(b.Slots, slot)
		}
	}
	return b, nil
}

func writeRecoveryBudgetLocked(path string, b recoveryBudget) error {
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	if atomicWriteFileSynced(path, data, 0600) != nil {
		return errors.New("recovery budget write failed")
	}
	return nil
}

var errRecoveryBudgetUnchanged = errors.New("recovery budget unchanged")

// updateRecoveryBudgetLocked runs change under the budget's cross-process
// lock and persists the result. A corrupt or unreadable budget grants nothing.
func updateRecoveryBudgetLocked(path string, now time.Time, change func(*recoveryBudget) bool) error {
	unlock, err := acquireJWTStoreLock(path)
	if err != nil {
		return err
	}
	defer unlock()
	b, err := readRecoveryBudgetLocked(path, now)
	if err != nil {
		return err
	}
	if !change(&b) {
		return errRecoveryBudgetUnchanged
	}
	return writeRecoveryBudgetLocked(path, b)
}

// recoveryBudgetWait reads the current wait without changing the budget.
func recoveryBudgetWait(path, key string, now time.Time) (time.Duration, error) {
	b, err := readRecoveryBudgetFile(path, now)
	if err != nil {
		return 0, err
	}
	if until := b.Next; now.Before(until) {
		return until.Sub(now), nil
	}
	if until := b.Slots[recoverySlotName(key)]; now.Before(until) {
		return until.Sub(now), nil
	}
	return 0, nil
}

func readRecoveryBudgetFile(path string, now time.Time) (recoveryBudget, error) {
	b := recoveryBudget{Slots: map[string]time.Time{}, Lost: map[string]int{}}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return b, nil
		}
		return b, err
	}
	if json.Unmarshal(data, &b) != nil || b.Slots == nil || b.Refusals < 0 {
		return b, errors.New("recovery budget unreadable")
	}
	// Older budgets used Next for both spacing and refusal holds.
	if b.HoldUntil.IsZero() && b.Refusals > 0 {
		b.HoldUntil = b.Next
	}
	if b.Lost == nil {
		b.Lost = map[string]int{}
	}
	return b, nil
}

// reserveRecoveryTurn takes one replacement turn for key, or reports how long
// until one is available. The turn is written before the create is sent.
func reserveRecoveryTurn(path, key string, now time.Time) (bool, time.Duration, error) {
	return reserveRecoveryUntil(path, key, now, now.Add(recoverySpacing+recoveryJitter(recoverySpacingJitter)))
}

func reserveRecoveryUntil(path, key string, now, deadline time.Time) (bool, time.Duration, error) {
	granted := false
	var wait time.Duration
	err := updateRecoveryBudgetLocked(path, now, func(b *recoveryBudget) bool {
		if until := b.Next; now.Before(until) {
			wait = until.Sub(now)
			return false
		}
		slot := recoverySlotName(key)
		if until := b.Slots[slot]; now.Before(until) {
			wait = until.Sub(now)
			return false
		}
		b.Next = deadline
		b.Slots[slot] = now.Add(recoverySlotCooldown)
		granted = true
		return true
	})
	if err != nil && !errors.Is(err, errRecoveryBudgetUnchanged) {
		return false, 0, err
	}
	return granted, wait, nil
}

// giveBackRecoveryTurn clears a slot's cooldown for a turn that was never sent.
// The spacing in Next stays, so other slots keep their pace.
func giveBackRecoveryTurn(path, key string, now, cooldown time.Time) error {
	return updateRecoveryBudgetLocked(path, now, func(b *recoveryBudget) bool {
		slot := recoverySlotName(key)
		if !b.Slots[slot].Equal(cooldown) {
			return false
		}
		delete(b.Slots, slot)
		return true
	})
}

func recordRecoverySuccess(path, key string, now time.Time) error {
	return updateRecoveryBudgetLocked(path, now, func(b *recoveryBudget) bool {
		slot := recoverySlotName(key)
		if !b.HoldUntil.After(now) {
			b.Refusals = 0
		}
		b.Slots[slot] = now.Add(recoverySlotCooldown)
		delete(b.Lost, slot)
		return true
	})
}

// recordRecoveryRefusalTurn holds every slot and gives this slot's turn back:
// the platform clearly refused the create, so nothing was allocated.
func recordRecoveryRefusalTurn(path, key string, retryAfter time.Duration, now time.Time) (time.Duration, error) {
	var hold time.Duration
	err := updateRecoveryBudgetLocked(path, now, func(b *recoveryBudget) bool {
		slot := recoverySlotName(key)
		delete(b.Slots, slot)
		hold = b.recordRefusal(retryAfter, now)
		return true
	})
	return hold, err
}

func (b *recoveryBudget) recordRefusal(retryAfter time.Duration, now time.Time) time.Duration {
	b.Refusals++
	hold := recoveryRefusalDelay(b.Refusals)
	if retryAfter > hold {
		hold = retryAfter
	}
	until := now.Add(hold)
	if until.After(b.HoldUntil) {
		b.HoldUntil = until
	}
	if until.After(b.Next) {
		b.Next = until
	}
	return b.HoldUntil.Sub(now)
}

func recoveryRefusalDelay(refusals int) time.Duration {
	if refusals < 1 {
		refusals = 1
	}
	shift := min(refusals-1, 8)
	hold := recoveryRefusalHold << shift
	if hold > recoveryRefusalMax {
		hold = recoveryRefusalMax
	}
	return hold
}

// recordRecoveryLost records an unanswered or unclear create result. The
// server may have created a client, so the same slot waits one hour the first
// time and a day after that.
func recordRecoveryLost(path, key string, now time.Time) (time.Duration, error) {
	var wait time.Duration
	err := updateRecoveryBudgetLocked(path, now, func(b *recoveryBudget) bool {
		slot := recoverySlotName(key)
		b.Lost[slot]++
		if b.Lost[slot] <= 1 {
			wait = recoveryLostFirst
		} else {
			wait = recoverySlotCooldown
		}
		b.Slots[slot] = now.Add(wait)
		return true
	})
	return wait, err
}

// recoveryRefusal reports whether err is a clear create refusal (client limit,
// 409 or 429) and any Retry-After it asked for. Other HTTP errors, including a
// 503 with Retry-After, are not refusals.
func recoveryRefusal(err error) (time.Duration, bool) {
	if errors.Is(err, errIdentityLimit) {
		return 0, true
	}
	var status *connect.HttpStatusError
	if errors.As(err, &status) && (status.StatusCode == 409 || status.StatusCode == 429) {
		return status.RetryAfter, true
	}
	return 0, false
}

// renewalRefusal reports the refusal hold an ordinary same-ID renewal may set.
// Only a 429 does; other renewal answers must not hold replacement slots.
func renewalRefusal(err error) (time.Duration, bool) {
	var status *connect.HttpStatusError
	if errors.As(err, &status) && status.StatusCode == 429 {
		return status.RetryAfter, true
	}
	return 0, false
}

// recordRecoveryHold records a refusal hold for a create path outside the
// replacement loop (first registration) or a 429 on an ordinary renewal.
func recordRecoveryHold(account string, retryAfter time.Duration, now time.Time) {
	path := recoveryBudgetPath(accountNetworkId(account))
	if path == "" {
		return
	}
	var hold time.Duration
	err := updateRecoveryBudgetLocked(path, now, func(b *recoveryBudget) bool {
		hold = b.recordRefusal(retryAfter, now)
		return true
	})
	if err != nil {
		tlog("[identity] could not persist network hold\n")
		return
	}
	tlog("[identity] new client requests paused for %s after a platform refusal\n", formatDuration(hold))
}

// resetRecoveryRefusals clears the doubling after a new client was created.
func resetRecoveryRefusals(account string, now time.Time) {
	path := recoveryBudgetPath(accountNetworkId(account))
	if path == "" {
		return
	}
	if _, err := os.Stat(path); err != nil {
		return
	}
	_ = updateRecoveryBudgetLocked(path, now, func(b *recoveryBudget) bool {
		if b.Refusals == 0 || b.HoldUntil.After(now) {
			return false
		}
		b.Refusals = 0
		return true
	})
}

func sessionRecoverySleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type recoveryResult struct {
	next    clientJWTEntry
	reason  string
	retry   time.Duration
	renewed bool
}

type identityRecovery struct {
	updateDispatch func(string, time.Time, func(*recoveryBudget) bool) error
	now            func() time.Time
	sleep          func(context.Context, time.Duration) error
	admit          func(context.Context, int) (func(), error)
	mint           func(context.Context, string) (*connect.AuthNetworkClientResult, error)
}

func (r *identityRecovery) replace(ctx context.Context, cfg proxyJWTWatcherConfig, account, old string) (clientJWTEntry, string) {
	now := r.now
	if now == nil {
		now = time.Now
	}
	res := r.replaceSince(ctx, cfg, account, old, now(), nil)
	return res.next, res.reason
}

// replaceSince replaces a confirmed missing identity. It waits in line for
// the account's next turn, rechecks once when the wait lasted over ten
// minutes, and never writes the new login before the platform returns it.
func (r *identityRecovery) replaceSince(ctx context.Context, cfg proxyJWTWatcherConfig, account, old string, since time.Time, recheck func(context.Context, string) (bool, error)) recoveryResult {
	network := recoveryNetwork(account, old, cfg.ClientID, r.clock()())
	store := globalClientJWTStore
	if network == "" || store.path == "" || !identityRecoveryEnabled() {
		return recoveryResult{reason: "disabled or unverified account"}
	}
	return r.replaceCore(ctx, cfg, account, old, cfg.ClientID.String(), network, since, recheck, store, false)
}

// prepareDispatch advances only this reservation. The clock starts inside the
// file lock. A slow write or ownership check can consume the spacing, so check
// the durable deadline again before sending. Bound retries under disk pressure.
func (r *identityRecovery) prepareDispatch(path, key string, deadline time.Time, cooldown *time.Time, valid func() bool) bool {
	now := r.clock()
	update := r.updateDispatch
	if update == nil {
		update = updateRecoveryBudgetLocked
	}
	slot := recoverySlotName(key)
	owns := func(b *recoveryBudget) bool {
		return b.Slots[slot].Equal(*cooldown) && b.Next.Equal(deadline) && !b.HoldUntil.After(now())
	}
	jitter := recoveryJitter(recoverySpacingJitter)
	var allowance time.Duration
	for attempt := 0; attempt < 3; attempt++ {
		var dispatch time.Time
		err := update(path, now(), func(b *recoveryBudget) bool {
			if !owns(b) {
				return false
			}
			dispatch = now()
			b.Next = dispatch.Add(recoverySpacing + jitter + allowance)
			b.Slots[slot] = dispatch.Add(recoverySlotCooldown)
			return true
		})
		if err != nil {
			return false
		}
		deadline = dispatch.Add(recoverySpacing + jitter + allowance)
		*cooldown = dispatch.Add(recoverySlotCooldown)
		if !valid() {
			return false
		}
		b, err := readRecoveryBudgetFile(path, now())
		if err != nil || !owns(&b) {
			return false
		}
		ready := now()
		if deadline.Sub(ready) >= recoverySpacing {
			return true
		}
		if attempt > 0 {
			allowance = ready.Sub(dispatch)
		}
	}
	return false
}

func (r *identityRecovery) replaceCore(ctx context.Context, cfg proxyJWTWatcherConfig, account, oldToken, oldID, network string, since time.Time, recheck func(context.Context, string) (bool, error), store *clientJWTStore, requireSaved bool) recoveryResult {
	// Every exit releases what is held, a contained panic included: the watcher
	// starts again after one, and a kept hold would stop every later replacement
	// and hot restart. The newest hold goes first.
	var holds []func()
	releaseHolds := func() {
		held := holds
		holds = nil
		for _, release := range held {
			defer release()
		}
	}
	defer releaseHolds()

	path := recoveryBudgetPath(network)
	if path == "" || !identityRecoveryEnabled() {
		return recoveryResult{reason: "disabled or unverified account"}
	}
	now := r.now
	if now == nil {
		now = time.Now
	}
	sleep := r.sleep
	if sleep == nil {
		sleep = sessionRecoverySleep
	}
	if since.IsZero() {
		since = now()
	}
	owned := func() bool {
		if !identityCurrent(ctx, cfg.IdentityKey) {
			return false
		}
		a, err := readAccountJWT()
		return err == nil && a == account && recoveryAccountNetwork(a, now()) == network
	}
	current := func() bool {
		return owned() && !isHotSwapDraining.Load() && identityRecoveryEnabled() && !renewalBackendDegraded()
	}
	for {
		if ctx.Err() != nil {
			return recoveryResult{reason: "canceled"}
		}
		if !current() {
			return recoveryResult{reason: "hold or ownership change", retry: time.Minute}
		}
		if wait, err := recoveryBudgetWait(path, cfg.IdentityKey, now()); err != nil {
			return recoveryResult{reason: "budget or storage", retry: time.Hour}
		} else if wait > 0 {
			wait = min(wait, recoveryPoll)
			if err := sleep(ctx, wait+recoveryJitter(min(wait, recoverySpacingJitter))); err != nil {
				return recoveryResult{reason: "canceled"}
			}
			continue
		}

		// One create at a time. Wait for another slot's create instead of
		// giving the turn up.
		select {
		case identityMint <- struct{}{}:
			holds = append(holds, func() { <-identityMint })
		case <-ctx.Done():
			return recoveryResult{reason: "canceled"}
		}
		// Reserve the account's next create turn before waiting for an
		// admission slot, so a closed line never holds the admission gate.
		reservedAt := now()
		deadline := reservedAt.Add(recoverySpacing + recoveryJitter(recoverySpacingJitter))
		granted, wait, err := reserveRecoveryUntil(path, cfg.IdentityKey, reservedAt, deadline)
		if err != nil {
			return recoveryResult{reason: "budget or storage", retry: time.Hour}
		}
		if !granted {
			releaseHolds()
			if wait <= 0 {
				wait = recoverySpacing
			}
			wait = min(wait, recoveryPoll)
			if err := sleep(ctx, wait+recoveryJitter(min(wait, recoverySpacingJitter))); err != nil {
				return recoveryResult{reason: "canceled"}
			}
			continue
		}
		cooldown := reservedAt.Add(recoverySlotCooldown)
		giveBack := func() {
			_ = giveBackRecoveryTurn(path, cfg.IdentityKey, now(), cooldown)
		}

		release, err := r.admit(ctx, 0)
		if err != nil {
			giveBack()
			if ctx.Err() != nil {
				return recoveryResult{reason: "canceled"}
			}
			return recoveryResult{reason: "admission", retry: time.Minute}
		}
		holds = append(holds, release)
		abort := func(reason string, retry time.Duration) recoveryResult {
			giveBack()
			return recoveryResult{reason: reason, retry: retry}
		}
		if !current() {
			return abort("ownership or hold changed", time.Minute)
		}
		expected, existed, identityOK := store.identityToken(cfg.IdentityKey, oldID, network)
		if !identityOK || (requireSaved && (!existed || expected != oldToken)) {
			return abort("ownership changed or storage failed", time.Hour)
		}
		// A concurrent renewal invalidates the earlier proof even before ten minutes.
		if (recheck != nil && now().Sub(since) >= recoveryRecheckAfter) || (existed && expected != oldToken) {
			if recheck == nil {
				return abort("saved login needs a new check", time.Minute)
			}
			checkCtx, cancelCheck := context.WithTimeout(ctx, proxyJWTRenewTimeout)
			restored, rerr := recheck(checkCtx, account)
			cancelCheck()
			if restored {
				res := abort("renewed", 0)
				res.renewed = true
				return res
			}
			if !errors.Is(rerr, errClientMissing) {
				res := abort("recheck failed", time.Minute)
				res.retry = max(res.retry, recoveryCurrentWait(account, cfg.IdentityKey, now()))
				return res
			}
			since = now()
			token, exists, ok := store.identityToken(cfg.IdentityKey, oldID, network)
			if !ok || exists != existed || token != expected {
				return abort("saved login changed during recheck", time.Minute)
			}
		}
		if !identityHandoff.TryRLock() {
			return abort("handoff", time.Minute)
		}
		holds = append(holds, identityHandoff.RUnlock)
		if !current() {
			return abort("ownership or hold changed", time.Minute)
		}
		valid := func() bool {
			token, exists, ok := store.identityToken(cfg.IdentityKey, oldID, network)
			return ok && exists == existed && token == expected && current() &&
				(recheck == nil || now().Sub(since) < recoveryRecheckAfter)
		}
		if !r.prepareDispatch(path, cfg.IdentityKey, deadline, &cooldown, valid) {
			return abort("budget or ownership changed before dispatch", time.Minute)
		}

		recoveryAttempted.Add(1)
		mintCtx, cancel := context.WithTimeout(ctx, proxyJWTRenewTimeout)
		result, err := r.mint(connect.WithSinglePostAttempt(mintCtx), account)
		cancel()
		if err == nil && result != nil && result.Error != nil {
			err = renewalRejection(result)
		}
		globalAuthRateLimiter.ReportResult(err)

		if err == nil && result != nil {
			token := result.ByClientJwt
			id, parseErr := connect.ParseId(jwtClientId(token))
			exp := parseJWTExpiryTime(token)
			if parseErr != nil || id == (connect.Id{}) || id.String() == oldID || accountNetworkId(token) != network || exp == nil || !exp.After(now()) {
				err = errors.New("invalid create response")
			} else {
				next := clientJWTEntry{ByClientJWT: token, ClientID: id.String(), NetworkID: network, MintedAt: now()}
				if rotateErr := store.rotate(cfg.IdentityKey, oldID, expected, existed, next, owned); rotateErr != nil {
					wait, _ := recordRecoveryLost(path, cfg.IdentityKey, now())
					if wait <= 0 {
						wait = recoveryLostFirst
					}
					return recoveryResult{reason: "ownership changed or storage failed", retry: wait}
				}
				_ = recordRecoverySuccess(path, cfg.IdentityKey, now())
				return recoveryResult{next: next, reason: "stored"}
			}
		}
		if retryAfter, refused := recoveryRefusal(err); refused {
			hold, holdErr := recordRecoveryRefusalTurn(path, cfg.IdentityKey, retryAfter, now())
			if holdErr != nil {
				return recoveryResult{reason: "hold write failed", retry: time.Hour}
			}
			return recoveryResult{reason: "client or rate limit", retry: hold}
		}
		wait, lostErr := recordRecoveryLost(path, cfg.IdentityKey, now())
		if lostErr != nil {
			return recoveryResult{reason: "create failed", retry: time.Hour}
		}
		return recoveryResult{reason: "create failed", retry: wait}
	}
}

// recoverDamagedIdentity replaces a saved entry that has no usable client
// identity. It shares the replacement pacing and holds with the normal path.
func recoverDamagedIdentity(ctx context.Context, cfg proxyJWTWatcherConfig, account string, old clientJWTEntry) (next clientJWTEntry, reason string) {
	r := cfg.recovery
	if r == nil {
		r = defaultIdentityRecovery(cfg)
	}
	identityWaitingForIdentity(cfg.IdentityKey)
	defer func() {
		if next.ByClientJWT == "" {
			identityRecoveryClear(cfg.IdentityKey)
		} else {
			identitySettling(cfg.IdentityKey, r.clock()())
		}
	}()
	network := recoveryAccountNetwork(account, r.clock()())
	store := globalClientJWTStore
	if network == "" || store.path == "" || !identityRecoveryEnabled() {
		return clientJWTEntry{}, "disabled or unverified account"
	}
	// A readable ID must return through startup confirmation after a long wait.
	var recheck func(context.Context, string) (bool, error)
	if _, err := connect.ParseId(old.ClientID); err == nil {
		recheck = func(context.Context, string) (bool, error) {
			return false, errors.New("saved login needs confirmation")
		}
	}
	res := r.replaceCore(ctx, cfg, account, old.ByClientJWT, old.ClientID, network, r.clock()(), recheck, store, true)
	return res.next, res.reason
}

func defaultIdentityRecovery(cfg proxyJWTWatcherConfig) *identityRecovery {
	return &identityRecovery{now: time.Now, sleep: sessionRecoverySleep, admit: globalProxyAdmissionGate.Admit,
		mint: func(ctx context.Context, bearer string) (*connect.AuthNetworkClientResult, error) {
			api := connect.NewBringYourApi(ctx, cfg.ClientStrategy, cfg.ApiURL)
			api.SetByJwt(bearer)
			description := cfg.Description
			if cfg.DescribeFn != nil {
				description = cfg.DescribeFn()
			}
			return api.AuthNetworkClientSync(&connect.AuthNetworkClientArgs{Description: description, ProvideIntent: provideIntentEnabled()})
		}}
}

func recoverIdentity(ctx context.Context, cfg proxyJWTWatcherConfig, account, old string) (clientJWTEntry, string) {
	r := cfg.recovery
	if r == nil {
		r = defaultIdentityRecovery(cfg)
	}
	return r.replace(ctx, cfg, account, old)
}

func (r *identityRecovery) clock() func() time.Time {
	if r.now != nil {
		return r.now
	}
	return time.Now
}

type storedRenewalFailure struct{ error }

func (e *storedRenewalFailure) Unwrap() error { return e.error }

// damagedStoredIdentity reports a durable login that has no usable client
// identity: its client ID cannot be read, or its token names no client and the
// platform says that client is gone. It is routed to paced replacement.
type damagedStoredIdentity struct {
	Entry  clientJWTEntry
	Reason string
	// Account holds the account token that received the first gone-client
	// answer. Confirm asks for one more renewal answer before replacement.
	Account string
	Confirm bool
}

func (e *damagedStoredIdentity) Error() string {
	return "saved client identity is unusable: " + e.Reason
}

const (
	identityConfirmationDelay  = 60 * time.Second
	identityConfirmationJitter = 30 * time.Second
)

type damagedIdentityDecision int

const (
	replaceDamagedIdentity damagedIdentityDecision = iota
	retryDamagedIdentity
	salvagedDamagedIdentity
)

// handleDamagedSavedIdentity confirms a gone-client answer before replacing a
// saved entry that has a valid client ID. It waits 60 to 90 seconds and asks
// the platform once more with the same account token. A second gone answer
// allows replacement, a successful renewal is stored as a same-ID renewal, and
// any other answer asks the caller to retry later.
func handleDamagedSavedIdentity(
	ctx context.Context,
	damaged *damagedStoredIdentity,
	account string,
	key string,
	store *clientJWTStore,
	renew func(context.Context, string, connect.Id) (string, error),
	sleep func(context.Context, time.Duration) error,
	current func() bool,
) (decision damagedIdentityDecision, saved clientJWTEntry, err error) {
	if !damaged.Confirm {
		return replaceDamagedIdentity, clientJWTEntry{}, nil
	}
	// A confirmed loss hands the waiting slot to recoverDamagedIdentity.
	identityWaitingForIdentity(key)
	defer func() {
		if decision != replaceDamagedIdentity {
			identityRecoveryClear(key)
		}
	}()
	if damaged.Account != account || recoveryAccountNetwork(account, time.Now()) == "" {
		return retryDamagedIdentity, clientJWTEntry{}, errors.New("account changed before saved login confirmation")
	}
	clientID, err := connect.ParseId(damaged.Entry.ClientID)
	if err != nil {
		return retryDamagedIdentity, clientJWTEntry{}, errors.New("saved client ID is unreadable")
	}
	if sleep != nil {
		if err := sleep(ctx, identityConfirmationDelay+recoveryJitter(identityConfirmationJitter)); err != nil {
			return retryDamagedIdentity, clientJWTEntry{}, err
		}
	}
	if !current() {
		return retryDamagedIdentity, clientJWTEntry{}, errors.New("account changed during confirmation")
	}
	renewedJwt, renewErr := renew(ctx, damaged.Account, clientID)
	if retryAfter, ok := renewalRefusal(renewErr); ok {
		recordRecoveryHold(account, retryAfter, time.Now())
	}
	if !current() {
		return retryDamagedIdentity, clientJWTEntry{}, errors.New("account changed during renewal")
	}
	if renewErr == nil {
		networkID := accountNetworkId(account)
		if networkID == "" {
			networkID = damaged.Entry.NetworkID
		}
		if err := validateRenewedLogin(renewedJwt, clientID, networkID, time.Now()); err != nil {
			return retryDamagedIdentity, clientJWTEntry{}, err
		}
		next := clientJWTEntry{
			ByClientJWT: renewedJwt,
			ClientID:    damaged.Entry.ClientID,
			NetworkID:   networkID,
			MintedAt:    time.Now(),
		}
		if err := store.rotate(key, damaged.Entry.ClientID, damaged.Entry.ByClientJWT, true, next, current); err != nil {
			return retryDamagedIdentity, clientJWTEntry{}, err
		}
		return salvagedDamagedIdentity, next, nil
	}
	if errors.Is(renewErr, errClientMissing) {
		return replaceDamagedIdentity, clientJWTEntry{}, nil
	}
	return retryDamagedIdentity, clientJWTEntry{}, renewErr
}

// isRenewalTransportFailure reports whether a renewal failed before the
// platform answered (a broken path or dropped connection), so the failure
// belongs to the proxy path.
func isRenewalTransportFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if !isRenewalTransient(err) {
		return false
	}
	var status *connect.HttpStatusError
	return !errors.As(err, &status)
}

// recoveryCurrentWait returns any active account hold or slot wait.
func recoveryCurrentWait(account, key string, now time.Time) time.Duration {
	path := recoveryBudgetPath(accountNetworkId(account))
	if path == "" {
		return 0
	}
	wait, err := recoveryBudgetWait(path, key, now)
	if err != nil {
		return 0
	}
	return wait
}

var recoveryRejectedSlots sync.Map

func noteRecoveryRejected(key string) {
	if _, loaded := recoveryRejectedSlots.LoadOrStore(key, struct{}{}); !loaded {
		recoveryRejected.Add(1)
	}
}

func recoveryProgressLine() string {
	rejected := recoveryRejected.Load()
	if rejected == 0 {
		return ""
	}
	return fmt.Sprintf("[identity] progress: %d rejected, %d replaced, %d waiting", rejected, recoveryReplaced.Load(), identityWaitingCount())
}

func recoveryJitter(window time.Duration) time.Duration {
	if window <= 0 {
		return 0
	}
	return rand.N(window)
}

// identityRecoveryExempt holds, per slot key, until when the quality reaper
// must not judge that slot: it is down because of its identity, not its proxy.
var identityRecoveryExempt sync.Map

// identityWaitingKeys holds the slot keys that wait in line for a replacement.
// The progress line reads this set so a slot that renewed or left stops
// counting as waiting.
var identityWaitingKeys sync.Map

func identityRecoveryExempted(key string, now time.Time) bool {
	until, ok := identityRecoveryExempt.Load(key)
	return ok && now.Before(until.(time.Time))
}

func identityWaitingCount() uint64 {
	var count uint64
	identityWaitingKeys.Range(func(_, _ any) bool {
		count++
		return true
	})
	return count
}

func identityWaitingForIdentity(key string) {
	identityWaitingKeys.Store(key, struct{}{})
	identityRecoveryExempt.Store(key, time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC))
}

func identitySettling(key string, now time.Time) {
	identityWaitingKeys.Delete(key)
	identityRecoveryExempt.Store(key, now.Add(degradedReaperMinDownTime))
}

func identityRecoveryClear(key string) {
	identityWaitingKeys.Delete(key)
	identityRecoveryExempt.Delete(key)
}

// filterIdentityRecoveryExempt drops slots that are restarting because of
// their identity. They are not failed proxies and must not be reaped.
func filterIdentityRecoveryExempt(degraded []connect.DegradedProxyEntry, now time.Time) []connect.DegradedProxyEntry {
	out := degraded[:0]
	for _, d := range degraded {
		if !identityRecoveryExempted(degradedEntryKey(d), now) {
			out = append(out, d)
		}
	}
	return out
}

func closeIdentityTransport(t providerPlatformTransport) {
	if p, ok := t.(*proxiedPlatformTransport); ok {
		p.Close()
		t = p.providerPlatformTransport
	}
	if waiter, ok := t.(interface{ CloseAndWait(context.Context) error }); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if waiter.CloseAndWait(ctx) != nil {
			tlog("[identity] transport close timed out after cancellation\n")
		}
	} else {
		t.Close()
	}
}

func validateRenewedLogin(token string, id connect.Id, network string, now time.Time) error {
	exp := parseJWTExpiryTime(token)
	actual := accountNetworkId(token)
	if jwtClientId(token) != id.String() || exp == nil || !exp.After(now) || (actual != "" && network != "" && actual != network) {
		return errors.New("renewal returned an invalid client login")
	}
	return nil
}
