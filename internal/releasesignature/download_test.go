package releasesignature

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestVerifyDownload(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	previous := PublicKeys
	PublicKeys = []string{base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))}
	t.Cleanup(func() { PublicKeys = previous })
	sum := sha256.Sum256([]byte("asset"))
	digest := fmt.Sprintf("%x", sum)
	manifest := []byte(digest + "  asset.tar.gz\n")
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(key, manifest))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/release/SHA256SUMS":
			_, _ = w.Write(manifest)
		case "/release/SHA256SUMS.sig":
			_, _ = w.Write([]byte(signature))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if _, err := VerifyDownload(srv.URL+"/release/asset.tar.gz", "asset.tar.gz", digest); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyDownload(srv.URL+"/release/asset.tar.gz", "asset.tar.gz", fmt.Sprintf("%064x", 0)); err == nil {
		t.Fatal("accepted the wrong digest")
	}
}

// urnet-tools has the same file name in every release, so a signed list is tied
// to a tag only by another file it names. A list from another release is refused.
func TestVerifyDownloadRefusesAnotherReleasesList(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	previous := PublicKeys
	PublicKeys = []string{base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))}
	t.Cleanup(func() { PublicKeys = previous })
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("tool")))
	manifest := []byte(digest + "  urnet-tools-linux-amd64\n" + digest + "  urnetwork-provider-v1.tar.gz\n")
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(key, manifest))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/SHA256SUMS":
			_, _ = w.Write(manifest)
		case "/v2/SHA256SUMS.sig":
			_, _ = w.Write([]byte(signature))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	url := srv.URL + "/v2/urnet-tools-linux-amd64"
	if _, err := VerifyDownload(url, "urnet-tools-linux-amd64", digest, "urnetwork-provider-v1.tar.gz"); err != nil {
		t.Fatalf("a list naming the required file was refused: %v", err)
	}
	if _, err := VerifyDownload(url, "urnet-tools-linux-amd64", digest, "urnetwork-provider-v2.tar.gz"); err == nil {
		t.Fatal("a list from another release was accepted")
	}
}
