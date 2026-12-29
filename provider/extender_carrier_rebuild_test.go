package main

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// The server rebuilds a tcp 443 listener that ended under it. The role must bind
// it again through its own listen seam, and the status must follow both changes.
func TestExtenderRoleRebindsALostTcpCarrier(t *testing.T) {
	config := testExtenderRoleConfig(t)
	var lock sync.Mutex
	listeners := []net.Listener{}
	rebind := make(chan struct{})
	config.listen = func(network string, address string) (net.Listener, error) {
		lock.Lock()
		first := len(listeners) == 0
		lock.Unlock()
		if !first {
			// held so the lost carrier stays lost until the test has seen it
			<-rebind
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			lock.Lock()
			listeners = append(listeners, listener)
			lock.Unlock()
		}
		return listener, err
	}
	var rebindOnce sync.Once
	allowRebind := func() { rebindOnce.Do(func() { close(rebind) }) }
	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		allowRebind()
		closeExtenderRole(t, role)
		globalExtenderRole.Store(nil)
	})
	waitExtenderRoleReady(t, role)

	waitForTcp := func(bound bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for containsString(role.snapshot().Carriers, connect.ExtenderCarrierTcp) != bound {
			if time.Now().After(deadline) {
				t.Fatalf("tcp bound never became %v: %+v", bound, role.snapshot())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitForTcp(true)

	lock.Lock()
	first := listeners[0]
	lock.Unlock()
	first.Close()
	waitForTcp(false)
	if state := role.snapshot().State; state != extenderStateTcpUnavailable {
		t.Fatalf("state = %q with tcp lost, want %q", state, extenderStateTcpUnavailable)
	}

	allowRebind()
	waitForTcp(true)
	if state := role.snapshot().State; state != extenderStateServing {
		t.Fatalf("state = %q with tcp back, want %q", state, extenderStateServing)
	}
}
