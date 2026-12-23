package connect

import (
	"context"
	"testing"
)

func TestDohNamedDualStackReserve(t *testing.T) {
	const lead = "https://192.0.2.1/dns-query"
	settings := ControlDohSettings([]string{lead}, nil)
	settings.MaxConcurrentHttpRequests = 3
	slots := newDohRequestSlots(settings)
	servers := []DohServer{{Url: "fallback"}, {Url: lead}}
	if slots.leadFirst(servers)[0].Url != lead || servers[0].Url == lead {
		t.Fatal("named server ordering")
	}
	ctx := context.Background()
	done := slots.acquire(ctx, "fallback")
	defer done()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if slots.acquire(canceled, "other") != nil {
		t.Fatal("fallback used reserved capacity")
	}
	for range 2 {
		release := slots.acquire(ctx, lead)
		defer release()
	}
	if slots.acquire(canceled, lead) != nil {
		t.Fatal("exceeded total cap")
	}
}
