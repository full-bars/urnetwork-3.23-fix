package connect

import (
	"container/heap"
	"context"
	"errors"
	"time"
)

// transportTimes keeps one anonymous timestamp per live start or retry wait.
// Callers serialize access. The heap keeps reads constant-time and cleanup
// logarithmic even when many transports disconnect together.
type transportTimes []*transportTime

type transportTime struct {
	at    time.Time
	index int
}

func (s transportTimes) first() time.Time {
	if len(s) == 0 {
		return time.Time{}
	}
	return s[0].at
}

func (s *transportTimes) add(at time.Time) *transportTime {
	entry := &transportTime{at: at}
	heap.Push(s, entry)
	return entry
}

func (s *transportTimes) remove(entry *transportTime) {
	heap.Remove(s, entry.index)
}

func (s transportTimes) Len() int           { return len(s) }
func (s transportTimes) Less(i, j int) bool { return s[i].at.Before(s[j].at) }
func (s transportTimes) Swap(i, j int) {
	s[i], s[j] = s[j], s[i]
	s[i].index, s[j].index = i, j
}

func (s *transportTimes) Push(value any) {
	entry := value.(*transportTime)
	entry.index = len(*s)
	*s = append(*s, entry)
}

func (s *transportTimes) Pop() any {
	last := len(*s) - 1
	entry := (*s)[last]
	(*s)[last] = nil
	*s = (*s)[:last]
	return entry
}

// transportErrorClass matches the coarse H3 failure reasons. No raw errors,
// routes or peer details are kept.
func transportErrorClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case isTimeoutFailure(err):
		return "timeout"
	default:
		return "other"
	}
}
