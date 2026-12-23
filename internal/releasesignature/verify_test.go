package releasesignature

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

func TestVerify(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	other := ed25519.NewKeyFromSeed(bytesOf(1, ed25519.SeedSize))
	keys := []string{base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))}
	sum := sha256.Sum256([]byte("asset"))
	digest := fmt.Sprintf("%x", sum)
	manifest := []byte(digest + "  asset.tar.gz\n")
	sign := func(k ed25519.PrivateKey) []byte {
		return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(k, manifest)))
	}
	sig := sign(key)
	tests := []struct {
		name                          string
		manifest, sig                 []byte
		asset, digest                 string
		keys                          []string
		require, wantErr, wantWarning bool
	}{
		{"good", manifest, sig, "asset.tar.gz", digest, keys, false, false, false},
		{"wrong key", manifest, sign(other), "asset.tar.gz", digest, keys, false, true, false},
		{"tampered", append(append([]byte{}, manifest...), 'x'), sig, "asset.tar.gz", digest, keys, false, true, false},
		{"unlisted", manifest, sig, "other", digest, keys, false, true, false},
		{"mismatch", manifest, sig, "asset.tar.gz", strings.Repeat("0", 64), keys, false, true, false},
		{"missing optional", nil, nil, "asset.tar.gz", digest, keys, false, false, true},
		{"missing required", nil, nil, "asset.tar.gz", digest, keys, true, true, false},
		{"empty keys", nil, sig, "asset.tar.gz", digest, nil, false, true, false},
		{"empty keys required", nil, sig, "asset.tar.gz", digest, nil, true, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warning, err := Verify(tt.manifest, tt.sig, tt.asset, tt.digest, tt.keys, tt.require)
			if (err != nil) != tt.wantErr || (warning != "") != tt.wantWarning {
				t.Fatalf("warning=%q err=%v", warning, err)
			}
		})
	}
}

func bytesOf(b byte, n int) []byte {
	r := make([]byte, n)
	for i := range r {
		r[i] = b
	}
	return r
}
