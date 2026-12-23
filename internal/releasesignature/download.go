package releasesignature

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// VerifyDownload checks the release signature before an asset is installed.
// Both companion files are fetched from the same release directory as the asset.
// A signed list must also name every file in mustList.
func VerifyDownload(assetURL, assetName, digest string, mustList ...string) error {
	// A release feed on disk names its assets by path. The signature files sit
	// beside the asset, and an absent one means the release is not signed.
	if local, ok := localAsset(assetURL); ok {
		return verifyFetched(assetName, digest, mustList, func(name string) ([]byte, error) {
			f, err := os.Open(filepath.Join(filepath.Dir(local), name))
			if errors.Is(err, fs.ErrNotExist) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			defer f.Close()
			return readCompanion(f, name)
		})
	}
	u, err := url.Parse(assetURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid release asset URL")
	}
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || (via[0].URL.Scheme == "https" && req.URL.Scheme != "https") {
			return fmt.Errorf("unsafe release redirect")
		}
		return nil
	}}
	fetch := func(name string) ([]byte, error) {
		v := *u
		v.Path = path.Join(path.Dir(u.Path), name)
		v.RawPath = ""
		resp, err := client.Get(v.String())
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("fetch %s: HTTP %s", name, resp.Status)
		}
		return readCompanion(resp.Body, name)
	}
	return verifyFetched(assetName, digest, mustList, fetch)
}

func localAsset(location string) (string, bool) {
	if rest, ok := strings.CutPrefix(location, "file://"); ok {
		return rest, true
	}
	return location, !strings.Contains(location, "://") && filepath.IsAbs(location)
}

func readCompanion(r io.Reader, name string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, 1<<20+1))
	if len(data) > 1<<20 {
		return nil, fmt.Errorf("%s too large", name)
	}
	return data, err
}

func verifyFetched(assetName, digest string, mustList []string, fetch func(string) ([]byte, error)) error {
	sig, err := fetch("SHA256SUMS.sig")
	if err != nil {
		return fmt.Errorf("fetch release signature: %w", err)
	}
	var manifest []byte
	if sig != nil {
		manifest, err = fetch("SHA256SUMS")
		if err != nil {
			return fmt.Errorf("fetch release manifest: %w", err)
		}
		if manifest == nil {
			return fmt.Errorf("signed release manifest is missing")
		}
	}
	warning, err := Verify(manifest, sig, assetName, digest, PublicKeys, RequireReleaseSignature)
	if warning != "" {
		fmt.Fprintln(os.Stderr, "warning:", warning)
	}
	if err != nil || sig == nil {
		return err
	}
	for _, name := range mustList {
		if !bytes.Contains(append([]byte("\n"), manifest...), []byte("  "+name+"\n")) {
			return fmt.Errorf("signed release manifest is not for this release: %s is missing", name)
		}
	}
	return nil
}
