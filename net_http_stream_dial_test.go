package connect

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

// A non-replayable reader the stream request cannot rewind.
type testNonReplayableStreamBody struct {
	io.Reader
}

// The streaming POST must use the caller's strategy route, so a SOCKS proxy
// carries the body and the token rather than a direct dial from the host.
func TestHttpPostStreamWithStrategyUsesTheProxy(t *testing.T) {
	socks := newTestPlainSocks(t)
	var hits atomic.Int64
	var direct atomic.Int64
	var gotBody atomic.Value
	var gotAuth atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stream" {
			w.Write([]byte("{}"))
			return
		}
		hits.Add(1)
		if !socks.opened(r.RemoteAddr) {
			direct.Add(1)
		}
		body, _ := io.ReadAll(r.Body)
		gotBody.Store(string(body))
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Write([]byte("{}"))
	}))
	t.Cleanup(server.Close)
	settings := testPlainDialSettings(socks, server)
	strategy := NewClientStrategy(t.Context(), settings)
	t.Cleanup(strategy.Close)

	file, err := os.CreateTemp(t.TempDir(), "stream")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("file-body"); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	for _, item := range []struct {
		name string
		body io.Reader
		want string
	}{
		{name: "strings reader", body: strings.NewReader("string-body"), want: "string-body"},
		{name: "file", body: file, want: "file-body"},
		{name: "non replayable", body: testNonReplayableStreamBody{strings.NewReader("stream-body")}, want: "stream-body"},
	} {
		t.Run(item.name, func(t *testing.T) {
			hits.Store(0)
			direct.Store(0)
			if item.name == "file" {
				if _, err := file.Seek(0, io.SeekStart); err != nil {
					t.Fatal(err)
				}
			}
			body, err := HttpPostStreamWithStrategyRaw(t.Context(), strategy, server.URL+"/stream", item.body, "test")
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != "{}" {
				t.Fatalf("body = %q", body)
			}
			if hits.Load() != 1 || direct.Load() != 0 {
				t.Fatalf("hits = %d, direct = %d", hits.Load(), direct.Load())
			}
			if got := gotBody.Load(); got != item.want {
				t.Fatalf("server body = %v, want %q", got, item.want)
			}
			if got := gotAuth.Load(); got != "Bearer test" {
				t.Fatalf("Authorization = %v", got)
			}
		})
	}
}
