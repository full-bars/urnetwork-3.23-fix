package connect

import "testing"

func TestFamilyPlatformAltUrl(t *testing.T) {
	const platform = "wss://connect.example.com:443"
	automaticAlt := AltUrlFromPlatformUrl(platform)
	for _, tc := range []struct {
		name, platform, family, alt, want string
	}{
		{"v4 default port", platform, "wss://connect-v4.example.com:443", automaticAlt, "wss://alt-v4.example.com"},
		{"v6 default port", platform, "wss://connect-v6.example.com:443", automaticAlt, "wss://alt-v6.example.com"},
		{"explicit override", platform, "wss://connect-v4.example.com:443", "wss://custom.example.com:443", "wss://custom.example.com:443"},
		{"empty alt", platform, "wss://connect-v4.example.com:443", "", ""},
		{"empty family", platform, "", automaticAlt, automaticAlt},
		{"unrecognized family", platform, "wss://other.example.com", automaticAlt, automaticAlt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := familyPlatformAltUrl(tc.platform, tc.family, tc.alt); got != tc.want {
				t.Fatalf("family alt = %q, want %q", got, tc.want)
			}
		})
	}
}
