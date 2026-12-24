package urnettools

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The provider's release check reads the same feed update installs from, and
// gets the release's publication time from it.
func TestLatestStableReleaseReadsTagAndPublicationTime(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"tag_name":"v3.23.0-fix.9.9","published_at":"2026-12-10T08:30:00Z","assets":[{"name":"urnetwork-provider-v3.23.0-fix.9.9.tar.gz","digest":"sha256:abc"}]}]`)
	}))
	defer server.Close()
	oldAPI := repoAPIBase
	repoAPIBase = server.URL
	latestReleaseMu.Lock()
	oldInfo, oldTime := cachedLatest, cachedLatestTime
	cachedLatest = nil
	latestReleaseMu.Unlock()
	t.Cleanup(func() {
		repoAPIBase = oldAPI
		latestReleaseMu.Lock()
		cachedLatest, cachedLatestTime = oldInfo, oldTime
		latestReleaseMu.Unlock()
	})

	got, err := LatestStableRelease()
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 10, 8, 30, 0, 0, time.UTC)
	if got.Tag != "v3.23.0-fix.9.9" || !got.PublishedAt.Equal(want) {
		t.Fatalf("got %+v", got)
	}
}

func TestCompareReleaseTags(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"v3.23.0-fix.35.6", "v3.23.0-fix.35.5", 1},
		{"v3.23.0-fix.35.5", "3.23.0-fix.35.6", -1},
		{"v3.23.0-fix.35.6", "3.23.0-fix.35.6", 0},
		{"v3.23.0-fix.36.0", "v3.23.0-fix.35.9", 1},
	} {
		if got := CompareReleaseTags(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareReleaseTags(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
