package connect

import (
	"errors"
	"testing"
)

func TestClientIpv6TallyCountsRescues(t *testing.T) {
	tally := newClientIpv6Tally()
	capable := func(key string) bool { return key == "v6" }
	tally.capable.Store(&capable)
	fail := errors.New("host unreachable")

	// Three failures mark the proxy under the old rule.
	for i := 0; i < carrierIpv6FailureThreshold; i++ {
		tally.begin("v6", true)(fail)
	}
	if got := tally.counts(clientIpv6Capable); got != (ClientIpv6DialCounts{Failed: 3}) {
		t.Fatalf("before the mark: %+v", got)
	}
	// The old rule would refuse both of these.
	tally.begin("v6", true)(nil)
	tally.begin("v6", true)(fail)
	want := ClientIpv6DialCounts{OK: 1, Failed: 4, WouldRefuse: 2, Rescued: 1}
	if got := tally.counts(clientIpv6Capable); got != want {
		t.Fatalf("after the mark: %+v, want %+v", got, want)
	}
	// The provider's own dials feed the old rule and are not counted.
	tally.begin("plain", false)(fail)
	tally.begin("plain", true)(nil)
	if got := tally.counts(clientIpv6Other); got != (ClientIpv6DialCounts{OK: 1}) {
		t.Fatalf("other proxies: %+v", got)
	}
}

func TestAddClientIpv6Counters(t *testing.T) {
	saved := clientIpv6
	defer func() { clientIpv6 = saved }()
	clientIpv6 = newClientIpv6Tally()

	AddClientIpv6Counters(map[string]uint64{"client_ipv6.capable.rescued": 2, "client_ipv6.other.ok": 5, "other.key": 9, "client_ipv6.bad": 1}, false)
	AddClientIpv6Counters(map[string]uint64{"client_ipv6.capable.rescued": 1, "client_ipv6.other.ok": 7}, true)
	capable, other := ClientIpv6Dials()
	if capable.Rescued != 2 || other.OK != 7 || ClientIpv6Counters()["client_ipv6.other.ok"] != 7 {
		t.Fatalf("capable=%+v other=%+v", capable, other)
	}
}
