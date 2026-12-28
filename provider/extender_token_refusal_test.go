package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// One slot's activation and ping reports post with the same login, so they share
// what the platform said of it. Another slot does not.
func TestExtenderTokenRefusalIsSharedPerSlot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newProbeTestHarness(t, ctx, "192.0.2.10")
	reporters := map[string]*connect.ExtenderTokenRefusal{}
	configure := h.manager.probes.configurePingReporter
	h.manager.probes.configurePingReporter = func(inputs *extenderProbeSlotInputs, settings *connect.ExtenderPingReporterSettings) {
		reporters[inputs.slotKey] = settings.TokenRefusal
		configure(inputs, settings)
	}

	direct := connect.NewExtenderTokenRefusal()
	proxy := connect.NewExtenderTokenRefusal()
	for slotKey, refusal := range map[string]*connect.ExtenderTokenRefusal{"direct": direct, "proxy": proxy} {
		detach := h.manager.AttachProviderProbe(&extenderProbeSlotInputs{
			ctx:            ctx,
			slotKey:        slotKey,
			direct:         slotKey == "direct",
			clientId:       connect.NewId(),
			sign:           func(data []byte) []byte { return data },
			apiUrl:         "https://api.example.com",
			byJwt:          func() string { return "jwt-" + slotKey },
			clientStrategy: connect.NewClientStrategyWithDefaults(ctx),
			label:          slotKey,
			tokenRefusal:   refusal,
		})
		defer detach()
	}
	if reporters["direct"] != direct || reporters["proxy"] != proxy {
		t.Fatalf("reporter refusals = %p %p, expected each slot's own", reporters["direct"], reporters["proxy"])
	}

	role := &extenderRole{ctx: ctx}
	settings := role.activatorSettings(&extenderActivationInputs{
		ctx:          ctx,
		apiUrl:       "http://127.0.0.1:1",
		byJwt:        func() string { return "jwt-direct" },
		tokenRefusal: direct,
	})
	if settings.TokenRefusal != direct || settings.Label != "direct" {
		t.Fatalf("activation refusal = %p label = %q, expected the direct slot's", settings.TokenRefusal, settings.Label)
	}
}

// A 401 on an extender post asks the slot's renewal watcher for a renewal at once,
// when the refused token is still the slot's. An answer about an older token does
// not.
func TestExtenderPostRefusalAsksForARenewal(t *testing.T) {
	refusal := connect.NewExtenderTokenRefusal()
	jwt := "jwt-live"
	renewals := make(chan struct{}, 1)
	wireExtenderTokenRefusalRenewal(refusal, func() string { return jwt }, renewals)
	refused := &connect.HttpStatusError{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"}
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)

	refusal.Observe("jwt-replaced", refused, now)
	refusal.Observe("jwt-live", &connect.HttpStatusError{StatusCode: http.StatusForbidden}, now)
	select {
	case <-renewals:
		t.Fatal("a request that was not a 401 on the live token asked for a renewal")
	default:
	}

	refusal.Observe("jwt-live", refused, now)
	select {
	case <-renewals:
	default:
		t.Fatal("the refusal did not ask for a renewal")
	}
	// a second refusal does not block while one request is queued
	refusal.Observe("jwt-live", refused, now.Add(time.Second))
}
