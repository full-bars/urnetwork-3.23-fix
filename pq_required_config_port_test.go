package connect

import (
	"crypto/tls"
	"testing"
)

func TestPortRequiredPostQuantumTLSConfig(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   *tls.Config
		mode    EncryptionMode
		wantNil bool
		want    []tls.CurveID
	}{
		{"required filters classical", &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519, tls.X25519MLKEM768}}, EncryptionModeRequired, false, []tls.CurveID{tls.X25519MLKEM768}},
		{"required rejects classical", &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}}, EncryptionModeRequired, true, nil},
		{"required uses hybrid default", &tls.Config{}, EncryptionModeRequired, false, []tls.CurveID{tls.X25519MLKEM768}},
		{"required rejects TLS 1.2 maximum", &tls.Config{MaxVersion: tls.VersionTLS12}, EncryptionModeRequired, true, nil},
		{"required raises TLS 1.2 minimum", &tls.Config{MinVersion: tls.VersionTLS12}, EncryptionModeRequired, false, []tls.CurveID{tls.X25519MLKEM768}},
		{"opportunistic keeps classical", &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}}, EncryptionModeOpportunistic, false, []tls.CurveID{tls.X25519}},
		{"required rejects config callback", &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { return &tls.Config{}, nil }}, EncryptionModeRequired, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := requiredPostQuantumTLSConfig(tc.input, tc.mode)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("expected no config, got %#v", got)
				}
				return
			}
			if got == nil || len(got.CurvePreferences) != len(tc.want) {
				t.Fatalf("unexpected config: %#v", got)
			}
			if tc.mode == EncryptionModeRequired && got.MinVersion != tls.VersionTLS13 {
				t.Fatalf("required minimum TLS version = %v, want TLS 1.3", got.MinVersion)
			}
			for i := range tc.want {
				if got.CurvePreferences[i] != tc.want[i] {
					t.Fatalf("curves = %v, want %v", got.CurvePreferences, tc.want)
				}
			}
		})
	}
}
