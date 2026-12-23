package connect

import (
	"net/http"
	"testing"
)

func TestAPITransportConnectionCap(t *testing.T) {
	settings := DefaultClientStrategySettings()
	d := &clientDialer{settings: settings}
	tr := d.HttpClient().Transport.(*http.Transport)
	if tr.MaxConnsPerHost != 2 {
		t.Fatalf("connection cap = %d, want 2", tr.MaxConnsPerHost)
	}
	d.Close()
}
