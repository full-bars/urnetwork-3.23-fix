package connect

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type redirectTestTransport func(*http.Request) (*http.Response, error)

func (f redirectTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDohRedirectPolicy(t *testing.T) {
	tests := []struct {
		name, target string
		allowed      bool
	}{
		{"same host", "https://dns.example/next", true},
		{"same explicit default port", "https://dns.example:443/next", true},
		{"different host", "https://other.example/next?dns=secret", false},
		{"different port", "https://dns.example:444/next", false},
		{"downgrade", "http://dns.example/next", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := httpClientWithSettings(DefaultDohSettings())
			calls := 0
			client.Transport = redirectTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{tt.target}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
			})
			resp, err := client.Get("https://dns.example/query?dns=secret")
			if resp != nil {
				resp.Body.Close()
			}
			if tt.allowed && (err != nil || calls != 2) {
				t.Fatalf("allowed redirect: calls=%d err=%v", calls, err)
			}
			if !tt.allowed && (err == nil || calls != 1) {
				t.Fatalf("unsafe redirect: calls=%d err=%v", calls, err)
			}
		})
	}
	t.Run("redirect limit", func(t *testing.T) {
		client := httpClientWithSettings(DefaultDohSettings())
		client.Transport = redirectTestTransport(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{fmt.Sprintf("https://dns.example/%s", r.URL.Path)}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		})
		resp, err := client.Get("https://dns.example/query")
		if resp != nil {
			resp.Body.Close()
		}
		if err == nil {
			t.Fatal("redirect loop accepted")
		}
	})
}
