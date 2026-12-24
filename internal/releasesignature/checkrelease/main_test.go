package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"testing"
)

func TestCheck(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	keys := []string{base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))}
	digest := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	tarball, tool := "urnetwork-provider-v2.tar.gz", "urnet-tools-linux-amd64"
	manifest := []byte(digest("p") + "  " + tarball + "\n" + digest("t") + "  " + tool + "\n")
	sign := func(data []byte) []byte {
		return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, data)) + "\n")
	}
	assets := func() map[string]string {
		return map[string]string{
			tarball:          "sha256:" + digest("p"),
			tool:             "sha256:" + digest("t"),
			"SHA256SUMS":     "sha256:" + digest("m"),
			"SHA256SUMS.sig": "sha256:" + digest("s"),
		}
	}
	if err := check(manifest, sign(manifest), "v2", assets(), keys); err != nil {
		t.Fatalf("a good release was refused: %v", err)
	}

	rebuilt := assets()
	rebuilt[tool] = "sha256:" + digest("rebuilt")
	missing := assets()
	delete(missing, tool)
	unlisted := assets()
	unlisted["urnet-docker-linux-amd64"] = "sha256:" + digest("d")
	noDigest := assets()
	noDigest[tool] = ""
	raw := ed25519.Sign(key, manifest)
	cases := map[string]struct {
		sig    []byte
		tag    string
		assets map[string]string
		keys   []string
	}{
		"wrong key":             {sign(manifest), "v2", assets(), []string{base64.StdEncoding.EncodeToString(make([]byte, 32))}},
		"another file signed":   {sign([]byte("other")), "v2", assets(), keys},
		"raw signature bytes":   {raw, "v2", assets(), keys},
		"list of another tag":   {sign(manifest), "v3", assets(), keys},
		"asset rebuilt":         {sign(manifest), "v2", rebuilt, keys},
		"listed asset missing":  {sign(manifest), "v2", missing, keys},
		"updater asset omitted": {sign(manifest), "v2", unlisted, keys},
		"asset without digest":  {sign(manifest), "v2", noDigest, keys},
	}
	for name, c := range cases {
		if err := check(manifest, c.sig, c.tag, c.assets, c.keys); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
