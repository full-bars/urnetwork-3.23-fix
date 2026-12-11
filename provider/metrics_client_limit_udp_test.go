package main

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

func TestClientLimitAndUDPCircuitMetricsEndpoint(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	slot := &proxySlotUdp{mode: proxySlotUdpTcpOnly}
	untrack := trackProxyUDPSlot(slot)
	defer untrack()
	connect.SetExtraMetricsProvider(providerExtraMetrics)
	defer connect.SetExtraMetricsProvider(nil)
	w := httptest.NewRecorder()
	connect.PrometheusHandler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{
		"# TYPE urnet_client_limit_held_clients gauge",
		"# TYPE urnet_client_limit_hold_remaining_seconds gauge",
		"# TYPE urnet_proxy_udp_circuit gauge",
		`urnet_proxy_udp_circuit{state="failed"} 1`,
		`urnet_proxy_udp_circuit{state="ok"} 0`,
		`urnet_proxy_udp_circuit{state="unchecked"} 0`,
	} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("missing %q", want)
		}
	}
}
