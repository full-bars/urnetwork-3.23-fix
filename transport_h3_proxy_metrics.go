package connect

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
)

type proxyH3Refusal int

const (
	proxyH3NotOK proxyH3Refusal = iota
	proxyH3NoFactory
	proxyH3ResolverFailed
	proxyH3RefusalCount
)

var proxyH3Refusals [proxyH3RefusalCount]atomic.Uint64
var proxyH3RefusalNames = [proxyH3RefusalCount]string{"not_ok", "no_factory", "resolver_failed"}

func (self *PlatformTransport) refuseProxyH3(reason proxyH3Refusal) error {
	proxyH3Refusals[reason].Add(1)
	name := proxyH3RefusalNames[reason]
	if self.settings.H3ProxyRefused != nil {
		self.settings.H3ProxyRefused(name)
	}
	return errors.New("proxy H3 refused: " + name)
}

func writeProxyH3Metrics(b *strings.Builder) {
	b.WriteString("# HELP urnet_h3_proxy_refusals_total Proxy H3 admission and resolver refusals by reason.\n")
	b.WriteString("# TYPE urnet_h3_proxy_refusals_total counter\n")
	for reason, name := range proxyH3RefusalNames {
		fmt.Fprintf(b, "urnet_h3_proxy_refusals_total{reason=%q} %d\n", name, proxyH3Refusals[reason].Load())
	}
}
