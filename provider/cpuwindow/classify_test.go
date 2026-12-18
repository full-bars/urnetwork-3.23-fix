package cpuwindow

import "testing"

func TestClassify(t *testing.T) {
	tests := []struct {
		stack []string
		want  Class
	}{
		{nil, Other}, {[]string{"runtime.schedule"}, Other}, {[]string{"crypto/aes.encryptBlock"}, Other},
		{[]string{"crypto/tls.(*Conn).Write", "runtime.gcAssistAlloc"}, GC},
		{[]string{"x.PlatformTransport).runH3", "x.PlatformTransport).runH1"}, H3},
		{[]string{"x.PlatformTransport).runH3", "crypto/tls.(*Conn).Write"}, TLS},
	}
	for _, tt := range tests {
		if got := Classify(tt.stack); got != tt.want {
			t.Errorf("Classify(%v) = %v, want %v", tt.stack, got, tt.want)
		}
	}
}

func TestClassifyCodecs(t *testing.T) {
	tests := []struct {
		stack []string
		want  Class
	}{
		{[]string{"crypto/aes.encryptBlock", "github.com/urnetwork/connect.(*PlatformTransport).runH3"}, TLS},
		{[]string{"compress/flate.(*compressor).deflate", "github.com/urnetwork/connect.(*PlatformTransport).runH1"}, TLS},
		{[]string{"golang.org/x/crypto/chacha20.(*Cipher).XORKeyStream", "crypto/tls.(*Conn).Write"}, TLS},
		{[]string{"compress/flate.(*compressor).deflate", "net/http.(*Transport).RoundTrip"}, Other},
		{[]string{"crypto/aes.encryptBlock", "net/http.(*Transport).RoundTrip"}, Other},
		{[]string{"github.com/urnetwork/quic-go/internal/handshake.(*updatableAEAD).Seal"}, TLS},
		{[]string{"github.com/urnetwork/quic-go/internal/handshake.(*longHeaderOpener).Open"}, TLS},
		{[]string{"github.com/urnetwork/quic-go/internal/handshake.(*cryptoSetup).Close"}, Other},
	}
	for _, tt := range tests {
		if got := Classify(tt.stack); got != tt.want {
			t.Errorf("Classify(%v) = %v, want %v", tt.stack, got, tt.want)
		}
	}
}

func TestClassifyRuntimeAndExtenderScope(t *testing.T) {
	tests := []struct {
		stack []string
		want  Class
	}{
		{[]string{"runtime.gcWriteBarrier", "github.com/urnetwork/connect.(*PlatformTransport).runH3"}, H3},
		{[]string{"runtime.gcStart", "github.com/urnetwork/connect.(*PlatformTransport).runH1"}, H1},
		{[]string{"runtime.gcAssistAlloc", "github.com/urnetwork/connect.(*PlatformTransport).runH3"}, GC},
		{[]string{"runtime.gcBgMarkWorker.func2"}, GC},
		{[]string{"runtime.(*scavengerState).run"}, GC},
		{[]string{"github.com/urnetwork/connect/extender.(*ExtenderServer).Stats", "github.com/urnetwork/connect.(*PlatformTransport).runH3"}, H3},
		{[]string{"github.com/urnetwork/connect/extender.(*ExtenderServer).relay.func1"}, Extender},
		{[]string{"github.com/urnetwork/connect/extender.(*ExtenderServer).relayDatagram"}, Extender},
	}
	for _, tt := range tests {
		if got := Classify(tt.stack); got != tt.want {
			t.Errorf("Classify(%v) = %v, want %v", tt.stack, got, tt.want)
		}
	}
}
