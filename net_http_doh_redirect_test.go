package connect

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A DoH server that redirects to a plain http origin must not be followed: the
// DNS query would go out in clear text.
func TestDohClientRefusesHttpsToHttpRedirect(t *testing.T) {
	var plainHits atomic.Int64
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		w.Write([]byte("plain"))
	}))
	t.Cleanup(plain.Close)
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL, http.StatusFound)
	}))
	t.Cleanup(redirect.Close)

	roots := x509.NewCertPool()
	roots.AddCert(redirect.Certificate())
	settings := DefaultDohSettings()
	settings.RequestTimeout = 5 * time.Second
	settings.DnsResolverSettings = &DnsResolverSettings{TlsConfig: &tls.Config{RootCAs: roots}}

	client := httpClientWithDialerCounts(settings, settings.DialContext, &dohTlsNameCounts{})
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, redirect.URL+"/dns-query", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, expected the redirect itself", response.StatusCode)
	}
	if plainHits.Load() != 0 {
		t.Fatal("the plain http redirect target was reached")
	}
}
