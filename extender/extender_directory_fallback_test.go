package extender

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"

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
			settings.SetExtenderDirectoryFallback(directory)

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
