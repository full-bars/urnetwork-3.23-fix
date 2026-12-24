package connect

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

func TestReceiveHoldRetainedMaxByteCount(t *testing.T) {
	cases := []struct {
		name         string
		maxByteCount ByteCount
		want         ByteCount
	}{
		{"zero", 0, 0},
		{"negative", -kib(4), -kib(4)},
		{"tiny", kib(4), mib(16)},
		{"320k", kib(320), mib(16)},
		{"512k", kib(512), mib(16)},
		{"1m", mib(1), mib(16)},
		{"default", mib(2) + kib(512), 16 * (mib(2) + kib(512))},
		{"2m", mib(2), mib(32)},
		{"8m", mib(8), mib(128)},
		{"max_without_overflow", math.MaxInt64 / 16, (math.MaxInt64 / 16) * 16},
		{"max_before_overflow", math.MaxInt64/16 + 1, math.MaxInt64},
		{"max_int64", math.MaxInt64, math.MaxInt64},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := receiveHoldRetainedMaxByteCount(c.maxByteCount); got != c.want {
				t.Fatalf("receiveHoldRetainedMaxByteCount(%d) = %d, want %d", c.maxByteCount, got, c.want)
			}
		})
	}
}

// grants every contract request, signed with the receiver's key, like the platform
type holdOob struct {
	clientId func() Id
	secret   func() []byte
	mu       sync.Mutex
	granted  int
}

func (self *holdOob) SendControl(frames []*protocol.Frame, callback OobResultFunction) {
	results := []*protocol.Frame{}
	for _, frame := range frames {
		if frame.MessageType != protocol.MessageType_TransferCreateContract {
			continue
		}
		create := &protocol.CreateContract{}
		if err := ProtoUnmarshal(frame.MessageBytes, create); err != nil {
			panic(err)
		}
		id := self.clientId()
		stored, _ := ProtoMarshal(&protocol.StoredContract{
			ContractId: NewId().Bytes(), TransferByteCount: create.TransferByteCount,
			SourceId: id.Bytes(), DestinationId: create.DestinationId,
		})
		mac := hmac.New(sha256.New, self.secret())
		mac.Write(stored)
		result, err := ToFrame(&protocol.CreateContractResult{Contract: &protocol.Contract{
			StoredContractBytes: stored, StoredContractHmac: mac.Sum(nil),
			ProvideMode: protocol.ProvideMode_Network,
		}}, DefaultProtocolVersion)
		if err != nil {
			panic(err)
		}
		self.mu.Lock()
		self.granted++
		self.mu.Unlock()
		results = append(results, result)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		if callback != nil {
			callback(results, nil)
		}
	}()
}

type holdReports struct {
	mu     sync.Mutex
	seen   map[Id]bool
	frames int
	acked  map[Id]uint64
	left   map[Id]uint64
}

// reads the close reports a client sends to the platform, once per report id
func captureHoldCloseReports(ctx context.Context, wg *sync.WaitGroup, client *Client) *holdReports {
	reports := &holdReports{seen: map[Id]bool{}, acked: map[Id]uint64{}, left: map[Id]uint64{}}
	sink := make(chan []byte)
	client.RouteManager().UpdateTransport(newControlBlackholeTransport(), []Route{sink})
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case b := <-sink:
				tf := &protocol.TransferFrame{}
				if ProtoUnmarshal(b, tf) != nil || tf.Frame == nil {
					continue
				}
				reports.frames++
				pack := &protocol.Pack{}
				if ProtoUnmarshal(tf.Frame.MessageBytes, pack) != nil {
					continue
				}
				for _, frame := range pack.Frames {
					if frame.MessageType != protocol.MessageType_TransferCloseContract {
						continue
					}
					c := &protocol.CloseContract{}
					if ProtoUnmarshal(frame.MessageBytes, c) != nil {
						continue
					}
					reportId, _ := IdFromBytes(c.ReportId)
					contractId, _ := IdFromBytes(c.ContractId)
					reports.mu.Lock()
					if !reports.seen[reportId] {
						reports.seen[reportId] = true
						reports.acked[contractId] += c.AckedByteCount
						reports.left[contractId] += c.UnackedByteCount
					}
					reports.mu.Unlock()
				}
			}
		}
	})
	return reports
}

type holdPathPacket struct {
	at    time.Time
	frame []byte
	to    Route
}

// A simulated path that drains at a fixed rate, drops every Nth frame and holds
// every reorderEvery-th frame back by reorderDelay so later frames pass it.
// It runs inside a synctest bubble, so the clock and the order are exact.
type holdPathLink struct {
	bytesPerSecond float64
	delay          time.Duration
	queueByteCount ByteCount
	dropEvery      int
	reorderEvery   int
	reorderDelay   time.Duration

	stateLock sync.Mutex
	free      time.Time
	frames    int
	sent      ByteCount
	packets   chan holdPathPacket
}

func newHoldPathLink(ctx context.Context, wg *sync.WaitGroup, megabits int, delay time.Duration) *holdPathLink {
	link := &holdPathLink{
		bytesPerSecond: float64(megabits) * 1e6 / 8,
		delay:          delay,
		packets:        make(chan holdPathPacket, 1<<16),
	}
	link.queueByteCount = max(ByteCount(link.bytesPerSecond*(2*delay).Seconds()), kib(256))
	wg.Go(func() {
		pending := []holdPathPacket{}
		returnPending := func() {
			for _, packet := range pending {
				MessagePoolReturn(packet.frame)
			}
		}
		for {
			now := time.Now()
			idx := -1
			for i, packet := range pending {
				if idx < 0 || packet.at.Before(pending[idx].at) {
					idx = i
				}
			}
			if 0 <= idx && !now.Before(pending[idx].at) {
				packet := pending[idx]
				pending = append(pending[:idx], pending[idx+1:]...)
				select {
				case <-ctx.Done():
					MessagePoolReturn(packet.frame)
					returnPending()
					return
				case packet.to <- packet.frame:
				}
				continue
			}
			var timer *time.Timer
			var timerC <-chan time.Time
			if 0 <= idx {
				timer = time.NewTimer(pending[idx].at.Sub(now))
				timerC = timer.C
			}
			select {
			case <-ctx.Done():
				if timer != nil {
					timer.Stop()
				}
				returnPending()
				return
			case packet := <-link.packets:
				if timer != nil {
					timer.Stop()
				}
				pending = append(pending, packet)
			case <-timerC:
			}
		}
	})
	return link
}

func (self *holdPathLink) send(ctx context.Context, frame []byte, to Route) {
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
		self.frames++
		frameIndex := self.frames
		if 0 < self.dropEvery && frameIndex%self.dropEvery == 0 {
			self.stateLock.Unlock()
			MessagePoolReturn(frame)
			return
		}
		at := self.free.Add(self.delay)
		if 0 < self.reorderEvery && frameIndex%self.reorderEvery == 0 {
			at = at.Add(self.reorderDelay)
		}
		packet := holdPathPacket{at: at, frame: frame, to: to}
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

func holdPathPump(ctx context.Context, wg *sync.WaitGroup, from Route, link *holdPathLink, to Route) {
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

func runSmallPackHoldCase(t *testing.T, packByteCount int, hold ByteCount, pps int) {
	const (
		dropEvery    = 100
		reorderEvery = 7
		reorderDelay = 20 * time.Millisecond
		trafficTime  = 4 * time.Second
	)
	count := pps * int(trafficTime/time.Second)

	resetBackendDegradedState()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		wg := &sync.WaitGroup{}
		makeClient := func(oob OutOfBandControl) *Client {
			settings := DefaultClientSettings()
			settings.EncryptionSettings.Mode = EncryptionModeOff
			settings.ControlPingTimeout = 0
			settings.Log = NewNoopLogger()
			settings.SendBufferSettings.ResendQueueMaxByteCount = mib(4)
			settings.SendBufferSettings.IdleTimeout = 20 * time.Second
			settings.ReceiveBufferSettings.IdleTimeout = 40 * time.Second
			// longer than the 60 second send ack timeout, so the ack timeout
			// is what ends a stalled sequence
			settings.ReceiveBufferSettings.GapTimeout = 90 * time.Second
			settings.ReceiveBufferSettings.ReceiveQueueMaxByteCount = hold
			// the fake clock starts in 2000, before contracts are required
			settings.ContractManagerSettings.NetworkEventTimeEnableContracts = time.Time{}
			settings.ContractManagerSettings.NetworkEventTimeChangeHmac = time.Time{}
			settings.ContractManagerSettings.InitialContractTransferByteCount = mib(1)
			settings.ContractManagerSettings.StandardContractTransferByteCount = mib(1)
			return NewClient(ctx, NewId(), oob, settings)
		}
		receiver := makeClient(NewNoContractClientOob())
		receiver.ContractManager().SetProvideModes(map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true})
		oob := &holdOob{}
		sender := makeClient(oob)
		oob.clientId = sender.ClientId
		oob.secret = func() []byte {
			return receiver.ContractManager().RequireProvideSecretKey(protocol.ProvideMode_Network)
		}
		sr, rr := captureHoldCloseReports(ctx, wg, sender), captureHoldCloseReports(ctx, wg, receiver)

		up := newHoldPathLink(ctx, wg, 200, 50*time.Millisecond)
		down := newHoldPathLink(ctx, wg, 0, 50*time.Millisecond)
		up.dropEvery = dropEvery
		up.reorderEvery = reorderEvery
		up.reorderDelay = reorderDelay
		down.reorderEvery = reorderEvery
		down.reorderDelay = reorderDelay
		sIn, sOut := make(Route, 64), make(Route, 64)
		rIn, rOut := make(Route, 64), make(Route, 64)
		sender.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{sIn})
		receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{rIn})
		receiver.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{rOut})
		destination := DestinationId(receiver.ClientId())
		sender.RouteManager().UpdateTransport(NewSendClientTransport(destination), []Route{sOut})
		holdPathPump(ctx, wg, sOut, up, rIn)
		holdPathPump(ctx, wg, rOut, down, sIn)

		var mu sync.Mutex
		got := map[uint64]int{}
		delivered := uint64(0)
		receiver.AddReceiveCallback(func(source TransferPath, frames []*protocol.Frame, peer Peer) {
			mu.Lock()
			defer mu.Unlock()
			for _, frame := range frames {
				got[binary.BigEndian.Uint64(frame.MessageBytes)]++
				delivered += uint64(len(frame.MessageBytes))
			}
		})
		start := time.Now()
		ackErrs := 0
		for i := range count {
			if i%20 == 0 {
				time.Sleep(20 * time.Second / time.Duration(pps))
			}
			b := MessagePoolGet(packByteCount)
			binary.BigEndian.PutUint64(b, uint64(i))
			if !sender.SendWithTimeout(&protocol.Frame{MessageType: protocol.MessageType_TestSimpleMessage, MessageBytes: b}, destination, func(err error) {
				if err != nil {
					mu.Lock()
					ackErrs++
					mu.Unlock()
				}
			}, -1) {
				t.Fatal("send refused")
			}
		}
		// long enough to pass the 60 second ack timeout
		for range 75 {
			time.Sleep(time.Second)
			mu.Lock()
			n := len(got)
			mu.Unlock()
			if n == count {
				break
			}
		}
		took := time.Since(start)
		mu.Lock()
		sent := uint64(packByteCount) * uint64(count)
		deliveredCount := delivered
		uniqueCount := len(got)
		mu.Unlock()
		if deliveredCount == sent && uniqueCount == count {
			time.Sleep(120 * time.Second) // both sequences go idle and report
			synctest.Wait()

			ss, rs := sender.ContractManager().LocalStats(), receiver.ContractManager().LocalStats()
			mu.Lock()
			opens := uint64(ss.ContractCloseCount)
			t.Logf("%d-byte packs hold=%d pps=%d sent=%d delivered=%d senderReported=%d receiverReported=%d contracts=%d stillOpen=%d ackErrs=%d took=%s sinkFrames=%d/%d",
				packByteCount, hold, pps, sent, delivered, ss.ContractCloseByteCount, rs.ReceiveContractCloseByteCount,
				opens, len(ss.ContractOpenByteCounts), ackErrs, took, sr.frames, rr.frames)
			if ss.ContractCloseByteCount != rs.ReceiveContractCloseByteCount {
				t.Errorf("sender reported %d, receiver %d", ss.ContractCloseByteCount, rs.ReceiveContractCloseByteCount)
			}
			// each contract open costs the one byte minimum
			if uint64(rs.ReceiveContractCloseByteCount) < delivered || delivered+opens < uint64(rs.ReceiveContractCloseByteCount) {
				t.Errorf("receiver reported %d for %d delivered", rs.ReceiveContractCloseByteCount, delivered)
			}
			mu.Unlock()
		} else {
			t.Logf("%d-byte packs hold=%d pps=%d sent=%d delivered=%d unique=%d took=%s",
				packByteCount, hold, pps, sent, deliveredCount, uniqueCount, took)
			t.Errorf("delivered %d of %d (%d unique of %d)", deliveredCount, sent, uniqueCount, count)
		}
		cancel()
		sender.Close()
		receiver.Close()
		wg.Wait()
		synctest.Wait()
	})
}

func TestReceiveHoldSmallPacksDeliveredUnderLossAndReordering(t *testing.T) {
	for _, c := range []struct {
		name          string
		packByteCount int
		hold          ByteCount
		pps           int
	}{
		{"40_320k", 40, kib(320), 2000},
		{"40_512k", 40, kib(512), 2000},
		{"40_2560k", 40, kib(2560), 5000},
		{"100_320k", 100, kib(320), 2000},
		{"100_512k", 100, kib(512), 2000},
		{"100_2560k", 100, kib(2560), 5000},
	} {
		t.Run(c.name, func(t *testing.T) {
			runSmallPackHoldCase(t, c.packByteCount, c.hold, c.pps)
		})
	}
}
