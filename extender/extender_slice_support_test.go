package extender

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	quic "github.com/quic-go/quic-go"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
)

// testProbeCarriers is the carriers the tcp-only slice of the port can dial
// from the tests. The client carrier layer (connect.DialExtender) is a later
// slice of the fork, so the quic and dns entries return with it; the probe
// tests that need a client carrier are skipped until then.
var testProbeCarriers = []string{connect.ExtenderCarrierTcp}

// nextNLayerError waits for the next attributed error of one stage, skipping
// the others. It is defined by the nlayer test in the pin; the admission test
// (which is a core test) uses it, so the core slice carries it until the
// nlayer slice moves it beside its own tests.
func nextNLayerError(fixture *extenderFixture, stage string) (error, bool) {
	deadline := time.After(10 * time.Second)
	for {
		select {
		case err := <-fixture.errors:
			if strings.HasPrefix(err.Error(), stage+":") {
				return err, true
			}
		case <-deadline:
			return nil, false
		}
	}
}

var _ = fmt.Sprintf

// testProbeConfig is the client config of one probe on a fixture carrier. It
// is defined by the probe latency test in the pin; the fixture ports test
// (a core test) uses it, so the core slice carries it until the probe client
// slice moves it beside its own tests.
func testProbeConfig(fixture *extenderFixture, carrier string, publicKey []byte) *connect.ExtenderConfig {
	return &connect.ExtenderConfig{
		Profile:   fixture.profile(carrier),
		Ip:        fixture.ip,
		PublicKey: publicKey,
	}
}

// The operator's carrier probe as a dial with a fresh challenge. The probe library
// itself is not ported yet.
func testDialProbeCarrier(
	ctx context.Context,
	connectSettings *connect.ConnectSettings,
	ip netip.Addr,
	connectMode connect.ExtenderConnectMode,
	port int,
	dnsTld string,
	serverName string,
	publicKey []byte,
	destinationHost string,
	destinationPort int,
) (*protocol.ExtenderResponse, error) {
	challenge, err := connect.NewExtenderChallenge()
	if err != nil {
		return nil, err
	}
	conn, response, err := connect.DialExtender(
		ctx,
		connectSettings,
		&connect.ExtenderConfig{
			Profile: connect.ExtenderProfile{
				ConnectMode: connectMode,
				ServerName:  serverName,
				Port:        port,
				DnsTld:      dnsTld,
			},
			Ip:        ip,
			PublicKey: publicKey,
		},
		&connect.ExtenderDial{
			DestinationHost: destinationHost,
			DestinationPort: destinationPort,
			Challenge:       challenge,
			Service:         connect.ExtenderServiceForward,
		},
	)
	if conn != nil {
		conn.Close()
	}
	return response, err
}

func drainFixtureErrors(fixture *extenderFixture) []error {
	errs := []error{}
	for {
		select {
		case err := <-fixture.errors:
			errs = append(errs, err)
		default:
			return errs
		}
	}
}

// The errors of a peer that ended its connection the ordinary way.
func extenderIosMemoryExpectedPeerErrors() []error {
	return []error{
		context.Canceled, net.ErrClosed, io.EOF, http.ErrServerClosed, quic.ErrServerClosed,
		syscall.ECONNRESET,
		&quic.ApplicationError{ErrorCode: 0},
		errors.Join(io.EOF, net.ErrClosed),
	}
}

// The connect mode of one carrier name, as a probe is asked for it.
func testProbeConnectMode(carrier string) connect.ExtenderConnectMode {
	switch carrier {
	case connect.ExtenderCarrierQuic:
		return connect.ExtenderConnectModeQuic
	case connect.ExtenderCarrierDns:
		return connect.ExtenderConnectModeDns
	default:
		return connect.ExtenderConnectModeTcpTls
	}
}

// The carrier port and encoding tld of one carrier on a fixture.
func testProbeEndpoint(fixture *extenderFixture, carrier string) (int, string) {
	switch carrier {
	case connect.ExtenderCarrierQuic:
		return fixture.quicPort, ""
	case connect.ExtenderCarrierDns:
		return fixture.dnsPort, testDnsTld
	default:
		return fixture.tcpPort, ""
	}
}

// Inspect each typed cause before following unwraps: QUIC protocol failures
// and timeouts also unwrap to net.ErrClosed. A mixed error is expected only
// when every joined cause is an expected closure; wrapping never masks one.
func extenderIosMemoryExpectedPeerClosure(err error) bool {
	switch current := err.(type) {
	case *quic.ApplicationError:
		return current.ErrorCode == 0
	case *quic.TransportError, *quic.IdleTimeoutError, *quic.HandshakeTimeoutError,
		*quic.VersionNegotiationError, *quic.StatelessResetError, *quic.StreamError:
		return false
	case *websocket.CloseError:
		return current.Code == websocket.CloseNormalClosure || current.Code == websocket.CloseGoingAway
	case interface{ Unwrap() []error }:
		// quic-go transport close unwraps to net.ErrClosed plus an
		// optional cause. Nil is absent, not a second failure; retain
		// every nonnil unexpected cause, and reject empty/nil-only sets.
		hasCause := false
		for _, cause := range current.Unwrap() {
			if cause == nil {
				continue
			}
			hasCause = true
			if !extenderIosMemoryExpectedPeerClosure(cause) {
				return false
			}
		}
		return hasCause
	}
	if cause := errors.Unwrap(err); cause != nil {
		return extenderIosMemoryExpectedPeerClosure(cause)
	}
	// a socket closed with bytes it has not read resets its peer, which is how the
	// extender's relay can end its forward connection during a teardown
	return errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, http.ErrServerClosed) || errors.Is(err, quic.ErrServerClosed)
}

// Keep protocol, framing, deadline and handler failures visible even when
// they wrap net.ErrClosed or share a joined error with an expected closure.
func extenderIosMemoryUnexpectedPeerErrors() []struct {
	name string
	err  error
} {
	failure := errors.New("synthetic peer handler failure")
	return []struct {
		name string
		err  error
	}{
		{name: "handler", err: failure},
		{name: "truncated-frame", err: io.ErrUnexpectedEOF},
		{name: "short-write", err: io.ErrShortWrite},
		{name: "deadline", err: context.DeadlineExceeded},
		{name: "application-nonzero", err: &quic.ApplicationError{ErrorCode: 7}},
		{name: "transport-protocol", err: &quic.TransportError{ErrorCode: quic.ProtocolViolation}},
		{name: "idle-timeout", err: &quic.IdleTimeoutError{}},
		{name: "handshake-timeout", err: &quic.HandshakeTimeoutError{}},
		{name: "version-negotiation", err: &quic.VersionNegotiationError{}},
		{name: "stateless-reset", err: &quic.StatelessResetError{}},
		{name: "stream-protocol", err: &quic.StreamError{ErrorCode: 7}},
		{name: "mixed-eof-failure", err: errors.Join(io.EOF, failure)},
		{name: "mixed-zero-application-failure", err: errors.Join(&quic.ApplicationError{ErrorCode: 0}, failure)},
		{name: "closure-text-is-not-identity", err: errors.New(net.ErrClosed.Error())},
		{name: "websocket-protocol", err: &websocket.CloseError{Code: websocket.CloseProtocolError}},
		{name: "websocket-abnormal", err: &websocket.CloseError{Code: websocket.CloseAbnormalClosure}},
	}
}
