package main

import (
	"errors"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/extender"
)

// The binds of a role whose primary server the test can end, and whose udp 443
// bind the test can fail.
type portMapRebindBinds struct {
	stateLock sync.Mutex
	udpDown   bool
}

func (self *portMapRebindBinds) configure(config *extenderRoleConfig) {
	config.retryInterval = 10 * time.Millisecond
	config.listen = func(network string, address string) (net.Listener, error) {
		return net.Listen("tcp", "127.0.0.1:0")
	}
	config.listenPacket = func(network string, address string) (net.PacketConn, error) {
		self.stateLock.Lock()
		udpDown := self.udpDown
		self.stateLock.Unlock()
		if udpDown && strings.HasSuffix(address, ":443") {
			return nil, errors.New("test: udp 443 is held")
		}
		return net.ListenPacket("udp", "127.0.0.1:0")
	}
}

func (self *portMapRebindBinds) setUdpDown(udpDown bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.udpDown = udpDown
}

// Ends the primary server and waits for the role to serve the next one. A lost
// listener no longer ends a server, so the server is closed.
func (self *portMapRebindBinds) restartPrimary(t *testing.T, role *extenderRole) {
	t.Helper()
	registered := func() *extender.ExtenderServer {
		role.mu.Lock()
		defer role.mu.Unlock()
		if len(role.servers) == 0 {
			return nil
		}
		return role.servers[0]
	}
	var primary *extender.ExtenderServer
	waitPortMapRebind(t, "a primary server", func() bool {
		primary = registered()
		return primary != nil
	})
	primary.Close()
	waitPortMapRebind(t, "the primary server to restart", func() bool {
		next := registered()
		return next != nil && next != primary
	})
}

func waitPortMapRebind(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for !done() {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func portMapWatcherCount() int {
	stacks := make([]byte, 1<<22)
	stacks = stacks[:runtime.Stack(stacks, true)]
	return strings.Count(string(stacks), ".(*extenderRole).watchPortMapping(")
}

func startPortMapRebindRole(t *testing.T, binds *portMapRebindBinds) (*extenderRole, *portMapTestRouter) {
	t.Helper()
	router := newPortMapTestRouter()
	config := testExtenderRoleConfig(t)
	router.configure(&config)
	binds.configure(&config)
	role := startPortMapTestRole(t, config)
	waitPortMapperAnswered(t, role)
	return role, router
}

func (self *portMapTestRouter) heldKeys() []string {
	keys := []string{}
	for key := range self.heldMappings() {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func TestExtenderPortMappingFollowsTheBoundCarriers(t *testing.T) {
	binds := &portMapRebindBinds{udpDown: true}
	role, router := startPortMapRebindRole(t, binds)
	without := []string{"tcp/443", "udp/4053"}
	with := []string{"tcp/443", "udp/4053", "udp/443"}
	slices.Sort(with)
	if keys := router.heldKeys(); !slices.Equal(keys, without) {
		t.Fatalf("the router holds %v, want %v", keys, without)
	}

	// udp 443 binds on the next start, so it is asked for
	binds.setUdpDown(false)
	binds.restartPrimary(t, role)
	waitPortMapRebind(t, "udp 443 to be mapped", func() bool { return slices.Equal(router.heldKeys(), with) })

	// and lost again, so its mapping is removed
	binds.setUdpDown(true)
	binds.restartPrimary(t, role)
	waitPortMapRebind(t, "udp 443 to be released", func() bool { return slices.Equal(router.heldKeys(), without) })
	waitPortMapRebind(t, "one watcher", func() bool { return portMapWatcherCount() == 1 })

	closeExtenderRole(t, role)
	if keys := router.heldKeys(); len(keys) != 0 {
		t.Fatalf("the router still holds %v after the role closed", keys)
	}
	waitPortMapRebind(t, "no watcher", func() bool { return portMapWatcherCount() == 0 })
}

func TestExtenderPortMappingIsKeptWhenTheCarriersAreTheSame(t *testing.T) {
	binds := &portMapRebindBinds{}
	role, router := startPortMapRebindRole(t, binds)
	mapper := role.currentPortMapper()

	binds.restartPrimary(t, role)
	// the second restart proves the first one's start finished
	binds.restartPrimary(t, role)

	if role.currentPortMapper() != mapper {
		t.Fatal("the mapper was replaced for the same carriers")
	}
	router.stateLock.Lock()
	defer router.stateLock.Unlock()
	if len(router.requests) != 3 {
		t.Fatalf("the router was asked %v", router.requests)
	}
	if router.held["tcp/443"] == 0 {
		t.Fatal("tcp 443 is not mapped")
	}
}
