package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// The internals reply carries the TLS hello new connections present, read live
// on every rebuild, and the Chrome release the profile follows.
func TestInternalsReplyCarriesTheTlsHello(t *testing.T) {
	previous := connect.SetTlsClientHelloChrome(true)
	t.Cleanup(func() { connect.SetTlsClientHelloChrome(previous) })

	collector := &internalsCollector{}
	internals := collector.Get(time.Now())
	if internals.TlsHello == nil || internals.TlsHello.Hello != "chrome" || internals.TlsHello.ChromeVersion != connect.ChromeClientHelloReferenceVersion {
		t.Fatalf("TlsHello = %+v, want chrome and the reference version", internals.TlsHello)
	}

	connect.SetTlsClientHelloChrome(false)
	// a fresh collector, since a rebuild inside the cache window is served as is
	internals = (&internalsCollector{}).Get(time.Now())
	if internals.TlsHello == nil || internals.TlsHello.Hello != "go" {
		t.Fatalf("TlsHello = %+v, want go after the switch", internals.TlsHello)
	}

	data, err := json.Marshal(internals)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"tls_hello":{"hello":"go","chrome_version":`) {
		t.Fatalf("the reply does not carry the tls_hello block: %s", data)
	}
}
