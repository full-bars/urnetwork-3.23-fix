package cpuwindow

import "testing"

func TestRealisticStacks(t *testing.T) {
	tests := []struct {
		name  string
		stack []string
		want  Class
	}{
		{"h3", []string{"github.com/urnetwork/connect.(*PlatformTransport).runH3"}, H3},
		{"h1", []string{"github.com/urnetwork/connect.(*PlatformTransport).runH1"}, H1},
		{"tls", []string{"crypto/tls.(*Conn).Write"}, TLS},
		{"proxy", []string{"golang.org/x/net/internal/socks.(*Dialer).Dial"}, ProxyDial},
		{"extender", []string{"github.com/urnetwork/connect/extender.(*ExtenderServer).relay"}, Extender},
		{"contracts", []string{"github.com/urnetwork/connect.(*ContractManager).CreateContract"}, Contracts},
		{"gc", []string{"runtime.gcAssistAlloc"}, GC},
		{"idle scheduler", []string{"runtime.findRunnable", "runtime.schedule"}, Other},
		{"other", []string{"net/http.(*Transport).RoundTrip"}, Other},
		{"gc over tls", []string{"crypto/tls.(*Conn).Write", "runtime.gcAssistAlloc"}, GC},
		{"tls over proxy", []string{"golang.org/x/net/internal/socks.(*Dialer).Dial", "crypto/tls.(*Conn).Handshake"}, TLS},
		{"proxy over extender", []string{"github.com/urnetwork/connect/extender.(*ExtenderServer).relay", "golang.org/x/net/internal/socks.(*Dialer).Dial"}, ProxyDial},
		{"extender before contracts", []string{"github.com/urnetwork/connect/extender.(*ExtenderServer).relay", "github.com/urnetwork/connect.(*ContractManager).CreateContract"}, Extender},
		{"contracts before extender", []string{"github.com/urnetwork/connect.(*ContractManager).CreateContract", "github.com/urnetwork/connect/extender.(*ExtenderServer).relay"}, Contracts},
		{"h3 before h1", []string{"github.com/urnetwork/connect.(*PlatformTransport).runH3", "github.com/urnetwork/connect.(*PlatformTransport).runH1"}, H3},
		{"h1 before h3", []string{"github.com/urnetwork/connect.(*PlatformTransport).runH1", "github.com/urnetwork/connect.(*PlatformTransport).runH3"}, H1},
		{"contracts over h3", []string{"github.com/urnetwork/connect.(*PlatformTransport).runH3", "github.com/urnetwork/connect.(*ContractManager).CreateContract"}, Contracts},
		{"codec with transport caller", []string{"crypto/aes.encryptBlock", "github.com/urnetwork/connect.(*PlatformTransport).runH3"}, TLS},
		{"codec without transport caller", []string{"crypto/aes.encryptBlock", "net/http.(*Transport).RoundTrip"}, Other},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Classify(tt.stack); got != tt.want {
				t.Errorf("Classify(%v) = %v, want %v", tt.stack, got, tt.want)
			}
		})
	}
}

func TestIdleFromRuntimeAccounting(t *testing.T) {
	r := Aggregate(nil, RuntimeDelta{TotalSec: 1, IdleSec: 1}, 0, false)
	if !r.Valid || r.Rows[Idle] != 1000 {
		t.Fatalf("idle accounting: %+v", r)
	}
}
