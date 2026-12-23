package connect

import (
	"context"
	"io"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// flowEndWakeConn serves a fixed number of bytes, then stays quiet.
type flowEndWakeConn struct {
	net.Conn
	unread int
	closed chan struct{}
}

func (self *flowEndWakeConn) Read(p []byte) (int, error) {
	if 0 < self.unread {
		n := min(len(p), self.unread)
		self.unread -= n
		return n, nil
	}
	<-self.closed
	return 0, io.EOF
}

func (self *flowEndWakeConn) Write(p []byte) (int, error)      { return len(p), nil }
func (self *flowEndWakeConn) Close() error                     { close(self.closed); return nil }
func (self *flowEndWakeConn) SetReadDeadline(time.Time) error  { return nil }
func (self *flowEndWakeConn) SetWriteDeadline(time.Time) error { return nil }

// countFlowStacks counts the goroutines of TCP flows, and those of them that
// wait for an acknowledgement.
func countFlowStacks() (total int, waiting int) {
	stacks := make([]byte, 1<<22)
	for _, stack := range strings.Split(string(stacks[:runtime.Stack(stacks, true)]), "\n\n") {
		if strings.Contains(stack, "(*TcpSequence).Run") {
			total++
			if strings.Contains(stack, "sync.(*Cond).Wait") {
				waiting++
			}
		}
	}
	return
}

// A flow that a reset ends leaves no goroutine behind: neither the
// acknowledgement sender of a quiet flow nor the reader of a flow whose client
// stopped acknowledging. The cancel is slow here, so a waiter that is woken
// before it always finds a live flow.
func TestTcpSequenceEndWakesEveryWaiter(t *testing.T) {
	for name, unread := range map[string]int{"quiet": 0, "full window": 1 << 20} {
		t.Run(name, func(t *testing.T) {
			// flows of earlier tests may still be ending
			before, beforeWaiting := countFlowStacks()
			for range 200 {
				if before == 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
				before, beforeWaiting = countFlowStacks()
			}

			settings := DefaultTcpBufferSettings()
			settings.Log = NewNoopLogger()
			settings.ConnectTimeout = time.Minute
			settings.DialContextSettings = &DialContextSettings{
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					return &flowEndWakeConn{unread: unread, closed: make(chan struct{})}, nil
				},
			}
			seq := NewTcpSequence(context.Background(), func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {},
				TransferPath{}, protocol.ProvideMode_Network, 4,
				net.IPv4(127, 0, 0, 1).To4(), TCPPort(40000), net.IPv4(127, 0, 0, 1).To4(), TCPPort(443), settings)
			cancel := seq.cancel
			seq.cancel = func() {
				time.Sleep(50 * time.Millisecond)
				cancel()
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				seq.Run()
			}()
			send := func(tcp *parsedTcp) {
				if ok, err := seq.send(&TcpSendItem{tcp: tcp, ipPacket: MessagePoolGet(64)}, -1); !ok || err != nil {
					t.Fatalf("send: %v %v", ok, err)
				}
			}
			send(&parsedTcp{syn: true, windowSize: 65535})
			end := time.Now().Add(time.Minute)
			for {
				if _, waiting := countFlowStacks(); beforeWaiting < waiting && (unread == 0 || beforeWaiting+1 < waiting) {
					break
				}
				if end.Before(time.Now()) {
					t.Fatal("the flow did not reach its waits")
				}
				time.Sleep(time.Millisecond)
			}
			send(&parsedTcp{seq: 1, rst: true})
			<-done

			for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
				total, waiting := countFlowStacks()
				if total <= before {
					return
				}
				if end.Before(time.Now()) {
					t.Fatalf("%d goroutines remain after the flow ended, %d of them waiting", total-before, waiting-beforeWaiting)
				}
			}
		})
	}
}
