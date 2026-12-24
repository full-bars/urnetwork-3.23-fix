package releasesignature

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A release feed on disk has no web address. An unsigned one still installs,
// and a junk signature beside the asset is still refused.
func TestVerifyDownloadLocalAsset(t *testing.T) {
	asset := filepath.Join(t.TempDir(), "urnetwork-provider.tar.gz")
	digest := strings.Repeat("a", 64)
	for _, location := range []string{asset, "file://" + asset} {
		if signed, err := VerifyDownload(location, filepath.Base(asset), digest); err != nil || signed {
			t.Fatalf("unsigned local release %q: %v", location, err)
		}
	}
	for name, data := range map[string]string{"SHA256SUMS": "", "SHA256SUMS.sig": "junk"} {
		if err := os.WriteFile(filepath.Join(filepath.Dir(asset), name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := VerifyDownload(asset, filepath.Base(asset), digest); err == nil {
		t.Fatal("a junk signature was accepted")
	}
}
