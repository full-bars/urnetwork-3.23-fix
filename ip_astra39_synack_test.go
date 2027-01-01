package connect

import (
	"context"
	"encoding/binary"
	"testing"
	"testing/synctest"
	"time"
)

func TestAstra39ZeroBufferRetriesSynAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f := newReturnRefusedFixture(t, ctx, false)
		defer f.client.Cancel()
		firstSeq, firstConn, firstDone := f.seq, f.conn, f.done
		defer func() { firstSeq.Cancel(); firstConn.Close(); <-firstDone }()
		synctest.Wait()
		f.zeroBuffer = true
		f.start(t, ctx, 40001, false)
		defer f.close()
		synctest.Wait()
		<-time.After(2*f.provider.settings.WriteTimeout + 5*time.Second)
		synctest.Wait()
		route := make(chan []byte)
		f.client.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{route})
		end := time.After(time.Minute)
		for {
			select {
			case <-end:
				t.Fatal("unbuffered flow never delivered SYN+ACK")
			case frame := <-route:
				for _, packet := range returnRefusedPackets(frame) {
					ihl := int(packet[0]&15) * 4
					if packet[ihl+13]&2 != 0 && binary.BigEndian.Uint16(packet[ihl+2:]) == 40001 {
						return
					}
				}
			}
		}
	})
}
