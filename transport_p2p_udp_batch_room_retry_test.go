//go:build !js

package connect

import (
	"errors"
	"net/netip"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestRoomRetry(t *testing.T) {
	warmP2pUdpBatchMessagePool()
	for _, tc := range []struct {
		name  string
		retry error
		want  error
	}{
		{"packet error", syscall.EMSGSIZE, nil},
		{"no room", syscall.ENOBUFS, syscall.ENOBUFS},
		{"bad descriptor", syscall.EBADF, syscall.EBADF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &p2pUdpBatchFailWriter{failWith: map[byte]error{1: syscall.ENOBUFS}}
				c := newP2pUdpBatchFaultTestConn(w, 8, 4, true)
				defer c.Close()
				dst := netip.MustParseAddrPort("127.0.0.1:32132")
				if _, err := c.WriteToAddrPort([]byte{0x80, 1}, dst); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				w.stateLock.Lock()
				w.failWith[1] = tc.retry
				w.stateLock.Unlock()
				<-time.After(datagramRoomLimit + time.Millisecond)
				synctest.Wait()
				_, err := c.WriteToAddrPort([]byte{0x80, 2}, dst)
				if tc.want == nil && err != nil {
					t.Fatalf("usable socket refused next packet: %v", err)
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Fatalf("error = %v, want %v", err, tc.want)
				}
			})
		})
	}
}

// pausedDatagramError holds the retry inside its error check, so a newer refusal
// can start before the retry finishes.
type pausedDatagramError struct {
	once           sync.Once
	paused, resume chan struct{}
}

func (*pausedDatagramError) Error() string { return "message too long" }

func (self *pausedDatagramError) Unwrap() error {
	self.once.Do(func() { close(self.paused); <-self.resume })
	return syscall.EMSGSIZE
}

func TestLateRoomRetryKeepsANewerRefusal(t *testing.T) {
	warmP2pUdpBatchMessagePool()
	synctest.Test(t, func(t *testing.T) {
		w := &p2pUdpBatchFailWriter{failWith: map[byte]error{1: syscall.ENOBUFS, 3: syscall.ENOBUFS}}
		c := newP2pUdpBatchFaultTestConn(w, 8, 4, true)
		defer c.Close()
		send := func(b byte) error {
			_, err := c.WriteToAddrPort([]byte{0x80, b}, netip.MustParseAddrPort("127.0.0.1:32132"))
			return err
		}
		if err := send(1); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		late := &pausedDatagramError{paused: make(chan struct{}), resume: make(chan struct{})}
		w.stateLock.Lock()
		w.failWith[1] = late
		w.stateLock.Unlock()
		<-late.paused
		for _, b := range []byte{2, 3} {
			if err := send(b); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		close(late.resume)
		synctest.Wait()
		<-time.After(datagramRoomLimit + time.Millisecond)
		synctest.Wait()
		if err := send(4); !errors.Is(err, syscall.ENOBUFS) {
			t.Fatalf("the newer refusal lost its timer: got %v, want ENOBUFS", err)
		}
	})
}
