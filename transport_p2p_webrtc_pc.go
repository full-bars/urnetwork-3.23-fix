//go:build !js

package connect

import (
	"context"
	"net"

	"github.com/pion/datachannel"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
	"github.com/pion/webrtc/v4"
)

type p2pUdpSocketNet struct {
	transport.Net
	socketBufferByteCount int
}

func (n *p2pUdpSocketNet) ListenUDP(network string, loc *net.UDPAddr) (transport.UDPConn, error) {
	conn, err := n.Net.ListenUDP(network, loc)
	if err != nil {
		return nil, err
	}
	applyP2pUdpSocketBuffers(conn, n.socketBufferByteCount)
	return conn, nil
}

// ListenPacket sizes the buffers of Pion call sites that ask for the
// net.PacketConn shape, as p2pUdpBatchNet does.
func (n *p2pUdpSocketNet) ListenPacket(network string, address string) (net.PacketConn, error) {
	conn, err := n.Net.ListenPacket(network, address)
	if err != nil {
		return nil, err
	}
	applyP2pUdpSocketBuffers(conn, n.socketBufferByteCount)
	return conn, nil
}

// newP2pUdpSocketStack wraps a socket network as the settings ask: batched
// writes with sized buffers, sized buffers alone, or the network unchanged.
func newP2pUdpSocketStack(base transport.Net, settings *WebRtcSettings) transport.Net {
	byteCount := int(settings.UdpSocketBufferByteCount)
	if 0 < settings.DatagramFastPathWriteQueueSize && 0 < settings.DatagramFastPathWriteBatchSize {
		return newP2pUdpBatchNet(
			base,
			settings.DatagramFastPathWriteQueueSize,
			settings.DatagramFastPathWriteBatchSize,
			byteCount,
		)
	}
	if 0 < byteCount {
		return &p2pUdpSocketNet{Net: base, socketBufferByteCount: byteCount}
	}
	return base
}

// webRtcPeerConnectionOptions carries per-peer-connection behavior that is
// not part of the shared WebRtcSettings.
type webRtcPeerConnectionOptions struct {
	quietPionLogs bool
}

type webRtcPeerConnectionOption func(*webRtcPeerConnectionOptions)

// withQuietPionLogs suppresses pion logs below Error on this peer connection.
// The extender carrier serves arbitrary clients and pion's ice scope logs
// candidate addresses at debug/trace; those stay out of operator logs.
func withQuietPionLogs() webRtcPeerConnectionOption {
	return func(options *webRtcPeerConnectionOptions) {
		options.quietPionLogs = true
	}
}

// createWebRtcPeerConnection builds one peer connection and returns the cancel
// func for its per-generation ICE name resolver, which the caller must call
// before PeerConnection.Close (see ice_resolve_net.go and peerConn.Run).
//
// The ctx is the peer generation's context; Pion gathers ICE server hostnames
// through the returned resolver, so a lookup parked for this generation is
// canceled when the generation retires.
func createWebRtcPeerConnection(ctx context.Context, active bool, settings *WebRtcSettings, options ...webRtcPeerConnectionOption) (*webrtc.PeerConnection, context.CancelFunc, error) {
	peerOptions := webRtcPeerConnectionOptions{}
	for _, option := range options {
		option(&peerOptions)
	}
	s := webrtc.SettingEngine{}
	s.LoggerFactory = &pionLoggerFactory{log: loggerOrDefault(settings.Log), errorOnly: peerOptions.quietPionLogs}
	s.DetachDataChannels()
	s.SetSCTPMaxReceiveBufferSize( /*16 * 1024 * 1024*/ uint32(settings.ReceiveBufferSize))
	s.SetReceiveMTU( /*16384*/ uint(settings.ReceiveMtu))
	if 0 < settings.SctpCwndCAStep {
		s.SetSCTPCwndCAStep(settings.SctpCwndCAStep)
	}
	s.SetICETimeouts(
		settings.DisconnectedTimeout,
		settings.FailedTimeout,
		settings.KeepAliveTimeout,
	)
	if 0 < settings.StunGatherTimeout {
		s.SetSTUNGatherTimeout(settings.StunGatherTimeout)
	}

	// The socket network is the standard net that Pion would have created for
	// itself, behind the UDP wrapper the settings ask for, and then wrapped in
	// the per-generation cancellation-aware resolver. Socket operations still
	// delegate to the selected network; only the context-free Resolve* calls
	// are overridden.
	stdNet, err := stdnet.NewNet()
	if err != nil {
		return nil, nil, err
	}
	cancelIceResolve := context.CancelFunc(func() {})
	if settings.Network != nil {
		// an injected network owns candidate enumeration and socket routing
		s.SetNet(newP2pUdpSocketStack(settings.Network, settings))
	} else {
		var resolveNet transport.Net
		resolveNet, cancelIceResolve = newPeerConnectionResolveNet(
			ctx,
			newP2pUdpSocketStack(stdNet, settings),
			settings.iceResolverForTest,
			settings.StunGatherTimeout,
		)
		s.SetNet(resolveNet)
	}

	if 0 < settings.StunGatherTimeout {
		s.SetSTUNGatherTimeout(settings.StunGatherTimeout)
	}

	if !ipv6Available() {
		s.SetNetworkTypes([]webrtc.NetworkType{
			webrtc.NetworkTypeUDP4,
			webrtc.NetworkTypeTCP4,
		})
	}

	// Hermetic same-host mode (tests): gather only loopback candidates, so a
	// local connect costs a couple of pairs independent of the host's
	// interface population (see WebRtcSettings.UseLoopbackOnlyIceInterfaces).
	if settings.UseLoopbackOnlyIceInterfaces {
		s.SetIncludeLoopbackCandidate(true)
		s.SetInterfaceFilter(func(interfaceName string) bool {
			ifc, err := net.InterfaceByName(interfaceName)
			return err == nil && ifc.Flags&net.FlagLoopback != 0
		})
	}

	if settings.DtlsClientHelloMimicry {
		// Shape the DTLS ClientHello to a browser profile on whichever side
		// becomes the DTLS client (the SDP answerer); pion fires the hook only
		// on the client flight. One fingerprint per peer connection.
		if hook := dtlsClientHelloMimicryHook(settings.dtlsClientHelloRandForTest); hook != nil {
			s.SetDTLSClientHelloMessageHook(hook)
		}
	}

	api := webrtc.NewAPI(webrtc.WithSettingEngine(s))
	pc, err := api.NewPeerConnection(webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{
			webrtc.ICEServer{
				// per-session random subset of the pool (or the pinned override), drawn
				// once for this manager-scoped factory
				URLs: settings.selectIceServerUrls(),
			},
		},
	})
	if err != nil {
		cancelIceResolve()
		return nil, nil, err
	}
	return pc, cancelIceResolve, nil
}

func detachWithDeadline(dc *webrtc.DataChannel) (datachannel.ReadWriteCloserDeadliner, error) {
	return dc.DetachWithDeadline()
}

// webRtcSctpProgress returns the native association signals used by the lazy
// no-progress watchdog. BytesReceived counts all SCTP packets read from DTLS,
// including SACKs; BufferedAmount covers pending plus in-flight user data.
func webRtcSctpProgress(pc *webrtc.PeerConnection) (bufferedAmount int, bytesReceived uint64, ok bool) {
	if pc == nil {
		return
	}
	sctp := pc.SCTP()
	if sctp == nil {
		return
	}
	stats := sctp.Stats()
	return sctp.BufferedAmount(), stats.BytesReceived, true
}
