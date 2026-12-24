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
// A signed list must also name every file in mustList. It reports whether a
// signature was checked: false with a nil error is an unsigned release.
func VerifyDownload(assetURL, assetName, digest string, mustList ...string) (bool, error) {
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
		return false, fmt.Errorf("invalid release asset URL")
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
		var err error
		for attempt := 1; attempt <= fetchAttempts; attempt++ {
			if attempt > 1 {
				time.Sleep(time.Duration(attempt-1) * retryDelay)
			}
			data, retry, fetchErr := fetchCompanion(client, v.String(), name)
			if !retry {
				return data, fetchErr
			}
			err = fetchErr
		}
		return nil, err
	}
	return verifyFetched(assetName, digest, mustList, fetch)
}

// fetchAttempts bounds the requests for one companion file. retryDelay grows
// with each attempt, and is a variable so tests do not wait.
const fetchAttempts = 3

var retryDelay = 2 * time.Second

// fetchCompanion makes one request. An absent file is nil with no error. retry
// reports a failure that another request could change.
func fetchCompanion(client *http.Client, location, name string) (data []byte, retry bool, err error) {
	resp, err := client.Get(location)
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, false, nil
	case resp.StatusCode == http.StatusForbidden:
		return nil, false, fmt.Errorf("fetch %s: HTTP %s: the server refused the request; a mirror must answer 404 for a file it does not have", name, resp.Status)
	case resp.StatusCode != http.StatusOK:
		retry = resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return nil, retry, fmt.Errorf("fetch %s: HTTP %s", name, resp.Status)
	}
	data, err = readCompanion(resp.Body, name)
	// a body cut short is worth another request, an oversized one is not
	return data, err != nil && len(data) <= maxCompanionByteCount, err
}

func localAsset(location string) (string, bool) {
	if rest, ok := strings.CutPrefix(location, "file://"); ok {
		return rest, true
	}
	return location, !strings.Contains(location, "://") && filepath.IsAbs(location)
}

const maxCompanionByteCount = 1 << 20

func readCompanion(r io.Reader, name string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxCompanionByteCount+1))
	if len(data) > maxCompanionByteCount {
		return data, fmt.Errorf("%s too large", name)
	}
	return data, err
}

func verifyFetched(assetName, digest string, mustList []string, fetch func(string) ([]byte, error)) (bool, error) {
	sig, err := fetch("SHA256SUMS.sig")
	if err != nil {
		return false, fmt.Errorf("fetch release signature: %w", err)
	}
	var manifest []byte
	if sig != nil {
		manifest, err = fetch("SHA256SUMS")
		if err != nil {
			return false, fmt.Errorf("fetch release manifest: %w", err)
		}
		if manifest == nil {
			return false, fmt.Errorf("signed release manifest is missing")
		}
	}
	warning, err := Verify(manifest, sig, assetName, digest, PublicKeys, RequireReleaseSignature)
	if warning != "" {
		fmt.Fprintln(os.Stderr, "warning:", warning)
	}
	if err != nil || sig == nil {
		return false, err
	}
	for _, name := range mustList {
		if !bytes.Contains(append([]byte("\n"), manifest...), []byte("  "+name+"\n")) {
			return false, fmt.Errorf("signed release manifest is not for this release: %s is missing", name)
		}
	}
	return true, nil
}
