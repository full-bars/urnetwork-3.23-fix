package connect

import (
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A simulated slow path between one sender and several receivers. It runs in a
// synctest bubble, so delay and rate are exact and a result does not depend on
// the speed of the host. CPU cost is not modelled.
//
// Run the whole table with:
//
//	go test -run TestSendWindowPathTable -window-table -v .

var windowTable = flag.Bool("window-table", false, "measure the send window path table")
var windowGrowth = flag.Bool("window-growth", false, "measure the table with send window growth on")

const windowPathMessageByteCount = 8 * 1024

type windowPathCell struct {
	roundTrip time.Duration
	// megabits per second of the shared uplink
	megabits int
	// peers, each with its own send sequence, sharing the uplink
	flows int
	// the hold each receiver advertises
	advertised ByteCount
	// drops every Nth frame on the uplink, or none when zero
	dropEvery int
	// changes the sender settings for the arm being measured
	configure func(settings *SendBufferSettings)
}

type windowPathResult struct {
	megabits float64
	p95      time.Duration
	// uplink bytes carried beyond the payload delivered, as a percent of it
	overhead float64
}

type windowPathPacket struct {
	at    time.Time
	frame []byte
	to    Route
}

// one direction of the path: a queue drained at a fixed rate, then a fixed
// delay. The carrier is a reliable stream, so a full queue blocks the writer.
// A rate of zero is unlimited.
type windowPathLink struct {
	bytesPerSecond float64
	delay          time.Duration
	queueByteCount ByteCount
	dropEvery      int

	stateLock sync.Mutex
	free      time.Time
	frames    int
	sent      ByteCount
	packets   chan windowPathPacket
}

func newWindowPathLink(ctx context.Context, wg *sync.WaitGroup, megabits int, delay time.Duration) *windowPathLink {
	link := &windowPathLink{
		bytesPerSecond: float64(megabits) * 1e6 / 8,
		delay:          delay,
		packets:        make(chan windowPathPacket, 1<<16),
	}
	// one bandwidth delay product of queue, and at least 256 KiB
	link.queueByteCount = max(ByteCount(link.bytesPerSecond*(2*delay).Seconds()), kib(256))
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case packet := <-link.packets:
				if d := time.Until(packet.at); 0 < d {
					select {
					case <-ctx.Done():
						MessagePoolReturn(packet.frame)
						return
					case <-time.After(d):
					}
				}
				select {
				case <-ctx.Done():
					MessagePoolReturn(packet.frame)
					return
				case packet.to <- packet.frame:
				}
			}
		}
	})
	return link
}

// send returns once the frame is queued.
func (self *windowPathLink) send(ctx context.Context, frame []byte, to Route) {
	for {
		self.stateLock.Lock()
		now := time.Now()
		if self.free.Before(now) {
			self.free = now
		}
		serialize := time.Duration(0)
		if 0 < self.bytesPerSecond {
			serialize = time.Duration(float64(len(frame)) / self.bytesPerSecond * float64(time.Second))
			full := time.Duration(float64(self.queueByteCount) / self.bytesPerSecond * float64(time.Second))
			if wait := self.free.Sub(now) + serialize - full; 0 < wait {
				self.stateLock.Unlock()
				select {
				case <-ctx.Done():
					MessagePoolReturn(frame)
					return
				case <-time.After(wait):
				}
				continue
			}
		}
		self.free = self.free.Add(serialize)
		self.sent += ByteCount(len(frame))
		self.frames += 1
		if 0 < self.dropEvery && self.frames%self.dropEvery == 0 {
			self.stateLock.Unlock()
			MessagePoolReturn(frame)
			return
		}
		packet := windowPathPacket{at: self.free.Add(self.delay), frame: frame, to: to}
		select {
		case self.packets <- packet:
			self.stateLock.Unlock()
		default:
			self.stateLock.Unlock()
			MessagePoolReturn(frame)
		}
		return
	}
}

func (self *windowPathLink) sentByteCount() ByteCount {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.sent
}

// reads every frame a client writes to from and puts it on link
func windowPathPump(ctx context.Context, wg *sync.WaitGroup, from Route, link *windowPathLink, to Route) {
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case frame := <-from:
				link.send(ctx, frame, to)
			}
		}
	})
}

func windowPathClient(ctx context.Context, configure func(settings *ClientSettings)) *Client {
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.ControlPingTimeout = 0
	settings.Log = NewNoopLogger()
	configure(settings)
	return NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
}

// measureWindowPath must run inside a synctest bubble.
func measureWindowPath(cell windowPathCell, warmup time.Duration, measure time.Duration) windowPathResult {
	ctx, cancel := context.WithCancel(context.Background())
	wg := &sync.WaitGroup{}

	uplink := newWindowPathLink(ctx, wg, cell.megabits, cell.roundTrip/2)
	downlink := newWindowPathLink(ctx, wg, 0, cell.roundTrip/2)
	uplink.dropEvery = cell.dropEvery

	sender := windowPathClient(ctx, func(settings *ClientSettings) {
		// the host memory scale must not change the arm
		settings.SendBufferSettings.ResendQueueMaxByteCount = mib(4)
		if cell.configure != nil {
			cell.configure(settings.SendBufferSettings)
		}
	})
	blackholeControlId(ctx, sender.RouteManager())
	senderIn := make(Route, 64)
	sender.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{senderIn})

	var stateLock sync.Mutex
	measuring := false
	delivered := ByteCount(0)
	latencies := []time.Duration{}

	clients := []*Client{sender}
	for range cell.flows {
		receiver := windowPathClient(ctx, func(settings *ClientSettings) {
			settings.ReceiveBufferSettings.ReceiveQueueMaxByteCount = cell.advertised
		})
		clients = append(clients, receiver)
		blackholeControlId(ctx, receiver.RouteManager())
		sender.ContractManager().AddNoContractPeer(receiver.ClientId())
		receiver.ContractManager().AddNoContractPeer(sender.ClientId())

		receiverIn := make(Route, 64)
		receiverOut := make(Route, 64)
		receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{receiverIn})
		receiver.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{receiverOut})
		windowPathPump(ctx, wg, receiverOut, downlink, senderIn)

		senderOut := make(Route, 64)
		destination := DestinationId(receiver.ClientId())
		sender.RouteManager().UpdateTransport(NewSendClientTransport(destination), []Route{senderOut})
		windowPathPump(ctx, wg, senderOut, uplink, receiverIn)

		receiver.AddReceiveCallback(func(source TransferPath, frames []*protocol.Frame, peer Peer) {
			now := time.Now()
			stateLock.Lock()
			defer stateLock.Unlock()
			if !measuring {
				return
			}
			for _, frame := range frames {
				delivered += ByteCount(len(frame.MessageBytes))
				sent := time.Unix(0, int64(binary.BigEndian.Uint64(frame.MessageBytes)))
				latencies = append(latencies, now.Sub(sent))
			}
		})

		wg.Go(func() {
			for ctx.Err() == nil {
				message := MessagePoolGet(windowPathMessageByteCount)
				binary.BigEndian.PutUint64(message, uint64(time.Now().UnixNano()))
				frame := &protocol.Frame{
					MessageType:  protocol.MessageType_TestSimpleMessage,
					MessageBytes: message,
				}
				if !sender.SendWithTimeout(frame, destination, nil, -1) {
					MessagePoolReturn(message)
					return
				}
			}
		})
	}

	time.Sleep(warmup)
	sentBefore := uplink.sentByteCount()
	stateLock.Lock()
	measuring = true
	stateLock.Unlock()
	time.Sleep(measure)
	stateLock.Lock()
	measuring = false
	result := windowPathResult{
		megabits: float64(delivered) * 8 / 1e6 / measure.Seconds(),
	}
	if 0 < len(latencies) {
		slices.Sort(latencies)
		result.p95 = latencies[len(latencies)*95/100]
	}
	stateLock.Unlock()
	if 0 < delivered {
		result.overhead = 100 * (float64(uplink.sentByteCount()-sentBefore)/float64(delivered) - 1)
	}

	cancel()
	for _, client := range clients {
		client.Close()
	}
	wg.Wait()
	synctest.Wait()
	return result
}

func runWindowPath(t *testing.T, cell windowPathCell, warmup time.Duration, measure time.Duration) windowPathResult {
	var result windowPathResult
	synctest.Test(t, func(t *testing.T) {
		result = measureWindowPath(cell, warmup, measure)
	})
	return result
}

// The harness itself: with the window as the limit, goodput is about the window
// per round trip, and a slow link holds goodput to its rate.
func TestSendWindowPathHarness(t *testing.T) {
	windowBound := runWindowPath(t, windowPathCell{
		roundTrip: 500 * time.Millisecond, megabits: 1000, flows: 1, advertised: mib(8),
	}, 3*time.Second, 3*time.Second)
	// 4 MiB per 500 ms is 67 Mbit/s
	if windowBound.megabits < 45 || 75 < windowBound.megabits {
		t.Fatalf("window bound goodput = %.1f Mbit/s, want about 67", windowBound.megabits)
	}

	linkBound := runWindowPath(t, windowPathCell{
		roundTrip: 20 * time.Millisecond, megabits: 10, flows: 1, advertised: mib(8),
	}, 3*time.Second, 3*time.Second)
	if linkBound.megabits < 7 || 10.5 < linkBound.megabits {
		t.Fatalf("link bound goodput = %.1f Mbit/s, want about 10", linkBound.megabits)
	}
}

// every round trip at the two fast rates with 1 and 8 flows, then the slow link
// and 40 flows at 200 ms only, which keeps the table under an hour
func windowPathCells(dropEvery int) []windowPathCell {
	cells := []windowPathCell{}
	for _, advertised := range []ByteCount{kib(320), mib(2) + kib(512), mib(8), mib(32)} {
		add := func(roundTripMillis int, megabits int, flows int) {
			cells = append(cells, windowPathCell{
				roundTrip:  time.Duration(roundTripMillis) * time.Millisecond,
				megabits:   megabits,
				flows:      flows,
				advertised: advertised,
				dropEvery:  dropEvery,
			})
		}
		for _, roundTrip := range []int{20, 100, 200, 500} {
			for _, megabits := range []int{100, 1000} {
				for _, flows := range []int{1, 8} {
					add(roundTrip, megabits, flows)
				}
			}
		}
		add(200, 10, 1)
		add(200, 10, 8)
		for _, megabits := range []int{10, 100, 1000} {
			add(200, megabits, 40)
		}
	}
	return cells
}

func windowPathRow(cell windowPathCell, result windowPathResult) string {
	return fmt.Sprintf("ROW | %3d | %5d | %3d | %4d | %2d | %8.1f | %6d | %6.1f |",
		cell.dropEvery,
		cell.advertised/1024, cell.roundTrip.Milliseconds(), cell.megabits, cell.flows,
		result.megabits, result.p95.Milliseconds(), result.overhead)
}

func TestSendWindowPathTable(t *testing.T) {
	if !*windowTable {
		t.Skip("set -window-table to measure")
	}
	if *windowGrowth {
		SetSendWindowGrowth(true)
		defer SetSendWindowGrowth(false)
	}
	for _, dropEvery := range []int{0, 500} {
		for _, cell := range windowPathCells(dropEvery) {
			fmt.Println(windowPathRow(cell, runWindowPath(t, cell, 3*time.Second, 3*time.Second)))
		}
	}
}
