package urnettools

import (
	"strings"
	"testing"
)

// diagCredentialCases is the same list in the tool and in the provider: the
// two scrubbers must agree.
var diagCredentialCases = []struct {
	name string
	in   string
	gone []string
	kept []string
}{
	{"camel case json key", `{"authToken":"synthetic-a9","kind":"keepme9"}`, []string{"synthetic-a9"}, []string{`"authToken":"REDACTED"`, "keepme9"}},
	{"prefixed json keys", `{"access_token": "synthetic-a9", "refreshToken":"synthetic-b9", "clientSecret":"synthetic-c9", "proxy_password":"synthetic-d9"}`, []string{"synthetic-a9", "synthetic-b9", "synthetic-c9", "synthetic-d9"}, []string{"refreshToken"}},
	{"json value with an escaped quote", `{"token":"synthetic-a9\"synthetic-b9","kind":"keepme9"}`, []string{"synthetic-a9", "synthetic-b9"}, []string{"keepme9"}},
	{"json value cut off", `{"authToken":"synthetic-a9 synthetic-b9`, []string{"synthetic-a9", "synthetic-b9"}, []string{"authToken"}},
	{"escaped json", `body "{\"authToken\":\"synthetic-a9\",\"kind\":\"keepme9\"}"`, []string{"synthetic-a9"}, []string{"authToken", "keepme9"}},
	{"assigned value cut off", `token="synthetic-a9 synthetic-b9`, []string{"synthetic-a9", "synthetic-b9"}, []string{"token="}},
	{"basic header", `Authorization: Basic Zm9vOmJhcg== sent`, []string{"Zm9vOmJhcg"}, []string{"Authorization: Basic REDACTED", "sent"}},
	{"proxy basic header", `Proxy-Authorization: basic Zm9vOmJhcg==`, []string{"Zm9vOmJhcg"}, []string{"Proxy-Authorization:"}},
	{"basic header in json", `{"Authorization":"Basic Zm9vOmJhcg==","kind":"keepme9"}`, []string{"Zm9vOmJhcg"}, []string{"Authorization", "keepme9"}},
	{"basic header in a json list", `{"Authorization":["Basic Zm9vOmJhcg=="],"kind":["keepme9"]}`, []string{"Zm9vOmJhcg"}, []string{"Authorization", "keepme9"}},
	{"basic header in a printed map", `map[Authorization:[Basic Zm9vOmJhcg==] Kind:[keepme9]]`, []string{"Zm9vOmJhcg"}, []string{"Authorization", "keepme9"}},
	{"header without a scheme", `Authorization: synthetic-a9`, []string{"synthetic-a9"}, []string{"Authorization:"}},
	{"digest header", `Authorization: Digest username="synthetic-a9", response="synthetic-b9"`, []string{"synthetic-a9", "synthetic-b9"}, []string{"Authorization:"}},
	{"basic without the header name", `sent Basic Zm9vOmJhcg== upstream`, []string{"Zm9vOmJhcg"}, []string{"sent Basic REDACTED upstream"}},
	{"basic without padding", `sent Basic Zm9vOmJhcg upstream`, []string{"Zm9vOmJhcg"}, []string{"upstream"}},
	{"bearer header", `Authorization: Bearer synthetic-a9`, []string{"synthetic-a9"}, []string{"Bearer REDACTED"}},
	{"basic as a word", `basic settings loaded, Basic configuration done`, nil, []string{"basic settings loaded, Basic configuration done"}},
	{"proxy addresses in json", `{"proxy":"198.51.100.7:1080","url":"socks5://proxy.example.com:3128"}`, nil, []string{`{"proxy":"198.51.100.7:1080","url":"socks5://proxy.example.com:3128"}`}},
	{"empty and null values", `{"kind":"keepme9","token":null}`, nil, []string{`{"kind":"keepme9","token":null}`}},
}

func TestDiagScrubCredentials(t *testing.T) {
	for _, tc := range diagCredentialCases {
		out := diagScrubText(tc.in)
		for _, g := range tc.gone {
			if strings.Contains(out, g) {
				t.Errorf("%s: scrubbed text still has %q:\n%s", tc.name, g, out)
			}
		}
		for _, k := range tc.kept {
			if !strings.Contains(out, k) {
				t.Errorf("%s: scrubbed text lost %q:\n%s", tc.name, k, out)
			}
		}
	}
}
