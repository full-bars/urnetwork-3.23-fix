package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	gojwt "github.com/golang-jwt/jwt/v5"
)

func selfRegisterTestToken(t *testing.T, claims gojwt.MapClaims) string {
	t.Helper()
	token, err := gojwt.NewWithClaims(gojwt.SigningMethodNone, claims).SignedString(gojwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func writeSelfRegisterFile(t *testing.T, home string, name string, content string) {
	t.Helper()
	path := filepath.Join(home, ".urnetwork", name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// A signed-in operator directory with no client history registers by itself,
// and every other missing-key case keeps its refusal.
func TestOperatorChildRegistersItselfOnlyWhenSignedInWithoutHistory(t *testing.T) {
	network := selfRegisterTestToken(t, gojwt.MapClaims{"network_id": "n1"})
	client := selfRegisterTestToken(t, gojwt.MapClaims{"network_id": "n1", "client_id": "c1"})
	child := []string{"provide", "--api_url=https://api.example", "--operator-child"}

	cases := []struct {
		name    string
		prepare func(t *testing.T, home string)
		refused bool
	}{
		{"signed in, no history", func(t *testing.T, home string) {
			writeSelfRegisterFile(t, home, "jwt", network)
		}, false},
		{"no sign-in", func(t *testing.T, home string) {}, true},
		{"empty sign-in", func(t *testing.T, home string) {
			writeSelfRegisterFile(t, home, "jwt", "")
		}, true},
		{"sign-in that is not a token", func(t *testing.T, home string) {
			writeSelfRegisterFile(t, home, "jwt", "not-a-token")
		}, true},
		{"sign-in that names a client", func(t *testing.T, home string) {
			writeSelfRegisterFile(t, home, "jwt", client)
		}, true},
		{"client history without its key", func(t *testing.T, home string) {
			writeSelfRegisterFile(t, home, "jwt", network)
			writeSelfRegisterFile(t, home, providerClientHistoryFile, "{}")
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := operatorTestHome(t)
			c.prepare(t, home)
			err := providerClientIdentityGateForOpts(parseOperatorsArgsForTest(t, child))
			var refused *RegistrationRefusedError
			if c.refused != errors.As(err, &refused) {
				t.Fatalf("gate = %v, want refused %v", err, c.refused)
			}
			if _, statErr := os.Stat(filepath.Join(home, ".urnetwork", ".provider.key")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("the gate created .provider.key: %v", statErr)
			}
		})
	}
}

// An existing key is kept, signed in or not, and plain provide never asks.
func TestSelfRegistrationKeepsAnExistingKeyAndPlainProvide(t *testing.T) {
	home := operatorTestHome(t)
	seed := make([]byte, 32)
	seed[0] = 1
	writeSelfRegisterFile(t, home, ".provider.key", string(seed))
	if err := providerClientIdentityGateForOpts(parseOperatorsArgsForTest(t, []string{"provide", "--api_url=https://api.example", "--operator-child"})); err != nil {
		t.Fatalf("existing key refused: %v", err)
	}
	if err := providerClientIdentityGateForOpts(parseOperatorsArgsForTest(t, []string{"provide", "--api_url=https://api.example"})); err != nil {
		t.Fatalf("plain provide refused: %v", err)
	}
}
