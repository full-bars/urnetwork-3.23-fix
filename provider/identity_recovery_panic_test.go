package main

import (
	"context"
	"testing"

	"github.com/urnetwork/connect"
)

// The renewal watcher contains a panic and starts again, so a replacement that
// panics must release what it holds: the create turn, the admission slot and
// the handoff lock. A kept one stops every later replacement or hot restart.
func TestIdentityReplacementPanicReleasesEverything(t *testing.T) {
	f := newRecoveryFixture(t)
	admitted := 0
	f.r.admit = func(context.Context, int) (func(), error) {
		admitted++
		return func() { admitted-- }, nil
	}
	minted := false
	f.r.mint = func(context.Context, string) (*connect.AuthNetworkClientResult, error) {
		minted = true
		if admitted != 1 || len(identityMint) != 1 {
			t.Errorf("held during the create: admission=%d turn=%d, want 1 and 1", admitted, len(identityMint))
		}
		panic("create exploded")
	}
	connect.HandleError(func() {
		f.r.replaceSince(context.Background(), f.cfg, f.account, f.old.ByClientJWT, f.now, nil)
	})
	if !minted {
		t.Fatal("the create was never reached")
	}
	if admitted != 0 {
		t.Errorf("admission slots still held = %d", admitted)
	}
	if len(identityMint) != 0 {
		t.Error("the create turn is still held")
		<-identityMint
	}
	if !identityHandoff.TryLock() {
		t.Error("the handoff lock is still held: a hot restart blocks here")
		identityHandoff.RUnlock()
		return
	}
	identityHandoff.Unlock()
}
