package cpuwindow

import "strings"

// RulesVersion identifies the classifier's fixed rule set.
const RulesVersion = 1

type Sample struct {
	Stack []string
	Nanos int64
}
type Class uint8

const (
	H3 Class = iota
	H1
	TLS
	ProxyDial
	Extender
	Contracts
	GC
	Idle
	Other
)

type rule struct {
	tier     int
	class    Class
	contains string
}

var rules = []rule{
	{1, GC, "runtime.gc"}, {1, GC, "runtime.bgscavenge"}, {1, GC, "runtime.(*scavengerState)"}, {1, GC, "runtime.scavenge"},
	{2, TLS, "crypto/tls."},
	{3, ProxyDial, "ProxySettings).NewDialContext"}, {3, ProxyDial, "socks.(*Dialer).Dial"}, {3, ProxyDial, "socks.(*Dialer).connect"},
	{4, Extender, "extender.(*ExtenderServer)"}, {4, Contracts, "ContractManager)."},
	{5, H1, "PlatformTransport).runH1"}, {5, H3, "PlatformTransport).runH3"},
}

// Classify applies tier priority before stack order.
func Classify(stack []string) Class {
	for tier := 1; tier <= 5; tier++ {
		for _, frame := range stack {
			for _, r := range rules {
				if r.tier == tier && strings.Contains(frame, r.contains) {
					return r.class
				}
			}
		}
	}
	return Other
}
