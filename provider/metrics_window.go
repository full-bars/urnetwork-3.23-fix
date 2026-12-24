package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/urnetwork/connect"
)

// writeWindowMetrics exposes the transfer send window: how often it is what
// limits sending, what peers say they can hold, and how long their paths are.
func writeWindowMetrics(b *strings.Builder, stats connect.TransferWindowStats) {
	fmt.Fprintf(b, "# HELP urnet_transfer_window_blocked_total Waits for send window space.\n# TYPE urnet_transfer_window_blocked_total counter\nurnet_transfer_window_blocked_total %d\n", stats.BlockedCount)
	fmt.Fprintf(b, "# HELP urnet_transfer_window_blocked_seconds_total Time send sequences waited for window space, by which limit was full.\n# TYPE urnet_transfer_window_blocked_seconds_total counter\nurnet_transfer_window_blocked_seconds_total{limit=\"own\"} %.3f\nurnet_transfer_window_blocked_seconds_total{limit=\"peer\"} %.3f\n", stats.BlockedOwn.Seconds(), stats.BlockedPeer.Seconds())
	fmt.Fprintf(b, "# HELP urnet_transfer_window_growth_bytes Bytes send sequences hold above their configured windows.\n# TYPE urnet_transfer_window_growth_bytes gauge\nurnet_transfer_window_growth_bytes %d\n", stats.GrowthHeld)
	writeTransferHistogram(b, "urnet_transfer_peer_window_bytes", "Receive window peers advertise, sampled once a second from each busy send sequence.", stats.PeerWindow)
	fmt.Fprintf(b, "# HELP urnet_transfer_peer_window_unadvertised_total Samples of a busy send sequence whose peer never advertised a window.\n# TYPE urnet_transfer_peer_window_unadvertised_total counter\nurnet_transfer_peer_window_unadvertised_total %d\n", stats.PeerWindowUnknown)
	writeTransferHistogram(b, "urnet_transfer_min_rtt_seconds", "Minimum round trip of each busy send sequence, sampled once a second.", stats.MinRtt)
}

func writeTransferHistogram(b *strings.Builder, name string, help string, histogram connect.TransferHistogram) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	cumulative := int64(0)
	for i, bound := range histogram.Bounds {
		cumulative += histogram.Counts[i]
		label := "+Inf"
		if !math.IsInf(bound, 1) {
			label = strconv.FormatFloat(bound, 'f', -1, 64)
		}
		fmt.Fprintf(b, "%s_bucket{le=\"%s\"} %d\n", name, label, cumulative)
	}
	fmt.Fprintf(b, "%s_sum %s\n%s_count %d\n", name, strconv.FormatFloat(histogram.Sum, 'f', -1, 64), name, cumulative)
}
