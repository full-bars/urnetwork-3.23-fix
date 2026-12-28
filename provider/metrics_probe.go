package main

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// A tailnet port can be taken by a program that forwards it back to this
// process (`tailscale serve` is one). The bind then fails although /metrics
// is reachable there. A request with a one-time value tells the two apart:
// only this process's handler can report having seen it.

const metricsProbeHeader = "X-Urnet-Metrics-Probe"

var metricsProbeTimeout = 10 * time.Second

// metricsProbes holds the values in flight, each with whether it arrived.
var metricsProbes sync.Map

// noteMetricsProbe records a request that carries a value this process sent.
func noteMetricsProbe(r *http.Request) {
	if seen, ok := metricsProbes.Load(r.Header.Get(metricsProbeHeader)); ok {
		seen.(*atomic.Bool).Store(true)
	}
}

// withMetricsProbe lets next's requests answer this process's own question.
func withMetricsProbe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		noteMetricsProbe(r)
		next.ServeHTTP(w, r)
	})
}

// reachesThisProcess reports whether a request to addr arrives here.
func reachesThisProcess(addr string) bool {
	value := rand.Text()
	seen := &atomic.Bool{}
	metricsProbes.Store(value, seen)
	defer metricsProbes.Delete(value)

	ctx, cancel := context.WithTimeout(context.Background(), metricsProbeTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/metrics", nil)
	if err != nil {
		return false
	}
	request.Header.Set(metricsProbeHeader, value)
	// never through an environment proxy: the question is about this host.
	// A redirect must not count either: a loopback handler would see the probe
	// header while remote scrapers still cannot reach this endpoint.
	client := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	response.Body.Close()
	return seen.Load()
}

func isAddrInUse(err error) bool {
	// 10048 is WSAEADDRINUSE, which Windows returns in place of EADDRINUSE
	return errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, syscall.Errno(10048))
}

// reportTakenAddr logs what a tailnet address held by another program means.
// It runs beside the server, which has to answer the request.
func (m *metricsMultiListener) reportTakenAddr(addr string, bindErr error) {
	forwarded := reachesThisProcess(addr)
	select {
	case <-m.done:
		return
	default:
	}
	if forwarded {
		tlog("[metrics] /metrics on Tailscale address %s is already reachable through another program on this host (`tailscale serve` does this); nothing to fix\n", addr)
		return
	}
	tlog("[metrics] could not serve /metrics on Tailscale address %s: %v\n", addr, bindErr)
}
