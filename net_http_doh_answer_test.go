package connect

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Answers each DoH host with its own A records, in memory.
func dohAnswerClient(answers map[string][]string) *http.Client {
	return &http.Client{Transport: dohRoundTripper(func(r *http.Request) (*http.Response, error) {
		response := &DohResponse{}
		for _, data := range answers[r.URL.Host] {
			response.Answer = append(response.Answer, DohAnswer{Type: 1, TTL: 60, Data: data})
		}
		body, err := json.Marshal(response)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}
}

func dohAnswerAddrs(settings *DohSettings, answers map[string][]string, servers []string, name string) []string {
	dohServers := []DohServer{}
	for _, host := range servers {
		dohServers = append(dohServers, DohServer{Url: "https://" + host + "/dns-query", Format: DohFormatJson})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result := dohQueryWithClientResult(ctx, dohAnswerClient(answers), nil, dohServers, 0, "A", settings, name)
	addrs := []string{}
	for addr := range result.AddrTtls {
		addrs = append(addrs, addr.String())
	}
	slices.Sort(addrs)
	return addrs
}

func TestDohPlatformNameRejectsImpossibleAnswers(t *testing.T) {
	impossible := []string{
		"0.0.0.0", "::",
		"127.0.0.1", "::1",
		"10.0.0.1", "172.16.0.1", "192.168.1.1", "fd00::1",
		"169.254.1.1", "fe80::1",
		"224.0.0.1", "ff02::1",
		"::ffff:10.0.0.1", "::ffff:127.0.0.1",
	}
	for _, name := range []string{"api.bringyour.com", "extender.ur.network", "API.BringYour.com.", "bringyour.com"} {
		for _, bad := range impossible {
			synctest.Test(t, func(t *testing.T) {
				answers := map[string][]string{"liar.test": {bad}, "honest.test": {"192.0.2.1"}}
				got := dohAnswerAddrs(DefaultDohSettings(), answers, []string{"liar.test", "honest.test"}, name)
				if !slices.Equal(got, []string{"192.0.2.1"}) {
					t.Errorf("%s answered %s: got %v, want the other server's answer", name, bad, got)
				}
			})
		}
	}
}

func TestDohPlatformNameKeepsUsableAnswers(t *testing.T) {
	// NAT64 (64:ff9b::/96) and the IPv4 fake-ip range (198.18.0.0/15) are kept
	for _, good := range []string{"192.0.2.1", "64:ff9b::c000:201", "198.18.0.1", "100.64.0.1", "2001:db8::1"} {
		synctest.Test(t, func(t *testing.T) {
			answers := map[string][]string{"one.test": {good, "10.0.0.1"}}
			got := dohAnswerAddrs(DefaultDohSettings(), answers, []string{"one.test"}, "api.bringyour.com")
			want := netip.MustParseAddr(good).String()
			if !slices.Equal(got, []string{want}) {
				t.Errorf("got %v, want %s alone", got, want)
			}
		})
	}
}

// Other names keep private answers: a self-hosted deployment, a proxy on the
// local network, and every name carried for others.
func TestDohOtherNamesKeepPrivateAnswers(t *testing.T) {
	for _, test := range []struct {
		name     string
		settings *DohSettings
	}{
		{"api.self.hosted.example", DefaultDohSettings()},
		{"notbringyour.com", DefaultDohSettings()},
		{"bringyour.com.example", DefaultDohSettings()},
		{"api.bringyour.com", CarriedDohSettings()},
	} {
		synctest.Test(t, func(t *testing.T) {
			answers := map[string][]string{"one.test": {"10.0.0.1"}}
			got := dohAnswerAddrs(test.settings, answers, []string{"one.test"}, test.name)
			if !slices.Equal(got, []string{"10.0.0.1"}) {
				t.Errorf("%s: got %v, want the private answer", test.name, got)
			}
		})
	}
}

// Servers that only answer impossible addresses count as not responding: the
// backups are asked, and nothing is remembered as "no such name".
func TestDohLyingDefaultsReachTheBackups(t *testing.T) {
	for _, backups := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			defer SetDohBackupEnabled(SetDohBackupEnabled(backups))
			settings := DefaultDohSettings()
			settings.Log = NewNoopLogger()
			settings.IpVersion = 4
			settings.DnsResolverSettings = &DnsResolverSettings{
				EnableRemoteDoh:      true,
				RemoteDohServersIpv4: []DohServer{{Url: "https://liar.test/dns-query", Format: DohFormatJson}},
				BackupDohServersIpv4: []DohServer{{Url: "https://backup.test/dns-query", Format: DohFormatJson}},
			}
			cache := NewDohCache(settings)
			defer cache.Close()
			cache.httpClient = dohAnswerClient(map[string][]string{"liar.test": {"0.0.0.0"}, "backup.test": {"192.0.2.1"}})
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			addrs, authoritative := cache.QueryResult(ctx, "A", "api.bringyour.com")
			if backups && (len(addrs) != 1 || addrs[0] != netip.MustParseAddr("192.0.2.1")) {
				t.Errorf("got %v, want the backup's answer", addrs)
			}
			if !backups && (len(addrs) != 0 || authoritative) {
				t.Errorf("backups off: got %v authoritative=%t, want a failed lookup", addrs, authoritative)
			}
		})
	}
}
