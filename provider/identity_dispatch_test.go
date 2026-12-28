package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

type recoveryFixture struct {
	now                       time.Time
	network, account, jwtPath string
	old                       clientJWTEntry
	cfg                       proxyJWTWatcherConfig
	r                         identityRecovery
	calls                     int
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	dir := filepath.Join(setTestHome(t), ".urnetwork")
	t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "1")
	t.Setenv("URNETWORK_HOT_RESTART", "1")
	t.Cleanup(withGlobalStore(t, filepath.Join(dir, "store")))
	f := &recoveryFixture{now: time.Unix(2200000000, 0), network: connect.NewId().String(), jwtPath: filepath.Join(dir, "jwt")}
	f.account = sessionTestToken(f.network, "", f.now.Add(48*time.Hour))
	if err := os.WriteFile(f.jwtPath, []byte(f.account), 0600); err != nil {
		t.Fatal(err)
	}
	f.cfg = proxyJWTWatcherConfig{IdentityKey: "dispatch", ClientID: connect.NewId(), ProxyIndex: -1, recovery: &f.r}
	f.cfg.CurrentJWT = sessionTestToken(f.network, f.cfg.ClientID.String(), f.now.Add(time.Hour))
	f.old = clientJWTEntry{ClientID: f.cfg.ClientID.String(), ByClientJWT: f.cfg.CurrentJWT, NetworkID: f.network, MintedAt: f.now}
	if err := globalClientJWTStore.Put(f.cfg.IdentityKey, f.old); err != nil {
		t.Fatal(err)
	}
	f.r.now = func() time.Time { return f.now }
	f.r.sleep = func(_ context.Context, d time.Duration) error { f.now = f.now.Add(d); return nil }
	f.r.admit = func(context.Context, int) (func(), error) { return func() {}, nil }
	f.r.mint = func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
		f.calls++
		return &connect.AuthNetworkClientResult{ByClientJwt: sessionTestToken(f.network, connect.NewId().String(), f.now.Add(time.Hour))}, nil
	}
	previous := renewClientJWTFn
	t.Cleanup(func() { renewClientJWTFn = previous; identityRecoveryClear(f.cfg.IdentityKey) })
	return f
}

func TestRecoveryDispatch(t *testing.T) {
	for _, mode := range []string{"late", "hold", "renewed", "degraded-after-create"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecoveryFixture(t)
			degraded := renewalBackendDegraded
			defer func() { renewalBackendDegraded = degraded }()
			renewalBackendDegraded = func() bool { return mode == "degraded-after-create" && f.calls > 0 }
			f.r.admit = func(context.Context, int) (func(), error) {
				f.now = f.now.Add(time.Minute)
				switch mode {
				case "hold":
					recordRecoveryHold(f.account, time.Hour, f.now)
				case "renewed":
					entry := f.old
					entry.ByClientJWT = sessionTestToken(f.network, entry.ClientID, f.now.Add(24*time.Hour))
					if err := globalClientJWTStore.Put(f.cfg.IdentityKey, entry); err != nil {
						t.Fatal(err)
					}
				}
				return func() {}, nil
			}
			res := f.r.replaceSince(context.Background(), f.cfg, f.account, f.old.ByClientJWT, f.now, func(context.Context, string) (bool, error) { return true, nil })
			if mode == "hold" || mode == "renewed" {
				if f.calls != 0 {
					t.Fatal("created after a hold or a concurrent renewal")
				}
				return
			}
			if res.next.ByClientJWT == "" {
				t.Fatal(res.reason)
			}
			if d, err := recoveryBudgetWait(recoveryBudgetPath(f.network), "other", f.now); err != nil || d < 5*time.Second {
				t.Fatalf("dispatch left %v spacing, err %v", d, err)
			}
		})
	}
}

func TestRecoveryInterruptedTurnKeepsLostHistory(t *testing.T) {
	f := newRecoveryFixture(t)
	path := recoveryBudgetPath(f.network)
	key := f.cfg.IdentityKey
	if _, err := recordRecoveryLost(path, key, f.now); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Hour)
	if ok, _, err := reserveRecoveryTurn(path, key, f.now); !ok || err != nil {
		t.Fatal(err)
	}
	if err := giveBackRecoveryTurn(path, key, f.now); err != nil {
		t.Fatal(err)
	}
	if d, err := recordRecoveryLost(path, key, f.now.Add(time.Minute)); err != nil || d != 24*time.Hour {
		t.Fatalf("second loss waited %v, err %v", d, err)
	}
}

func TestRecoveryEmptyTokenOwnershipChanged(t *testing.T) {
	f := newRecoveryFixture(t)
	key := f.cfg.IdentityKey
	f.old.ByClientJWT = ""
	if err := globalClientJWTStore.Put(key, f.old); err != nil {
		t.Fatal(err)
	}
	other := f.old
	other.ClientID = connect.NewId().String()
	mint := f.r.mint
	f.r.mint = func(ctx context.Context, account string) (*connect.AuthNetworkClientResult, error) {
		if err := newClientJWTStore(globalClientJWTStore.path).Put(key, other); err != nil {
			t.Fatal(err)
		}
		return mint(ctx, account)
	}
	next, _ := recoverDamagedIdentity(context.Background(), f.cfg, f.account, f.old)
	saved, _ := newClientJWTStore(globalClientJWTStore.path).Get(key)
	if f.calls != 1 || next.ByClientJWT != "" || saved.ClientID != other.ClientID {
		t.Fatal("overwrote a different client with the same empty token")
	}
}

func TestRecoveryOverlappingRefusal(t *testing.T) {
	for _, order := range []string{"during replacement", "after replacement", "during registration"} {
		t.Run(order, func(t *testing.T) {
			f := newRecoveryFixture(t)
			path := recoveryBudgetPath(f.network)
			hold := func() { recordRecoveryHold(f.account, time.Hour, f.now) }
			if order == "during registration" {
				hold()
				resetRecoveryRefusals(f.account, f.now)
			} else {
				mint := f.r.mint
				f.r.mint = func(ctx context.Context, account string) (*connect.AuthNetworkClientResult, error) {
					if order == "during replacement" {
						hold()
					}
					return mint(ctx, account)
				}
				res := f.r.replaceSince(t.Context(), f.cfg, f.account, f.old.ByClientJWT, f.now, nil)
				if res.next.ByClientJWT == "" {
					t.Fatal(res.reason)
				}
				if order == "after replacement" {
					hold()
				}
			}
			b, err := readRecoveryBudgetFile(path, f.now)
			if err != nil || b.Refusals != 1 || !b.HoldUntil.Equal(b.Next) || !b.Next.Equal(f.now.Add(time.Hour)) {
				t.Fatalf("active hold lost: %+v, %v", b, err)
			}
			if ok, _, err := reserveRecoveryTurn(path, "fresh", b.HoldUntil); err != nil || !ok {
				t.Fatal("hold did not expire", err)
			}
			b, err = readRecoveryBudgetFile(path, f.now.Add(time.Hour))
			if err != nil || b.HoldUntil.After(f.now.Add(time.Hour)) || !b.Next.After(b.HoldUntil) {
				t.Fatal("replacement spacing extended the registration hold", err)
			}
			resetRecoveryRefusals(f.account, f.now.Add(time.Hour))
			b, err = readRecoveryBudgetFile(path, f.now.Add(time.Hour))
			if err != nil || b.Refusals != 0 {
				t.Fatal("expired hold survived success", err)
			}
		})
	}
}
