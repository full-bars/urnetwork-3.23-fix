package connect

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
)

// These are the stages visible at the outer connect boundary. In particular,
// dial includes socket setup, packet translation and QUIC, while auth can
// include an unfinished handshake when DialEarly is in use.
type h3FailureStage uint8

const (
	h3FailureSetup h3FailureStage = iota
	h3FailureResolve
	h3FailureDial
	h3FailureAuth
	h3FailureStageCount
)

var h3FailureStages = [...]string{"setup", "resolve", "dial", "auth"}
var h3FailureReasons = [...]string{"timeout", "canceled", "other"}
var h3FailureCounts [3][h3FailureStageCount][3]atomic.Uint64

func h3FailureModeIndex(mode TransportMode) int {
	switch mode {
	case TransportModeH3Dns:
		return 1
	case TransportModeH3DnsPump:
		return 2
	default:
		return 0
	}
}

func h3FailureReason(err error) int {
	if errors.Is(err, context.Canceled) {
		return 1
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return 0
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return 0
	}
	return 2
}

func recordH3Failure(mode TransportMode, stage h3FailureStage, err error) {
	if stage >= h3FailureStageCount {
		return
	}
	h3FailureCounts[h3FailureModeIndex(mode)][stage][h3FailureReason(err)].Add(1)
}

func writeH3FailureMetrics(b *strings.Builder) {
	fmt.Fprintln(b, "# HELP urnet_h3_connect_failure_detail_total H3 connect failures by outer stage and coarse error class since process start.")
	fmt.Fprintln(b, "# TYPE urnet_h3_connect_failure_detail_total counter")
	for modeIndex, mode := range [...]string{"h3", "h3dns", "h3dnspump"} {
		for stage, stageName := range h3FailureStages {
			for reason, reasonName := range h3FailureReasons {
				fmt.Fprintf(b, "urnet_h3_connect_failure_detail_total{mode=\"%s\",stage=\"%s\",reason=\"%s\"} %d\n", mode, stageName, reasonName, h3FailureCounts[modeIndex][stage][reason].Load())
			}
		}
	}
}
