package main

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A tcp 443 listener lost under a running role and bound again is one loss and
// one recovery, written when the role stops.
func TestExtenderRoleSummarizesALostCarrier(t *testing.T) {
	config := testExtenderRoleConfig(t)
	var lock sync.Mutex
	listeners := []net.Listener{}
	rebind := make(chan struct{})
	config.listen = func(network string, address string) (net.Listener, error) {
		lock.Lock()
		first := len(listeners) == 0
		lock.Unlock()
		if !first {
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
	var lines []string
	config.summaryAfter = func(time.Duration, func()) func() { return func() {} }
	config.summaryEmit = func(line string) {
		lock.Lock()
		defer lock.Unlock()
		lines = append(lines, line)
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
				t.Fatalf("tcp bound never became %v", bound)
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
	allowRebind()
	waitForTcp(true)
	closeExtenderRole(t, role)

	lock.Lock()
	defer lock.Unlock()
	want := "carrier changes in the last 5 minutes: tcp 443 lost 1, recovered 1 (up now)."
	if len(lines) != 1 || !strings.Contains(lines[0], want) {
		t.Fatalf("lines = %q, want one with %q", lines, want)
	}
}
