package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect"
)

func TestIdentityRecoveryVerdict(t *testing.T) {
	for _, tt := range []struct {
		msg     string
		limit   bool
		token   string
		missing bool
	}{
		{"Client does not exist.", false, "", true},
		{"Client does not exist.", true, "", false},
		{"Client does not exist.", false, "unexpected", false},
		{"401 Client does not exist.", false, "", false},
		{"Client does not exist", false, "", false},
		{"403", false, "", false},
	} {
		err := renewalRejection(&connect.AuthNetworkClientResult{ByClientJwt: tt.token, Error: &connect.AuthNetworkClientError{Message: tt.msg, ClientLimitExceeded: tt.limit}})
		if errors.Is(err, errClientMissing) != tt.missing {
			t.Fatal(tt)
		}
	}
}

func TestIdentityRecoveryRefusalClassification(t *testing.T) {
	for _, tt := range []struct {
		err        error
		refusal    bool
		retryAfter time.Duration
	}{
		{errIdentityLimit, true, 0},
		{&connect.HttpStatusError{StatusCode: 409}, true, 0},
		{&connect.HttpStatusError{StatusCode: 429, RetryAfter: 7 * time.Second}, true, 7 * time.Second},
		{&connect.HttpStatusError{StatusCode: 503, RetryAfter: 5 * time.Second}, false, 0},
		{&connect.HttpStatusError{StatusCode: 401}, false, 0},
		{context.DeadlineExceeded, false, 0},
	} {
		ra, ok := recoveryRefusal(tt.err)
		if ok != tt.refusal || ra != tt.retryAfter {
			t.Fatalf("recoveryRefusal(%v) = %v,%v want %v,%v", tt.err, ra, ok, tt.retryAfter, tt.refusal)
		}
	}
	if _, ok := renewalRefusal(&connect.HttpStatusError{StatusCode: 409}); ok {
		t.Fatal("renewal 409 set the create refusal hold")
	}
	if _, ok := renewalRefusal(&connect.HttpStatusError{StatusCode: 503, RetryAfter: 5 * time.Second}); ok {
		t.Fatal("renewal 503 set the create refusal hold")
	}
	if _, ok := renewalRefusal(&connect.HttpStatusError{StatusCode: 429}); !ok {
		t.Fatal("renewal 429 did not set the refusal hold")
	}
}

func TestStartupRenewalRetryBackoff(t *testing.T) {
	for _, code := range []int{403, 500, 503} {
		err := &connect.HttpStatusError{StatusCode: code}
		if d := startupRenewalRetryDelay(err, 1); d <= 0 || d > 15*time.Second {
			t.Fatalf("status %d attempt 1 delay = %s, want short ramp", code, d)
		}
		if d := startupRenewalRetryDelay(err, 0); d <= 0 || d > 15*time.Second {
			t.Fatalf("status %d attempt 0 delay = %s, want short ramp", code, d)
		}
		prev := time.Duration(0)
		for attempt := 4; attempt <= 9; attempt++ {
			d := startupRenewalRetryDelay(err, attempt)
			if d <= prev || d < 30*time.Second {
				t.Fatalf("status %d attempt %d delay = %s, want growth from 30s", code, attempt, d)
			}
			prev = d
		}
		d := startupRenewalRetryDelay(err, 100)
		if d < 10*time.Minute || d > 11*time.Minute {
			t.Fatalf("status %d attempt 100 delay = %s, want a 10 minute ceiling with jitter", code, d)
		}
	}
}

func TestIdentityRecoveryBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget")
	now := time.Unix(1000, 0)
	if granted, _, err := reserveRecoveryTurn(path, "a", now); err != nil || !granted {
		t.Fatalf("first turn: granted=%v err=%v", granted, err)
	}
	b, err := readRecoveryBudgetFile(path, now)
	if err != nil {
		t.Fatal(err)
	}
	spacing := b.Next.Sub(now)
	if spacing < recoverySpacing || spacing >= recoverySpacing+recoverySpacingJitter {
		t.Fatalf("spacing = %s, want 5s plus up to 1s jitter", spacing)
	}
	if granted, wait, err := reserveRecoveryTurn(path, "b", now); err != nil || granted || wait < recoverySpacing || wait >= recoverySpacing+recoverySpacingJitter {
		t.Fatalf("second slot in line: granted=%v wait=%s err=%v", granted, wait, err)
	}
	if granted, _, err := reserveRecoveryTurn(path, "b", now.Add(spacing)); err != nil || !granted {
		t.Fatalf("second slot after spacing: granted=%v err=%v", granted, err)
	}
	// A success keeps the slot for 24 hours from the success.
	successAt := now.Add(time.Minute)
	if err := recordRecoverySuccess(path, "a", successAt); err != nil {
		t.Fatal(err)
	}
	if granted, wait, err := reserveRecoveryTurn(path, "a", successAt.Add(23*time.Hour)); err != nil || granted || wait < time.Hour-recoverySlotCooldown%time.Hour || wait <= 0 {
		t.Fatalf("slot cooldown: granted=%v wait=%s err=%v", granted, wait, err)
	}
	if granted, _, err := reserveRecoveryTurn(path, "a", successAt.Add(recoverySlotCooldown)); err != nil || !granted {
		t.Fatalf("slot after cooldown: granted=%v err=%v", granted, err)
	}

	// Refusals double from 5 minutes to 1 hour; a longer Retry-After wins.
	holdPath := filepath.Join(t.TempDir(), "hold")
	at := time.Unix(2000, 0)
	for i, want := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour} {
		got, err := recordRecoveryRefusalTurn(holdPath, "a", 0, at)
		if err != nil || got != want {
			t.Fatalf("refusal %d hold=%s want %s err=%v", i+1, got, want, err)
		}
	}
	got, err := recordRecoveryRefusalTurn(holdPath, "a", 3*time.Hour, at)
	if err != nil || got != 3*time.Hour {
		t.Fatalf("retry-after hold=%s err=%v", got, err)
	}
	if err := recordRecoverySuccess(holdPath, "a", at.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err = recordRecoveryRefusalTurn(holdPath, "a", 0, at.Add(4*time.Hour))
	if err != nil || got != 5*time.Minute {
		t.Fatalf("hold after success=%s err=%v", got, err)
	}

	// A clear refusal releases the slot; a lost reply waits 1h then 24h.
	lostPath := filepath.Join(t.TempDir(), "lost")
	if granted, _, err := reserveRecoveryTurn(lostPath, "x", at); err != nil || !granted {
		t.Fatalf("reserve before refusal: granted=%v err=%v", granted, err)
	}
	if _, err := recordRecoveryRefusalTurn(lostPath, "x", 0, at); err != nil {
		t.Fatal(err)
	}
	lb, _ := readRecoveryBudgetFile(lostPath, at)
	if _, ok := lb.Slots[recoverySlotName("x")]; ok {
		t.Fatal("clear refusal kept the slot cooldown")
	}
	if wait, err := recordRecoveryLost(lostPath, "x", at); err != nil || wait != time.Hour {
		t.Fatalf("first lost wait=%s err=%v", wait, err)
	}
	if wait, err := recordRecoveryLost(lostPath, "x", at); err != nil || wait != 24*time.Hour {
		t.Fatalf("second lost wait=%s err=%v", wait, err)
	}

	// A corrupt budget grants nothing.
	corrupt := filepath.Join(t.TempDir(), "corrupt")
	if err := os.WriteFile(corrupt, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if granted, _, err := reserveRecoveryTurn(corrupt, "z", now); err == nil || granted {
		t.Fatal("corrupt budget allowed a create")
	}
}

func TestRecoveryManySlotsSpacing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget")
	now := time.Unix(5000, 0)
	start := now
	spacings := make([]time.Duration, 0, 100)
	for i := 0; i < 100; i++ {
		key := fmt.Sprintf("slot-%d", i)
		prevNext := now
		if i > 0 {
			b, err := readRecoveryBudgetFile(path, now)
			if err != nil {
				t.Fatal(err)
			}
			prevNext = b.Next
		}
		for {
			granted, wait, err := reserveRecoveryTurn(path, key, now)
			if err != nil {
				t.Fatal(err)
			}
			if granted {
				break
			}
			if wait <= 0 {
				t.Fatal("closed window without wait")
			}
			now = now.Add(wait)
		}
		if i > 0 {
			spacings = append(spacings, now.Sub(prevNext.Add(-recoverySpacing)))
		}
		b, err := readRecoveryBudgetFile(path, now)
		if err != nil {
			t.Fatal(err)
		}
		if gap := b.Next.Sub(now); gap < recoverySpacing || gap >= recoverySpacing+recoverySpacingJitter {
			t.Fatalf("slot %d spacing %s", i, gap)
		}
	}
	if len(spacings) != 99 {
		t.Fatalf("spacings = %d", len(spacings))
	}
	if elapsed := now.Sub(start); elapsed < 99*recoverySpacing || elapsed >= 99*(recoverySpacing+recoverySpacingJitter) {
		t.Fatalf("100 slots elapsed = %s", elapsed)
	}
}

func TestRecoveryWaitAndRefusalRules(t *testing.T) {
	setup := func(t *testing.T) (string, time.Time, string, connect.Id, string, clientJWTEntry) {
		t.Helper()
		home := setTestHome(t)
		t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "1")
		t.Setenv("URNETWORK_HOT_RESTART", "1")
		t.Setenv("DISABLE_DIRECT_IP", "0")
		path := filepath.Join(home, ".urnetwork", "store")
		t.Cleanup(withGlobalStore(t, path))
		now := time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC)
		network := connect.NewId().String()
		id := connect.NewId()
		account := sessionTestToken(network, "", now.Add(1000*time.Hour))
		if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte(account), 0600); err != nil {
			t.Fatal(err)
		}
		old := sessionTestToken(network, id.String(), now.Add(30*24*time.Hour))
		entry := clientJWTEntry{ByClientJWT: old, NetworkID: network, ClientID: id.String(), MintedAt: now}
		if err := globalClientJWTStore.Put("direct", entry); err != nil {
			t.Fatal(err)
		}
		return path, now, network, id, account, entry
	}

	t.Run("waits in line then creates once", func(t *testing.T) {
		_, now, network, id, account, old := setup(t)
		fakeNow := now
		calls := 0
		var slept []time.Duration
		replacement := sessionTestToken(network, connect.NewId().String(), now.Add(time.Hour))
		r := &identityRecovery{
			now: func() time.Time { return fakeNow },
			sleep: func(_ context.Context, d time.Duration) error {
				slept = append(slept, d)
				fakeNow = fakeNow.Add(d)
				return nil
			},
			admit: func(context.Context, int) (func(), error) { return func() {}, nil },
			mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
				calls++
				return &connect.AuthNetworkClientResult{ByClientJwt: replacement}, nil
			},
		}
		cfg := proxyJWTWatcherConfig{IdentityKey: "direct", ClientID: id}
		// First slot takes a turn and succeeds.
		if next, reason := r.replace(context.Background(), cfg, account, old.ByClientJWT); next.ByClientJWT != replacement {
			t.Fatalf("first replace: %s", reason)
		}
		// A second slot starting at the same time must sleep until the next turn.
		otherID := connect.NewId()
		otherOld := sessionTestToken(network, otherID.String(), now.Add(time.Hour))
		res := r.replaceSince(context.Background(), proxyJWTWatcherConfig{IdentityKey: "other", ClientID: otherID}, account, otherOld, fakeNow, nil)
		if res.next.ByClientJWT == "" || len(slept) == 0 || calls != 2 {
			t.Fatalf("line wait result=%+v slept=%v calls=%d", res, slept, calls)
		}
		if total := slept[0]; total < recoverySpacing || total >= recoverySpacing+2*recoverySpacingJitter {
			t.Fatalf("line wait = %s", total)
		}
	})

	t.Run("unrelated client limit hold does not stop recovery", func(t *testing.T) {
		_, now, network, id, account, old := setup(t)
		resetClientLimitHoldsForTest()
		t.Cleanup(resetClientLimitHoldsForTest)
		other := connect.NewId()
		hold := clientLimitHoldFor(other, now)
		hold.Restore(now.Add(15 * time.Minute))
		if path, err := clientLimitHoldPath(); err == nil {
			raw, _ := json.Marshal(clientLimitHoldFile{other.String(): now.Add(15 * time.Minute).Unix()})
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
		calls := 0
		replacement := sessionTestToken(network, connect.NewId().String(), now.Add(time.Hour))
		r := &identityRecovery{now: func() time.Time { return now },
			sleep: func(context.Context, time.Duration) error { return nil },
			admit: func(context.Context, int) (func(), error) { return func() {}, nil },
			mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
				calls++
				return &connect.AuthNetworkClientResult{ByClientJwt: replacement}, nil
			}}
		next, reason := r.replace(context.Background(), proxyJWTWatcherConfig{IdentityKey: "direct", ClientID: id}, account, old.ByClientJWT)
		if next.ByClientJWT != replacement || calls != 1 {
			t.Fatalf("unrelated hold blocked recovery: %s calls=%d", reason, calls)
		}
	})

	t.Run("ten minute wait rechecks once before create", func(t *testing.T) {
		path, now, network, id, account, old := setup(t)
		// Hold the line for 11 minutes.
		if _, _, err := reserveRecoveryTurn(globalClientJWTStore.path+".recovery-"+network, "busy", now); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		// Recreate the old entry after truncating.
		if err := globalClientJWTStore.Put("direct", old); err != nil {
			t.Fatal(err)
		}
		budgetPath := globalClientJWTStore.path + ".recovery-" + network
		if err := atomicWriteFileSynced(budgetPath, []byte(`{"next":"2040-01-01T00:11:00Z","slots":{},"refusals":0}`), 0600); err != nil {
			t.Fatal(err)
		}
		fakeNow := now
		slept := false
		calls := 0
		rechecks := 0
		replacement := sessionTestToken(network, connect.NewId().String(), now.Add(time.Hour))
		r := &identityRecovery{now: func() time.Time { return fakeNow },
			sleep: func(_ context.Context, d time.Duration) error { slept = true; fakeNow = fakeNow.Add(d); return nil },
			admit: func(context.Context, int) (func(), error) { return func() {}, nil },
			mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
				calls++
				return &connect.AuthNetworkClientResult{ByClientJwt: replacement}, nil
			}}
		cfg := proxyJWTWatcherConfig{IdentityKey: "direct", ClientID: id}
		res := r.replaceSince(context.Background(), cfg, account, old.ByClientJWT, now, func(context.Context, string) (bool, error) {
			rechecks++
			return false, errClientMissing
		})
		if res.next.ByClientJWT == "" || !slept || rechecks != 1 || calls != 1 {
			t.Fatalf("recheck flow res=%+v slept=%v rechecks=%d calls=%d", res, slept, rechecks, calls)
		}

		// If the recheck renews instead, no create is sent.
		if err := globalClientJWTStore.Put("direct", old); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(budgetPath)
		if _, _, err := reserveRecoveryTurn(budgetPath, "busy", now); err != nil {
			t.Fatal(err)
		}
		_ = atomicWriteFileSynced(budgetPath, []byte(`{"next":"2040-01-01T00:11:00Z","slots":{}}`), 0600)
		fakeNow = now
		calls, rechecks = 0, 0
		r.mint = func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
			calls++
			return nil, errors.New("must not create")
		}
		res = r.replaceSince(context.Background(), cfg, account, old.ByClientJWT, now, func(context.Context, string) (bool, error) {
			rechecks++
			return true, nil
		})
		if !res.renewed || calls != 0 || rechecks != 1 {
			t.Fatalf("renewed recheck res=%+v calls=%d rechecks=%d", res, calls, rechecks)
		}
	})

	t.Run("refusal holds all slots and gives the turn back", func(t *testing.T) {
		_, now, network, id, account, old := setup(t)
		fakeNow := now
		attempts := 0
		replacement := sessionTestToken(network, connect.NewId().String(), now.Add(time.Hour))
		r := &identityRecovery{now: func() time.Time { return fakeNow },
			sleep: func(_ context.Context, d time.Duration) error { fakeNow = fakeNow.Add(d); return nil },
			admit: func(context.Context, int) (func(), error) { return func() {}, nil },
			mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
				attempts++
				if attempts == 1 {
					return &connect.AuthNetworkClientResult{Error: &connect.AuthNetworkClientError{ClientLimitExceeded: true}}, nil
				}
				return &connect.AuthNetworkClientResult{ByClientJwt: replacement}, nil
			}}
		cfg := proxyJWTWatcherConfig{IdentityKey: "direct", ClientID: id}
		res := r.replaceSince(context.Background(), cfg, account, old.ByClientJWT, now, nil)
		if res.next.ByClientJWT != "" || res.retry != recoveryRefusalHold {
			t.Fatalf("refusal res=%+v", res)
		}
		b, _ := readRecoveryBudgetFile(globalClientJWTStore.path+".recovery-"+network, now)
		if _, ok := b.Slots[recoverySlotName("direct")]; ok {
			t.Fatal("refusal spent the 24h slot allowance")
		}
		// After the hold the same slot can go again.
		fakeNow = now.Add(res.retry)
		res = r.replaceSince(context.Background(), cfg, account, old.ByClientJWT, now, nil)
		if res.next.ByClientJWT != replacement {
			t.Fatalf("slot did not get its turn back after refusal: %+v", res)
		}
	})

	t.Run("lost reply waits one hour then a day", func(t *testing.T) {
		_, now, network, id, account, old := setup(t)
		replacement := sessionTestToken(network, connect.NewId().String(), now.Add(10000*time.Hour))
		attempts := 0
		fakeNow := now
		r2 := &identityRecovery{now: func() time.Time { return fakeNow },
			sleep: func(_ context.Context, d time.Duration) error { fakeNow = fakeNow.Add(d); return nil },
			admit: func(context.Context, int) (func(), error) { return func() {}, nil },
			mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
				attempts++
				if attempts < 3 {
					return nil, context.DeadlineExceeded
				}
				return &connect.AuthNetworkClientResult{ByClientJwt: replacement}, nil
			}}
		cfg := proxyJWTWatcherConfig{IdentityKey: "direct", ClientID: id}
		res := r2.replaceSince(context.Background(), cfg, account, old.ByClientJWT, now, nil)
		if res.retry != time.Hour {
			t.Fatalf("first lost reply retry=%s", res.retry)
		}
		fakeNow = now.Add(res.retry)
		res = r2.replaceSince(context.Background(), cfg, account, old.ByClientJWT, now, nil)
		if res.retry != 24*time.Hour {
			t.Fatalf("second lost reply retry=%s", res.retry)
		}
		fakeNow = fakeNow.Add(res.retry)
		res = r2.replaceSince(context.Background(), cfg, account, old.ByClientJWT, now, nil)
		if res.next.ByClientJWT != replacement {
			t.Fatalf("lost reply slot did not recover: %+v", res)
		}
	})
}

func TestRecoveryReservesTurnBeforeAdmissionAndReleasesHandoff(t *testing.T) {
	setup := func(t *testing.T) (string, time.Time, string, connect.Id, string, clientJWTEntry) {
		t.Helper()
		home := setTestHome(t)
		t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "1")
		t.Setenv("URNETWORK_HOT_RESTART", "1")
		t.Setenv("DISABLE_DIRECT_IP", "0")
		path := filepath.Join(home, ".urnetwork", "store")
		t.Cleanup(withGlobalStore(t, path))
		now := time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC)
		network := connect.NewId().String()
		id := connect.NewId()
		account := sessionTestToken(network, "", now.Add(1000*time.Hour))
		if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte(account), 0600); err != nil {
			t.Fatal(err)
		}
		old := sessionTestToken(network, id.String(), now.Add(30*24*time.Hour))
		entry := clientJWTEntry{ByClientJWT: old, NetworkID: network, ClientID: id.String(), MintedAt: now}
		if err := globalClientJWTStore.Put("direct", entry); err != nil {
			t.Fatal(err)
		}
		return path, now, network, id, account, entry
	}

	t.Run("reserves turn before admission without handoff lock", func(t *testing.T) {
		_, now, network, id, account, old := setup(t)
		budgetPath := globalClientJWTStore.path + ".recovery-" + network
		replacement := sessionTestToken(network, connect.NewId().String(), now.Add(24*time.Hour))
		admitCalls, mintCalls := 0, 0
		reservedBeforeAdmit := false
		handoffFreeDuringAdmit := false
		r := &identityRecovery{
			now:   func() time.Time { return now },
			sleep: func(context.Context, time.Duration) error { return nil },
			admit: func(context.Context, int) (func(), error) {
				admitCalls++
				if b, err := readRecoveryBudgetFile(budgetPath, now); err == nil {
					_, reservedBeforeAdmit = b.Slots[recoverySlotName("direct")]
				}
				if identityHandoff.TryLock() {
					handoffFreeDuringAdmit = true
					identityHandoff.Unlock()
				}
				return func() {}, nil
			},
			mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
				mintCalls++
				return &connect.AuthNetworkClientResult{ByClientJwt: replacement}, nil
			},
		}
		next, reason := r.replace(context.Background(), proxyJWTWatcherConfig{IdentityKey: "direct", ClientID: id}, account, old.ByClientJWT)
		if next.ByClientJWT != replacement || mintCalls != 1 || admitCalls != 1 {
			t.Fatalf("replace result=%s mintCalls=%d admitCalls=%d", reason, mintCalls, admitCalls)
		}
		if !reservedBeforeAdmit {
			t.Fatal("admission ran before the recovery turn was reserved")
		}
		if !handoffFreeDuringAdmit {
			t.Fatal("recovery held the handoff lock across admission")
		}
		if identityHandoff.TryLock() {
			identityHandoff.Unlock()
		} else {
			t.Fatal("handoff read lock stayed held after replace")
		}
	})

	t.Run("releases handoff during recheck", func(t *testing.T) {
		_, now, network, id, account, old := setup(t)
		budgetPath := globalClientJWTStore.path + ".recovery-" + network
		b := recoveryBudget{Next: now.Add(11 * time.Minute), Slots: map[string]time.Time{}}
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		if err := atomicWriteFileSynced(budgetPath, raw, 0600); err != nil {
			t.Fatal(err)
		}
		fakeNow := now
		replacement := sessionTestToken(network, connect.NewId().String(), now.Add(24*time.Hour))
		rechecks, mintCalls := 0, 0
		handoffFreeDuringRecheck := false
		r := &identityRecovery{
			now:   func() time.Time { return fakeNow },
			sleep: func(_ context.Context, d time.Duration) error { fakeNow = fakeNow.Add(d); return nil },
			admit: func(context.Context, int) (func(), error) { return func() {}, nil },
			mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
				mintCalls++
				return &connect.AuthNetworkClientResult{ByClientJwt: replacement}, nil
			},
		}
		res := r.replaceSince(context.Background(), proxyJWTWatcherConfig{IdentityKey: "direct", ClientID: id}, account, old.ByClientJWT, now, func(context.Context, string) (bool, error) {
			rechecks++
			if identityHandoff.TryLock() {
				handoffFreeDuringRecheck = true
				identityHandoff.Unlock()
			}
			return false, errClientMissing
		})
		if res.next.ByClientJWT != replacement || rechecks != 1 || mintCalls != 1 {
			t.Fatalf("recheck flow res=%+v rechecks=%d mintCalls=%d", res, rechecks, mintCalls)
		}
		if !handoffFreeDuringRecheck {
			t.Fatal("recovery held the handoff lock during the renewal recheck")
		}
		if identityHandoff.TryLock() {
			identityHandoff.Unlock()
		} else {
			t.Fatal("handoff read lock stayed held after the recheck")
		}
		if got, ok := newClientJWTStore(globalClientJWTStore.path).Get("direct"); !ok || got.ByClientJWT != replacement {
			t.Fatalf("replacement was not stored: %+v ok=%v", got, ok)
		}
	})
}

func TestIdentityRecovery(t *testing.T) {
	for _, mode := range []string{"running", "renewed", "expired", "returning", "direct-off", "wrong-network", "canceled", "reload", "swap", "disabled", "account", "client", "limit", "stale", "invalid", "degraded", "lost", "disk"} {
		t.Run(mode, func(t *testing.T) {
			home := setTestHome(t)
			t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "1")
			t.Setenv("URNETWORK_HOT_RESTART", "1")
			t.Setenv("DISABLE_DIRECT_IP", "0")
			path := filepath.Join(home, ".urnetwork", "store")
			defer withGlobalStore(t, path)()
			now := time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC)
			network := connect.NewId().String()
			id, next := connect.NewId(), connect.NewId()
			token := func(net, client string, exp time.Time) string {
				m := map[string]any{"network_id": net, "exp": exp.Unix()}
				if client != "" {
					m["client_id"] = client
				}
				return createFakeJWTWithClaims(m)
			}
			account := token(network, "", now.Add(time.Hour))
			if mode == "client" {
				account = token(network, next.String(), now.Add(time.Hour))
			}
			if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte(account), 0600); err != nil {
				t.Fatal(err)
			}
			old := token(network, id.String(), now.Add(30*24*time.Hour))
			if mode == "wrong-network" {
				old = token(connect.NewId().String(), id.String(), now.Add(time.Hour))
			}
			if mode == "expired" {
				old = token(network, id.String(), time.Unix(1, 0))
			}
			key := "direct"
			if mode == "reload" || mode == "returning" {
				key = "fake-proxy"
			}
			entry := clientJWTEntry{ByClientJWT: old, NetworkID: network, ClientID: id.String(), MintedAt: now}
			if err := globalClientJWTStore.Put(key, entry); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "reload" || mode == "returning" {
				ctx = withProxyLaunchGen(ctx, beginProxyLaunch(key))
			}
			if mode == "disabled" {
				t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "0")
			}
			if mode == "swap" {
				identityHandoff.Lock()
				defer identityHandoff.Unlock()
			}
			degraded := renewalBackendDegraded
			renewalBackendDegraded = func() bool { return mode == "degraded" }
			defer func() { renewalBackendDegraded = degraded }()
			calls := 0
			replacement := token(network, next.String(), now.Add(time.Hour))
			r := identityRecovery{now: func() time.Time { return now }, sleep: func(context.Context, time.Duration) error { return nil },
				admit: func(context.Context, int) (func(), error) {
					if mode == "account" {
						if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte("changed"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					return func() {}, nil
				},
				mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
					calls++
					switch mode {
					case "direct-off":
						t.Setenv("DISABLE_DIRECT_IP", "1")
					case "canceled":
						cancel()
					case "reload":
						beginProxyLaunch(key)
					case "limit":
						return &connect.AuthNetworkClientResult{Error: &connect.AuthNetworkClientError{ClientLimitExceeded: true}}, nil
					case "lost":
						return nil, context.DeadlineExceeded
					case "disk":
						rename := atomicFileRename
						t.Cleanup(func() { atomicFileRename = rename })
						atomicFileRename = func(src, dst string) error {
							if dst == path {
								return os.ErrPermission
							}
							return rename(src, dst)
						}
					case "invalid":
						return &connect.AuthNetworkClientResult{ByClientJwt: old}, nil
					case "stale":
						other := newClientJWTStore(path)
						entry.ByClientJWT = token(network, id.String(), now.Add(2*time.Hour))
						if err := other.Put(key, entry); err != nil {
							t.Fatal(err)
						}
					}
					return &connect.AuthNetworkClientResult{ByClientJwt: replacement}, nil
				}}
			cfg := proxyJWTWatcherConfig{IdentityKey: key, ClientID: id, CurrentJWT: old, recovery: &r, ProxyIndex: -1}
			if mode == "running" || mode == "renewed" || mode == "expired" || mode == "returning" {
				previous := renewClientJWTFn
				defer func() { renewClientJWTFn = previous }()
				renewals := 0
				renewClientJWTFn = func(_ context.Context, _, bearer string, requested connect.Id, _ string, _ *connect.ClientStrategy) (string, error) {
					renewals++
					if requested != id || bearer != account {
						t.Fatal("wrong renewal target")
					}
					if mode == "renewed" && renewals == 3 {
						cancel()
						return "", context.Canceled
					}
					if mode == "renewed" && renewals == 2 {
						return token(network, id.String(), now.Add(time.Hour)), nil
					}
					if mode == "returning" && renewals == 1 {
						return "", context.DeadlineExceeded
					}
					return "", errClientMissing
				}
				got, gotID, reused, err := provideAuth(ctx, nil, "", docopt.Opts{}, "test", key)
				if mode == "expired" {
					var deferred *storedRenewalFailure
					if !errors.As(err, &deferred) || reused || got != "" || gotID != (connect.Id{}) {
						t.Fatalf("expired startup = token=%q id=%v reused=%v err=%v, want deferred saved login", got, gotID, reused, err)
					}
					if saved, ok := globalClientJWTStore.Get(key); !ok || saved.ByClientJWT != old {
						t.Fatal("expired startup dropped the saved login")
					}
				} else if err != nil || !reused || got != old || gotID != id {
					t.Fatalf("startup %v %v", reused, err)
				}
				result := make(chan clientJWTEntry, 1)
				cfg.Replacement = result
				cfg.Refused = make(chan struct{}, 1)
				cfg.Refused <- struct{}{}
				cfg.OOB = connect.NewApiOutOfBandControl(ctx, nil, old, "")
				if mode == "renewed" {
					cfg.OnRenewed = func(jwt string) { entry.ByClientJWT = jwt; cfg.Refused <- struct{}{} }
				}
				cfg.after = func(d time.Duration) <-chan time.Time {
					switch {
					case mode == "returning" && renewals == 1:
						if d < 10*time.Minute {
							t.Fatal("no transient backoff")
						}
					case mode == "returning" && renewals == 2:
						if d < time.Minute || d >= 2*time.Minute {
							t.Fatalf("unexpected missing-client delay %s", d)
						}
					default:
						if calls != 0 || d < time.Minute || d >= 2*time.Minute {
							t.Fatalf("unexpected retry %v calls=%d", d, calls)
						}
					}
					tick := make(chan time.Time, 1)
					tick <- now.Add(d)
					return tick
				}
				runProxyJWTWatcher(ctx, cfg)
				if mode == "renewed" {
					if calls != 0 || len(result) != 0 || renewals < 2 {
						t.Fatal("renewal did not win")
					}
				} else if len(result) != 1 || (<-result).ByClientJWT != replacement || calls != 1 || renewals < 2 {
					t.Fatal("missing replacement")
				}
				if mode != "renewed" {
					entry.ByClientJWT = replacement
				}
			} else {
				if result, reason := r.replace(ctx, cfg, account, old); result.ByClientJWT != "" {
					t.Fatalf("unexpected success %s", reason)
				}
				switch mode {
				case "wrong-network", "account", "client", "disabled", "swap", "degraded":
					if calls != 0 {
						t.Fatal("unexpected create")
					}
				default:
					if calls != 1 {
						t.Fatal("did not reach create")
					}
				}
			}

			if got, _ := newClientJWTStore(path).Get(key); got.ByClientJWT != entry.ByClientJWT {
				t.Fatal("incorrect durable identity")
			}
			if got, _ := globalClientJWTStore.Get(key); mode != "stale" && got.ByClientJWT != entry.ByClientJWT {
				t.Fatal("incorrect memory identity")
			}
		})
	}
}

func TestIdentityRecoveryLiveSwitch(t *testing.T) {
	t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "")
	old := globalControlState
	globalControlState = newControlState()
	defer func() { globalControlState = old }()
	if !identityRecoveryEnabled() {
		t.Fatal("expected default on")
	}
	const key = "identity_self_heal"
	if validateControlValue(key, "maybe") == nil {
		t.Fatal("accepted invalid switch")
	}
	for _, v := range []string{"off", "on"} {
		if validateControlValue(key, v) != nil || globalControlState.set(key, v) != nil || identityRecoveryEnabled() != (v == "on") {
			t.Fatal(v)
		}
	}
	t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "0")
	if identityRecoveryEnabled() {
		t.Fatal("environment kill switch ignored")
	}
}

func TestWatcherRenewedRecheckClearsReaperExemption(t *testing.T) {
	home := setTestHome(t)
	t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "1")
	t.Setenv("URNETWORK_HOT_RESTART", "1")
	t.Setenv("DISABLE_DIRECT_IP", "0")
	path := filepath.Join(home, ".urnetwork", "store")
	defer withGlobalStore(t, path)()
	now := time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC)
	fakeNow := now
	network := connect.NewId().String()
	id := connect.NewId()
	account := sessionTestToken(network, "", now.Add(99*time.Hour))
	if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte(account), 0600); err != nil {
		t.Fatal(err)
	}
	key := "proxy-recheck"
	old := sessionTestToken(network, id.String(), now.Add(30*24*time.Hour))
	if err := globalClientJWTStore.Put(key, clientJWTEntry{ByClientJWT: old, ClientID: id.String(), NetworkID: network, MintedAt: now}); err != nil {
		t.Fatal(err)
	}
	budget := recoveryBudget{Next: now.Add(11 * time.Minute), Slots: map[string]time.Time{}}
	raw, err := json.Marshal(budget)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteFileSynced(globalClientJWTStore.path+".recovery-"+network, raw, 0600); err != nil {
		t.Fatal(err)
	}
	renewed := sessionTestToken(network, id.String(), now.Add(24*time.Hour))
	prevRenew := renewClientJWTFn
	defer func() { renewClientJWTFn = prevRenew }()
	renewCalls := 0
	renewedCh := make(chan struct{}, 1)
	exemptDuringRenew := false
	renewClientJWTFn = func(_ context.Context, _, bearer string, requested connect.Id, _ string, _ *connect.ClientStrategy) (string, error) {
		renewCalls++
		if bearer != account || requested != id {
			return "", errors.New("wrong renewal target")
		}
		if renewCalls <= 2 {
			return "", errClientMissing
		}
		exemptDuringRenew = identityRecoveryExempted(key, fakeNow)
		select {
		case renewedCh <- struct{}{}:
		default:
		}
		return renewed, nil
	}
	prevDegraded := renewalBackendDegraded
	renewalBackendDegraded = func() bool { return false }
	defer func() { renewalBackendDegraded = prevDegraded }()
	identityRecoveryClear(key)
	defer identityRecoveryClear(key)
	waitingBefore := identityWaitingCount()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mintCalls := 0
	r := &identityRecovery{
		now:   func() time.Time { return fakeNow },
		sleep: func(_ context.Context, d time.Duration) error { fakeNow = fakeNow.Add(d); return nil },
		admit: func(context.Context, int) (func(), error) { return func() {}, nil },
		mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
			mintCalls++
			return nil, errors.New("must not create")
		},
	}
	afterCalls := 0
	cfg := proxyJWTWatcherConfig{
		IdentityKey: key, ClientID: id, CurrentJWT: old, ProxyIndex: -1,
		Replacement: make(chan clientJWTEntry, 1),
		OOB:         connect.NewApiOutOfBandControl(ctx, nil, old, ""),
		Refused:     make(chan struct{}, 1),
		recovery:    r,
		OnRenewed:   func(string) {},
		after: func(time.Duration) <-chan time.Time {
			afterCalls++
			ch := make(chan time.Time, 1)
			if afterCalls == 1 {
				ch <- now
				return ch
			}
			return make(chan time.Time)
		},
	}
	cfg.Refused <- struct{}{}
	done := make(chan struct{})
	go func() { runProxyJWTWatcher(ctx, cfg); close(done) }()
	select {
	case <-renewedCh:
	case <-time.After(3 * time.Second):
		cancel()
		<-done
		t.Fatalf("renewal did not happen (renewCalls=%d)", renewCalls)
	}
	checkNow := fakeNow
	if !exemptDuringRenew {
		cancel()
		<-done
		t.Fatal("slot was not marked exempt while waiting for the identity")
	}
	deadline := time.After(2 * time.Second)
	for identityRecoveryExempted(key, checkNow) {
		select {
		case <-deadline:
			cancel()
			<-done
			t.Fatal("renewed recheck left the reaper exemption active")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	<-done
	if mintCalls != 0 {
		t.Fatalf("mint calls = %d, want 0", mintCalls)
	}
	if gotWaiting := identityWaitingCount(); gotWaiting != waitingBefore {
		t.Fatalf("waiting slots = %d, want %d after the renewal", gotWaiting, waitingBefore)
	}
	if len(cfg.Replacement) != 0 {
		t.Fatal("renewal stored a replacement instead of renewing")
	}
	if got, ok := newClientJWTStore(path).Get(key); !ok || got.ByClientJWT != renewed {
		t.Fatalf("stored entry = %+v ok=%v, want renewed token", got, ok)
	}
}

func TestIdentityRecoveryReaperExemption(t *testing.T) {
	key := "proxy-a"
	identityRecoveryClear(key)
	t.Cleanup(func() { identityRecoveryClear(key) })
	now := time.Unix(5000, 0)
	if identityRecoveryExempted(key, now) {
		t.Fatal("exempt before marked")
	}
	waitingBefore := identityWaitingCount()
	identityWaitingForIdentity(key)
	if got := identityWaitingCount(); got != waitingBefore+1 {
		t.Fatalf("waiting slots = %d, want %d", got, waitingBefore+1)
	}
	if !identityRecoveryExempted(key, now.Add(48*time.Hour)) {
		t.Fatal("waiting identity was not exempt")
	}
	identitySettling(key, now)
	if got := identityWaitingCount(); got != waitingBefore {
		t.Fatalf("waiting slots after settling = %d, want %d", got, waitingBefore)
	}
	if !identityRecoveryExempted(key, now.Add(degradedReaperMinDownTime-time.Second)) {
		t.Fatal("settling slot was not exempt")
	}
	if identityRecoveryExempted(key, now.Add(degradedReaperMinDownTime)) {
		t.Fatal("settling exemption did not expire")
	}
	entries := []connect.DegradedProxyEntry{{Index: 1, Key: key, DownFor: time.Hour}, {Index: 2, Key: "proxy-b", DownFor: time.Hour}}
	identityWaitingForIdentity(key)
	filtered := filterIdentityRecoveryExempt(entries, now)
	if len(filtered) != 1 || filtered[0].Key != "proxy-b" {
		t.Fatalf("filtered = %+v", filtered)
	}
}

// A long cooldown or refusal hold is rechecked at each poll, so an account
// switch is seen without waiting out the old account's wait.
func TestRecoveryWaitBoundedByPoll(t *testing.T) {
	for _, mode := range []string{"hold", "cooldown"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecoveryFixture(t)
			path := recoveryBudgetPath(f.network)
			if mode == "hold" {
				recordRecoveryHold(f.account, 24*time.Hour, f.now)
			} else {
				if err := recordRecoverySuccess(path, f.cfg.IdentityKey, f.now); err != nil {
					t.Fatal(err)
				}
			}
			var slept []time.Duration
			f.r.sleep = func(_ context.Context, d time.Duration) error {
				slept = append(slept, d)
				if err := os.WriteFile(f.jwtPath, []byte(sessionTestToken(connect.NewId().String(), "", f.now.Add(48*time.Hour))), 0600); err != nil {
					t.Error(err)
				}
				return nil
			}
			res := f.r.replaceSince(context.Background(), f.cfg, f.account, f.old.ByClientJWT, f.now, nil)
			if len(slept) != 1 {
				t.Fatalf("slept %v times, want one bounded poll", slept)
			}
			if slept[0] < recoveryPoll || slept[0] > recoveryPoll+recoverySpacingJitter {
				t.Fatalf("first wait = %s, want bounded by poll %s", slept[0], recoveryPoll)
			}
			if res.retry != time.Minute {
				t.Fatalf("result = %+v, want the account change noticed", res)
			}
		})
	}
}
