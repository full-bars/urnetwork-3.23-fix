package extender

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A provider whose direct path to the platform is refused reads it through an
// extender of its directory, with TLS still ending at the platform. All sockets
// are loopback: the dial seam maps the extender's documentation address to the
// fixture and refuses everything else.
func TestExtenderDirectoryFallbackReachesPlatform(t *testing.T) {
	for _, directWorks := range []bool{false, true} {
		t.Run(fmt.Sprintf("direct_works=%t", directWorks), func(t *testing.T) {
			fixture := newExtenderFixtureWithSecrets(t, "127.0.0.1", []string{}, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			directory := connect.NewExtenderDirectory(ctx, connect.DefaultExtenderDirectorySettings())
			defer directory.Close()
			extenderIp := netip.MustParseAddr("192.0.2.10")
			// manual is the one unsigned address the directory offers
			directory.AddManual(extenderIp)

			settings := connect.DefaultClientStrategySettings()
			settings.ConnectSettings = *fixture.connectSettings()
			settings.DisableIpv6 = true
			settings.DialContextSettings = &connect.DialContextSettings{
				DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
					host, _, err := net.SplitHostPort(address)
					if err != nil {
						return nil, err
					}
					switch {
					case host == extenderIp.String():
						return (&net.Dialer{}).DialContext(ctx, network, fixture.authority(fixture.tcpPort))
					case host == "dest.example" && directWorks:
						return (&net.Dialer{}).DialContext(ctx, network, fixture.destination.addressesForHost(host)["tcp4"])
					default:
						return nil, errors.New("direct connection refused by the test")
					}
				},
				PacketConnFactory: func(context.Context) (net.PacketConn, error) {
					return nil, errors.New("no udp in this test")
				},
			}
			fallback := connect.NewExtenderFallback(func() *connect.ExtenderDirectory { return directory })
			fallback.SetEnabled(true)
			settings.SetExtenderFallback(fallback)

			strategy := connect.NewClientStrategy(ctx, settings)
			defer strategy.Close()

			body, err := connect.HttpGetWithStrategyRaw(ctx, strategy, "https://dest.example/hello", "")
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if !strings.Contains(string(body), "client_address") {
				t.Fatalf("get body %q", body)
			}
			// a post goes over the dialer that worked, not a new race
			for i := range 3 {
				if _, err := connect.HttpPostWithStrategyRaw(ctx, strategy, "https://dest.example/hello", []byte("{}"), ""); err != nil {
					t.Fatalf("post %d: %v", i, err)
				}
			}
			if forwarded := fixture.forwardDialCount.get(); (forwarded == 0) != directWorks {
				t.Fatalf("direct works=%t, extender forwarded %d connections", directWorks, forwarded)
			}
		})
	}
}

// A direct path that hangs, instead of refusing, must leave enough of the
// request for the extender. A get is raced, so it must not wait for a hung
// dial at all. A post is tried one dialer at a time, so there each dial is
// bounded by the connect timeout, a quarter of the request as in production.
func TestExtenderDirectoryFallbackWithABlackHoledDirectPath(t *testing.T) {
	for _, test := range []struct {
		method         string
		connectTimeout time.Duration
	}{
		{method: "GET", connectTimeout: 30 * time.Second},
		{method: "POST", connectTimeout: time.Second},
	} {
		t.Run(test.method, func(t *testing.T) {
			testBlackHoledDirectPath(t, test.method, test.connectTimeout)
		})
	}
}

func testBlackHoledDirectPath(t *testing.T, method string, connectTimeout time.Duration) {
	fixture := newExtenderFixtureWithSecrets(t, "127.0.0.1", []string{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	directory := connect.NewExtenderDirectory(ctx, connect.DefaultExtenderDirectorySettings())
	defer directory.Close()
	extenderIp := netip.MustParseAddr("192.0.2.10")
	directory.AddManual(extenderIp)

	settings := connect.DefaultClientStrategySettings()
	settings.ConnectSettings = *fixture.connectSettings()
	settings.DisableIpv6 = true
	settings.DialContextSettings = &connect.DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			if host == extenderIp.String() {
				return (&net.Dialer{}).DialContext(ctx, network, fixture.authority(fixture.tcpPort))
			}
			// bounded as the net dialer bounds a connect
			dialCtx, dialCancel := context.WithTimeout(ctx, connectTimeout)
			defer dialCancel()
			<-dialCtx.Done()
			return nil, dialCtx.Err()
		},
		PacketConnFactory: func(context.Context) (net.PacketConn, error) {
			return nil, errors.New("no udp in this test")
		},
	}
	fallback := connect.NewExtenderFallback(func() *connect.ExtenderDirectory { return directory })
	fallback.SetEnabled(true)
	settings.SetExtenderFallback(fallback)
	settings.ConnectTimeout = connectTimeout
	settings.TlsTimeout = connectTimeout
	settings.RequestTimeout = 4 * time.Second
	settings.ExtenderFallbackRequestTimeout = 0

	strategy := connect.NewClientStrategy(ctx, settings)
	defer strategy.Close()
	var err error
	if method == "GET" {
		_, err = connect.HttpGetWithStrategyRaw(ctx, strategy, "https://dest.example/hello", "")
	} else {
		_, err = connect.HttpPostWithStrategyRaw(ctx, strategy, "https://dest.example/hello", []byte("{}"), "")
	}
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
}
