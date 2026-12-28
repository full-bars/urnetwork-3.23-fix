package main

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/connect"
)

// A cancellable queue serializes renewals. A removed slot can leave
// immediately even when many other slots are waiting for a reply.
var renewalMutex = make(chan struct{}, 1)

// proxyJWTRenewBefore is how long before a client JWT's exp claim the watcher
// renews it. Tokens live 24h on the beta backend (and now mainnet's new
// format), so this fires ~12h into a token's life, leaving 12h of runway for
// retries. On backends still issuing long-lived tokens (~51 days), the
// threshold simply never fires until the token is 12h from its own expiry —
// the watcher is a no-op there, preserving the old behavior.
const proxyJWTRenewBefore = 12 * time.Hour

// proxyJWTRenewTimeout bounds a single /network/auth-client renewal call so a
// hung transport cannot block the watcher (and the process-wide mutex)
// indefinitely. Mirrors the account-JWT refresher's verification timeout.
const proxyJWTRenewTimeout = 30 * time.Second

// proxyJWTWatcherConfig carries everything the per-proxy renewal watcher
// needs. Every field except Tick is populated by the provideWithProxy wiring.
type proxyJWTWatcherConfig struct {
	Replacement chan<- clientJWTEntry
	// Deterministic watcher tests can supply a clock and fake platform.
	after    func(time.Duration) <-chan time.Time
	recovery *identityRecovery

	IdentityKey string
	ClientID    connect.Id
	// CurrentJWT is the live client JWT the proxy started with. It seeds the
	// watcher's expiry decision so a store-write failure at startup cannot
	// leave currentJwt empty (which would disable the exp-driven renewal).
	// Falls back to the store entry when empty.
	CurrentJWT string
	// Description is the client description sent with a renewal. It is a
	// fixed fallback for callers (and tests) that don't need it to track
	// runtime changes; DescribeFn, when set, takes priority and is
	// re-evaluated on every renewal instead.
	Description string
	// DescribeFn, when non-nil, recomputes the description immediately
	// before each renewal (startup check, hourly tick, or 401 fast-path)
	// instead of reusing the value captured when the watcher was started.
	// Without this, a runtime node rename (`urnet-tools rename`) or a
	// public-IP change picked up by ip-autodetect between renewals would
	// never reach the server: the watcher would keep sending the identity
	// string it had at startup for the proxy's entire lifetime.
	DescribeFn     func() string
	ApiURL         string
	ClientStrategy *connect.ClientStrategy
	OOB            *connect.ApiOutOfBandControl
	Transport      transportAuthSetter
	// RenewNow is signaled by the OOB's 401 callback (and available for
	// tests to drive the fast-path directly).
	RenewNow chan struct{}
	// Refused is signaled when the platform definitively refuses the
	// credential (revoked, expired, rejected). It forces a renewal behind the
	// same limiter: a refusal reaches neither the OOB 401 counter nor the
	// transport auth-failure counter, so without it nothing would renew.
	Refused chan struct{}
	// Tick overrides the internal 1h ticker in tests; nil means 1h.
	Tick       <-chan time.Time
	ProxyIndex int
	// InstanceId is the proxy's transport instance id from startup; it is
	// reused on every renewal so the server sees a stable session identity
	// instead of a fresh one per token rotation.
	InstanceId connect.Id
	// OnRenewed, when set, receives every renewed JWT right after it is
	// swapped into the OOB control and the transport. The extender activation
	// reads the live token through it, so a post a day after the last one never
	// carries a stale token.
	OnRenewed func(jwt string)
}

// runProxyJWTWatcher renews the proxy's client JWT before it expires and
// immediately when the backend rejects the current token. It blocks until ctx
// is done.
//
// Renewal conditions (OR):
//  1. Immediately at startup if the cached client JWT is already within
//     proxyJWTRenewBefore of expiry (covers hot-restart with an expired or
//     near-expired token — no waiting for the first hourly tick).
//  2. The cached client JWT's exp is within proxyJWTRenewBefore (12h).
//  3. The OOB control observed a 401 since the last reset (renew-now signal
//     from SetOn401, or the counter polled on tick).
//  4. The platform transport accumulated auth failures (ProxyAuthFailureCount
//     >= threshold) — the transport auth path is separate from the OOB, and
//     a 401 there would otherwise go undetected until the hourly tick.
//
// On success the fresh JWT (SAME client_id — the server UPDATEs the existing
// network_client row) is hot-swapped into the OOB control and the platform
// transport, then persisted to the client-JWT store so a restart reuses it.
func runProxyJWTWatcher(ctx context.Context, cfg proxyJWTWatcherConfig) {
	tick := cfg.Tick
	if tick == nil {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		tick = ticker.C
	}

	// Wire the immediate 401 trigger: when the OOB control sees a 401 it
	// pings renewNow (non-blocking), so renewal fires at once instead of
	// waiting up to an hour for the next tick. OOB is required (every
	// production and test config supplies it).
	cfg.OOB.SetOn401(func() {
		select {
		case cfg.RenewNow <- struct{}{}:
		default:
		}
	})

	currentJwt := cfg.CurrentJWT
	if currentJwt == "" {
		if entry, ok := globalClientJWTStore.Get(cfg.IdentityKey); ok {
			currentJwt = entry.ByClientJWT
		}
	}

	now := time.Now
	if cfg.recovery != nil && cfg.recovery.now != nil {
		now = cfg.recovery.now
	}
	recovery := cfg.recovery
	if recovery == nil {
		recovery = defaultIdentityRecovery(cfg)
	}
	var retry <-chan time.Time
	var finished bool
	var missingAccount string
	var confirmed string
	var confirmedAt time.Time
	var delay time.Duration
	descriptionText := func() string {
		if cfg.DescribeFn != nil {
			return cfg.DescribeFn()
		}
		return cfg.Description
	}
	applyRenewed := func(newJwt, accountJwt string) bool {
		renewNetwork := accountNetworkId(accountJwt)
		if renewNetwork == "" {
			if prev, ok := globalClientJWTStore.Get(cfg.IdentityKey); ok {
				renewNetwork = prev.NetworkID
			}
		}
		latest, readErr := readAccountJWT()
		if !identityCurrent(ctx, cfg.IdentityKey) || readErr != nil || latest != accountJwt ||
			validateRenewedLogin(newJwt, cfg.ClientID, renewNetwork, now()) != nil {
			return false
		}
		cfg.OOB.SetByJwt(newJwt)
		if cfg.OnRenewed != nil {
			cfg.OnRenewed(newJwt)
		}
		if cfg.Transport != nil {
			cfg.Transport.SetAuth(newProviderClientAuth(newJwt, cfg.InstanceId))
		}
		// Keep the stored network when the account JWT has no network_id claim.
		// A mismatch would make the store treat the entry as mint-fresh on
		// restart, silently losing the identity we just renewed.
		networkID := renewNetwork
		if networkID == "" {
			networkID = accountNetworkId(newJwt)
		}
		if err := globalClientJWTStore.rotateSameIdentity(cfg.IdentityKey, clientJWTEntry{
			ByClientJWT: newJwt,
			ClientID:    cfg.ClientID.String(),
			NetworkID:   networkID,
			MintedAt:    time.Now(),
		}, func() bool { return identityCurrent(ctx, cfg.IdentityKey) }); err != nil {
			tlog("⚠️ [jwt-renew] proxy[%d] %s renewal OK in memory but store write failed: %v — keeping old token armed for retry\n",
				cfg.ProxyIndex, proxyKeyDisplay(cfg.IdentityKey), err)
			return false
		}
		currentJwt = newJwt
		cfg.OOB.ResetAudit401Count()
		if exp := parseJWTExpiryTime(newJwt); exp != nil {
			tlog("🔁 [jwt-renew] proxy[%d] %s renewed client JWT (client_id %s, exp %s)\n",
				cfg.ProxyIndex, proxyKeyDisplay(cfg.IdentityKey), cfg.ClientID, formatDuration(time.Until(*exp)))
		} else {
			tlog("🔁 [jwt-renew] proxy[%d] %s renewed client JWT (client_id %s)\n",
				cfg.ProxyIndex, proxyKeyDisplay(cfg.IdentityKey), cfg.ClientID)
		}
		return true
	}
	recheck := func(rctx context.Context, accountJwt string) (bool, error) {
		select {
		case renewalMutex <- struct{}{}:
		case <-rctx.Done():
			return false, rctx.Err()
		}
		defer func() { <-renewalMutex }()
		renewCtx, cancel := context.WithTimeout(rctx, proxyJWTRenewTimeout)
		defer cancel()
		newJwt, err := renewClientJWTFn(renewCtx, cfg.ApiURL, accountJwt, cfg.ClientID, descriptionText(), cfg.ClientStrategy)
		globalAuthRateLimiter.ReportResult(err)
		if err != nil {
			if retryAfter, ok := renewalRefusal(err); ok {
				recordRecoveryHold(accountJwt, retryAfter, now())
			}
			return false, err
		}
		if !applyRenewed(newJwt, accountJwt) {
			return false, errors.New("renewed identity was not accepted")
		}
		return true, nil
	}
	renew := func() bool {
		select {
		case renewalMutex <- struct{}{}:
		case <-ctx.Done():
			return false
		}
		defer func() { <-renewalMutex }()
		renewCtx, cancel := context.WithTimeout(ctx, proxyJWTRenewTimeout)
		defer cancel()

		// H-2: route through the shared adaptive rate limiter (same AIMD
		// throttle as the mint path). Without this, a 401 storm drives one
		// renewal per backend-401 — the fast-path fires as fast as the
		// backend rejects, and the mutex serializes but does not rate-limit.
		if err := globalAuthRateLimiter.Wait(renewCtx); err != nil {
			missingAccount = ""
			tlog("⚠️ [jwt-renew] proxy[%d] %s renewal skipped: rate limiter: %v\n", cfg.ProxyIndex, proxyKeyDisplay(cfg.IdentityKey), err)
			return false
		}

		accountJWT, err := readAccountJWT()
		if err != nil || renewCtx.Err() != nil {
			missingAccount = ""
			tlog("[jwt-renew] proxy[%d] cannot read account JWT or request canceled, retrying\n", cfg.ProxyIndex)
			return false
		}
		if validateJWTExpiryAt(accountJWT, now()) != nil {
			// The server rejects a renewal under an expired account token.
			// The next tick or 401 reads the file again.
			logAccountTokenExpired()
			return false
		}
		newJwt, err := renewClientJWTFn(renewCtx, cfg.ApiURL, accountJWT, cfg.ClientID, descriptionText(), cfg.ClientStrategy)
		// Feed the outcome back so the limiter's AIMD adjusts (429s halve
		// the rate, sustained success creeps it back up).
		globalAuthRateLimiter.ReportResult(err)
		if err != nil {
			if retryAfter, ok := renewalRefusal(err); ok {
				recordRecoveryHold(accountJWT, retryAfter, now())
			}
			if cfg.Replacement != nil && !renewalBackendDegraded() && err == errClientMissing &&
				recoveryNetwork(accountJWT, currentJwt, cfg.ClientID, now()) != "" {
				if missingAccount == accountJWT {
					if confirmed != accountJWT {
						confirmed = accountJWT
						confirmedAt = now()
						recoveryConfirmed.Add(1)
						noteRecoveryRejected(cfg.IdentityKey)
						if line := recoveryProgressLine(); line != "" {
							tlog("%s\n", line)
						}
					}
				} else {
					missingAccount = accountJWT
					if identityRecoveryEnabled() {
						identityWaitingForIdentity(cfg.IdentityKey)
					}
					delay = time.Minute
					tlog("[identity] proxy[%d] same-ID renewal reports missing client, checking again before replacement\n", cfg.ProxyIndex)
				}
			} else {
				missingAccount = ""
				tlog("[jwt-renew] proxy[%d] renewal failed (%v), keeping identity for retry\n", cfg.ProxyIndex, redactedErrorMessage(err))
			}
			return false
		}
		missingAccount = ""
		if !applyRenewed(newJwt, accountJWT) {
			return false
		}
		return true
	}

	// H-4: snapshot the transport auth-failure count at startup and refresh
	// it after every successful renewal. ProxyAuthFailureCount is a CUMULATIVE
	// lifetime counter — comparing it raw against the threshold would renew
	// every hour forever once a flaky spell crossed 5 at any point. Comparing
	// against a baseline means only NEW failures since the last renewal
	// trigger the transport-auth fast path.
	authFailureBaseline := int64(0)
	if cfg.ProxyIndex >= 0 {
		authFailureBaseline = connect.ProxyAuthFailureCount(cfg.ProxyIndex)
	}

	scheduleRetry := func(d time.Duration) {
		if d <= 0 {
			d = time.Hour
		}
		after := cfg.after
		if after == nil {
			after = time.After
		}
		jitter := d / 2
		if jitter > time.Minute {
			jitter = time.Minute
		}
		retry = after(d + recoveryJitter(jitter))
	}
	attemptReplacement := func() {
		if confirmed == "" {
			return
		}
		identityWaitingForIdentity(cfg.IdentityKey)
		if confirmedAt.IsZero() {
			confirmedAt = now()
		}
		res := recovery.replaceSince(ctx, cfg, confirmed, currentJwt, confirmedAt, recheck)
		if res.renewed {
			identityRecoveryClear(cfg.IdentityKey)
			confirmed = ""
			confirmedAt = time.Time{}
			if cfg.ProxyIndex >= 0 {
				authFailureBaseline = connect.ProxyAuthFailureCount(cfg.ProxyIndex)
			}
			if line := recoveryProgressLine(); line != "" {
				tlog("%s\n", line)
			}
			return
		}
		if res.next.ByClientJWT != "" {
			recoveryReplaced.Add(1)
			identitySettling(cfg.IdentityKey, now())
			tlog("[identity] proxy[%d] stored replacement (client_id %s), rebuilding session\n", cfg.ProxyIndex, res.next.ClientID)
			select {
			case cfg.Replacement <- res.next:
				finished = true
			case <-ctx.Done():
			}
			return
		}
		recoveryDeferred.Add(1)
		tlog("[identity] proxy[%d] replacement deferred (%s), keeping saved identity\n", cfg.ProxyIndex, res.reason)
		if line := recoveryProgressLine(); line != "" {
			tlog("%s\n", line)
		}
		// A deferred attempt can outlive its account token or its proof.
		// Start the next check with the current account and a fresh pair of answers.
		confirmed, missingAccount = "", ""
		if !identityRecoveryEnabled() {
			identityRecoveryClear(cfg.IdentityKey)
		}
		scheduleRetry(res.retry)
	}

	renewIfNeeded := func(reason string, force bool) {
		if retry != nil {
			return
		}
		need := force || cfg.OOB.Audit401Count() > 0
		if !need && cfg.ProxyIndex >= 0 && connect.ProxyAuthFailureCount(cfg.ProxyIndex)-authFailureBaseline >= revokedIdentityAuthFailureThreshold {
			// The transport auth path is separate from the OOB; repeated
			// transport auth failures mean the bearer is being rejected at
			// the data-plane level even if no OOB call has fired.
			need = true
		}
		if !need && currentJwt != "" {
			if exp := parseJWTExpiryTime(currentJwt); exp != nil && exp.Sub(now()) < proxyJWTRenewBefore {
				need = true
			}
		}
		if need {
			tlog("🔁 [jwt-renew] proxy[%d] %s renewal trigger: %s\n", cfg.ProxyIndex, proxyKeyDisplay(cfg.IdentityKey), reason)
			delay = 10 * time.Minute
			confirmed = ""
			confirmedAt = time.Time{}
			if renew() {
				identityRecoveryClear(cfg.IdentityKey)
				if cfg.ProxyIndex >= 0 {
					authFailureBaseline = connect.ProxyAuthFailureCount(cfg.ProxyIndex)
				}
			} else if cfg.Replacement != nil && ctx.Err() == nil {
				if confirmed != "" {
					attemptReplacement()
				} else {
					if missingAccount == "" {
						identityRecoveryClear(cfg.IdentityKey)
					}
					scheduleRetry(delay)
				}
			}
		}
	}

	// Startup check: a hot-restart that reused an already-expired client JWT
	// must not sit as a black hole until the first hourly tick.
	renewIfNeeded("startup check", false)

	for !finished {
		select {
		case <-ctx.Done():
			if confirmed == "" || !finished {
				identityRecoveryClear(cfg.IdentityKey)
			}
			return
		case <-retry:
			retry = nil
			renewIfNeeded("retry", true)
		case <-tick:
			renewIfNeeded("hourly check", false)
		case <-cfg.RenewNow:
			renewIfNeeded("401 fast-path", false)
		case <-cfg.Refused:
			renewIfNeeded("the platform refused the credential", true)
		}
	}
}

// transportAuthSetter is what the renewal watcher needs of the platform
// transport: the new JWT. It is an interface because the direct identity may run
// a dual-stack transport group instead of one transport; both take the new auth.
// The field must be left as a nil interface, never a typed nil, when unset.
type transportAuthSetter interface {
	SetAuth(auth *connect.ClientAuth)
}
