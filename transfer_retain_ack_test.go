package connect

import (
	"strings"
	"testing"
	"time"
)

// A retained item acknowledged before the ack timeout was not held by
// retention at all. The old retain_ack event computed held as
// now - (sendTime + AckTimeout), which was negative for those fast acks
// (about -59.9s with a 60s ack timeout) and fired for every retained TCP
// return packet, flooding the health log. Only a real hold past the ack
// timeout is a retention save and gets an event.
func TestRetainedAckEventOnlyWhenHeldPastAckTimeout(t *testing.T) {
	seq, cancel := newRetainedSilenceSequence(t, time.Minute)
	defer cancel()

	var events []string
	seq.sendBufferSettings.RetentionEventCallback = func(event string) {
		events = append(events, event)
	}

	fast := addRetainedItem(seq, 1, func(error) {})
	seq.receiveAck(fast.messageId, false, nil)
	for _, event := range events {
		if strings.Contains(event, "held=-") {
			t.Fatalf("negative held time in retention event %q", event)
		}
	}
	if len(events) != 0 {
		t.Fatalf("ack before the ack timeout fired retention events %v; want none", events)
	}

	held := addRetainedItem(seq, 2, func(error) {})
	held.sendTime = time.Now().Add(-2 * time.Hour) // AckTimeout is 1h
	seq.receiveAck(held.messageId, false, nil)
	if len(events) != 1 {
		t.Fatalf("ack past the ack timeout fired %d retention events (%v); want 1", len(events), events)
	}
	event := events[0]
	if !strings.HasPrefix(event, "retain_ack held=") {
		t.Fatalf("retention event = %q; want retain_ack with held", event)
	}
	field := strings.Fields(event)[1]
	got, err := time.ParseDuration(strings.TrimPrefix(field, "held="))
	if err != nil {
		t.Fatalf("held field in %q is not a duration: %v", event, err)
	}
	if got <= 0 {
		t.Fatalf("held = %s in %q; want a positive hold", got, event)
	}
}
