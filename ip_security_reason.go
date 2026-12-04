package connect

// Verdict reasons name the rule that decided a security policy result: the
// static CFAA layer, the privileged-port skip, a positive standard, the RTP
// probation, the plaintext/budget allowances, or the encrypted heuristic.
//
// Reasons are local diagnostics only: they feed the [security][dpi] log lines
// (ip_security_dpi_log.go), which carry ports and protocols and never an
// address, and nothing about them is sent off the device. Nothing on the wire
// changes.

type SecurityPolicyReason int

const (
	SecurityPolicyReasonUnknown SecurityPolicyReason = iota
	// same-network relationship bypass
	SecurityPolicyReasonNetwork
	// the destination is not public unicast
	SecurityPolicyReasonNotPublic
	// the CFAA ip reputation table matched
	SecurityPolicyReasonCfaaDropIp
	// the CFAA port policy dropped the destination port
	SecurityPolicyReasonCfaaDropPort
	// the CFAA layer allowed without inspection (ntp, ike, dns/udp, icmp, telegram calls)
	SecurityPolicyReasonCfaaAllow
	// a positive BitTorrent signature
	SecurityPolicyReasonBittorrent
	// the fully encrypted heuristic
	SecurityPolicyReasonDropEncrypted
	// the flow is still being inspected (allowed until decided)
	SecurityPolicyReasonInspecting
	// a privileged destination port allowed without stateful inspection
	SecurityPolicyReasonAllowPrivileged
	// a provider-scoped gaming endpoint
	SecurityPolicyReasonAllowGaming
	// web and communication standards
	SecurityPolicyReasonAllowTls
	SecurityPolicyReasonAllowDtls
	SecurityPolicyReasonAllowQuic
	SecurityPolicyReasonAllowStun
	SecurityPolicyReasonAllowTurn
	SecurityPolicyReasonAllowRtcp
	SecurityPolicyReasonAllowRtp
	// a plaintext http request line
	SecurityPolicyReasonAllowHttp
	// an unidentified plaintext protocol
	SecurityPolicyReasonAllowPlaintext
	// the inspection budget was exhausted without a decision
	SecurityPolicyReasonAllowBudget
	// payload inspection is disabled, or the transport is not tcp/udp
	SecurityPolicyReasonAllowUninspected
	// application standards (ip_security_appstandard.go)
	SecurityPolicyReasonAllowWireGuard
	SecurityPolicyReasonAllowOpenVpn
	SecurityPolicyReasonAllowRtmp
	SecurityPolicyReasonAllowLevin
	SecurityPolicyReasonAllowRakNet
	SecurityPolicyReasonAllowEthereumDiscv4
	SecurityPolicyReasonAllowEthereumRlpx
	// a provider-scoped messaging endpoint (ip_security_messaging.go)
	SecurityPolicyReasonAllowMessaging
	// the WhatsApp Noise transport, an application standard
	// (ip_security_appstandard.go)
	SecurityPolicyReasonAllowWhatsApp

	// provider-local destinations, and the unavailable local snapshot that
	// is retained for compatibility: the rule is open before the first read
	// since 2026-12-03, so nothing produces the second reason
	SecurityPolicyReasonProviderLocal
	SecurityPolicyReasonProviderLocalUnknown

	// one past the last reason
	securityPolicyReasonEnd
)

func (self SecurityPolicyReason) String() string {
	switch self {
	case SecurityPolicyReasonNetwork:
		return "network"
	case SecurityPolicyReasonNotPublic:
		return "not-public"
	case SecurityPolicyReasonProviderLocal:
		return "provider-local"
	case SecurityPolicyReasonProviderLocalUnknown:
		return "provider-local-unknown"
	case SecurityPolicyReasonCfaaDropIp:
		return "cfaa-drop-ip"
	case SecurityPolicyReasonCfaaDropPort:
		return "cfaa-drop-port"
	case SecurityPolicyReasonCfaaAllow:
		return "cfaa-allow"
	case SecurityPolicyReasonBittorrent:
		return "bittorrent"
	case SecurityPolicyReasonDropEncrypted:
		return "drop-encrypted"
	case SecurityPolicyReasonInspecting:
		return "inspecting"
	case SecurityPolicyReasonAllowPrivileged:
		return "allow-privileged"
	case SecurityPolicyReasonAllowGaming:
		return "allow-gaming"
	case SecurityPolicyReasonAllowTls:
		return "allow-web-standard:tls"
	case SecurityPolicyReasonAllowDtls:
		return "allow-web-standard:dtls"
	case SecurityPolicyReasonAllowQuic:
		return "allow-web-standard:quic"
	case SecurityPolicyReasonAllowStun:
		return "allow-web-standard:stun"
	case SecurityPolicyReasonAllowTurn:
		return "allow-web-standard:turn"
	case SecurityPolicyReasonAllowRtcp:
		return "allow-web-standard:rtcp"
	case SecurityPolicyReasonAllowRtp:
		return "allow-rtp"
	case SecurityPolicyReasonAllowHttp:
		return "allow-http"
	case SecurityPolicyReasonAllowPlaintext:
		return "allow-plaintext"
	case SecurityPolicyReasonAllowBudget:
		return "allow-budget"
	case SecurityPolicyReasonAllowUninspected:
		return "allow-uninspected"
	case SecurityPolicyReasonAllowWireGuard:
		return "allow-app-standard:wireguard"
	case SecurityPolicyReasonAllowOpenVpn:
		return "allow-app-standard:openvpn"
	case SecurityPolicyReasonAllowRtmp:
		return "allow-app-standard:rtmp"
	case SecurityPolicyReasonAllowLevin:
		return "allow-app-standard:levin"
	case SecurityPolicyReasonAllowRakNet:
		return "allow-app-standard:raknet"
	case SecurityPolicyReasonAllowEthereumDiscv4:
		return "allow-app-standard:ethereum-discv4"
	case SecurityPolicyReasonAllowEthereumRlpx:
		return "allow-app-standard:ethereum-rlpx"
	case SecurityPolicyReasonAllowMessaging:
		return "allow-messaging"
	case SecurityPolicyReasonAllowWhatsApp:
		return "allow-app-standard:whatsapp"
	default:
		return "unknown"
	}
}
