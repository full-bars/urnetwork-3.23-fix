package connect

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A client's flow is never refused by the carrier's v6 memory, and its failures
// do not mark the carrier.
func TestCarrierIpv6DoesNotApplyToClientDials(t *testing.T) {
	withCarrierClock(t)
	exit := newFakeSocksExit(t, true)
	a := exit.settings(1)
	client := context.WithValue(context.Background(), providerNatClientKey{}, true)
	dialClient := func() error {
		dial := a.NewDialContext(context.Background(), &net.Dialer{Timeout: 2 * time.Second})
		conn, err := dial(client, "tcp6", net.JoinHostPort(testV6Target.String(), "443"))
		closeConn(conn)
		return err
	}

	for i := 0; i < 2*carrierIpv6FailureThreshold; i++ {
		if err := dialClient(); err == nil {
			t.Fatal("want a real v6 failure")
		}
	}
	if len(CarrierIpv6Snapshot()) != 0 {
		t.Fatalf("client dials marked the carrier: %v", CarrierIpv6Snapshot())
	}

	for i := 0; i < carrierIpv6FailureThreshold; i++ {
		conn, _ := dialThrough(a, testV6Target)
		closeConn(conn)
	}
	if _, err := dialThrough(a, testV6Target); !errors.Is(err, errCarrierIpv6Suppressed) {
		t.Fatalf("own dials should still be suppressed, got %v", err)
	}
	seen := exit.v6Seen.Load()
	if err := dialClient(); errors.Is(err, errCarrierIpv6Suppressed) {
		t.Fatal("a client dial was refused")
	}
	if exit.v6Seen.Load() != seen+1 {
		t.Fatal("the client dial did not reach the proxy")
	}
}

func TestProviderNatDialMarksClientFlows(t *testing.T) {
	marked := false
	settings := &ConnectSettings{
		DialContextSettings: &DialContextSettings{
			DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
				marked = isProviderNatClientDial(ctx)
				return nil, errors.New("stop")
			},
		},
	}
	dialProviderNatDestination(&providerNatDialPolicy{}, settings, protocol.ProvideMode_Network,
		context.Background(), "tcp", "192.0.2.1:443")
	if !marked {
		t.Fatal("a nat dial is not marked as a client's")
	}
}
