package connect

// When the bootstrap plain DNS step follows DoH answers without an address. The
// step's dialer counts and refuses every dial, so nothing is sent.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// Asks cache's two servers, which answer with what reply makes, and returns the
// dials of the bootstrap plain DNS step.
func testDohBootstrapDials(t *testing.T, cache *DohCache, reply func(url string, query []byte) []byte) int {
	t.Helper()
	cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
		return testDohBodyResponse(request, reply(request.URL.Host, testDohRequestWire(t, request))), nil
	})
	dials := &atomic.Int32{}
	cache.bootstrapLookupIP = newBootstrapPlainDnsLookupWithView(cache.view, &net.Dialer{
		Control: func(string, string, syscall.RawConn) error {
			dials.Add(1)
			return errors.New("refused by the test")
		},
	})
	cache.QueryResult(context.Background(), "A", "connect.space.example")
	return int(dials.Load())
}

func testDohBootstrapSettings() *DohSettings {
	settings := testDohAnswerSettings(DohFormatWire, testDohAnswerFirstUrl, testDohAnswerSecondUrl)
	settings.BootstrapPlainDnsDomains = []string{"space.example"}
	return settings
}

func TestDohTruncatedAnswersAndTheBootstrapPlainDnsStep(t *testing.T) {
	truncated := func(_ string, query []byte) []byte {
		return testDohTruncated(testDohReply(t, query, dnsmessage.RCodeSuccess))
	}
	mixed := func(host string, query []byte) []byte {
		if strings.Contains(testDohAnswerFirstUrl, host) {
			return truncated(host, query)
		}
		return testDohReply(t, query, dnsmessage.RCodeSuccess)
	}
	for _, c := range []struct {
		label  string
		region string
		reply  func(string, []byte) []byte
		dials  bool
	}{
		{"every answer truncated", "", truncated, true},
		{"one truncated, one miss", "", mixed, false},
		{"region set", "ir", truncated, false},
	} {
		t.Run(c.label, func(t *testing.T) {
			settings := testDohBootstrapSettings()
			settings.IngressCountryCode = c.region
			cache := NewDohCache(settings)
			defer cache.Close()
			if dials := testDohBootstrapDials(t, cache, c.reply); (0 < dials) != c.dials {
				t.Errorf("%d plain dns dials, want any %t", dials, c.dials)
			}
		})
	}
}

// A proxy slot installs no resolver for the platform names, so it has no such
// step: the proxy gets the name.
func TestDohProxySlotHasNoBootstrapPlainDnsStep(t *testing.T) {
	settings := DefaultClientStrategySettings()
	settings.InternalDohDomains = []string{"space.example"}
	if _, resolver := clientStrategySettingsWithInternalDoh(settings); resolver == nil {
		t.Fatal("the direct slot has no resolver")
	} else {
		resolver.cache.Close()
	}
	settings.ConnectSettings.ProxySettings = &ProxySettings{Network: "tcp", Address: "192.0.2.90:1080"}
	copied, resolver := clientStrategySettingsWithInternalDoh(settings)
	if resolver != nil || copied != settings {
		t.Fatal("a proxy slot has a resolver of its own")
	}
}
