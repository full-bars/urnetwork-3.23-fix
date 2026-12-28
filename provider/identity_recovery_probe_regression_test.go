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
