package connect

import (
	"testing"
	"time"
)

func TestDestinationYieldWritesPruneWithoutSweeper(t *testing.T) {
	buffer := &SendBuffer{}
	now := time.Now()
	expired, recent, next := NewId(), NewId(), NewId()
	buffer.yieldFor(expired).noteSend(100, now.Add(-2*yieldRetention).UnixNano())
	buffer.yieldFor(recent).noteSend(100, now.Add(-time.Minute).UnixNano())

	sequence := &SendSequence{sendBuffer: buffer, destination: DestinationId(next)}
	sequence.recordDestinationWrite(100, true)

	if _, retained := buffer.yields.Load(expired); retained {
		t.Error("expired destination survived a write with no sweeper")
	}
	for _, id := range []Id{recent, next} {
		if _, retained := buffer.yields.Load(id); !retained {
			t.Errorf("recent destination %s was pruned", id)
		}
	}
}
