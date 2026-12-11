package main

import (
	"context"
	"testing"

	"github.com/urnetwork/connect"
)

func TestProxyH3SlotVerdictAdmissionAndRevocation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slot := &proxySlotUdp{
		ctx: ctx, proxySettings: &connect.ProxySettings{}, settings: testProxySlotUdpSettings(),
		mode: proxySlotUdpEnabled, verdict: proxyUDPOK, failures: make(chan error, 1),
		endpoints: map[*slotUdpEndpoint]bool{}, h3Endpoints: map[*slotUdpEndpoint]bool{}, unproven: map[*slotUdpEndpoint]bool{},
	}
	open := slot.packetConnFactory()
	for _, verdict := range []proxyUDPStatus{proxyUDPUnknown, proxyUDPNoRelay, proxyUDPExitMismatch} {
		slot.setEnabled(verdict)
		if endpoint, err := open(ctx); err == nil {
			endpoint.Close()
			t.Fatalf("H3 admitted verdict %v", verdict)
		}
	}
	slot.setEnabled(proxyUDPOK)
	h3, err := open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ordinary, err := slot.openPacketConn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ordinary.Close()
	slot.setEnabled(proxyUDPUnknown)
	h3Endpoint := h3.(*slotUdpEndpoint)
	h3Endpoint.stateLock.Lock()
	closed := h3Endpoint.closed
	h3Endpoint.stateLock.Unlock()
	if !closed {
		t.Fatal("H3 endpoint survived loss of ok verdict")
	}
	ordinaryUnknown, err := slot.openPacketConn(ctx)
	if err != nil {
		t.Fatalf("ordinary UDP refused unknown: %v", err)
	}
	ordinaryUnknown.Close()
	slot.setEnabled(proxyUDPOK)
	again, err := open(ctx)
	if err != nil {
		t.Fatalf("H3 did not recover after ok: %v", err)
	}
	again.Close()
}
