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

var (
	errClientMissing  = errors.New("requested client does not exist")
	errIdentityLimit  = errors.New("client limit exceeded")
	identityHandoff   sync.RWMutex
	identityMint      sync.Mutex
	recoveryConfirmed atomic.Uint64
	recoveryDeferred  atomic.Uint64
	recoveryAttempted atomic.Uint64
	recoveryReplaced  atomic.Uint64
)

func identityRecoveryStatus() map[string]uint64 {
	return map[string]uint64{
		"confirmed": recoveryConfirmed.Load(),
		"deferred":  recoveryDeferred.Load(),
		"attempted": recoveryAttempted.Load(),
		"replaced":  recoveryReplaced.Load(),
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

// A client bearer can receive the same missing-row response for an active
// sibling. Only an account bearer for this slot's network can establish loss.
func recoveryNetwork(account, token string, id connect.Id, now time.Time) string {
	claims := gojwt.MapClaims{}
	if _, _, err := gojwt.NewParser().ParseUnverified(account, claims); err != nil {
		return ""
	}
	network, _ := claims["network_id"].(string)
	if netID, err := connect.ParseId(network); err != nil || netID == (connect.Id{}) || id == (connect.Id{}) || claims["client_id"] != nil || accountNetworkId(token) != network || jwtClientId(token) != id.String() {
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

func recoveryHeld(now time.Time) bool {
	if n, _ := clientLimitHoldMetrics(now); n > 0 {
		return true
	}
	path, err := clientLimitHoldPath()
	if err != nil {
		return true
	}
	var holds clientLimitHoldFile
	if readOptionalHoldJSON(path, &holds) != nil {
		return true
	}
	for _, until := range holds {
		if until > now.Unix() {
			return true
		}
	}
	return false
}

// Reserve before dispatch. A lost response, crash or failed store commit
// consumes the slot's allowance too. Never persist proxy keys or credentials.
type recoveryBudget struct {
	Next  time.Time
	Slots map[string]time.Time
}

// Consult the small budget before queuing or decoding thousands of saved JWTs.
// The locked update below remains authoritative across processes.
func recoveryWindowOpen(path string, now time.Time) bool {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return true
	}
	var b recoveryBudget
	return err == nil && json.Unmarshal(data, &b) == nil && b.Slots != nil && !now.Before(b.Next)
}

func recordRecoveryHold(account string, err error) {
	hold := recoveryHold(err)
	if hold == 0 || globalClientJWTStore.path == "" {
		return
	}
	network := accountNetworkId(account)
	if _, parseErr := connect.ParseId(network); parseErr != nil {
		return
	}
	if !updateRecoveryBudget(globalClientJWTStore.path+".recovery-"+network, "", time.Now(), hold) {
		tlog("[identity] could not persist network hold\n")
	}
}

func updateRecoveryBudget(path, key string, now time.Time, hold time.Duration) bool {
	unlock, err := acquireJWTStoreLock(path)
	if err != nil {
		return false
	}
	defer unlock()
	b := recoveryBudget{Slots: make(map[string]time.Time)}
	data, err := os.ReadFile(path)
	if err == nil {
		if json.Unmarshal(data, &b) != nil || b.Slots == nil {
			return false
		}
	} else if !os.IsNotExist(err) {
		return false
	}
	if hold > 0 {
		if !now.Add(hold).After(b.Next) {
			return true
		}
		b.Next = now.Add(hold)
	} else {
		slot := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
		if now.Before(b.Next) || now.Before(b.Slots[slot]) {
			return false
		}
		for k, until := range b.Slots {
			if !now.Before(until) {
				delete(b.Slots, k)
			}
		}
		b.Next = now.Add(20*time.Minute + rand.N(2*time.Minute))
		b.Slots[slot] = now.Add(24 * time.Hour)
	}
	data, err = json.Marshal(b)
	return err == nil && atomicWriteFileSynced(path, data, 0600) == nil
}

func recoveryHold(err error) time.Duration {
	if errors.Is(err, errIdentityLimit) {
		return time.Hour
	}
	var status *connect.HttpStatusError
	if errors.As(err, &status) && (status.StatusCode == 429 || status.RetryAfter > 0) {
		return max(time.Hour, status.RetryAfter)
	}
	return 0
}

type identityRecovery struct {
	now   func() time.Time
	admit func(context.Context, int) (func(), error)
	mint  func(context.Context, string) (*connect.AuthNetworkClientResult, error)
	held  func(time.Time) bool
}

func (r identityRecovery) replace(ctx context.Context, cfg proxyJWTWatcherConfig, account, old string) (clientJWTEntry, string) {
	var none clientJWTEntry
	network := recoveryNetwork(account, old, cfg.ClientID, r.now())
	store := globalClientJWTStore
	if network == "" || store.path == "" || !identityRecoveryEnabled() {
		return none, "disabled or unverified account"
	}
	if !identityMint.TryLock() {
		return none, "busy"
	}
	defer identityMint.Unlock()
	if !identityHandoff.TryRLock() {
		return none, "handoff"
	}
	defer identityHandoff.RUnlock()
	path := store.path + ".recovery-" + network
	if !recoveryWindowOpen(path, r.now()) {
		return none, "budget or storage"
	}
	current := func() bool {
		a, err := readAccountJWT()
		return err == nil && a == account && !isHotSwapDraining.Load() &&
			identityCurrent(ctx, cfg.IdentityKey) && identityRecoveryEnabled() &&
			!renewalBackendDegraded() && recoveryNetwork(a, old, cfg.ClientID, r.now()) == network
	}
	if !current() || r.held(r.now()) {
		return none, "hold or ownership change"
	}
	release, err := r.admit(ctx, 0)
	if err != nil {
		return none, "admission"
	}
	defer release()
	// Check the durable revision again after queueing, before spending capacity.
	if !current() || r.held(r.now()) || !store.matchesIdentity(cfg.IdentityKey, old, cfg.ClientID.String(), network) {
		return none, "hold or stale identity"
	}
	if !updateRecoveryBudget(path, cfg.IdentityKey, r.now(), 0) {
		return none, "budget or storage"
	}
	if !current() || r.held(r.now()) || !store.matchesIdentity(cfg.IdentityKey, old, cfg.ClientID.String(), network) {
		return none, "ownership or hold changed"
	}
	recoveryAttempted.Add(1)
	result, err := r.mint(connect.WithSinglePostAttempt(ctx), account)
	if err == nil && result != nil && result.Error != nil {
		err = renewalRejection(result)
	}
	globalAuthRateLimiter.ReportResult(err)
	if hold := recoveryHold(err); hold > 0 {
		if !updateRecoveryBudget(path, "", r.now(), hold) {
			return none, "hold write failed"
		}
		return none, "client or rate limit"
	}
	if err != nil || result == nil {
		return none, "create failed"
	}
	token := result.ByClientJwt
	id, err := connect.ParseId(jwtClientId(token))
	exp := parseJWTExpiryTime(token)
	if err != nil || id == cfg.ClientID || id == (connect.Id{}) || accountNetworkId(token) != network || exp == nil || !exp.After(r.now()) {
		return none, "invalid response"
	}
	next := clientJWTEntry{ByClientJWT: token, ClientID: id.String(), NetworkID: network, MintedAt: r.now()}
	if store.rotate(cfg.IdentityKey, old, next, current) != nil {
		return none, "ownership changed or storage failed"
	}
	return next, "stored"
}

func (s *clientJWTStore) matchesIdentity(key, old, id, network string) bool {
	unlock, err := acquireJWTStoreLock(s.path)
	if err != nil {
		return false
	}
	defer unlock()
	var disk map[string]clientJWTEntry
	data, err := os.ReadFile(s.path)
	if err != nil || json.Unmarshal(data, &disk) != nil {
		return false
	}
	e := disk[key]
	return e.ByClientJWT == old && e.ClientID == id && e.NetworkID == network
}

func recoverIdentity(ctx context.Context, cfg proxyJWTWatcherConfig, account, old string) (clientJWTEntry, string) {
	ctx, cancel := context.WithTimeout(ctx, proxyJWTRenewTimeout)
	defer cancel()
	r := cfg.recovery
	if r == nil {
		r = &identityRecovery{now: time.Now, held: recoveryHeld, admit: globalProxyAdmissionGate.Admit,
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
	return r.replace(ctx, cfg, account, old)
}

type storedRenewalFailure struct{ error }

func (e *storedRenewalFailure) Unwrap() error { return e.error }

func recoveryJitter(window time.Duration) time.Duration { return rand.N(window) }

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
