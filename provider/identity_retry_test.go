package main

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestRecoveryReaperFinalCheck(t *testing.T) {
	key := "late-wait"
	defer identityRecoveryClear(key)
	identityWaitingForIdentity(key)
	n := reapProxies([]connect.DegradedProxyEntry{{Key: key}}, map[string]context.CancelFunc{key: func() {}}, new(sync.Mutex), func(string) bool { return true })
	if n != 0 {
		t.Fatal("reaped a slot that began waiting during scoring")
	}
}

func TestRecoveryAccountRefresh(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fresh := sessionTestToken(f.network, "", f.now.Add(72*time.Hour))
	f.cfg.OOB = connect.NewApiOutOfBandControl(ctx, nil, f.old.ByClientJWT, "")
	f.cfg.Replacement = make(chan clientJWTEntry, 1)
	n := 0
	renewClientJWTFn = func(_ context.Context, _, account string, _ connect.Id, _ string, _ *connect.ClientStrategy) (string, error) {
		n++
		if account == fresh {
			cancel()
			return "", context.Canceled
		}
		if n == 2 {
			if err := os.WriteFile(f.jwtPath, []byte(fresh), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return "", errClientMissing
	}
	retries := 0
	f.cfg.after = func(d time.Duration) <-chan time.Time {
		retries++
		if retries > 2 {
			cancel()
			return nil
		}
		f.now = f.now.Add(d)
		ch := make(chan time.Time, 1)
		ch <- f.now
		return ch
	}
	runProxyJWTWatcher(ctx, f.cfg)
	if n != 3 || f.calls != 0 {
		t.Fatalf("renewals=%d creates=%d", n, f.calls)
	}
}
