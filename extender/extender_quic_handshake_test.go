// The bounds on quic handshakes that are not complete (EXTENDER.md A9): a
// client is counted as a connection only once its handshake is, and until then
// its address can be forged.

package extender

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/urnetwork/connect"
)

// The socket of a client with a forged address: its first packet is sent, and
// it neither hears an answer nor sends anything else.
type silentPacketConn struct {
	net.PacketConn
	sent atomic.Bool
}

func (self *silentPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if self.sent.Swap(true) {
		return len(b), nil
	}
	return self.PacketConn.WriteTo(b, addr)
}

func (self *silentPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		if _, _, err := self.PacketConn.ReadFrom(b); err != nil {
			return 0, nil, err
		}
	}
}

// Clients that never answer cost the extender state and a certificate each only
// up to the bound. Past it a client must first show it receives at its address,
// which a real one does on both udp carriers and a forged one cannot.
func TestExtenderAsksForAnAddressProofWhenHandshakesPileUp(t *testing.T) {
	const silentPrefix = "silent"
	const retryCount = extenderQuicHandshakeRetryCount
	const silentCount = retryCount + 40
	silentCertificates := make(chan string, silentCount)
	fixture := newExtenderFixture(t, "127.0.0.1", func(settings *ExtenderSettings) {
		settings.CertificateHandler = func(serverName string) {
			if strings.HasPrefix(serverName, silentPrefix) {
				silentCertificates <- serverName
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	certificateCount := 0
	for i := range silentCount {
		packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer packetConn.Close()
		remoteAddr, err := net.ResolveUDPAddr("udp", fixture.authority(fixture.quicPort))
		if err != nil {
			t.Fatal(err)
		}
		go quic.Dial(ctx, &silentPacketConn{PacketConn: packetConn}, remoteAddr, &tls.Config{
			ServerName:         fmt.Sprintf("%s%d.example", silentPrefix, i),
			InsecureSkipVerify: true,
			NextProtos:         []string{http3.NextProtoH3},
			// a hello of one packet, the only one that is sent
			CurvePreferences: []tls.CurveID{tls.X25519},
		}, &quic.Config{})
		wait := 5 * time.Second
		if retryCount <= i {
			wait = 5 * time.Millisecond
		}
		select {
		case <-silentCertificates:
			certificateCount += 1
		case <-time.After(wait):
			if i < retryCount {
				t.Fatalf("silent client %d was given no certificate", i)
			}
		}
	}

	// a real client is served by both udp carriers in the middle of it
	for _, carrier := range []string{connect.ExtenderCarrierQuic, connect.ExtenderCarrierDns} {
		dialCtx, dialCancel := context.WithTimeout(ctx, 10*time.Second)
		conn, _, err := connect.DialExtender(
			dialCtx,
			fixture.connectSettings(),
			fixture.extenderConfig(carrier),
			&connect.ExtenderDial{Service: connect.ExtenderServiceProbe},
		)
		dialCancel()
		if err != nil {
			t.Fatalf("a real client on %s was refused: %v", carrier, err)
		}
		conn.Close()
	}

	certificateCount += len(silentCertificates)
	if certificateCount != retryCount {
		t.Fatalf("certificates for silent clients = %d, expected no more than %d", certificateCount, retryCount)
	}

	// a handshake that went silent is released when quic gives up on it
	waitForExtender(t, "the release of the silent handshakes", func() bool {
		handshakes := fixture.server.quicHandshakes
		handshakes.stateLock.Lock()
		defer handshakes.stateLock.Unlock()
		return handshakes.count == 0 && len(handshakes.sourceCounts) == 0
	})
}

// A proven address is held to the bounds of a connection, a claimed one is never
// counted against its source, and each handshake is released once.
func TestExtenderQuicHandshakeBounds(t *testing.T) {
	settings := DefaultExtenderSettings()
	settings.MaxConnectionCount = 6
	settings.MaxConnectionCountPerSource = 2
	handshakes := newExtenderQuicHandshakes(settings)
	source := &net.UDPAddr{IP: net.ParseIP("192.0.2.5"), Port: 1}
	other := &net.UDPAddr{IP: net.ParseIP("192.0.2.6"), Port: 1}
	releases := []func(){}
	begin := func(remoteAddr net.Addr, proven bool, expected bool) {
		t.Helper()
		release, ok := handshakes.begin(remoteAddr, proven)
		if ok != expected {
			t.Fatalf("handshake of %v admitted = %t, expected %t", remoteAddr, ok, expected)
		}
		if ok {
			releases = append(releases, release)
		}
	}

	// packets that claim the address of a source do not spend its budget
	for range 3 {
		if handshakes.needsAddressProof(source) {
			t.Fatal("asked for an address proof below the bound")
		}
		begin(source, false, true)
	}
	if !handshakes.needsAddressProof(source) {
		t.Fatal("no address proof was asked for at half of the total")
	}
	begin(source, true, true)
	begin(source, true, true)
	begin(source, true, false)
	begin(other, true, true)
	// the total
	begin(other, true, false)

	for _, release := range releases {
		release()
		release()
	}
	if handshakes.count != 0 || len(handshakes.sourceCounts) != 0 {
		t.Fatalf("after release: %d handshakes, %d sources, expected none", handshakes.count, len(handshakes.sourceCounts))
	}
}
