package releasesignature

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"time"
)

// VerifyDownload checks the release signature before an asset is installed.
// Both companion files are fetched from the same release directory as the asset.
func VerifyDownload(assetURL, assetName, digest string) error {
	if len(PublicKeys) == 0 {
		warning, err := Verify(nil, nil, assetName, "", PublicKeys, RequireReleaseSignature)
		if warning != "" {
			fmt.Fprintln(os.Stderr, "warning:", warning)
		}
		return err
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
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
		if len(data) > 1<<20 {
			return nil, fmt.Errorf("%s too large", name)
		}
		return data, err
	}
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
	return err
}
