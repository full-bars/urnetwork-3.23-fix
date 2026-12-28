package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func sessionTestToken(network, client string, exp time.Time) string {
	claims := map[string]any{"exp": exp.Unix()}
	if network != "" {
		claims["network_id"] = network
	}
	if client != "" {
		claims["client_id"] = client
	}
	return createFakeJWTWithClaims(claims)
}

func TestRotateSameIdentityHealsMissingAndAdoptedToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.json")
	network, otherNetwork := connect.NewId().String(), connect.NewId().String()
	id, otherID := connect.NewId(), connect.NewId()
	oldToken := sessionTestToken(network, id.String(), time.Unix(1000, 0))
	newToken := sessionTestToken(network, id.String(), time.Unix(2000, 0))
	entry := clientJWTEntry{ByClientJWT: newToken, ClientID: id.String(), NetworkID: network, MintedAt: time.Unix(2000, 0)}

	// A missing store file is accepted for a same-ID renewal.
	store := newClientJWTStore(path)
	if err := store.rotateSameIdentity("k", entry, func() bool { return true }); err != nil {
		t.Fatalf("missing entry renewal refused: %v", err)
	}
	if got, _ := store.Get("k"); got.ByClientJWT != newToken {
		t.Fatal("missing entry renewal was not stored")
	}

	// A different token for the same client ID is adopted.
	other := newClientJWTStore(path)
	otherEntry := clientJWTEntry{ByClientJWT: oldToken, ClientID: id.String(), NetworkID: network, MintedAt: time.Unix(1000, 0)}
	if err := other.Put("k", otherEntry); err != nil {
		t.Fatal(err)
	}
	store2 := newClientJWTStore(path)
	if err := store2.rotateSameIdentity("k", entry, func() bool { return true }); err != nil {
		t.Fatalf("same-ID token adoption refused: %v", err)
	}
	disk := newClientJWTStore(path)
	if got, _ := disk.Get("k"); got.ByClientJWT != newToken {
		t.Fatal("adopted renewal token was not stored")
	}

	// Another client ID or network in the durable entry is never overwritten.
	for _, wrong := range []clientJWTEntry{
		{ByClientJWT: oldToken, ClientID: otherID.String(), NetworkID: network, MintedAt: time.Unix(1000, 0)},
		{ByClientJWT: oldToken, ClientID: id.String(), NetworkID: otherNetwork, MintedAt: time.Unix(1000, 0)},
	} {
		if err := disk.Put("k", wrong); err != nil {
			t.Fatal(err)
		}
		if err := newClientJWTStore(path).rotateSameIdentity("k", entry, func() bool { return true }); err == nil {
			t.Fatalf("renewal overwrote %+v", wrong)
		}
	}
}

func TestRotateReplacementRequiresExactRereadToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.json")
	network := connect.NewId().String()
	oldID, newID := connect.NewId(), connect.NewId()
	oldToken := sessionTestToken(network, oldID.String(), time.Unix(1000, 0))
	otherToken := sessionTestToken(network, oldID.String(), time.Unix(2000, 0))
	newToken := sessionTestToken(network, newID.String(), time.Unix(3000, 0))
	entry := clientJWTEntry{ByClientJWT: newToken, ClientID: newID.String(), NetworkID: network, MintedAt: time.Unix(3000, 0)}
	store := newClientJWTStore(path)
	if err := store.Put("k", clientJWTEntry{ByClientJWT: oldToken, ClientID: oldID.String(), NetworkID: network, MintedAt: time.Unix(1000, 0)}); err != nil {
		t.Fatal(err)
	}
	// The disk token changed since it was re-read: replacement must not write.
	if err := newClientJWTStore(path).rotate("k", oldID.String(), oldToken, true, entry, func() bool { return true }); err != nil {
		t.Fatal("expected matching re-read token to write")
	}
	// Restore old, then simulate a concurrent change after re-read.
	if err := newClientJWTStore(path).Put("k", clientJWTEntry{ByClientJWT: oldToken, ClientID: oldID.String(), NetworkID: network, MintedAt: time.Unix(1000, 0)}); err != nil {
		t.Fatal(err)
	}
	expected, existed, ok := newClientJWTStore(path).identityToken("k", oldID.String(), network)
	if !ok || !existed || expected != oldToken {
		t.Fatalf("re-read token = %q existed=%v ok=%v", expected, existed, ok)
	}
	if err := newClientJWTStore(path).Put("k", clientJWTEntry{ByClientJWT: otherToken, ClientID: oldID.String(), NetworkID: network, MintedAt: time.Unix(2000, 0)}); err != nil {
		t.Fatal(err)
	}
	if err := newClientJWTStore(path).rotate("k", oldID.String(), expected, existed, entry, func() bool { return true }); err == nil {
		t.Fatal("replacement wrote over a token that changed after re-read")
	}

	// A missing disk entry is accepted only when the re-read found none.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := newClientJWTStore(path).rotate("k", oldID.String(), "", true, entry, func() bool { return true }); err == nil {
		t.Fatal("replacement wrote when the re-read found an existing entry and disk has none")
	}
	if err := newClientJWTStore(path).rotate("k", oldID.String(), "", false, entry, func() bool { return true }); err != nil {
		t.Fatalf("replacement of a missing entry refused: %v", err)
	}
	if got, ok := newClientJWTStore(path).Get("k"); !ok || got.ByClientJWT != newToken {
		t.Fatal("replacement of a missing entry was not stored")
	}

	// A damaged entry with an empty token can be replaced when the re-read
	// saw that same entry. A non-empty token written after the re-read blocks it.
	if err := newClientJWTStore(path).Put("k", clientJWTEntry{ByClientJWT: "", ClientID: oldID.String(), NetworkID: network, MintedAt: time.Unix(1000, 0)}); err != nil {
		t.Fatal(err)
	}
	expected, existed, ok = newClientJWTStore(path).identityToken("k", oldID.String(), network)
	if !ok || !existed || expected != "" {
		t.Fatalf("damaged re-read token = %q existed=%v ok=%v", expected, existed, ok)
	}
	if err := newClientJWTStore(path).rotate("k", oldID.String(), expected, existed, entry, func() bool { return true }); err != nil {
		t.Fatalf("replacement of an empty-token entry refused: %v", err)
	}
	if got, ok := newClientJWTStore(path).Get("k"); !ok || got.ByClientJWT != newToken {
		t.Fatal("replacement of an empty-token entry was not stored")
	}
	if err := newClientJWTStore(path).Put("k", clientJWTEntry{ByClientJWT: otherToken, ClientID: oldID.String(), NetworkID: network, MintedAt: time.Unix(2000, 0)}); err != nil {
		t.Fatal(err)
	}
	if err := newClientJWTStore(path).rotate("k", oldID.String(), "", true, entry, func() bool { return true }); err == nil {
		t.Fatal("empty-token replacement wrote over a token that changed after re-read")
	}
}

func TestInMemoryStoreHonorsIdentityChecks(t *testing.T) {
	network := connect.NewId().String()
	id, otherID := connect.NewId(), connect.NewId()
	token := sessionTestToken(network, id.String(), time.Unix(1000, 0))
	renewed := sessionTestToken(network, id.String(), time.Unix(2000, 0))
	store := newClientJWTStore("")
	entry := clientJWTEntry{ByClientJWT: token, ClientID: id.String(), NetworkID: network, MintedAt: time.Unix(1000, 0)}
	if err := store.Put("k", entry); err != nil {
		t.Fatalf("in-memory put: %v", err)
	}
	renewedEntry := clientJWTEntry{ByClientJWT: renewed, ClientID: id.String(), NetworkID: network, MintedAt: time.Unix(2000, 0)}
	if err := store.rotateSameIdentity("k", renewedEntry, func() bool { return true }); err != nil {
		t.Fatalf("in-memory same-ID renewal refused: %v", err)
	}
	if got, ok := store.Get("k"); !ok || got.ByClientJWT != renewed {
		t.Fatalf("in-memory renewal entry = %+v ok=%v", got, ok)
	}
	if err := store.rotateSameIdentity("k", entry, func() bool { return false }); err == nil {
		t.Fatal("in-memory store ignored current()")
	}
	if got, _ := store.Get("k"); got.ByClientJWT != renewed {
		t.Fatal("refused in-memory write changed the entry")
	}
	otherEntry := clientJWTEntry{ByClientJWT: token, ClientID: otherID.String(), NetworkID: network, MintedAt: time.Unix(1000, 0)}
	if err := store.rotateSameIdentity("k", otherEntry, func() bool { return true }); err == nil {
		t.Fatal("in-memory renewal overwrote another client ID")
	}
	if err := store.Put("k", clientJWTEntry{ByClientJWT: "", ClientID: id.String(), NetworkID: network}); err != nil {
		t.Fatalf("in-memory empty-token put: %v", err)
	}
	if err := store.rotate("k", id.String(), "", true, otherEntry, func() bool { return true }); err != nil {
		t.Fatalf("in-memory empty-token replacement refused: %v", err)
	}
	if got, _ := store.Get("k"); got.ByClientJWT != token || got.ClientID != otherID.String() {
		t.Fatalf("in-memory replacement = %+v", got)
	}
	if err := store.rotate("k", id.String(), "", false, renewedEntry, func() bool { return true }); err == nil {
		t.Fatal("in-memory rotate accepted an existing entry with existed false")
	}
}

func TestWatcherRenewalUsesStoredNetworkIDWhenAccountHasNone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	network := connect.NewId().String()
	id := connect.NewId()
	now := time.Unix(1700000000, 0)
	// Account token has no network_id claim.
	account := sessionTestToken("", "", now.Add(99*time.Hour))
	if err := os.MkdirAll(filepath.Join(home, ".urnetwork"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte(account), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".urnetwork", "store")
	defer withGlobalStore(t, path)()
	old := sessionTestToken(network, id.String(), now.Add(30*time.Minute))
	if err := globalClientJWTStore.Put("k", clientJWTEntry{ByClientJWT: old, ClientID: id.String(), NetworkID: network, MintedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	renewed := sessionTestToken(network, id.String(), now.Add(24*time.Hour))
	prev := renewClientJWTFn
	defer func() { renewClientJWTFn = prev }()
	renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
		return renewed, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := proxyJWTWatcherConfig{
		IdentityKey: "k", ClientID: id, CurrentJWT: old, ProxyIndex: -1,
		Replacement: make(chan clientJWTEntry, 1),
		OOB:         connect.NewApiOutOfBandControl(ctx, nil, old, ""),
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
			t.Fatal("stored entry was not renewed")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	<-done
	if len(cfg.Replacement) != 0 {
		t.Fatal("renewal stored a replacement instead of renewing")
	}
	got, ok := newClientJWTStore(path).Get("k")
	if !ok || got.ByClientJWT != renewed || got.NetworkID != network {
		t.Fatalf("stored entry = %+v ok=%v, want renewed token with stored network", got, ok)
	}
}

func TestWatcherSkipsRenewalUnderExpiredAccountToken(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	network := connect.NewId().String()
	id := connect.NewId()
	now := time.Unix(1700000000, 0)
	// The account token is expired on the watcher's clock.
	account := sessionTestToken(network, "", now.Add(-time.Hour))
	if err := os.MkdirAll(filepath.Join(home, ".urnetwork"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".urnetwork", "jwt"), []byte(account), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".urnetwork", "store")
	defer withGlobalStore(t, path)()
	old := sessionTestToken(network, id.String(), now.Add(30*time.Minute))
	if err := globalClientJWTStore.Put("k", clientJWTEntry{ByClientJWT: old, ClientID: id.String(), NetworkID: network, MintedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	prev := renewClientJWTFn
	defer func() { renewClientJWTFn = prev }()
	called := make(chan struct{}, 1)
	renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
		select {
		case called <- struct{}{}:
		default:
		}
		return sessionTestToken(network, id.String(), now.Add(24*time.Hour)), nil
	}
	attempted := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := proxyJWTWatcherConfig{
		IdentityKey: "k", ClientID: id, CurrentJWT: old, ProxyIndex: -1,
		Replacement: make(chan clientJWTEntry, 1),
		OOB:         connect.NewApiOutOfBandControl(ctx, nil, old, ""),
		recovery:    &identityRecovery{now: func() time.Time { return now }, sleep: func(context.Context, time.Duration) error { return nil }},
		after: func(time.Duration) <-chan time.Time {
			select {
			case attempted <- struct{}{}:
			default:
			}
			return make(chan time.Time)
		},
	}
	done := make(chan struct{})
	go func() { runProxyJWTWatcher(ctx, cfg); close(done) }()
	select {
	case <-attempted:
	case <-called:
		cancel()
		<-done
		t.Fatal("watcher renewed under an account token expired on its clock")
	}
	cancel()
	<-done
	if len(called) != 0 {
		t.Fatal("watcher called renewal under an expired account token")
	}
	got, ok := newClientJWTStore(path).Get("k")
	if !ok || got.ByClientJWT != old {
		t.Fatalf("stored entry = %+v ok=%v, want the old token", got, ok)
	}
}
