package connect

import (
	"testing"
)

// A url whose question would be lost, or whose port does not exist, is refused
// instead of failing on every lookup.
func TestParseDnsServersRefusesUrlsThatCannotWork(t *testing.T) {
	for _, value := range []string{
		"https://dns.example/dns-query?",
		"https://dns.example/dns-query#",
		"https://dns.example/dns-query?#",
		"https://dns.example:0/dns-query",
		"https://dns.example:99999/dns-query",
	} {
		if _, err := ParseDnsServers(value); err == nil {
			t.Errorf("%q: accepted", value)
		}
	}
	// a server may answer at its root
	for _, value := range []string{
		"https://dns.example",
		"https://dns.example/",
		"https://dns.example:8443/dns-query",
		"https://[2001:db8::1]:8443/dns-query",
	} {
		if _, err := ParseDnsServers(value); err != nil {
			t.Errorf("%q: %v", value, err)
		}
	}
}
