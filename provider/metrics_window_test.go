package main

import (
	"math"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

func TestWriteWindowMetricsHistogramsAreCumulative(t *testing.T) {
	var b strings.Builder
	writeWindowMetrics(&b, connect.TransferWindowStats{
		BlockedCount: 3,
		BlockedOwn:   1500000000,
		BlockedPeer:  2500000000,
		PeerWindow: connect.TransferHistogram{
			Bounds: []float64{1024, 2048, math.Inf(1)},
			Counts: []int64{2, 3, 4},
			Sum:    9000,
		},
		PeerWindowUnknown: 7,
		GrowthHeld:        4096,
		MinRtt: connect.TransferHistogram{
			Bounds: []float64{0.1, math.Inf(1)},
			Counts: []int64{5, 1},
			Sum:    1.25,
		},
	})
	out := b.String()
	for _, line := range []string{
		"urnet_transfer_window_blocked_total 3",
		"urnet_transfer_window_growth_bytes 4096",
		`urnet_transfer_window_blocked_seconds_total{limit="own"} 1.500`,
		`urnet_transfer_window_blocked_seconds_total{limit="peer"} 2.500`,
		`urnet_transfer_peer_window_bytes_bucket{le="1024"} 2`,
		`urnet_transfer_peer_window_bytes_bucket{le="2048"} 5`,
		`urnet_transfer_peer_window_bytes_bucket{le="+Inf"} 9`,
		"urnet_transfer_peer_window_bytes_sum 9000",
		"urnet_transfer_peer_window_bytes_count 9",
		"urnet_transfer_peer_window_unadvertised_total 7",
		`urnet_transfer_min_rtt_seconds_bucket{le="0.1"} 5`,
		`urnet_transfer_min_rtt_seconds_bucket{le="+Inf"} 6`,
		"urnet_transfer_min_rtt_seconds_sum 1.25",
		"urnet_transfer_min_rtt_seconds_count 6",
	} {
		if !strings.Contains(out, line+"\n") {
			t.Errorf("missing %q in:\n%s", line, out)
		}
	}
}
