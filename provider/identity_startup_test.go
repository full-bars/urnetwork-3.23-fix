package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect"
)

func TestRecoveryStartupCustody(t *testing.T) {
	for _, mode := range []string{"mismatched", "bad-id", "wrong-network", "corrupt", "hold"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecoveryFixture(t)
			entry := f.old
			key := f.cfg.IdentityKey
			switch mode {
			case "mismatched":
				entry.ByClientJWT = sessionTestToken(f.network, connect.NewId().String(), f.now)
			case "bad-id":
				entry.ClientID = "broken"
			case "wrong-network":
				entry.ByClientJWT = sessionTestToken(connect.NewId().String(), entry.ClientID, f.now)
			case "corrupt":
				if err := os.WriteFile(globalClientJWTStore.path, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
				globalClientJWTStore = newClientJWTStore(globalClientJWTStore.path)
				key = "new"
			case "hold":
				recordRecoveryHold(f.account, time.Hour, f.now)
				key = "new"
			}
			if key != "new" {
				if err := globalClientJWTStore.Put(key, entry); err != nil {
					t.Fatal(err)
				}
			}
			renewClientJWTFn = func(_ context.Context, _, _ string, id connect.Id, _ string, _ *connect.ClientStrategy) (string, error) {
				if id != f.cfg.ClientID {
					t.Fatal("wrong renewal target")
				}
				return f.old.ByClientJWT, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			strategy := connect.NewClientStrategyWithDefaults(ctx)
			got, id, _, err := provideAuth(ctx, strategy, ":", docopt.Opts{}, "node", key)
			if mode == "mismatched" || mode == "bad-id" {
				if err != nil || got != f.old.ByClientJWT || id != f.cfg.ClientID {
					t.Fatalf("lost usable identity: %v", err)
				}
				if saved, _ := newClientJWTStore(globalClientJWTStore.path).Get(key); saved.ClientID != f.old.ClientID || saved.ByClientJWT != got {
					t.Fatal("repair did not persist")
				}
			} else {
				var deferred *storedRenewalFailure
				if !errors.As(err, &deferred) {
					t.Fatalf("unsafe startup did not defer: %v", err)
				}
			}
		})
	}
}

func TestRecoveryConfirmationSafety(t *testing.T) {
	for _, mode := range []string{"account", "wrong-network", "rate", "expired", "wrong-id"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecoveryFixture(t)
			d := &damagedStoredIdentity{Account: f.account, Confirm: true, Entry: f.old}
			calls := 0
			decision, _, err := handleDamagedSavedIdentity(context.Background(), d, f.account, f.cfg.IdentityKey, globalClientJWTStore,
				func(context.Context, string, connect.Id) (string, error) {
					calls++
					switch mode {
					case "account":
						return "", errClientMissing
					case "rate":
						return "", &connect.HttpStatusError{StatusCode: 429, RetryAfter: time.Hour}
					case "expired":
						return sessionTestToken(f.network, f.old.ClientID, time.Unix(1, 0)), nil
					case "wrong-id":
						return sessionTestToken(f.network, connect.NewId().String(), f.now), nil
					default:
						return sessionTestToken(connect.NewId().String(), f.old.ClientID, f.now), nil
					}
				}, f.r.sleep, func() bool { return mode != "account" })
			if decision != retryDamagedIdentity || err == nil || mode == "account" && calls != 0 {
				t.Fatalf("decision %d calls %d error %v", decision, calls, err)
			}
			if mode == "rate" {
				b, err := readRecoveryBudgetFile(recoveryBudgetPath(f.network), f.now)
				if err != nil || b.Refusals != 1 {
					t.Fatalf("missing hold: %v %v", b, err)
				}
			}
		})
	}
}

func TestRecoveryPreservesUnreadableStore(t *testing.T) {
	f := newRecoveryFixture(t)
	for _, data := range []string{"", "null", "{"} {
		if err := os.WriteFile(globalClientJWTStore.path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := globalClientJWTStore.rotateSameIdentity(f.cfg.IdentityKey, f.old, func() bool { return true }); err == nil {
			t.Fatal("renewal overwrote an unreadable store")
		}
		if raw, err := os.ReadFile(globalClientJWTStore.path); err != nil || string(raw) != data {
			t.Fatal("lost original bytes")
		}
	}
}

func TestRecoveryDamagedStartupExemption(t *testing.T) {
	for _, mode := range []string{"cancel", "defer", "salvage", "replace"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecoveryFixture(t)
			key := f.cfg.IdentityKey
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d := &damagedStoredIdentity{Account: f.account, Confirm: true, Entry: f.old}
			checkWaiting := func() {
				if _, ok := identityWaitingKeys.Load(key); !ok || !identityRecoveryExempted(key, f.now) {
					t.Error("startup exposed slot during recovery")
				}
			}
			decision, _, err := handleDamagedSavedIdentity(ctx, d, f.account, key, globalClientJWTStore,
				func(context.Context, string, connect.Id) (string, error) {
					checkWaiting()
					if mode == "salvage" {
						return f.old.ByClientJWT, nil
					}
					return "", errClientMissing
				}, func(ctx context.Context, delay time.Duration) error {
					checkWaiting()
					if mode == "cancel" {
						cancel()
					}
					return ctx.Err()
				}, func() bool { return ctx.Err() == nil })
			switch mode {
			case "cancel":
				if decision != retryDamagedIdentity || !errors.Is(err, context.Canceled) {
					t.Fatal("confirmation ignored cancellation")
				}
			case "salvage":
				if decision != salvagedDamagedIdentity {
					t.Fatal("renewal failed", err)
				}
			default:
				if decision != replaceDamagedIdentity {
					t.Fatal("replacement denied", err)
				}
				checkWaiting()
				f.r.admit = func(context.Context, int) (func(), error) {
					checkWaiting()
					if mode == "defer" {
						return nil, errors.New("busy")
					}
					return func() {}, nil
				}
				next, reason := recoverDamagedIdentity(ctx, f.cfg, f.account, f.old)
				if (next.ByClientJWT != "") != (mode == "replace") {
					t.Fatal(reason)
				}
			}
			if _, ok := identityWaitingKeys.Load(key); ok || identityRecoveryExempted(key, f.now) != (mode == "replace") || identityRecoveryExempted(key, f.now.Add(degradedReaperMinDownTime)) {
				t.Fatal("incorrect waiting or settling state")
			}
		})
	}
}

func TestRecoveryStartupOwnership(t *testing.T) {
	for _, mode := range []string{"sibling", "deleted", "changed"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecoveryFixture(t)
			key := f.cfg.IdentityKey
			switch mode {
			case "sibling":
				sibling := sessionTestToken(f.network, connect.NewId().String(), f.now)
				d := &damagedStoredIdentity{Entry: f.old, Account: sibling, Confirm: true}
				decision, _, _ := handleDamagedSavedIdentity(t.Context(), d, sibling, key, globalClientJWTStore, func(context.Context, string, connect.Id) (string, error) { return "", errClientMissing }, f.r.sleep, func() bool { return true })
				if decision != retryDamagedIdentity {
					t.Fatal("a sibling authorized rejection")
				}
			default:
				f.old.ClientID = "bad"
				f.old.ByClientJWT = "damaged"
				if err := globalClientJWTStore.Put(key, f.old); err != nil {
					t.Fatal(err)
				}
				f.r.admit = func(context.Context, int) (func(), error) {
					if mode == "deleted" {
						if err := globalClientJWTStore.Delete(key); err != nil {
							t.Fatal(err)
						}
					} else {
						other := f.old
						other.ByClientJWT = "another"
						if err := globalClientJWTStore.Put(key, other); err != nil {
							t.Fatal(err)
						}
					}
					return func() {}, nil
				}
				recoverDamagedIdentity(t.Context(), f.cfg, f.account, f.old)
				if f.calls != 0 {
					t.Fatal("allocated for a changed saved login")
				}
			}
		})
	}
}

// A repeated missing-client renewal answer for the same saved client under
// the owning account sign-in reaches the confirmation path instead of
// deferring startup forever; the saved login stays until confirmation.
func TestRecoveryMissingClientRepeatsToConfirmation(t *testing.T) {
	f := newRecoveryFixture(t)
	expired := sessionTestToken(f.network, f.cfg.ClientID.String(), time.Now().Add(-time.Hour))
	entry := f.old
	entry.ByClientJWT = expired
	if err := globalClientJWTStore.Put(f.cfg.IdentityKey, entry); err != nil {
		t.Fatal(err)
	}
	renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
		return "", errClientMissing
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := connect.NewClientStrategyWithDefaults(ctx)
	got, id, reused, err := provideAuth(ctx, strategy, ":", docopt.Opts{}, "node", f.cfg.IdentityKey)
	var deferred *storedRenewalFailure
	if !errors.As(err, &deferred) || !errors.Is(err, errClientMissing) || reused || got != "" || id != (connect.Id{}) {
		t.Fatalf("first provideAuth = token=%q id=%v reused=%v err=%v, want the saved login deferred", got, id, reused, err)
	}
	got, id, reused, err = provideAuth(ctx, strategy, ":", docopt.Opts{}, "node", f.cfg.IdentityKey)
	var damaged *damagedStoredIdentity
	if !errors.As(err, &damaged) || !damaged.Confirm || damaged.Entry.ClientID != entry.ClientID || damaged.Account != f.account || reused || got != "" || id != (connect.Id{}) {
		t.Fatalf("repeated provideAuth = token=%q id=%v reused=%v err=%v, want the confirmation path", got, id, reused, err)
	}
	if saved, ok := globalClientJWTStore.Get(f.cfg.IdentityKey); !ok || saved.ByClientJWT != expired || saved.ClientID != entry.ClientID {
		t.Fatalf("saved login = %+v ok=%v, want the expired token kept", saved, ok)
	}
}

// A client bearer for a sibling can get the same missing-client answer for an
// active client, so it never proves loss: repeated answers stay deferred and
// never reach the confirmation path or a replacement.
func TestRecoveryMissingClientSiblingBearerStaysDeferred(t *testing.T) {
	f := newRecoveryFixture(t)
	sibling := sessionTestToken(f.network, connect.NewId().String(), f.now.Add(48*time.Hour))
	if err := os.WriteFile(f.jwtPath, []byte(sibling), 0600); err != nil {
		t.Fatal(err)
	}
	expired := sessionTestToken(f.network, f.cfg.ClientID.String(), time.Now().Add(-time.Hour))
	entry := f.old
	entry.ByClientJWT = expired
	if err := globalClientJWTStore.Put(f.cfg.IdentityKey, entry); err != nil {
		t.Fatal(err)
	}
	renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
		return "", errClientMissing
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := connect.NewClientStrategyWithDefaults(ctx)
	for attempt := 1; attempt <= 3; attempt++ {
		_, _, reused, err := provideAuth(ctx, strategy, ":", docopt.Opts{}, "node", f.cfg.IdentityKey)
		var deferred *storedRenewalFailure
		var damaged *damagedStoredIdentity
		if errors.As(err, &damaged) || !errors.As(err, &deferred) || !errors.Is(err, errClientMissing) || reused {
			t.Fatalf("attempt %d: err=%v reused=%v, want a deferred failure that never confirms loss", attempt, err, reused)
		}
	}
	if saved, ok := globalClientJWTStore.Get(f.cfg.IdentityKey); !ok || saved.ByClientJWT != expired || saved.ClientID != entry.ClientID {
		t.Fatalf("saved login = %+v ok=%v, want the expired token kept", saved, ok)
	}
}

// A missing-client renewal answer for an expired saved login keeps the saved
// login but does not serve the expired token as a successful login.
func TestRecoveryMissingClientKeepsLoginOnDoubt(t *testing.T) {
	f := newRecoveryFixture(t)
	expired := sessionTestToken(f.network, f.cfg.ClientID.String(), time.Now().Add(-time.Hour))
	entry := f.old
	entry.ByClientJWT = expired
	if err := globalClientJWTStore.Put(f.cfg.IdentityKey, entry); err != nil {
		t.Fatal(err)
	}
	renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
		return "", errClientMissing
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := connect.NewClientStrategyWithDefaults(ctx)
	got, id, reused, err := provideAuth(ctx, strategy, ":", docopt.Opts{}, "node", f.cfg.IdentityKey)
	var deferred *storedRenewalFailure
	if !errors.As(err, &deferred) || reused || got != "" || id != (connect.Id{}) {
		t.Fatalf("provideAuth = token=%q id=%v reused=%v err=%v, want the saved login kept and the login deferred", got, id, reused, err)
	}
	saved, ok := globalClientJWTStore.Get(f.cfg.IdentityKey)
	if !ok || saved.ByClientJWT != expired || saved.ClientID != entry.ClientID {
		t.Fatalf("saved login = %+v ok=%v, want the expired token kept", saved, ok)
	}
}

// A renewal whose store write is refused because another writer owns the slot
// must not report the renewed token as live or persist it.
func TestStartupRenewalRefusedByStoreOwnershipDoesNotBind(t *testing.T) {
	f := newRecoveryFixture(t)
	expired := sessionTestToken(f.network, f.cfg.ClientID.String(), time.Now().Add(-time.Hour))
	entry := f.old
	entry.ByClientJWT = expired
	if err := globalClientJWTStore.Put(f.cfg.IdentityKey, entry); err != nil {
		t.Fatal(err)
	}
	renewed := sessionTestToken(f.network, f.cfg.ClientID.String(), time.Now().Add(time.Hour))
	otherID := connect.NewId().String()
	other := sessionTestToken(f.network, otherID, time.Now().Add(time.Hour))
	renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
		// Another writer saves a different client for this slot while the
		// renewal is in flight.
		next := entry
		next.ClientID = otherID
		next.ByClientJWT = other
		if err := globalClientJWTStore.Put(f.cfg.IdentityKey, next); err != nil {
			t.Fatal(err)
		}
		return renewed, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := connect.NewClientStrategyWithDefaults(ctx)
	got, id, reused, err := provideAuth(ctx, strategy, ":", docopt.Opts{}, "node", f.cfg.IdentityKey)
	var deferred *storedRenewalFailure
	if err == nil || !errors.As(err, &deferred) || reused || got != "" || id != (connect.Id{}) {
		t.Fatalf("ownership refusal: token=%q id=%v reused=%v err=%v, want a deferred failure", got, id, reused, err)
	}
	saved, ok := globalClientJWTStore.Get(f.cfg.IdentityKey)
	if !ok || saved.ClientID != otherID || saved.ByClientJWT != other {
		t.Fatalf("saved login = %+v ok=%v, want the other writer's client kept", saved, ok)
	}
}
