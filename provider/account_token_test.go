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
	return clientJWTEntry{
		ByClientJWT: createFakeJWTWithClaims(map[string]interface{}{
			"client_id": clientId.String(),
			"exp":       float64(exp.Unix()),
		}),
		ClientID:  clientId.String(),
		NetworkID: networkId,
		MintedAt:  time.Now(),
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

	for name, entry := range map[string]clientJWTEntry{
		"expired client token": storedClientEntry(connect.NewId(), tokenTestNetworkId, time.Unix(1, 0)),
		"other network":        storedClientEntry(connect.NewId(), "network-b", time.Now().Add(time.Hour)),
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

func TestNothingCanRun(t *testing.T) {
	home, restore := withHome(t)
	defer restore()
	store := newClientJWTStore(home + "/.urnetwork/.client_jwts.json")

	if nothingCanRun(store) {
		t.Fatal("a missing account token must wait for sign-in, not exit")
	}
	expiredAccountJWT(t, home)
	if !nothingCanRun(store) {
		t.Fatal("expired account token and empty store must end the start")
	}
	if err := store.Put("1.2.3.4:1080", storedClientEntry(connect.NewId(), tokenTestNetworkId, time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if nothingCanRun(store) {
		t.Fatal("a slot with a valid stored client token can run")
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
