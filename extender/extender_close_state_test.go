package extender

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
)

// recordingStream notes how the stream was ended. Write blocks until the
// write side is canceled when block is set.
type recordingStream struct {
	mu        sync.Mutex
	closed    int
	canceled  int
	block     bool
	started   chan struct{}
	unblocked chan struct{}
}

func newRecordingStream(block bool) *recordingStream {
	return &recordingStream{block: block, started: make(chan struct{}), unblocked: make(chan struct{})}
}

func (s *recordingStream) Read([]byte) (int, error) { return 0, net.ErrClosed }
func (s *recordingStream) Write(b []byte) (int, error) {
	if !s.block {
		return len(b), nil
	}
	close(s.started)
	<-s.unblocked
	return 0, net.ErrClosed
}
func (s *recordingStream) Close() error {
	s.mu.Lock()
	s.closed++
	s.mu.Unlock()
	return nil
}
func (s *recordingStream) CancelRead(quic.StreamErrorCode) {}
func (s *recordingStream) CancelWrite(quic.StreamErrorCode) {
	s.mu.Lock()
	s.canceled++
	first := s.canceled == 1
	s.mu.Unlock()
	if first && s.block {
		close(s.unblocked)
	}
}
func (s *recordingStream) SetDeadline(time.Time) error      { return nil }
func (s *recordingStream) SetReadDeadline(time.Time) error  { return nil }
func (s *recordingStream) SetWriteDeadline(time.Time) error { return nil }

func (s *recordingStream) counts() (closed int, canceled int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed, s.canceled
}

func TestExtenderStreamCloseWhenIdleEndsWithFin(t *testing.T) {
	s := newRecordingStream(false)
	c := &streamConn{stream: s}
	if _, err := c.Write([]byte("accepted")); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if closed, canceled := s.counts(); closed != 1 || canceled != 0 {
		t.Fatalf("closed=%d canceled=%d, want a FIN and no reset", closed, canceled)
	}
	if _, err := c.Write([]byte("late")); err == nil {
		t.Fatal("write after Close was accepted")
	}
}

func TestExtenderStreamCloseWithBlockedWriteCancelsOnly(t *testing.T) {
	s := newRecordingStream(true)
	c := &streamConn{stream: s}
	writeDone := make(chan struct{})
	go func() { _, _ = c.Write([]byte("blocked")); close(writeDone) }()
	<-s.started
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not wake the blocked write")
	}
	// quic-go forbids Close after CancelWrite.
	if closed, canceled := s.counts(); closed != 0 || canceled != 1 {
		t.Fatalf("closed=%d canceled=%d, want one reset and no Close", closed, canceled)
	}
}
