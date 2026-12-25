package connect

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// answerAllButSlowNames answers every name but slow.example, which gets no
// response while its request lasts.
func answerAllButSlowNames(w http.ResponseWriter, r *http.Request) {
	raw, _ := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
	var query dnsmessage.Message
	if err := query.Unpack(raw); err == nil && len(query.Questions) == 1 &&
		strings.HasPrefix(query.Questions[0].Name.String(), "slow.") {
		time.Sleep(20 * time.Second)
	}
	answerDohTierTest(w, r)
}

// A name whose own servers never reply does not mark the default servers as
// down while they answer other lookups.
func TestDohSlowNameDoesNotMarkAnsweringDefaultsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		primaries, _ := shippedDohTiers(4)
		network := newDohTierTestNetwork(t, primaries, nil)
		network.handler = answerAllButSlowNames
		settings := network.use(CarriedDohSettings())
		settings.IpVersion = 4
		cache := NewDohCache(settings)
		defer cache.Close()

		forward := func(name string) bool {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, ok := cache.Forward(ctx, dnsmessage.TypeA, name)
			return ok
		}
		slowEnded := make(chan bool)
		go func() { slowEnded <- forward("slow.example") }()
		time.Sleep(4 * time.Second)
		if !forward("quick.example") {
			t.Fatal("the default servers did not answer")
		}
		if <-slowEnded {
			t.Fatal("the slow name was answered")
		}
		if cache.primaryState.downUntil.Load() != 0 {
			t.Error("a slow name marked the default servers as down")
		}

		// without a response from them since the lookup began they are down
		if forward("slow.example") {
			t.Fatal("the slow name was answered")
		}
		if cache.primaryState.downUntil.Load() == 0 {
			t.Error("silent default servers were not marked as down")
		}
		cache.Close()
		time.Sleep(time.Minute)
	})
}
