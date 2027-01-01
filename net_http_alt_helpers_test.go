package connect

// Helpers of the upstream tests that came with the alt dialers, copied from
// test files this tree does not carry.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/qlog"
)

// Owns one ready cache entry and one unfinished foreign query. There is no
// network or global resolver change; cancellation must release only our waiter.
func newDohFirstAnswerCache(readyIpv6 bool) (*DohCache, netip.Addr) {
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.RequestTimeout = time.Hour
	settings.DnsResolverSettings = &DnsResolverSettings{}
	cache := NewDohCache(settings)
	readyType, heldType := "A", "AAAA"
	readyAddr := netip.MustParseAddr("192.0.2.91")
	if readyIpv6 {
		readyType, heldType = heldType, readyType
		readyAddr = netip.MustParseAddr("2001:db8::91")
	}
	cache.queryResultExpiration[NewDohKey(readyType, "first-answer.example")] = &DohResult{
		Time: time.Now(),
		AddrExpirations: map[netip.Addr]time.Time{
			readyAddr: time.Now().Add(time.Hour),
		},
	}
	cache.inflight[NewDohKey(heldType, "first-answer.example")] = &dohFlight{done: make(chan struct{})}
	return cache, readyAddr
}

// Upstream also zeroes a re-dial spread here, which this tree does not have.
func testingDefaultPlatformTransportSettings() *PlatformTransportSettings {
	settings := DefaultPlatformTransportSettings()
	return settings
}

func testingDefaultPlatformTransportSettingsWithMemoryTarget(memoryTargetByteCount ByteCount) *PlatformTransportSettings {
	settings := DefaultPlatformTransportSettingsWithMemoryTarget(memoryTargetByteCount)
	return settings
}

type memoryRaceSocket struct {
	net.PacketConn
	onClose func()
}

func (self *memoryRaceSocket) Close() error {
	err := self.PacketConn.Close()
	self.onClose()
	return err
}

var testingDirectRaceSchedule = quicDialRaceSchedule{stagger: 250 * time.Millisecond}

type flightBlackholePacketConn struct {
	net.PacketConn
	drop atomic.Bool
}

func (self *flightBlackholePacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if self.drop.Load() {
		return len(b), nil
	}
	return self.PacketConn.WriteTo(b, addr)
}

func assertFlightFinished(t *testing.T, flight *quicSendFlight, stream quic.StreamID, want bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := flight.waitFinished(ctx, stream)
	if want && err != nil || !want && !errors.Is(err, context.Canceled) {
		t.Fatalf("stream %d finished=%v: %v, ownership=%+v", stream, want, err, flight.snapshot())
	}
}

func flightSent(flight *quicSendFlight, packet int64, frames ...*qlog.StreamFrame) {
	event := qlog.PacketSent{Header: qlog.PacketHeader{PacketType: qlog.PacketType1RTT, PacketNumber: qlog.PacketNumber(packet)}}
	for _, frame := range frames {
		event.Frames = append(event.Frames, qlog.Frame{Frame: frame})
	}
	flight.sent(event)
}

// Provides a transport seam for exact request-attempt assertions.
type serialTestRoundTripper func(request *http.Request) (*http.Response, error)

func (self serialTestRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return self(request)
}

const testAltPlatformUrl = "wss://connect.space.example"

func newTestAltTransport(t *testing.T, settings *PlatformTransportSettings) *PlatformTransport {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	clientStrategy := NewClientStrategyWithDefaults(ctx)
	t.Cleanup(clientStrategy.Close)
	return &PlatformTransport{
		ctx:            ctx,
		log:            loggerOrDefault(nil),
		clientStrategy: clientStrategy,
		platformUrl:    testAltPlatformUrl,
		settings:       settings,
	}
}
