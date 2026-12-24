package connect

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"
)

func TestExtenderSecretStaysOutOfLogLines(t *testing.T) {
	config := &ExtenderConfig{Ip: netip.MustParseAddr("203.0.113.7"), Secret: "test-extender-secret"}
	dialer := &clientDialer{extenderConfig: config}
	for _, line := range []string{
		dialer.logLine(nil),
		dialer.routeIdentity(),
		fmt.Sprintf("%v %+v %s %v", config, config, config, *config),
	} {
		if strings.Contains(line, config.Secret) || !strings.Contains(line, "203.0.113.7") {
			t.Errorf("bad line: %q", line)
		}
	}
}
