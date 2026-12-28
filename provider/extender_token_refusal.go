package main

import (
	"github.com/urnetwork/connect"
)

// wireExtenderTokenRefusalRenewal asks the slot's renewal watcher for a renewal
// when an extender post is answered 401, as it does when the transport is refused.
// Only the slot's live token asks: an answer about a token already replaced says
// nothing of the current one.
func wireExtenderTokenRefusalRenewal(
	tokenRefusal *connect.ExtenderTokenRefusal,
	currentJwt func() string,
	refused chan<- struct{},
) {
	tokenRefusal.SetOnRefused(func(byJwt string) {
		if byJwt == "" || byJwt != currentJwt() {
			return
		}
		select {
		case refused <- struct{}{}:
		default:
		}
	})
}
