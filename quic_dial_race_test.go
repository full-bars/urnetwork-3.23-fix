package connect

import (
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

// The default whodis race schedule used by extender DNS port race tests.
var testingWhodisRaceSchedule = quicDialRaceSchedule{
	stagger:      1 * time.Second,
	whodis:       true,
	stallTimeout: 2 * time.Second,
	retryTimeout: 120 * time.Second,
}

type receiveClockTestConn struct {
	net.PacketConn
	readErr         error
	readBufferSize  int
	writeBufferSize int
}

func (self *receiveClockTestConn) ReadFrom(b []byte) (int, net.Addr, error) {
	if self.readErr != nil {
		return 0, nil, self.readErr
	}
	return 1, &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 53}, nil
}

func (self *receiveClockTestConn) SetReadBuffer(byteCount int) error {
	self.readBufferSize = byteCount
	return nil
}

func (self *receiveClockTestConn) SetWriteBuffer(byteCount int) error {
	self.writeBufferSize = byteCount
	return nil
}

type receiveClockTestBareConn struct {
	net.PacketConn
}

func TestQuicDialReceiveClockConnTimesDeliveredPackets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &receiveClockTestConn{}
		if conn := quicDialReceiveClockPacketConn(t.Context(), inner); conn != inner {
			t.Fatal("a dial outside a whodis race was wrapped")
		}
		clock := newQuicDialReceiveClock(nil)
		ctx := withQuicDialReceiveClock(t.Context(), clock)
		conn := quicDialReceiveClockPacketConn(ctx, inner)
		if !clock.silentSince().Equal(clock.startTime) {
			t.Fatal("a new clock has heard something")
		}

		time.Sleep(700 * time.Millisecond)
		if _, _, err := conn.ReadFrom(make([]byte, 8)); err != nil {
			t.Fatal(err)
		}
		heard := clock.silentSince()
		if want := clock.startTime.Add(700 * time.Millisecond); !heard.Equal(want) {
			t.Fatalf("silentSince = %s, want %s", heard.Sub(clock.startTime), want.Sub(clock.startTime))
		}

		time.Sleep(500 * time.Millisecond)
		inner.readErr = errors.New("read failed")
		if _, _, err := conn.ReadFrom(make([]byte, 8)); err == nil {
			t.Fatal("expected read error")
		}
		if !clock.silentSince().Equal(heard) {
			t.Fatal("failed read moved receive clock")
		}

		wrapped := conn.(*quicDialReceiveClockConn)
		if err := wrapped.SetReadBuffer(4096); err != nil || inner.readBufferSize != 4096 {
			t.Fatalf("SetReadBuffer err=%v size=%d", err, inner.readBufferSize)
		}
		if err := wrapped.SetWriteBuffer(8192); err != nil || inner.writeBufferSize != 8192 {
			t.Fatalf("SetWriteBuffer err=%v size=%d", err, inner.writeBufferSize)
		}

		bare := quicDialReceiveClockPacketConn(ctx, &receiveClockTestBareConn{}).(*quicDialReceiveClockConn)
		if err := bare.SetReadBuffer(4096); err == nil {
			t.Fatal("expected error for bare conn SetReadBuffer")
		}
		if err := bare.SetWriteBuffer(8192); err == nil {
			t.Fatal("expected error for bare conn SetWriteBuffer")
		}
	})
}
