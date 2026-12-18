package cpuwindow

import "strings"

// RulesVersion identifies the classifier's fixed rule set.
const RulesVersion = 2

type Sample struct {
	Stack []string
	Nanos int64
}
type Class uint8

const (
	H3 Class = iota
	H1
	TLS
	ProxyDial
	Extender
	Contracts
	GC
	Idle
	Other
)

type rule struct {
	tier     int
	class    Class
	contains string
}

var rules = []rule{
	{1, GC, "runtime.gcBgMarkWorker"}, {1, GC, "runtime.gcBgMarkWorker.func"}, {1, GC, "runtime.gcAssistAlloc"}, {1, GC, "runtime.gcAssistAlloc1"},
	{1, GC, "runtime.gcDrain"}, {1, GC, "runtime.gcDrainMarkWorkerDedicated"}, {1, GC, "runtime.gcDrainMarkWorkerIdle"}, {1, GC, "runtime.gcDrainMarkWorkerFractional"},
	{1, GC, "runtime.bgscavenge"}, {1, GC, "runtime.(*scavengerState).run"}, {1, GC, "runtime.(*scavengerState).scavenge"}, {1, GC, "runtime.scavenge"},
	{2, TLS, "crypto/tls."},
	{2, TLS, "quic-go/internal/handshake.(*updatableAEAD).Seal"}, {2, TLS, "quic-go/internal/handshake.(*updatableAEAD).Open"},
	{2, TLS, "quic-go/internal/handshake.(*longHeaderSealer).Seal"}, {2, TLS, "quic-go/internal/handshake.(*longHeaderOpener).Open"},
	{2, TLS, "quic-go/internal/handshake.(*updatableAEAD).EncryptHeader"}, {2, TLS, "quic-go/internal/handshake.(*updatableAEAD).DecryptHeader"},
	{2, TLS, "quic-go/internal/handshake.(*longHeaderSealer).EncryptHeader"}, {2, TLS, "quic-go/internal/handshake.(*longHeaderOpener).DecryptHeader"},
	{3, ProxyDial, "ProxySettings).NewDialContext"}, {3, ProxyDial, "socks.(*Dialer).Dial"}, {3, ProxyDial, "socks.(*Dialer).connect"},
	{4, Extender, "extender.(*ExtenderServer).relay"}, {4, Extender, "extender.(*ExtenderServer).relayDatagram"}, {4, Contracts, "ContractManager)."},
	{5, H1, "PlatformTransport).runH1"}, {5, H3, "PlatformTransport).runH3"},
}

// Classify applies tier priority before stack order.
func Classify(stack []string) Class {
	for tier := 1; tier <= 5; tier++ {
		for i, frame := range stack {
			if tier == 2 && sharedCodec(frame) && codecCaller(stack[i+1:]) {
				return TLS
			}
			for _, r := range rules {
				if r.tier == tier && matchesRule(frame, r) {
					return r.class
				}
			}
		}
	}
	return Other
}

func matchesRule(frame string, r rule) bool {
	if r.tier == 1 {
		return frame == r.contains || strings.HasPrefix(frame, r.contains+".func")
	}
	if r.class == Extender {
		return strings.HasSuffix(frame, r.contains) || strings.Contains(frame, r.contains+".func")
	}
	return strings.Contains(frame, r.contains)
}

// Shared codecs count only when a transport or TLS caller owns the work.
func sharedCodec(frame string) bool {
	for _, prefix := range []string{"crypto/aes.", "crypto/cipher.", "crypto/internal/fips140/aes", "golang.org/x/crypto/chacha20", "golang.org/x/crypto/poly1305.", "compress/flate.", "compress/gzip.", "compress/zlib."} {
		if strings.HasPrefix(frame, prefix) {
			return true
		}
	}
	return false
}

func codecCaller(stack []string) bool {
	for _, frame := range stack {
		if strings.HasPrefix(frame, "crypto/tls.") || strings.Contains(frame, "PlatformTransport).runH1") || strings.Contains(frame, "PlatformTransport).runH3") || strings.Contains(frame, "quic-go/internal/handshake.") {
			return true
		}
	}
	return false
}
