package connect

import (
	"errors"
	"net/netip"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestAstraRoomRetry(t *testing.T) {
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
