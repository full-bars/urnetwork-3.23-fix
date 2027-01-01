package urnettools

import (
	"strings"
	"testing"
)

// `urnet-tools set platform-auth` reaches the provider as platform_auth, takes
// only its three values, and saves off as a value.
func TestPlatformAuthKey(t *testing.T) {
	for _, alias := range []string{"platform-auth", "platform_auth", "Platform-Auth"} {
		if canonical, ok := canonicalControlKey(alias); !ok || canonical != "platform_auth" {
			t.Errorf("%q = %q %t", alias, canonical, ok)
		}
	}
	for _, good := range []string{"default", "on", "off", "ON"} {
		if err := validateControlValue("platform_auth", good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
	for _, bad := range []string{"", "enforce", "true"} {
		if err := validateControlValue("platform_auth", bad); err == nil {
			t.Errorf("%q is accepted", bad)
		}
	}
	if treatsOffAsClear("platform_auth") {
		t.Error("set platform-auth off would clear the key and keep checking")
	}
	found := false
	for _, line := range setKeyHelps {
		found = found || strings.HasPrefix(strings.TrimSpace(line), "platform-auth ")
	}
	if !found {
		t.Error("setKeyHelps has no platform-auth line")
	}
}

func TestPlatformAuthStatusLine(t *testing.T) {
	for _, c := range []struct {
		in   NodePlatformAuth
		want string
	}{
		{NodePlatformAuth{Mode: "default", State: "not_checked"}, "default: not checked yet"},
		{NodePlatformAuth{Mode: "default", State: "verified", Verified: 12}, "default: verified (12 ok, 0 failed)"},
		{NodePlatformAuth{Mode: "default", State: "failed", Verified: 2, Failed: 3, Reason: "unavailable"}, "default: FAILED, unavailable (2 ok, 3 failed)"},
		{NodePlatformAuth{Mode: "on", State: "verified", Verified: 1, Failed: 1, Reason: "expired"}, "on: verified (1 ok, 1 failed, last: expired)"},
		{NodePlatformAuth{Mode: "off", State: "off"}, "off: not checked"},
		{NodePlatformAuth{Mode: "on", State: "custom_platform", Unchecked: []string{"api", "connect"}}, "on: not checked (custom api and connect url)"},
		{NodePlatformAuth{Mode: "default", State: "verified", Verified: 4, Unchecked: []string{"connect"}}, "default: verified (4 ok, 0 failed), custom connect url"},
	} {
		if got := platformAuthText(c.in); got != c.want {
			t.Errorf("%+v\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}
