package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

func TestClientLimitAndUDPCircuitNonzeroEndpoint(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	now := time.Now()
	oldNow := clientLimitMetricsNow
	clientLimitMetricsNow = func() time.Time { return now }
	t.Cleanup(func() { clientLimitMetricsNow = oldNow })
	b := connect.NewClientLimitBackoffWithPersistence(nil)
	b.Restore(now.Add(90 * time.Second))
	clientLimitHolds.Lock()
	clientLimitHolds.m["metrics-test"] = &clientLimitHoldEntry{b: b, refs: 1}
	clientLimitHolds.Unlock()
	t.Cleanup(func() { clientLimitHolds.Lock(); delete(clientLimitHolds.m, "metrics-test"); clientLimitHolds.Unlock() })
	for _, mode := range []proxySlotUdpMode{proxySlotUdpEnabled, proxySlotUdpTcpOnly, proxySlotUdpOptimistic} {
		untrack := trackProxyUDPSlot(&proxySlotUdp{mode: mode})
		t.Cleanup(untrack)
	}
	connect.SetExtraMetricsProvider(providerExtraMetrics)
	t.Cleanup(func() { connect.SetExtraMetricsProvider(nil) })
	w := httptest.NewRecorder()
	connect.PrometheusHandler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{
		"urnet_client_limit_held_clients 1\n",
		"urnet_client_limit_hold_remaining_seconds 90\n",
		`urnet_proxy_udp_circuit{state="ok"} 1`,
		`urnet_proxy_udp_circuit{state="failed"} 1`,
		`urnet_proxy_udp_circuit{state="unchecked"} 1`,
	} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
}
