package main

import (
	"os"
	"strings"
	"testing"
)

// TestStartupClearsTheStaleProxyLockBeforeAnyLockConsumer pins the startup
// order that makes cleanStaleSelfProxyLock safe. A hot-swap successor inherits
// the previous image's proxy.lock under its own pid. Cleanup removes a lock
// stamped at or before this process's start, inclusive, so a lock this image
// took inside the startup second is indistinguishable from the predecessor's:
// cleanup has to run before any goroutine that can take the lock.
//
// The order lives in provide(), which cannot be driven from a test without
// refactoring the whole startup, so the test reads the source. It fails on the
// order that shipped the bug and passes on the fixed one.
func TestStartupClearsTheStaleProxyLockBeforeAnyLockConsumer(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	provide := string(source)
	cleanup := strings.Index(provide, "\n\tcleanStaleSelfProxyLock()")
	heartbeat := strings.Index(provide, "runHealthHeartbeat(ctx, provideStartTime")
	identity := strings.Index(provide, "\n\tstartClientIdentityService(ctx)")
	switch {
	case cleanup < 0:
		t.Fatal("provide() no longer calls cleanStaleSelfProxyLock; update this test")
	case heartbeat < 0:
		t.Fatal("provide() no longer starts runHealthHeartbeat; update this test")
	case identity < 0:
		t.Fatal("provide() no longer calls startClientIdentityService; update this test")
	case cleanup > identity:
		t.Fatalf("provide() starts the client identity service at byte %d and clears the stale proxy lock at byte %d", identity, cleanup)
	case cleanup > heartbeat:
		t.Fatalf("provide() starts the heartbeat at byte %d and clears the stale proxy lock at byte %d: a proxy lock this image took inside the startup second would be removed under its holder", heartbeat, cleanup)
	}
}
