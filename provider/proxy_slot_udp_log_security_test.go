package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

// The slot's operator report keeps a raw dial error out of the log, since the
// error can quote the proxy address. The slot's own reasons and the SOCKS5
// replies stay readable.
func TestProxySlotUdpReportRedactsDialErrors(t *testing.T) {
	const secret = "test-only-proxy-secret"
	settings := &connect.ProxySettings{Address: "socks5://alice:" + secret + "@127.0.0.1:1080/path"}
	out := captureTlog(t, func() {
		reportProxySlotUdp(settings, proxySlotUdpTcpOnly, errors.New("dial failed: "+settings.Address), 0)
	})
	if strings.Contains(out, secret) || strings.Contains(out, "/path") || strings.Contains(out, "dial failed") {
		t.Fatalf("the report leaked the raw error: %q", out)
	}
	out = captureTlog(t, func() {
		reportProxySlotUdp(settings, proxySlotUdpTcpOnly, &socks5ReplyError{Reply: 0x07}, 0)
	})
	if !strings.Contains(out, "command not supported") {
		t.Fatalf("a SOCKS5 reply was hidden: %q", out)
	}
	out = captureTlog(t, func() {
		reportProxySlotUdp(settings, proxySlotUdpTcpOnly, errProxySlotUdpTcpOnly, 0)
	})
	if !strings.Contains(out, errProxySlotUdpTcpOnly.Error()) {
		t.Fatalf("the slot's own reason was hidden: %q", out)
	}
}
