package connect

import (
	"errors"
	"testing"
)

// A failed login is listed apart from connecting, stays in the connecting set
// (so nothing evicts the proxy for it), and clears when a login works.
func TestProxyLoginFailing(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(1, "proxy:1", "proxy:1")
	RegisterProxy(2, "proxy:2", "proxy:2")
	check := func(step string, failing, connecting int) {
		t.Helper()
		_, _, _, _, entries := ProxyHealthSnapshot()
		r := ProxyHealthHeartbeat(false)
		if len(ProxyLoginFailing()) != failing || len(r.LoginFailing) != failing {
			t.Fatalf("%s: failing = %v / %v, want %d", step, ProxyLoginFailing(), r.LoginFailing, failing)
		}
		if len(entries) != connecting || len(r.Connecting) != connecting {
			t.Fatalf("%s: connecting = %v, want %d", step, entries, connecting)
		}
	}
	check("new", 0, 2)
	NoteProxyLogin(1, errors.New("socks connect: auth failed"))
	check("login failed", 1, 2)
	NoteProxyLogin(1, nil)
	check("login worked", 0, 2)
	RecordProxyAuthFailure(1, errors.New("dial"))
	check("connect failed", 1, 2)
	markProxyUp(1)
	check("up", 0, 1)
}
