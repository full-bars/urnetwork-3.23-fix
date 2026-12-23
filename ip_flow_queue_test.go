package connect

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

func TestFlowQueueStartsSmallAndGrowsOnceToMax(t *testing.T) {
	q := newFlowQueue[int](256)
	cursor := q.head()
	if got := cap(q.in()); got != flowQueueInitialSize {
		t.Fatalf("initial cap = %d, want %d", got, flowQueueInitialSize)
	}
	// every offer up to the maximum is taken with no consumer running
	n := 0
	for q.offer(n) {
		n++
	}
	if n < 256 || 256+flowQueueInitialSize < n {
		t.Fatalf("held %d items, want 256 to %d", n, 256+flowQueueInitialSize)
	}
	if got := cap(q.in()); got != 256 {
		t.Fatalf("grown cap = %d, want 256", got)
	}
	for want := 0; want < n; {
		v, ok := <-cursor.out()
		if !ok {
			if !cursor.advance() {
				t.Fatalf("queue ended at %d", want)
			}
			continue
		}
		if v != want {
			t.Fatalf("got %d, want %d", v, want)
		}
		want++
	}
	// the drained queue takes exactly the maximum again
	m := 0
	for q.offer(m) {
		m++
	}
	if m != 256 {
		t.Fatalf("held %d after draining, want 256", m)
	}
}

func TestFlowQueueSmallMaximumDoesNotGrow(t *testing.T) {
	for _, max := range []int{0, 1, flowQueueInitialSize} {
		q := newFlowQueue[int](max)
		n := 0
		for q.offer(n) {
			n++
		}
		if n != max || cap(q.in()) != max {
			t.Fatalf("max %d: held %d in cap %d", max, n, cap(q.in()))
		}
	}
}

func TestFlowQueueCloseEndsAfterEveryItem(t *testing.T) {
	q := newFlowQueue[int](64)
	cursor := q.head()
	for i := range 20 {
		if !q.offer(i) {
			t.Fatalf("offer %d refused", i)
		}
	}
	q.close()
	got := 0
	for {
		v, ok := <-cursor.out()
		if !ok {
			if cursor.advance() {
				continue
			}
			break
		}
		if v != got {
			t.Fatalf("got %d, want %d", v, got)
		}
		got++
	}
	if got != 20 {
		t.Fatalf("got %d items, want 20", got)
	}
}

// One producer and one consumer, for the race detector.
func TestFlowQueueConcurrentOrder(t *testing.T) {
	const count = 100000
	q := newFlowQueue[int](32)
	cursor := q.head()
	done := make(chan int)
	go func() {
		next := 0
		for {
			v, ok := <-cursor.out()
			if !ok {
				if cursor.advance() {
					continue
				}
				break
			}
			if v != next {
				break
			}
			next++
		}
		done <- next
	}()
	for i := range count {
		if !q.offer(i) {
			q.in() <- i
		}
	}
	q.close()
	if got := <-done; got != count {
		t.Fatalf("consumer saw %d in order, want %d", got, count)
	}
}

// flowOrderConn holds its writes until released and serves numbered reads.
type flowOrderConn struct {
	net.Conn
	reads   int
	next    int
	allRead chan struct{}
	release chan struct{}
	writes  chan uint32
	closed  chan struct{}
}

func (self *flowOrderConn) Read(p []byte) (int, error) {
	if self.next < self.reads {
		binary.BigEndian.PutUint32(p, uint32(self.next))
		self.next++
		return 4, nil
	}
	if self.next == self.reads {
		self.next++
		close(self.allRead)
	}
	<-self.closed
	return 0, io.EOF
}

func (self *flowOrderConn) Write(p []byte) (int, error) {
	<-self.release
	self.writes <- binary.BigEndian.Uint32(p)
	return len(p), nil
}

func (self *flowOrderConn) Close() error                     { return nil }
func (self *flowOrderConn) SetReadDeadline(time.Time) error  { return nil }
func (self *flowOrderConn) SetWriteDeadline(time.Time) error { return nil }

// A real flow with a backlog in both directions, so every queue grows, keeps
// its bytes in order.
func TestTcpSequenceQueuesGrowWithoutReordering(t *testing.T) {
	const count = 200
	conn := &flowOrderConn{
		reads:   count,
		allRead: make(chan struct{}),
		release: make(chan struct{}),
		writes:  make(chan uint32, count),
		closed:  make(chan struct{}),
	}
	settings := DefaultTcpBufferSettings()
	settings.Log = NewNoopLogger()
	settings.ConnectTimeout = time.Minute
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil },
	}

	deliver := make(chan struct{})
	received := make(chan uint32, count)
	ctx, cancel := context.WithCancel(context.Background())
	seq := NewTcpSequence(ctx, func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, p []byte) {
		ihl := int(p[0]&0x0f) * 4
		payload := p[ihl+int(p[ihl+12]>>4)*4:]
		if len(payload) == 4 {
			<-deliver
			received <- binary.BigEndian.Uint32(payload)
		}
	}, TransferPath{}, protocol.ProvideMode_Network, 4,
		net.IPv4(127, 0, 0, 1).To4(), TCPPort(40000), net.IPv4(127, 0, 0, 1).To4(), TCPPort(443), settings)
	done := make(chan struct{})
	go func() {
		defer close(done)
		seq.Run()
	}()
	defer func() {
		close(conn.closed)
		cancel()
		<-done
	}()

	send := func(tcp *parsedTcp) {
		if ok, err := seq.send(&TcpSendItem{tcp: tcp, ipPacket: MessagePoolGet(64)}, -1); !ok || err != nil {
			t.Fatalf("send: %v %v", ok, err)
		}
	}
	send(&parsedTcp{syn: true, enableWindowScale: true, windowScale: 7, windowSize: 65535})
	// the destination takes no write yet, so the upload backs up
	for i := range count {
		send(&parsedTcp{seq: uint32(1 + 4*i), payload: binary.BigEndian.AppendUint32(nil, uint32(i))})
	}
	// the source takes no packet yet, so the download backs up
	select {
	case <-conn.allRead:
	case <-time.After(time.Minute):
		t.Fatal("download did not queue")
	}

	close(conn.release)
	close(deliver)
	for name, c := range map[string]chan uint32{"upload": conn.writes, "download": received} {
		for want := range uint32(count) {
			select {
			case got := <-c:
				if got != want {
					t.Fatalf("%s: got %d, want %d", name, got, want)
				}
			case <-time.After(time.Minute):
				t.Fatalf("%s stopped at %d", name, want)
			}
		}
	}
}
