package connect

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestH3FailureDetail(t *testing.T) {
	for _, tc := range []struct {
		mode   TransportMode
		stage  h3FailureStage
		err    error
		reason int
	}{
		{TransportModeH3, h3FailureSetup, errors.New("private data"), 2},
		{TransportModeH3Dns, h3FailureResolve, context.DeadlineExceeded, 0},
		{TransportModeH3DnsPump, h3FailureDial, context.Canceled, 1},
		{TransportModeH3, h3FailureAuth, errors.New("private data"), 2},
	} {
		c := &h3FailureCounts[h3FailureModeIndex(tc.mode)][tc.stage][tc.reason]
		before := c.Load()
		recordH3Failure(tc.mode, tc.stage, tc.err)
		if c.Load() != before+1 {
			t.Fatalf("%s stage %d did not count", tc.mode, tc.stage)
		}
	}
	var b strings.Builder
	writeH3FailureMetrics(&b)
	if strings.Contains(b.String(), "private data") || !strings.Contains(b.String(), `mode="h3dns",stage="resolve",reason="timeout"`) {
		t.Fatal(b.String())
	}
}
