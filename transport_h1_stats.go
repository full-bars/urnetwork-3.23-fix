package connect

import (
	"sync"
	"time"
)

// H1ConnectionStats counts live, authenticated H1 connections whose routes are
// registered. Share one collector across a client's window or a provider's
// transport generations. It does not count pending upgrades or remember closed
// connections, and adds no work to packet reads or writes.
type H1ConnectionStats struct {
	mu                            sync.Mutex
	snapshot                      H1ConnectionStatsSnapshot
	webSocketStarts, h1PlusStarts transportTimes
	retries                       transportTimes
}

type H1ConnectionStatsSnapshot struct {
	WebSocketConnectionCount      int64
	H1PlusConnectionCount         int64
	WebSocketOldest, H1PlusOldest time.Time
	NextRetry                     time.Time
}

func (s *H1ConnectionStats) Snapshot() H1ConnectionStatsSnapshot {
	if s == nil {
		return H1ConnectionStatsSnapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.snapshot
	out.WebSocketOldest = s.webSocketStarts.first()
	out.H1PlusOldest = s.h1PlusStarts.first()
	out.NextRetry = s.retries.first()
	return out
}

func (s *H1ConnectionStats) connected(conn H1MessageConn) func() {
	if s == nil {
		return func() {}
	}
	// The compact framed connection only exists after the dialer validates the
	// custom 101 response. A rejected/mismatched upgrade returns a WebSocket.
	_, framed := unobservedH1MessageConn(conn).(*FramedMessageConn)
	s.mu.Lock()
	var started *transportTime
	if framed {
		s.snapshot.H1PlusConnectionCount++
		started = s.h1PlusStarts.add(time.Now())
	} else {
		s.snapshot.WebSocketConnectionCount++
		started = s.webSocketStarts.add(time.Now())
	}
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if framed {
			s.snapshot.H1PlusConnectionCount--
			s.h1PlusStarts.remove(started)
		} else {
			s.snapshot.WebSocketConnectionCount--
			s.webSocketStarts.remove(started)
		}
	}
}

// trackRetry records a wait shared by both H1 carriers, before selection.
func (s *H1ConnectionStats) trackRetry(delay time.Duration) func() {
	if s == nil || delay <= 0 {
		return func() {}
	}
	until := time.Now().Add(delay)
	s.mu.Lock()
	entry := s.retries.add(until)
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.retries.remove(entry)
		s.mu.Unlock()
	}
}
