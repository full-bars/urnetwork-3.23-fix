package connect

// net_carrier_ipv6_client_count.go counts clients' IPv6 dials through a proxy.
//
// A client's IPv6 dial is always tried. Before that rule, the per-proxy IPv6
// memory also counted client failures and refused client dials while a proxy was
// marked. A shadow copy of that old rule runs here. It enforces nothing: it only
// says which dials the old code would have refused, so the number of those that
// then connect shows what the rule is worth in real use.

import (
	"strings"
	"sync/atomic"
)

// ClientIpv6DialCounts counts clients' IPv6 dials for one class of proxy.
type ClientIpv6DialCounts struct {
	OK     uint64 `json:"ok"`
	Failed uint64 `json:"failed"`
	// WouldRefuse is how many of those the old rule would have refused, and
	// Rescued how many of the refused then connected.
	WouldRefuse uint64 `json:"would_refuse"`
	Rescued     uint64 `json:"rescued"`
}

// The two classes of proxy: one checked as able to reach IPv6, and any other.
const (
	clientIpv6Capable = iota
	clientIpv6Other
	clientIpv6Classes
)

var clientIpv6ClassNames = [clientIpv6Classes]string{"capable", "other"}

type clientIpv6Counter struct {
	ok, failed, wouldRefuse, rescued atomic.Uint64
}

func (self *clientIpv6Counter) fields() map[string]*atomic.Uint64 {
	return map[string]*atomic.Uint64{
		"ok": &self.ok, "failed": &self.failed,
		"would_refuse": &self.wouldRefuse, "rescued": &self.rescued,
	}
}

type clientIpv6Tally struct {
	// shadow is the old rule's memory. It is fed by every IPv6 dial.
	shadow  *carrierIpv6Table
	classes [clientIpv6Classes]clientIpv6Counter
	capable atomic.Pointer[func(string) bool]
}

func newClientIpv6Tally() *clientIpv6Tally {
	shadow := newCarrierIpv6Table()
	shadow.logf = func(string, ...any) {}
	return &clientIpv6Tally{shadow: shadow}
}

var clientIpv6 = newClientIpv6Tally()

// begin is called before an IPv6 dial through the carrier. The returned func
// takes the dial's error.
func (self *clientIpv6Tally) begin(key string, client bool) func(error) {
	allowed, probe := self.shadow.allow(key)
	return func(err error) {
		neutral := err != nil && carrierIpv6IgnoresError(err)
		if allowed {
			self.shadow.done(key, probe, err, neutral)
		}
		if !client || neutral {
			return
		}
		class := clientIpv6Other
		if capable := self.capable.Load(); capable != nil && (*capable)(key) {
			class = clientIpv6Capable
		}
		c := &self.classes[class]
		if !allowed {
			c.wouldRefuse.Add(1)
		}
		if err != nil {
			c.failed.Add(1)
			return
		}
		c.ok.Add(1)
		if !allowed {
			c.rescued.Add(1)
		}
	}
}

func (self *clientIpv6Tally) counts(class int) ClientIpv6DialCounts {
	c := &self.classes[class]
	return ClientIpv6DialCounts{OK: c.ok.Load(), Failed: c.failed.Load(), WouldRefuse: c.wouldRefuse.Load(), Rescued: c.rescued.Load()}
}

// SetClientIpv6CapableFunc installs the check that says whether the proxy keyed
// by ProxySettings.Key() is known to reach IPv6.
func SetClientIpv6CapableFunc(capable func(key string) bool) {
	clientIpv6.capable.Store(&capable)
}

// ClientIpv6Dials returns the counts for proxies known to reach IPv6 and for the
// others.
func ClientIpv6Dials() (capable ClientIpv6DialCounts, other ClientIpv6DialCounts) {
	return clientIpv6.counts(clientIpv6Capable), clientIpv6.counts(clientIpv6Other)
}

const clientIpv6CounterPrefix = "client_ipv6."

// ClientIpv6Counters is the counts as a flat map, for the persisted store.
func ClientIpv6Counters() map[string]uint64 {
	out := map[string]uint64{}
	for class, name := range clientIpv6ClassNames {
		for field, v := range clientIpv6.classes[class].fields() {
			out[clientIpv6CounterPrefix+name+"."+field] = v.Load()
		}
	}
	return out
}

// AddClientIpv6Counters adds stored counts to this process's counts. With raise
// set it takes each count to at least the stored value instead. Keys that are
// not from ClientIpv6Counters are ignored.
func AddClientIpv6Counters(vals map[string]uint64, raise bool) {
	for key, stored := range vals {
		rest, ok := strings.CutPrefix(key, clientIpv6CounterPrefix)
		if !ok {
			continue
		}
		name, field, ok := strings.Cut(rest, ".")
		if !ok {
			continue
		}
		for class, className := range clientIpv6ClassNames {
			v := clientIpv6.classes[class].fields()[field]
			if name != className || v == nil {
				continue
			}
			if !raise {
				v.Add(stored)
				continue
			}
			for current := v.Load(); current < stored && !v.CompareAndSwap(current, stored); current = v.Load() {
			}
		}
	}
}
