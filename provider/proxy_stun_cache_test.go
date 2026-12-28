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

// stunOnlyConn is a relay that answers STUN only for one destination.
type stunOnlyConn struct {
	net.PacketConn
	answers string
	reply   []byte
}

func (c *stunOnlyConn) SetReadDeadline(time.Time) error { return nil }

func (c *stunOnlyConn) WriteTo(request []byte, to net.Addr) (int, error) {
	c.reply = nil
	if to.String() == c.answers {
		// a binding success carrying XOR-MAPPED-ADDRESS 192.0.2.9
		c.reply = []byte{0x01, 0x01, 0x00, 0x0c}
		c.reply = append(c.reply, request[4:20]...)
		c.reply = append(c.reply, 0x00, 0x20, 0x00, 0x08, 0x00, 0x01, 0x00, 0x00,
			192^0x21, 0^0x12, 2^0xa4, 9^0x42)
	}
	return len(request), nil
}

func (c *stunOnlyConn) ReadFrom(b []byte) (int, net.Addr, error) {
	if c.reply == nil {
		return 0, nil, errors.New("no datagram")
	}
	return copy(b, c.reply), nil, nil
}

func TestUDPExitLooksUpAMovedSTUNAddressBeforeFailing(t *testing.T) {
	for _, c := range []struct {
		age  time.Duration
		want string
	}{
		{proxyIPv4STUNCacheMinAge, "192.0.2.9"},
		// an address looked up moments ago is not looked up again
		{time.Second, ""},
	} {
		now := time.Unix(1000, 0)
		current := net.IPv4(192, 0, 2, 1)
		cache := newProxyIPv4STUNCache(
			func() time.Time { return now },
			func(context.Context, string, string) ([]net.IP, error) { return []net.IP{current}, nil },
		)
		cache.lookup(context.Background(), "ip4", "stun.invalid")
		current = net.IPv4(192, 0, 2, 2)
		now = now.Add(c.age)

		pc := &stunOnlyConn{answers: "192.0.2.2:3478"}
		exit, err := udpExitViaProxyWith(context.Background(), pc, []string{"stun.invalid:3478"}, cache)
		if exit != c.want || (err == nil) != (c.want != "") {
			t.Fatalf("age %s: exit = %q, err = %v, want %q", c.age, exit, err, c.want)
		}
	}
}

func TestProxyIPv4STUNCacheSharesOneLookup(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 8)
	cache := newProxyIPv4STUNCache(time.Now, func(context.Context, string, string) ([]net.IP, error) {
		started <- struct{}{}
		<-release
		return []net.IP{net.IPv4(192, 0, 2, 1)}, nil
	})

	cancelled, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := cache.lookup(cancelled, "ip4", "stun.invalid")
		first <- err
	}()
	<-started
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter got %v", err)
	}
	second := make(chan []net.IP, 1)
	go func() {
		ips, _ := cache.lookup(context.Background(), "ip4", "stun.invalid")
		second <- ips
	}()
	close(release)
	if ips := <-second; len(ips) != 1 {
		t.Fatalf("second waiter got %v", ips)
	}
	if len(started) != 0 {
		t.Fatal("a second lookup ran")
	}
}

func TestUDPExitCutShortIsNotAVerdict(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Unix(1000, 0)
	cache := newProxyIPv4STUNCache(
		func() time.Time { return now },
		func(context.Context, string, string) ([]net.IP, error) { return []net.IP{net.IPv4(192, 0, 2, 1)}, nil },
	)
	cache.lookup(ctx, "ip4", "stun.invalid")
	now = now.Add(proxyIPv4STUNCacheMinAge)
	// the budget ends while the second look is under way
	cache.resolve = func(context.Context, string, string) ([]net.IP, error) {
		cancel()
		return []net.IP{net.IPv4(192, 0, 2, 2)}, nil
	}
	_, err := udpExitViaProxyWith(ctx, &stunOnlyConn{}, []string{"stun.invalid:3478"}, cache)
	if !errors.Is(err, errStunCheckCutShort) {
		t.Fatalf("err = %v", err)
	}
}

// With no current address to ask, silence says nothing about the proxy.
func TestUDPExitWithoutAnAddressIsNotAVerdict(t *testing.T) {
	cache := newProxyIPv4STUNCache(time.Now, func(context.Context, string, string) ([]net.IP, error) {
		return nil, errors.New("refused")
	})
	_, err := udpExitViaProxyWith(context.Background(), nil, []string{"stun.invalid:3478"}, cache)
	if !errors.Is(err, errStunUnconfirmed) {
		t.Fatalf("err = %v", err)
	}
}
