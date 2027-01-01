package connect

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// What a client took from the provider's returns.
type returnLostSeen struct {
	// the sequence numbers of the resets, in order, without repeats
	resets []uint32
	// the payload bytes of all returns, without repeats
	byteCount int
	seqs      map[uint32]bool
}

// A provider flow whose client reads the returns and acknowledges only what the
// test tells it to.
type returnLostClient struct {
	*returnRefusedFixture
	route chan []byte
	seen  *returnLostSeen
	// the number of returns acknowledged, not counting resets
	ackCount int
	packs    map[Id]bool
}

func newReturnLostClient(t *testing.T, ctx context.Context, eof bool, configure func(*ClientSettings)) *returnLostClient {
	clientSettings := DefaultClientSettings()
	clientSettings.EncryptionSettings.Mode = EncryptionModeOff
	if configure != nil {
		configure(clientSettings)
	}
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), clientSettings)
	destination := NewId()
	client.ContractManager().AddNoContractPeer(destination)
	f := &returnRefusedFixture{
		client:      client,
		provider:    newReturnRefusedProvider(client),
		destination: destination,
	}
	route := make(chan []byte)
	client.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{route})
	f.start(t, ctx, 40000, eof)
	return &returnLostClient{
		returnRefusedFixture: f,
		route:                route,
		seen:                 &returnLostSeen{seqs: map[uint32]bool{}},
		packs:                map[Id]bool{},
	}
}

// Reads the returns for d. The first ackPacks returns are acknowledged, and so is
// every reset, so that a delivered reset is not sent again. A ping is never
// acknowledged.
func (self *returnLostClient) read(d time.Duration, ackPacks int) {
	end := time.After(d)
	for {
		select {
		case <-end:
			return
		case transferFrameBytes := <-self.route:
			reset := false
			for _, packet := range returnRefusedPackets(transferFrameBytes) {
				ihl := int(packet[0]&0x0f) * 4
				seq := binary.BigEndian.Uint32(packet[ihl+4:])
				if packet[ihl+13]&tcpFlagRst != 0 {
					reset = true
					if !slices.Contains(self.seen.resets, seq) {
						self.seen.resets = append(self.seen.resets, seq)
					}
					continue
				}
				if payload := packet[ihl+int(packet[ihl+12]>>4)*4:]; 0 < len(payload) && !self.seen.seqs[seq] {
					self.seen.seqs[seq] = true
					self.seen.byteCount += len(payload)
				}
			}
			var transferFrame protocol.TransferFrame
			if ProtoUnmarshal(transferFrameBytes, &transferFrame) != nil {
				continue
			}
			pack := transferFrame.GetPack()
			if pack == nil {
				pack = &protocol.Pack{}
				if ProtoUnmarshal(transferFrame.GetFrame().GetMessageBytes(), pack) != nil {
					continue
				}
			}
			messageId, err := IdFromBytes(pack.MessageId)
			ping := slices.ContainsFunc(pack.Frames, func(frame *protocol.Frame) bool {
				return frame.MessageType == protocol.MessageType_IpIpPing
			})
			if err != nil || ping || self.packs[messageId] {
				continue
			}
			// a pack with no return, such as the client key, is always
			// acknowledged
			if !reset && 0 < len(returnRefusedPackets(transferFrameBytes)) {
				if ackPacks <= self.ackCount {
					continue
				}
				self.ackCount += 1
			}
			self.packs[messageId] = true
			// the sequence queues a pack after it writes it
			synctest.Wait()
			self.ack(pack)
		}
	}
}

func (self *returnLostClient) ack(pack *protocol.Pack) {
	sendBuffer := self.client.sendBuffer
	sendBuffer.mutex.Lock()
	sequences := []*SendSequence{}
	for _, sequence := range sendBuffer.sendSequences {
		sequences = append(sequences, sequence)
	}
	sendBuffer.mutex.Unlock()
	for _, sequence := range sequences {
		sequence.Ack(&protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId}, -1)
	}
}

func (self *returnLostClient) ended() bool {
	select {
	case <-self.done:
		return true
	default:
		return false
	}
}

// The SYN+ACK and the first three segments of 512 bytes are acknowledged. The
// client then expects byte 1537, and the provider has sent up to byte 8193. A
// stack that follows RFC 5961 takes only a reset at the byte it expects.
const (
	returnLostAckPacks  = 4
	returnLostDelivered = uint32(1 + 3*returnRefusedSegmentByteCount)
	returnLostEnd       = uint32(1 + 16*returnRefusedSegmentByteCount)
)

func assertReturnLostReset(t *testing.T, c *returnLostClient) {
	t.Helper()
	if want := []uint32{returnLostDelivered, returnLostEnd}; !slices.Equal(c.seen.resets, want) {
		t.Errorf("resets at %v, want %v", c.seen.resets, want)
	}
	if !c.ended() {
		t.Errorf("the flow lives on after its returns were lost")
	}
}

// The destination stops acknowledging and the sequence gives up its retained
// returns.
func TestTcpReturnLostOnRetainedSilenceResetsFlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var silent atomic.Bool
		c := newReturnLostClient(t, ctx, false, func(s *ClientSettings) {
			s.SendBufferSettings.RetainedAckTimeout = 20 * time.Second
			s.SendBufferSettings.RetentionEventCallback = func(event string) {
				if strings.HasPrefix(event, "retain_silence") {
					silent.Store(true)
				}
			}
		})
		defer c.client.Cancel()
		defer c.close()

		c.read(2*time.Minute, returnLostAckPacks)
		if !silent.Load() {
			t.Fatalf("the sequence did not exit on retained silence")
		}
		assertReturnLostReset(t, c)
	})
}

// Another send of the same sequence, which is not retained, reaches its ack
// timeout and ends the sequence with the returns still queued.
func TestTcpReturnLostOnAckTimeoutResetsFlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var exitLock sync.Mutex
		exits := []int{}
		c := newReturnLostClient(t, ctx, false, func(s *ClientSettings) {
			s.SendBufferSettings.AckTimeout = 20 * time.Second
			s.SendBufferSettings.RetainedAckTimeout = 0
			s.SendBufferSettings.SendSequenceExitRecorderForTest = func(_ *SendSequence, reason int) {
				exitLock.Lock()
				defer exitLock.Unlock()
				exits = append(exits, reason)
			}
		})
		defer c.client.Cancel()
		defer c.close()

		c.read(5*time.Second, returnLostAckPacks)
		frame, err := ToFrame(&protocol.IpPing{}, c.provider.settings.ProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		if !c.client.SendWithTimeout(frame, SourceId(c.destination).Reverse(), nil, -1, c.provider.replyOptions(TransferKey{})...) {
			t.Fatalf("the send was refused")
		}
		c.read(2*time.Minute, returnLostAckPacks)
		exitLock.Lock()
		defer exitLock.Unlock()
		if !slices.Contains(exits, sendExitAckTimeout) {
			t.Fatalf("sequence exits %v, want an ack timeout", exits)
		}
		assertReturnLostReset(t, c)
	})
}

// The sequence gets no contract and gives up. Contracts work again only after
// restore, which may be after the first reset was lost the same way.
func TestTcpReturnLostOnNoContractResetsFlow(t *testing.T) {
	cases := map[string]time.Duration{
		"contracts return":             65 * time.Second,
		"first reset is also not sent": 150 * time.Second,
	}
	for name, restore := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				clientSettings := DefaultClientSettings()
				clientSettings.EncryptionSettings.Mode = EncryptionModeOff
				clientSettings.ContractManagerSettings.NetworkEventTimeEnableContracts = time.Time{}
				client := NewClient(ctx, NewId(), NewNoContractClientOob(), clientSettings)
				f := &returnRefusedFixture{client: client, provider: newReturnRefusedProvider(client), destination: NewId()}
				f.start(t, ctx, 40000, false)
				defer client.Cancel()
				defer f.close()

				time.Sleep(restore)
				client.ContractManager().AddNoContractPeer(f.destination)
				segments, _, rst := f.deliver(ctx)
				if len(segments) != 0 {
					t.Errorf("segments %d delivered after the loss", len(segments))
				}
				if !rst {
					t.Errorf("accepted returns lost without a reset")
				}
				select {
				case <-f.done:
				default:
					t.Errorf("the flow lives on after its returns were lost")
				}
			})
		})
	}
}

// A flow that already ended gets no reset for returns lost later.
func TestTcpReturnLostAfterFlowEndedSendsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		c := newReturnLostClient(t, ctx, false, func(s *ClientSettings) {
			s.SendBufferSettings.RetainedAckTimeout = 20 * time.Second
		})
		defer c.client.Cancel()
		defer c.close()

		c.read(5*time.Second, returnLostAckPacks)
		c.seq.Cancel()
		c.read(2*time.Minute, returnLostAckPacks)
		if len(c.seen.resets) != 0 {
			t.Errorf("resets at %v for a flow that had ended", c.seen.resets)
		}
	})
}

// Closing the provider or its client fails the queued returns too. Nothing is
// sent then, and no flow is changed.
func TestTcpReturnLostOnShutdownIsQuiet(t *testing.T) {
	cases := map[string]func(*returnLostClient){
		"provider closed, then its sequences": func(c *returnLostClient) {
			c.provider.returnCancel()
			c.client.sendBuffer.Cancel()
		},
		"client closed": func(c *returnLostClient) {
			c.client.Close()
		},
	}
	for name, shutdown := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				c := newReturnLostClient(t, ctx, false, nil)
				defer c.client.Cancel()
				defer c.close()

				c.read(5*time.Second, returnLostAckPacks)
				shutdown(c)
				c.read(2*time.Minute, returnLostAckPacks)
				if len(c.seen.resets) != 0 {
					t.Errorf("resets at %v during shutdown", c.seen.resets)
				}
				if c.ended() {
					t.Errorf("shutdown ended the flow")
				}
			})
		})
	}
}

// The sequence space of a return in both address families, and the reset
// position across the wrap of the sequence numbers.
func TestTcpReturnLostRange(t *testing.T) {
	for _, ipVersion := range []int{4, 6} {
		flow := &TcpSequence{}
		flow.ipVersion = ipVersion
		flow.sourceIp = net.IPv4(203, 0, 113, 1).To4()
		flow.destinationIp = net.IPv4(203, 0, 113, 2).To4()
		if ipVersion == 6 {
			flow.sourceIp = net.ParseIP("2001:db8::1")
			flow.destinationIp = net.ParseIP("2001:db8::2")
		}
		flow.receiveSeq = 0xfffffe00

		synAck, err := flow.SynAck(1440)
		if err != nil {
			t.Fatal(err)
		}
		if seq, end, ok := tcpReturnRange(synAck); !ok || seq != 0xfffffe00 || end != 0xfffffe01 {
			t.Errorf("v%d syn+ack range %d %d %t", ipVersion, seq, end, ok)
		}
		packets, err := flow.DataPackets(make([]byte, 1024), 1024, 1440)
		if err != nil {
			t.Fatal(err)
		}
		seq, end, ok := tcpReturnRange(packets[0])
		if !ok || end-seq != 1024 {
			t.Errorf("v%d data range %d %d %t", ipVersion, seq, end, ok)
		}
		reset, err := flow.RstAck()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, ok := tcpReturnRange(reset); ok {
			t.Errorf("v%d a reset takes no sequence space", ipVersion)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	flow := &TcpSequence{ctx: ctx, cancel: cancel}
	// acknowledged up to just past the wrap, then a loss on each side of it
	flow.returnResult(0xffffff00, 0x00000100, nil)
	flow.returnResult(0x00000100, 0x00000300, errors.New("lost"))
	flow.returnResult(0xffffff00, 0x00000100, errors.New("lost"))
	if !flow.returnState.lost || flow.returnState.lostSeq != 0xffffff00 {
		t.Errorf("lost at %x, want ffffff00", flow.returnState.lostSeq)
	}
	if ctx.Err() == nil {
		t.Errorf("the flow was not ended")
	}
}
