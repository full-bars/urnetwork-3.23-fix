package main

import (
	"context"
	"testing"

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
