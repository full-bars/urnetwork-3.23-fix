// The provider's return path waits on the owner's share limiter before it
// hands a return to Transfer, on the flow's own reader, and a wait the
// client's close ends sends nothing.
package connect

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A provider with a 1,000,000 bytes/s limiter whose bucket is already spent,
// and one full-size TCP return from a destination it serves for another
// client. The packet is pooled by the production builder; the return path
// owns its release.
func newProviderShareLimitReceiveFixture(t *testing.T) (
	*providerShareLimiterTestClock,
	*RemoteUserNatProvider,
	TransferPath,
	*IpPath,
	[]byte,
) {
	t.Helper()
	clock := newProviderShareLimiterTestClock(t)
	limiter := newProviderShareLimiterForTest(clock, 1000*1000)
	if !limiter.Wait(context.Background(), 200*1000) {
		t.Fatal("limiter refused its own burst")
	}
	ctx, cancel := context.WithCancel(context.Background())
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), DefaultClientSettings())
	nat := NewLocalUserNat(ctx, "share limit receive", nil, DefaultLocalUserNatSettings())
	settings := DefaultRemoteUserNatProviderSettings()
	settings.ShareLimiter = limiter
	// not registered with the process-wide dead-client sweeper: a synctest
	// test constructs this provider inside its bubble, and the sweeper's
	// durable ticker would outlive the bubble
	provider := newRemoteUserNatProvider(client, nat, nil, settings)
	t.Cleanup(func() {
		provider.Close()
		nat.Close()
		client.Cancel()
		cancel()
	})
	state := ConnectionState{
		ipVersion:       4,
		sourceIp:        net.IPv4(203, 0, 113, 7).To4(),
		destinationIp:   net.IPv4(10, 0, 0, 9).To4(),
		sourcePort:      8080,
		destinationPort: 42001,
		sendSeq:         1,
		receiveSeq:      17,
		windowSize:      65535,
	}
	packet := state.tcpPacket(make([]byte, DefaultMtu-Ipv4HeaderSizeWithoutExtensions-TcpHeaderSizeWithoutExtensions), 17)
	ipPath, err := ParseIpPath(packet)
	if err != nil {
		t.Fatalf("parse provider return packet: %v", err)
	}
	return clock, provider, SourceId(NewId()), ipPath, packet
}

// Until the limiter's timer fires the return has reached nothing; once it
// fires the return completes.
func TestRemoteUserNatProviderReceiveWaitsOnTheShareLimiter(t *testing.T) {
	clock, provider, source, ipPath, packet := newProviderShareLimitReceiveFixture(t)
	done := make(chan struct{})
	go func() {
		provider.Receive(source, protocol.ProvideMode_Public, ipPath, packet)
		close(done)
	}()
	requireProviderShareLimiterWait(t, clock, time.Duration(len(packet))*time.Microsecond)
	select {
	case <-done:
		t.Fatal("the return completed before the limiter's timer")
	default:
	}
	clock.fire <- clock.nowTime
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the return never completed after the limiter's timer")
	}
}

// A client that closes while its return waits on the limiter ends the wait,
// so the return gives up instead of holding the flow's reader.
func TestRemoteUserNatProviderReceiveShareLimitWaitEndedByClose(t *testing.T) {
	clock, provider, source, ipPath, packet := newProviderShareLimitReceiveFixture(t)
	done := make(chan struct{})
	go func() {
		provider.Receive(source, protocol.ProvideMode_Public, ipPath, packet)
		close(done)
	}()
	requireProviderShareLimiterWait(t, clock, time.Duration(len(packet))*time.Microsecond)
	provider.client.Cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the return stayed in the limiter after the client closed")
	}
}
