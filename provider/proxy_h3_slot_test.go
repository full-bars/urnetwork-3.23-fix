package main

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func verifiedH3TestSlot(t *testing.T, settings *connect.ProxySettings) *proxySlotUdp {
	t.Helper()
	slot := &proxySlotUdp{
		ctx: t.Context(), proxySettings: settings, settings: testProxySlotUdpSettings(),
		mode: proxySlotUdpEnabled, verdict: proxyUDPOK, failures: make(chan error, 1),
		endpoints: map[*slotUdpEndpoint]bool{}, h3Endpoints: map[*slotUdpEndpoint]bool{}, unproven: map[*slotUdpEndpoint]bool{},
	}
	slot.setH3Selected(true)
	t.Cleanup(func() { slot.setH3Selected(false) })
	return slot
}

func TestProxyH3PolicyRevokeLeavesOtherUDPAlone(t *testing.T) {
	withTempHome(t)
	resetH3AutoForTest(t)
	h3AutoMemoryLimit = func() int64 { return 4 << 30 }
	proxy := testH3Proxies(1)[0]
	slot := verifiedH3TestSlot(t, proxy)
	t.Cleanup(func() { forgetH3Slot(slot) })
	noteTestH3Candidates([]*connect.ProxySettings{proxy}, h3Setting{Mode: h3ModeAll})
	if !configureH3Slot(h3Setting{Mode: h3ModeAll}, proxy.Key(), slot) {
		t.Fatal("all omitted its only candidate")
	}
	relay, err := slot.packetConnFactory()(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	clientUDP, err := slot.openPacketConn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer clientUDP.Close()

	rerankH3(h3Setting{Mode: h3ModeDirect})
	if slot.h3Allowed() {
		t.Fatal("direct kept the proxy H3 admission")
	}
	if err := relay.SetReadDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("displaced H3 packet connection is open: %v", err)
	}
	if err := clientUDP.SetReadDeadline(time.Now()); err != nil {
		t.Fatalf("client UDP was closed with H3: %v", err)
	}
}

func TestProxyH3SlotVerdictAdmissionAndRevocation(t *testing.T) {
	ctx := t.Context()
	slot := verifiedH3TestSlot(t, &connect.ProxySettings{})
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
