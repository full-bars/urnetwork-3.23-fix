package connect

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// A context that counts what is still registered on it (context.AfterFunc
// uses this method).
type dohCountingContext struct {
	context.Context
	lock       sync.Mutex
	registered int
}

func (self *dohCountingContext) Done() <-chan struct{} {
	return make(chan struct{})
}

func (self *dohCountingContext) AfterFunc(func()) func() bool {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.registered += 1
	return func() bool {
		self.lock.Lock()
		defer self.lock.Unlock()
		self.registered -= 1
		return true
	}
}

// A finished lookup leaves nothing registered on the cache's lifetime.
func TestDohLookupLeavesNothingOnTheCacheLifetime(t *testing.T) {
	cache := NewDohCache(DefaultDohSettings())
	defer cache.Close()
	lifetime := &dohCountingContext{Context: context.Background()}
	cache.lifecycleCtx = lifetime

	// an ended caller context: the resolvers are not reached
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 3 {
		var addrs []netip.Addr
		addrs, _ = cache.resolve(ctx, NewDohKey("A", "example.com"), time.Now(), false)
		_ = addrs
	}

	lifetime.lock.Lock()
	defer lifetime.lock.Unlock()
	if lifetime.registered != 0 {
		t.Fatalf("%d lookups are still registered", lifetime.registered)
	}
}
