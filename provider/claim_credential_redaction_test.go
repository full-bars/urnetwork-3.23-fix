package main

import (
	"strings"
	"testing"

	"github.com/docopt/docopt-go"
)

func TestClaimCredentialStoreKeyErrorsAreRedacted(t *testing.T) {
	withTempHome(t)
	for _, key := range []string{"host:1080;password=secret", "socks5://alice:secret@host:1080", "host:1080\x1fcredential-user"} {
		_, err := resolveClaimCredential(docopt.Opts{"--store-client": key})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		for _, leak := range []string{"secret", "password", "alice", "1080;", "credential-user", "\x1f"} {
			if strings.Contains(err.Error(), leak) {
				t.Errorf("claim credential error leaks %q: %v", leak, err)
			}
		}
	}
}

func TestClaimCredentialAmbiguousAddressIsRedacted(t *testing.T) {
	claimTestHome(t)
	address := "socks5://alice:secret@host:1080"
	claimTestStore(t, map[string]string{
		address + "\x1fbob":   "token-one",
		address + "\x1fcarol": "token-two",
	})
	_, err := resolveClaimCredential(docopt.Opts{"--store-client": address})
	if err == nil || !strings.Contains(err.Error(), "2 identities") {
		t.Fatalf("expected ambiguous identity error, got %v", err)
	}
	for _, leak := range []string{"alice", "secret", "bob", "carol"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("claim credential error leaks %q: %v", leak, err)
		}
	}
	if !strings.Contains(err.Error(), "host:1080") {
		t.Errorf("claim credential error lost the safe address: %v", err)
	}
}
