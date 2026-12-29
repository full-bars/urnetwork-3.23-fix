package main

import (
	"github.com/urnetwork/connect"
	"testing"
	"time"
)

func TestSavedUpRequiresThisProcessToReachSameIdentity(t *testing.T) {
	connect.ResetProxyHealthForTesting()
	t.Cleanup(connect.ResetProxyHealthForTesting)
	connect.SetSavedProxyUp([]string{"a", "b", "b", "direct"})
	connect.NoteLiveProxyHealth("c", "up", time.Time{})
	connect.NoteLiveProxyHealth("a", "up", time.Time{})
	connect.NoteLiveProxyHealth("a", "offline", time.Time{})
	p, _ := productionSnapshotSources().pool()
	if p.Up != 1 || p.SavedUnreached != 1 {
		t.Fatalf("pool %+v", p)
	}
	connect.NoteLiveProxyHealth("b", "up", time.Time{})
	if connect.SavedProxyUnreached() != 0 {
		t.Fatal("reached proxy still counted as saved only")
	}
}
