package main

import (
	"context"
	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect"
	"os"
	"testing"
	"time"
)

func TestRecoveryLateSignIn(t *testing.T) {
	f := newRecoveryFixture(t)
	key := f.cfg.IdentityKey
	f.old.ByClientJWT = "broken"
	if err := globalClientJWTStore.Put(key, f.old); err != nil {
		t.Fatal(err)
	}
	next := sessionTestToken(f.network, "", f.now.Add(time.Hour))
	renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
		if err := os.WriteFile(f.jwtPath, []byte(next), 0600); err != nil {
			t.Fatal(err)
		}
		return "", &connect.HttpStatusError{StatusCode: 401}
	}
	opts := docopt.Opts{"--operator-child": true, "--quarantine-rejected-sign-in": true}
	_, _, _, err := provideAuth(t.Context(), nil, ":", opts, "node", key)
	if !IsNetworkCredentialRejected(err) {
		t.Fatal(err)
	}
	if _, ok, err := quarantineRejectedOperatorSignIn(opts, err); ok || err != nil {
		t.Fatal("new sign-in quarantined", err)
	}
	if raw, err := os.ReadFile(f.jwtPath); err != nil || string(raw) != next {
		t.Fatal("lost new token")
	}
}
