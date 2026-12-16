// Package releasesignature verifies the offline signature of a release manifest.
package releasesignature

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
)

// PublicKeys is the single place to paste the owner's daily and spare base64
// Ed25519 public keys. Keep this list identical across all provider repositories.
var PublicKeys = []string{
	"CXBak7g9Boyl12+Z3mMXVENr/hRRM8hsNDsId+iTHJY=", // daily
	"OqBx20xPxeLonbHRbgJWsld+rGjbXHmFDIeeNdSZQ7I=", // spare
}

const RequireReleaseSignature = false

// Verify checks a signed manifest and the asset's independently computed SHA256.
// A nil signature means the asset was absent; an empty but present signature is
// invalid. The warning describes the staged fallback, if any.
func Verify(manifest, signature []byte, name, digest string, keys []string, require bool) (string, error) {
	if len(keys) == 0 {
		if require {
			return "", fmt.Errorf("release signature required but no public keys configured")
		}
		return "release signatures are not checked: no public keys configured", nil
	}
	if signature == nil {
		if require {
			return "", fmt.Errorf("release signature is missing")
		}
		return "release signature is missing; using release digest", nil
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(signature)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return "", fmt.Errorf("invalid release signature encoding")
	}
	valid := false
	for _, encoded := range keys {
		key, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(key) != ed25519.PublicKeySize {
			return "", fmt.Errorf("invalid release public key")
		}
		if ed25519.Verify(ed25519.PublicKey(key), manifest, sig) {
			valid = true
		}
	}
	if !valid {
		return "", fmt.Errorf("release signature verification failed")
	}
	if len(digest) != 64 {
		return "", fmt.Errorf("invalid asset digest")
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", fmt.Errorf("invalid asset digest")
	}
	found := false
	for _, line := range strings.Split(string(manifest), "\n") {
		parts := strings.SplitN(line, "  ", 2)
		if len(parts) != 2 || parts[1] != name {
			continue
		}
		if found {
			return "", fmt.Errorf("duplicate asset in signed manifest: %s", name)
		}
		found = true
		if !strings.EqualFold(parts[0], digest) {
			return "", fmt.Errorf("signed asset digest mismatch: %s", name)
		}
	}
	if !found {
		return "", fmt.Errorf("asset absent from signed manifest: %s", name)
	}
	return "", nil
}
