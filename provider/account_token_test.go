package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/connect"
)

const tokenTestNetworkId = "network-a"

func expiredAccountJWT(t *testing.T, home string) {
	t.Helper()
	writeAccountJWT(t, home, map[string]interface{}{"network_id": tokenTestNetworkId, "exp": float64(1)})
}

func storedClientEntry(clientId connect.Id, networkId string, exp time.Time) clientJWTEntry {
	return storedClientEntryWithToken(clientId, clientId.String(), networkId, "", exp)
}

func storedClientEntryWithToken(clientId connect.Id, tokenClientId, networkId, tokenNetworkId string, exp time.Time) clientJWTEntry {
	claims := map[string]interface{}{
		"client_id": tokenClientId,
		"exp":       float64(exp.Unix()),
	}
	if tokenNetworkId != "" {
		claims["network_id"] = tokenNetworkId
	}
	return clientJWTEntry{
		ByClientJWT: createFakeJWTWithClaims(claims),
		ClientID:    clientId.String(),
		NetworkID:   networkId,
		MintedAt:    time.Now(),
	}
}

func useTestClientStore(t *testing.T, path string) {
	t.Helper()
	previous := globalClientJWTStore
	globalClientJWTStore = newClientJWTStore(path)
	t.Cleanup(func() { globalClientJWTStore = previous })
}

func TestProvideAuthExpiredAccountTokenServesStoredClientToken(t *testing.T) {
	home, restore := withHome(t)
	defer restore()
	expiredAccountJWT(t, home)
	useTestClientStore(t, home+"/.urnetwork/.client_jwts.json")

	clientId := connect.NewId()
	entry := storedClientEntry(clientId, tokenTestNetworkId, time.Now().Add(time.Hour))
	if err := globalClientJWTStore.Put("direct", entry); err != nil {
		t.Fatal(err)
	}

	byClientJwt, got, reused, err := provideAuth(context.Background(), nil, "http://127.0.0.1:0", docopt.Opts{}, "", "direct")
	if err != nil || !reused || got != clientId || byClientJwt != entry.ByClientJWT {
		t.Fatalf("got reused=%t id=%s err=%v, want the stored identity", reused, got, err)
	}
}

func TestProvideAuthExpiredAccountTokenWithoutUsableTokenNeedsNoServer(t *testing.T) {
	home, restore := withHome(t)
	defer restore()
	expiredAccountJWT(t, home)
	useTestClientStore(t, home+"/.urnetwork/.client_jwts.json")

	clientId := connect.NewId()
	otherId := connect.NewId()
	for name, entry := range map[string]clientJWTEntry{
		"expired client token":              storedClientEntry(clientId, tokenTestNetworkId, time.Unix(1, 0)),
		"other network":                     storedClientEntry(clientId, "network-b", time.Now().Add(time.Hour)),
		"legacy entry, token other network": storedClientEntryWithToken(clientId, clientId.String(), "", "network-b", time.Now().Add(time.Hour)),
		"token names another client":        storedClientEntryWithToken(clientId, otherId.String(), tokenTestNetworkId, tokenTestNetworkId, time.Now().Add(time.Hour)),
	} {
		if err := globalClientJWTStore.Put("direct", entry); err != nil {
			t.Fatal(err)
		}
		// A nil client strategy panics on any server call.
		_, _, _, err := provideAuth(context.Background(), nil, "http://127.0.0.1:0", docopt.Opts{}, "", "direct")
		if !errors.Is(err, ErrTokenInvalid) {
			t.Fatalf("%s: err=%v, want ErrTokenInvalid", name, err)
		}
	}
}

func TestUsableClientEntryRejectsUnsafeStoredTokens(t *testing.T) {
	account := createFakeJWTWithClaims(map[string]interface{}{
		"network_id": tokenTestNetworkId,
		"exp":        float64(1),
	})
	clientId := connect.NewId()
	otherId := connect.NewId()
	future := time.Now().Add(time.Hour)

	if _, ok := usableClientEntry(storedClientEntryWithToken(clientId, clientId.String(), "", "network-b", future), account); ok {
		t.Fatal("a legacy entry whose client token belongs to another network must not be usable")
	}
	if _, ok := usableClientEntry(storedClientEntryWithToken(clientId, clientId.String(), "", tokenTestNetworkId, future), account); !ok {
		t.Fatal("a legacy entry whose client token belongs to the account network must be usable")
	}
	if _, ok := usableClientEntry(storedClientEntryWithToken(clientId, otherId.String(), tokenTestNetworkId, tokenTestNetworkId, future), account); ok {
		t.Fatal("an entry whose client token names another client must not be usable")
	}
	zero := connect.Id{}
	if _, ok := usableClientEntry(storedClientEntryWithToken(zero, zero.String(), tokenTestNetworkId, tokenTestNetworkId, future), account); ok {
		t.Fatal("an all-zero client id must not be usable")
	}
}

func TestLaunchClientJWTKeys(t *testing.T) {
	a := &connect.ProxySettings{Address: "10.0.0.1:1080"}
	b := &connect.ProxySettings{Address: "10.0.0.2:1080"}
	got := launchClientJWTKeys([]*connect.ProxySettings{a, b}, false)
	want := []string{directProxyKey, a.Key(), b.Key()}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("keys with direct = %v, want %v", got, want)
	}
	got = launchClientJWTKeys([]*connect.ProxySettings{a}, true)
	want = []string{a.Key()}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("keys without direct = %v, want %v", got, want)
	}
	if got := launchClientJWTKeys(nil, true); len(got) != 0 {
		t.Fatalf("no direct and no proxies = %v, want none", got)
	}
}

func TestNothingCanRun(t *testing.T) {
	home, restore := withHome(t)
	defer restore()
	store := newClientJWTStore(home + "/.urnetwork/.client_jwts.json")

	if nothingCanRun(store, []string{directProxyKey}) {
		t.Fatal("a missing account token must wait for sign-in, not exit")
	}
	expiredAccountJWT(t, home)
	if !nothingCanRun(store, []string{directProxyKey}) {
		t.Fatal("expired account token and empty store must end the start")
	}
	valid := storedClientEntry(connect.NewId(), tokenTestNetworkId, time.Now().Add(time.Hour))
	if err := store.Put(directProxyKey, valid); err != nil {
		t.Fatal(err)
	}
	if nothingCanRun(store, []string{directProxyKey}) {
		t.Fatal("a launched slot with a valid stored client token can run")
	}
	if !nothingCanRun(store, nil) {
		t.Fatal("a saved token for no launched slot must not prevent the exit")
	}
	if !nothingCanRun(store, []string{"10.0.0.1:1080"}) {
		t.Fatal("a saved direct token must not prevent the exit when direct is off")
	}
	if err := store.Put("10.0.0.1:1080", valid); err != nil {
		t.Fatal(err)
	}
	if nothingCanRun(store, []string{"10.0.0.1:1080"}) {
		t.Fatal("a launched proxy slot with a valid stored client token can run")
	}
	if !nothingCanRun(store, []string{"10.0.0.2:1080"}) {
		t.Fatal("a saved token for a held or removed proxy must not prevent the exit")
	}
}

func TestWaitForAccountTokenPicksUpNewSignIn(t *testing.T) {
	home, restore := withHome(t)
	defer restore()
	expiredAccountJWT(t, home)

	looks := 0
	tick := func() <-chan time.Time {
		looks++
		if looks == 3 {
			writeAccountJWT(t, home, map[string]interface{}{"network_id": tokenTestNetworkId})
		}
		c := make(chan time.Time, 1)
		c <- time.Time{}
		return c
	}
	if err := waitForAccountToken(context.Background(), tick); err != nil {
		t.Fatal(err)
	}
	if looks != 3 {
		t.Fatalf("looks=%d, want 3", looks)
	}
}

func TestWaitForAccountTokenEndsWithTheSlot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	never := func() <-chan time.Time { return nil }
	if err := waitForAccountToken(ctx, never); !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
}

func TestAccountTokenNoticeIsThrottled(t *testing.T) {
	var last atomic.Int64
	now := time.Unix(1000000, 0)
	if !claimAccountTokenNotice(&last, now) {
		t.Fatal("first notice must print")
	}
	if claimAccountTokenNotice(&last, now.Add(time.Minute)) {
		t.Fatal("second notice inside the interval")
	}
	if !claimAccountTokenNotice(&last, now.Add(accountTokenNoticeSeconds*time.Second)) {
		t.Fatal("notice after the interval must print")
	}
}

func TestSlotCodeHasNoTokenExit(t *testing.T) {
	// The only status 78 exit is the startup check in account_token.go.
	source := readProviderSource(t, "main.go")
	if strings.Contains(source, "shmLogFatal(78") {
		t.Fatal("main.go exits 78; a slot must park instead")
	}
}

func readProviderSource(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
