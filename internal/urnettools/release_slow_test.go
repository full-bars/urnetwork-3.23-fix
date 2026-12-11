package urnettools

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSmallReleasePageAndRetry(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if r.URL.Query().Get("per_page") != "10" {
					t.Errorf("per_page = %s, want 10", r.URL.Query().Get("per_page"))
				}
				if n == 1 || fail {
					w.WriteHeader(http.StatusOK)
					fmt.Fprint(w, "[")
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				fmt.Fprint(w, `[{"tag_name":"v1"}]`)
			}))
			defer server.Close()
			old := repoAPIBase
			repoAPIBase = server.URL
			defer func() { repoAPIBase = old }()
			releases, err := fetchReleasePage(&http.Client{Timeout: 50 * time.Millisecond}, 1)
			if calls.Load() != 2 {
				t.Errorf("requests = %d, want 2", calls.Load())
			}
			if fail {
				if err == nil || !strings.Contains(err.Error(), "decode releases page 1") || !strings.Contains(err.Error(), "retry") || !strings.Contains(err.Error(), "GITHUB_TOKEN") {
					t.Errorf("error = %v", err)
				}
			} else if err != nil || len(releases) != 1 {
				t.Errorf("releases = %v, error = %v", releases, err)
			}
		})
	}
}

func TestSmallFirstReleasePage(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("per_page") != "10" {
			t.Errorf("per_page = %s, want 10", r.URL.Query().Get("per_page"))
		}
		fmt.Fprint(w, `[{"tag_name":"v1","assets":[{"name":"urnetwork-provider-v1.tar.gz","digest":"sha256:abc"}]}]`)
	}))
	defer server.Close()
	old := repoAPIBase
	repoAPIBase = server.URL
	defer func() { repoAPIBase = old }()
	info, err := fetchLatestRelease()
	if err != nil || info.Tag != "v1" || calls.Load() != 1 {
		t.Errorf("info = %v, error = %v, calls = %d", info, err, calls.Load())
	}
}
