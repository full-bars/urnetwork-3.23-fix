package main

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestProxyIPv4STUNCache(t *testing.T) {
	now := time.Unix(1000, 0)
	lookups := 0
	var fail error
	cache := newProxyIPv4STUNCache(
		func() time.Time { return now },
		func(context.Context, string, string) ([]net.IP, error) {
			lookups++
			if fail != nil {
				return nil, fail
			}
			return []net.IP{net.IPv4(192, 0, 2, 1)}, nil
		},
	)
	resolve := func(want int) {
		t.Helper()
		cache.lookup(context.Background(), "ip4", "stun.invalid")
		if lookups != want {
			t.Fatalf("lookups = %d, want %d", lookups, want)
		}
	}

	fail = errors.New("no answer")
	resolve(1)
	fail = nil
	resolve(2) // a failed lookup is not kept
	resolve(2)

	cache.forget("stun.invalid:3478") // too young to drop
	resolve(2)
	now = now.Add(proxyIPv4STUNCacheMinAge)
	cache.forget("stun.invalid:3478")
	resolve(3)

	now = now.Add(proxyIPv4STUNCacheTTL - time.Second)
	resolve(3)
	now = now.Add(time.Second)
	resolve(4)
}
