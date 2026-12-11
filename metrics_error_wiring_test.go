package connect

import (
	"context"
	"testing"
)

func TestFailedTransportDialIncrementsErrorCounter(t *testing.T) {
	tr := newPinnedRouteTestTransport()
	before := globalProm.errorsTotal[ErrorTransport].Load()
	tr.noteDialFailure(context.DeadlineExceeded)
	if got := globalProm.errorsTotal[ErrorTransport].Load(); got != before+1 {
		t.Fatalf("transport errors = %d, want %d", got, before+1)
	}
}
