package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect"
)

func TestRejectedOperatorSignInStillQuarantines(t *testing.T) {
	home := setTestHome(t)
	path := filepath.Join(home, ".urnetwork", "store")
	defer withGlobalStore(t, path)()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			calls++
			http.Error(w, "unauthorized", 401)
			return
		}
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	now := time.Now()
	network, id := connect.NewId().String(), connect.NewId()
	account := sessionTestToken(network, "", now.Add(99*time.Hour))
	if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte(account), 0600); err != nil {
		t.Fatal(err)
	}
	if err := globalClientJWTStore.Put("direct", clientJWTEntry{
		ByClientJWT: sessionTestToken(network, id.String(), now.Add(-time.Hour)),
		ClientID:    id.String(),
		NetworkID:   network,
		MintedAt:    now,
	}); err != nil {
		t.Fatal(err)
	}
	// The old renewal path also falls back to an ordinary create. Keep that
	// create reaching the same server so the probe sees the rejection either way.
	prevRenew := renewClientJWTFn
	defer func() { renewClientJWTFn = prevRenew }()
	_ = prevRenew
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, _, _, err := provideAuth(ctx, connect.NewClientStrategyWithDefaults(ctx), srv.URL,
		docopt.Opts{"--operator-child": true, "--quarantine-rejected-sign-in": true}, "n", "direct")
	if err == nil || !IsNetworkCredentialRejected(err) {
		t.Fatalf("err = %T %v, credentialRejected=%v", err, err, IsNetworkCredentialRejected(err))
	}
	if calls == 0 {
		t.Fatal("rejected sign-in never reached the platform")
	}
}

func TestProxyJWTRenewalProbeTable(t *testing.T) {
	for _, tc := range []struct {
		name       string
		accountNet string
		disk       string
	}{
		{"account network present entry", "present", "present"},
		{"account network missing entry", "present", "absent"},
		{"account network handoff entry", "present", "handoff"},
		{"account nonetwork stored entry", "none", "present"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			path := filepath.Join(home, ".urnetwork", "store")
			defer withGlobalStore(t, path)()
			now := time.Unix(1700000000, 0)
			network := connect.NewId().String()
			id := connect.NewId()
			acctNet := network
			if tc.accountNet == "none" {
				acctNet = ""
			}
			account := sessionTestToken(acctNet, "", now.Add(99*time.Hour))
			if err := os.MkdirAll(filepath.Join(home, ".urnetwork"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte(account), 0600); err != nil {
				t.Fatal(err)
			}
			old := sessionTestToken(network, id.String(), now.Add(time.Hour))
			if tc.disk == "present" || tc.disk == "handoff" {
				if err := globalClientJWTStore.Put("k", clientJWTEntry{ByClientJWT: old, ClientID: id.String(), NetworkID: network, MintedAt: now}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.disk == "handoff" {
				// The process loaded old, then another process renewed on disk.
				other := newClientJWTStore(path)
				otherToken := sessionTestToken(network, id.String(), now.Add(23*time.Hour))
				if err := other.Put("k", clientJWTEntry{ByClientJWT: otherToken, ClientID: id.String(), NetworkID: network, MintedAt: now}); err != nil {
					t.Fatal(err)
				}
			}
			renewed := sessionTestToken(network, id.String(), now.Add(24*time.Hour))
			prev := renewClientJWTFn
			defer func() { renewClientJWTFn = prev }()
			renewals := 0
			renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
				renewals++
				return renewed, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			swaps := 0
			cfg := proxyJWTWatcherConfig{
				IdentityKey: "k", ClientID: id, CurrentJWT: old, ProxyIndex: -1,
				Replacement: make(chan clientJWTEntry, 1),
				OOB:         connect.NewApiOutOfBandControl(ctx, nil, old, ""),
				OnRenewed:   func(string) { swaps++ },
				recovery:    &identityRecovery{now: func() time.Time { return now }, sleep: func(context.Context, time.Duration) error { return nil }},
				after: func(time.Duration) <-chan time.Time {
					c := make(chan time.Time, 1)
					return c
				},
			}
			done := make(chan struct{})
			go func() { runProxyJWTWatcher(ctx, cfg); close(done) }()
			deadline := time.After(3 * time.Second)
			for {
				if got, ok := newClientJWTStore(path).Get("k"); ok && got.ByClientJWT == renewed {
					break
				}
				select {
				case <-deadline:
					cancel()
					<-done
					t.Fatalf("renewed token was not stored (renewals=%d)", renewals)
				case <-time.After(time.Millisecond):
				}
			}
			cancel()
			<-done
			if renewals == 0 || swaps == 0 {
				t.Fatalf("renewals=%d swaps=%d", renewals, swaps)
			}
		})
	}
}

func TestDamagedSavedEntryBecomesPacedReplacement(t *testing.T) {
	newSetup := func(t *testing.T, entry clientJWTEntry, account string) string {
		t.Helper()
		home := setTestHome(t)
		t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "1")
		path := filepath.Join(home, ".urnetwork", "store")
		t.Cleanup(withGlobalStore(t, path))
		if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte(account), 0600); err != nil {
			t.Fatal(err)
		}
		if err := globalClientJWTStore.Put("direct", entry); err != nil {
			t.Fatal(err)
		}
		return path
	}
	now := time.Now()
	network := connect.NewId().String()
	account := sessionTestToken(network, "", now.Add(time.Hour))

	t.Run("unreadable saved client id", func(t *testing.T) {
		entry := clientJWTEntry{ByClientJWT: sessionTestToken(network, "other", now.Add(-time.Hour)), ClientID: "not-an-id", NetworkID: network, MintedAt: now}
		newSetup(t, entry, account)
		prev := renewClientJWTFn
		defer func() { renewClientJWTFn = prev }()
		renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
			t.Fatal("unreadable client id called renewal")
			return "", nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _, _, err := provideAuth(ctx, nil, "", docopt.Opts{}, "n", "direct")
		var damaged *damagedStoredIdentity
		if !errors.As(err, &damaged) {
			t.Fatalf("err=%T %v, want damagedStoredIdentity", err, err)
		}
		if damaged.Confirm {
			t.Fatal("unreadable client ID asked for a renewal confirmation")
		}
	})

	t.Run("missing claim and gone client", func(t *testing.T) {
		entry := clientJWTEntry{ByClientJWT: sessionTestToken(network, "", now.Add(time.Hour)), ClientID: connect.NewId().String(), NetworkID: network, MintedAt: now}
		newSetup(t, entry, account)
		prev := renewClientJWTFn
		defer func() { renewClientJWTFn = prev }()
		renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
			return "", errClientMissing
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _, _, err := provideAuth(ctx, nil, "", docopt.Opts{}, "n", "direct")
		var damaged *damagedStoredIdentity
		if !errors.As(err, &damaged) {
			t.Fatalf("err=%T %v, want damagedStoredIdentity", err, err)
		}
		if !damaged.Confirm || damaged.Account != account {
			t.Fatalf("damaged confirmation = %v account match = %v", damaged.Confirm, damaged.Account == account)
		}
	})

	t.Run("mismatched claim and gone client", func(t *testing.T) {
		entry := clientJWTEntry{ByClientJWT: sessionTestToken(network, connect.NewId().String(), time.Now().Add(-time.Hour)), ClientID: connect.NewId().String(), NetworkID: network, MintedAt: now}
		newSetup(t, entry, account)
		prev := renewClientJWTFn
		defer func() { renewClientJWTFn = prev }()
		renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
			return "", errClientMissing
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _, _, err := provideAuth(ctx, nil, "", docopt.Opts{}, "n", "direct")
		var damaged *damagedStoredIdentity
		if !errors.As(err, &damaged) {
			t.Fatalf("err=%T %v, want damagedStoredIdentity", err, err)
		}
		if !damaged.Confirm || damaged.Account != account {
			t.Fatalf("damaged confirmation = %v account match = %v", damaged.Confirm, damaged.Account == account)
		}
	})

	t.Run("replacement stores a new client", func(t *testing.T) {
		oldID := connect.NewId()
		oldToken := sessionTestToken(network, oldID.String(), now.Add(time.Hour))
		entry := clientJWTEntry{ByClientJWT: oldToken, ClientID: oldID.String(), NetworkID: network, MintedAt: now}
		path := newSetup(t, entry, account)
		newID := connect.NewId()
		newToken := sessionTestToken(network, newID.String(), now.Add(24*time.Hour))
		calls := 0
		r := &identityRecovery{now: func() time.Time { return now },
			sleep: func(context.Context, time.Duration) error { return nil },
			admit: func(context.Context, int) (func(), error) { return func() {}, nil },
			mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
				calls++
				return &connect.AuthNetworkClientResult{ByClientJwt: newToken}, nil
			}}
		cfg := proxyJWTWatcherConfig{IdentityKey: "direct", recovery: r}
		next, reason := recoverDamagedIdentity(context.Background(), cfg, account, entry)
		if next.ByClientJWT != newToken || calls != 1 {
			t.Fatalf("recoverDamagedIdentity = %+v %s calls=%d", next, reason, calls)
		}
		if got, _ := newClientJWTStore(path).Get("direct"); got.ByClientJWT != newToken {
			t.Fatal("new damaged-listing replacement was not stored")
		}
	})

	t.Run("empty saved token is replaced and stored", func(t *testing.T) {
		oldID := connect.NewId()
		entry := clientJWTEntry{ByClientJWT: "", ClientID: oldID.String(), NetworkID: network, MintedAt: now}
		path := newSetup(t, entry, account)
		newID := connect.NewId()
		newToken := sessionTestToken(network, newID.String(), now.Add(24*time.Hour))
		calls := 0
		r := &identityRecovery{now: func() time.Time { return now },
			sleep: func(context.Context, time.Duration) error { return nil },
			admit: func(context.Context, int) (func(), error) { return func() {}, nil },
			mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
				calls++
				return &connect.AuthNetworkClientResult{ByClientJwt: newToken}, nil
			}}
		cfg := proxyJWTWatcherConfig{IdentityKey: "direct", recovery: r}
		next, reason := recoverDamagedIdentity(context.Background(), cfg, account, entry)
		if next.ByClientJWT != newToken || calls != 1 {
			t.Fatalf("recoverDamagedIdentity = %+v %s calls=%d", next, reason, calls)
		}
		if got, _ := newClientJWTStore(path).Get("direct"); got.ByClientJWT != newToken {
			t.Fatal("empty-token replacement was not stored")
		}
	})
}

func TestGoneSavedIdentityNeedsSecondCheck(t *testing.T) {
	setup := func(t *testing.T) (context.Context, *damagedStoredIdentity, string, string, connect.Id, time.Time, string) {
		t.Helper()
		home := setTestHome(t)
		t.Setenv("URNETWORK_IDENTITY_SELF_HEAL", "1")
		t.Setenv("URNETWORK_HOT_RESTART", "1")
		path := filepath.Join(home, ".urnetwork", "store")
		t.Cleanup(withGlobalStore(t, path))
		now := time.Now()
		network := connect.NewId().String()
		id := connect.NewId()
		account := sessionTestToken(network, "", now.Add(99*time.Hour))
		if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte(account), 0600); err != nil {
			t.Fatal(err)
		}
		entry := clientJWTEntry{ByClientJWT: sessionTestToken(network, "", now.Add(time.Hour)), ClientID: id.String(), NetworkID: network, MintedAt: now}
		if err := globalClientJWTStore.Put("direct", entry); err != nil {
			t.Fatal(err)
		}
		prev := renewClientJWTFn
		t.Cleanup(func() { renewClientJWTFn = prev })
		firstCalls := 0
		renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
			firstCalls++
			return "", errClientMissing
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		_, _, _, err := provideAuth(ctx, nil, "", docopt.Opts{}, "n", "direct")
		var damaged *damagedStoredIdentity
		if !errors.As(err, &damaged) {
			t.Fatalf("err=%T %v, want damagedStoredIdentity", err, err)
		}
		if !damaged.Confirm || damaged.Account != account || firstCalls != 1 {
			t.Fatalf("damaged confirm=%v accountMatch=%v renewCalls=%d", damaged.Confirm, damaged.Account == account, firstCalls)
		}
		return ctx, damaged, account, network, id, now, path
	}
	checkWait := func(t *testing.T, d time.Duration) {
		t.Helper()
		if d < identityConfirmationDelay || d >= identityConfirmationDelay+identityConfirmationJitter {
			t.Fatalf("confirmation wait = %s, want 60 to 90 seconds", d)
		}
	}

	t.Run("second gone answer allows replacement", func(t *testing.T) {
		ctx, damaged, account, network, _, now, path := setup(t)
		var slept time.Duration
		sleepCalls, secondCalls := 0, 0
		decision, salvaged, err := handleDamagedSavedIdentity(ctx, damaged, account, "direct", globalClientJWTStore,
			func(context.Context, string, connect.Id) (string, error) {
				secondCalls++
				return "", errClientMissing
			},
			func(_ context.Context, d time.Duration) error { sleepCalls++; slept = d; return nil },
			func() bool { return true },
		)
		if decision != replaceDamagedIdentity || salvaged.ByClientJWT != "" || err != nil || secondCalls != 1 || sleepCalls != 1 {
			t.Fatalf("decision=%v salvaged=%+v err=%v secondCalls=%d sleepCalls=%d", decision, salvaged, err, secondCalls, sleepCalls)
		}
		checkWait(t, slept)
		if got, _ := newClientJWTStore(path).Get("direct"); got.ByClientJWT != damaged.Entry.ByClientJWT {
			t.Fatal("first gone answer changed the saved login")
		}
		newID := connect.NewId()
		newToken := sessionTestToken(network, newID.String(), now.Add(24*time.Hour))
		mintCalls := 0
		r := &identityRecovery{now: func() time.Time { return now },
			sleep: func(context.Context, time.Duration) error { return nil },
			admit: func(context.Context, int) (func(), error) { return func() {}, nil },
			mint: func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
				mintCalls++
				return &connect.AuthNetworkClientResult{ByClientJwt: newToken}, nil
			}}
		next, reason := recoverDamagedIdentity(ctx, proxyJWTWatcherConfig{IdentityKey: "direct", recovery: r}, account, damaged.Entry)
		if next.ByClientJWT != newToken || mintCalls != 1 {
			t.Fatalf("recoverDamagedIdentity = %+v %s mintCalls=%d", next, reason, mintCalls)
		}
		if got, _ := newClientJWTStore(path).Get("direct"); got.ByClientJWT != newToken {
			t.Fatal("replacement after second gone answer was not stored")
		}
	})

	t.Run("second answer renews and stores same identity", func(t *testing.T) {
		ctx, damaged, account, network, id, now, path := setup(t)
		renewed := sessionTestToken(network, id.String(), now.Add(24*time.Hour))
		var slept time.Duration
		decision, salvaged, err := handleDamagedSavedIdentity(ctx, damaged, account, "direct", globalClientJWTStore,
			func(context.Context, string, connect.Id) (string, error) { return renewed, nil },
			func(_ context.Context, d time.Duration) error { slept = d; return nil },
			func() bool { return true },
		)
		if decision != salvagedDamagedIdentity || salvaged.ByClientJWT != renewed || err != nil {
			t.Fatalf("decision=%v salvaged=%+v err=%v", decision, salvaged, err)
		}
		checkWait(t, slept)
		if got, _ := newClientJWTStore(path).Get("direct"); got.ByClientJWT != renewed || got.ClientID != id.String() {
			t.Fatalf("salvaged login = %+v", got)
		}
	})

	t.Run("second answer error defers", func(t *testing.T) {
		ctx, damaged, account, _, _, _, path := setup(t)
		decision, _, err := handleDamagedSavedIdentity(ctx, damaged, account, "direct", globalClientJWTStore,
			func(context.Context, string, connect.Id) (string, error) {
				return "", &connect.HttpStatusError{StatusCode: 503}
			},
			func(context.Context, time.Duration) error { return nil },
			func() bool { return true },
		)
		if decision != retryDamagedIdentity || err == nil {
			t.Fatalf("decision=%v err=%v, want retry", decision, err)
		}
		if got, _ := newClientJWTStore(path).Get("direct"); got.ByClientJWT != damaged.Entry.ByClientJWT {
			t.Fatal("transient second answer changed the saved login")
		}
	})

	t.Run("account change defers before waiting", func(t *testing.T) {
		ctx, damaged, _, _, _, _, _ := setup(t)
		sleepCalls, renewCalls := 0, 0
		decision, _, err := handleDamagedSavedIdentity(ctx, damaged, damaged.Account+"x", "direct", globalClientJWTStore,
			func(context.Context, string, connect.Id) (string, error) { renewCalls++; return "", nil },
			func(context.Context, time.Duration) error { sleepCalls++; return nil },
			func() bool { return true },
		)
		if decision != retryDamagedIdentity || err == nil || sleepCalls != 0 || renewCalls != 0 {
			t.Fatalf("decision=%v err=%v sleepCalls=%d renewCalls=%d", decision, err, sleepCalls, renewCalls)
		}
	})

	t.Run("canceled wait defers", func(t *testing.T) {
		ctx, damaged, account, _, _, _, _ := setup(t)
		renewCalls := 0
		decision, _, err := handleDamagedSavedIdentity(ctx, damaged, account, "direct", globalClientJWTStore,
			func(context.Context, string, connect.Id) (string, error) { renewCalls++; return "", nil },
			func(context.Context, time.Duration) error { return context.Canceled },
			func() bool { return true },
		)
		if decision != retryDamagedIdentity || !errors.Is(err, context.Canceled) || renewCalls != 0 {
			t.Fatalf("decision=%v err=%v renewCalls=%d", decision, err, renewCalls)
		}
	})

	t.Run("unconfirmed damaged entry replaces at once", func(t *testing.T) {
		sleepCalls, renewCalls := 0, 0
		decision, _, err := handleDamagedSavedIdentity(context.Background(),
			&damagedStoredIdentity{Entry: clientJWTEntry{ClientID: "bad"}},
			"", "direct", newClientJWTStore(""),
			func(context.Context, string, connect.Id) (string, error) { renewCalls++; return "", nil },
			func(context.Context, time.Duration) error { sleepCalls++; return nil },
			func() bool { return true },
		)
		if decision != replaceDamagedIdentity || err != nil || sleepCalls != 0 || renewCalls != 0 {
			t.Fatalf("decision=%v err=%v sleepCalls=%d renewCalls=%d", decision, err, sleepCalls, renewCalls)
		}
	})
}

func TestRenewalTransportFailureClassification(t *testing.T) {
	netErr := &renewalTransientError{errors.New("connection reset by peer")}
	if !isRenewalTransportFailure(netErr) {
		t.Fatal("network error through proxy was not a transport failure")
	}
	for _, err := range []error{
		&renewalTransientError{&connect.HttpStatusError{StatusCode: 503}},
		&renewalTransientError{&connect.HttpStatusError{StatusCode: 429}},
		&connect.HttpStatusError{StatusCode: 401},
		errors.New("auth-client renewal refused"),
		context.Canceled,
	} {
		if isRenewalTransportFailure(err) {
			t.Fatalf("%v considered a transport failure", err)
		}
	}
}
