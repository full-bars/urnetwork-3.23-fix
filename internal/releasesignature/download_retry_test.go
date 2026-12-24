package releasesignature

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// A signed release behind a server that fails each file a set number of times.
func flakyRelease(t *testing.T, status, failures int) (string, string, map[string]int) {
	t.Helper()
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	previousKeys, previousDelay := PublicKeys, retryDelay
	PublicKeys = []string{base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))}
	retryDelay = 0
	t.Cleanup(func() { PublicKeys, retryDelay = previousKeys, previousDelay })
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("asset")))
	manifest := []byte(digest + "  asset.tar.gz\n")
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(key, manifest))
	var mu sync.Mutex
	requests := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests[r.URL.Path]++
		n := requests[r.URL.Path]
		mu.Unlock()
		if n <= failures {
			w.WriteHeader(status)
			return
		}
		if r.URL.Path == "/r/SHA256SUMS" {
			_, _ = w.Write(manifest)
			return
		}
		_, _ = w.Write([]byte(signature))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/r/asset.tar.gz", digest, requests
}

func TestVerifyDownloadRetriesATransientFailure(t *testing.T) {
	url, digest, _ := flakyRelease(t, http.StatusServiceUnavailable, 2)
	signed, err := VerifyDownload(url, "asset.tar.gz", digest)
	if err != nil || !signed {
		t.Fatalf("signed=%v err=%v", signed, err)
	}
}

func TestVerifyDownloadGivesUp(t *testing.T) {
	url, digest, requests := flakyRelease(t, http.StatusBadGateway, 100)
	if _, err := VerifyDownload(url, "asset.tar.gz", digest); err == nil {
		t.Fatal("a server that always fails was accepted")
	}
	if n := requests["/r/SHA256SUMS.sig"]; n != fetchAttempts {
		t.Fatalf("%d requests, want %d", n, fetchAttempts)
	}
}

// A mirror that answers 403 for a missing file stays refused, and the message
// says what the mirror has to do.
func TestVerifyDownloadNamesA403(t *testing.T) {
	url, digest, requests := flakyRelease(t, http.StatusForbidden, 100)
	_, err := VerifyDownload(url, "asset.tar.gz", digest)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err=%v", err)
	}
	if n := requests["/r/SHA256SUMS.sig"]; n != 1 {
		t.Fatalf("a 403 was requested %d times", n)
	}
}

func TestVerifyDownloadReportsUnsigned(t *testing.T) {
	url, digest, _ := flakyRelease(t, http.StatusNotFound, 100)
	signed, err := VerifyDownload(url, "asset.tar.gz", digest)
	if err != nil || signed {
		t.Fatalf("signed=%v err=%v", signed, err)
	}
}
