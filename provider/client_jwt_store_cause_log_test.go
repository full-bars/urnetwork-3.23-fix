package main

import (
	"time"
)

// fixtureMintedAt stays recent, because the store prunes entries older than
// clientJWTStaleAfter against the real clock. It is one value for the whole
// run, so two calls of fixedEntry compare equal.
var fixtureMintedAt = time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

func fixedEntry(jwt string) clientJWTEntry {
	return clientJWTEntry{
		ByClientJWT: jwt,
		ClientID:    testClientId,
		NetworkID:   "net-main",
		MintedAt:    fixtureMintedAt,
	}
}
