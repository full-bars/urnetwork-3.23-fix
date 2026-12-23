package connect

import (
	"context"
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// Throughput and per flow memory of one TcpSequence, through its real goroutines.

func benchTcpSequence(ctx context.Context, settings *TcpBufferSettings, port int, receive ReceivePacketFunction) (*TcpSequence, chan struct{}) {
	seq := NewTcpSequence(
		ctx, receive, TransferPath{}, protocol.ProvideMode_Network, 4,
		net.IPv4(127, 0, 0, 1).To4(), TCPPort(40000),
		net.IPv4(127, 0, 0, 1).To4(), TCPPort(port),
		settings,
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		seq.Run()
	}()
	seq.send(&TcpSendItem{
		tcp:      &parsedTcp{syn: true, enableWindowScale: true, windowScale: 7, windowSize: 65535},
		ipPacket: MessagePoolGet(64),
	}, -1)
	return seq, done
}

func benchTcpSettings(dial func(ctx context.Context, network string, addr string) (net.Conn, error)) *TcpBufferSettings {
	settings := DefaultTcpBufferSettings()
	settings.Log = NewNoopLogger()
	settings.ConnectTimeout = 60 * time.Second
	settings.DialContextSettings = &DialContextSettings{DialContext: dial}
	return settings
}

func benchLoopback(b *testing.B, serve func(net.Conn)) (*TcpBufferSettings, int) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				serve(c)
			}()
		}
	}()
	settings := benchTcpSettings((&net.Dialer{}).DialContext)
	return settings, ln.Addr().(*net.TCPAddr).Port
}

const benchSegment = 1400

func BenchmarkTcpSequenceUpload(b *testing.B) {
	received := make(chan struct{})
	total := int64(b.N) * benchSegment
	settings, port := benchLoopback(b, func(c net.Conn) {
		io.CopyN(io.Discard, c, total)
		close(received)
		io.Copy(io.Discard, c)
	})
	ctx, cancel := context.WithCancel(context.Background())
	seq, done := benchTcpSequence(ctx, settings, port, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {})
	payload := make([]byte, benchSegment)
	b.SetBytes(benchSegment)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq.send(&TcpSendItem{
			tcp:      &parsedTcp{seq: uint32(1 + i*benchSegment), payload: payload},
			ipPacket: MessagePoolGet(64),
		}, -1)
	}
	<-received
	b.StopTimer()
	cancel()
	<-done
}

func BenchmarkTcpSequenceDownload(b *testing.B) {
	total := int64(b.N) * benchSegment
	start := make(chan struct{})
	settings, port := benchLoopback(b, func(c net.Conn) {
		<-start
		chunk := make([]byte, 64*1024)
		for n := int64(0); n < total; {
			m, err := c.Write(chunk[:min(int64(len(chunk)), total-n)])
			if err != nil {
				return
			}
			n += int64(m)
		}
		io.Copy(io.Discard, c)
	})
	ctx, cancel := context.WithCancel(context.Background())
	var seq *TcpSequence
	ready := make(chan struct{})
	received := make(chan struct{})
	var lock sync.Mutex
	got := int64(0)
	packets := 0
	receive := func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, p []byte) {
		ihl := int(p[0]&0x0f) * 4
		n := len(p) - ihl - int(p[ihl+12]>>4)*4
		if n <= 0 {
			return
		}
		<-ready
		lock.Lock()
		got += int64(n)
		packets++
		ack := packets%16 == 0
		ackNumber := uint32(1 + got)
		finished := got == total
		lock.Unlock()
		if ack {
			seq.send(&TcpSendItem{
				tcp:      &parsedTcp{ack: true, seq: 1, ackNumber: ackNumber, windowSize: 65535},
				ipPacket: MessagePoolGet(64),
			}, -1)
		}
		if finished {
			close(received)
		}
	}
	seq, done := benchTcpSequence(ctx, settings, port, receive)
	close(ready)
	b.SetBytes(benchSegment)
	b.ReportAllocs()
	b.ResetTimer()
	close(start)
	<-received
	b.StopTimer()
	cancel()
	<-done
}

// benchIdleConn answers one read and then stays quiet, without goroutines or
// buffers of its own.
type benchIdleConn struct {
	net.Conn
	once    sync.Once
	replied bool
	wrote   chan struct{}
	closed  chan struct{}
}

func (self *benchIdleConn) Read(p []byte) (int, error) {
	if !self.replied {
		select {
		case <-self.wrote:
			self.replied = true
			return copy(p, "response"), nil
		case <-self.closed:
		}
	}
	<-self.closed
	return 0, io.EOF
}

func (self *benchIdleConn) Write(p []byte) (int, error) {
	select {
	case self.wrote <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (self *benchIdleConn) Close() error {
	self.once.Do(func() { close(self.closed) })
	return nil
}

func (self *benchIdleConn) SetReadDeadline(time.Time) error  { return nil }
func (self *benchIdleConn) SetWriteDeadline(time.Time) error { return nil }

// Memory of a flow that sent one request and got one reply.
func BenchmarkTcpSequenceIdleFlowMemory(b *testing.B) {
	const flows = 2000
	for _, size := range []int{256, 512} {
		b.Run(map[int]string{256: "queue256", 512: "queue512"}[size], func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				measure := func() (uint64, uint64) {
					runtime.GC()
					runtime.GC()
					var m runtime.MemStats
					runtime.ReadMemStats(&m)
					return m.HeapAlloc, m.StackInuse
				}
				var replies sync.WaitGroup
				replies.Add(flows)
				conns := []*benchIdleConn{}
				var lock sync.Mutex
				settings := benchTcpSettings(func(context.Context, string, string) (net.Conn, error) {
					c := &benchIdleConn{wrote: make(chan struct{}, 1), closed: make(chan struct{})}
					lock.Lock()
					conns = append(conns, c)
					lock.Unlock()
					return c, nil
				})
				settings.SequenceBufferSize = size
				ctx, cancel := context.WithCancel(context.Background())
				heap0, stack0 := measure()
				dones := []chan struct{}{}
				for range flows {
					seq, done := benchTcpSequence(ctx, settings, 443, func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, p []byte) {
						if 40+len("response") <= len(p) && string(p[len(p)-len("response"):]) == "response" {
							replies.Done()
						}
					})
					seq.send(&TcpSendItem{tcp: &parsedTcp{seq: 1, payload: []byte("request")}, ipPacket: MessagePoolGet(64)}, -1)
					dones = append(dones, done)
				}
				replies.Wait()
				heap1, stack1 := measure()
				b.ReportMetric(float64(heap1-heap0)/flows, "heapB/flow")
				b.ReportMetric(float64(stack1-stack0)/flows, "stackB/flow")
				cancel()
				lock.Lock()
				for _, c := range conns {
					c.Close()
				}
				lock.Unlock()
				for _, done := range dones {
					<-done
				}
			}
		})
	}
}

// benchStreamConn delivers `reads` datagrams as fast as they are taken and
// counts `writes` of them, so only the flow's own pipeline is measured.
type benchStreamConn struct {
	benchIdleConn
	reads  int
	start  chan struct{}
	writes int
	want   int
	wrote  chan struct{}
}

func (self *benchStreamConn) Read(p []byte) (int, error) {
	<-self.start
	if 0 < self.reads {
		self.reads--
		return min(len(p), 1200), nil
	}
	<-self.closed
	return 0, io.EOF
}

func (self *benchStreamConn) Write(p []byte) (int, error) {
	self.writes++
	if self.writes == self.want {
		close(self.wrote)
	}
	return len(p), nil
}

func benchUdpSequence(b *testing.B, reads int, writes int, receive ReceivePacketFunction) (*UdpSequence, *benchStreamConn, func()) {
	conn := &benchStreamConn{
		benchIdleConn: benchIdleConn{closed: make(chan struct{})},
		reads:         reads,
		start:         make(chan struct{}),
		want:          writes,
		wrote:         make(chan struct{}),
	}
	settings := DefaultUdpBufferSettings()
	settings.Log = NewNoopLogger()
	settings.SharedSocketLifecycle = false
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil },
	}
	ctx, cancel := context.WithCancel(context.Background())
	seq := NewUdpSequence(ctx, receive, TransferPath{}, protocol.ProvideMode_Network, 4,
		net.IPv4(127, 0, 0, 1).To4(), UDPPort(40000), net.IPv4(127, 0, 0, 1).To4(), UDPPort(443), settings)
	done := make(chan struct{})
	go func() {
		defer close(done)
		seq.Run()
	}()
	return seq, conn, func() {
		cancel()
		conn.Close()
		<-done
	}
}

func BenchmarkUdpSequenceUpload(b *testing.B) {
	seq, conn, stop := benchUdpSequence(b, 0, b.N, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {})
	close(conn.start)
	payload := make([]byte, 1200)
	b.SetBytes(1200)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq.send(&UdpSendItem{udp: &parsedUdp{payload: payload}, ipPacket: MessagePoolGet(64)}, -1)
	}
	<-conn.wrote
	b.StopTimer()
	stop()
}

func BenchmarkUdpSequenceDownload(b *testing.B) {
	got := 0
	received := make(chan struct{})
	n := b.N
	_, conn, stop := benchUdpSequence(b, n, 0, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {
		got++
		if got == n {
			close(received)
		}
	})
	b.SetBytes(1200)
	b.ReportAllocs()
	b.ResetTimer()
	close(conn.start)
	<-received
	b.StopTimer()
	stop()
}
