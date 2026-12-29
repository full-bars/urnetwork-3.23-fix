package connect

import (
	"bytes"
	"context"
	"fmt"
	"io"
	mathrand "math/rand"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-playground/assert/v2"
	"github.com/pion/webrtc/v4"

	"github.com/urnetwork/connect/protocol"
)

func TestWebRtc(t *testing.T) {
	// Hermetic transport smoke test: no public STUN, loopback candidates only.
	// The session data path is what this test proves. Reaching third-party
	// network services made it fail intermittently for reasons unrelated to
	// the data path (see the case comment below), so the test no longer
	// depends on them.
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	settingsA := DefaultWebRtcSettings()
	settingsB := DefaultWebRtcSettings()
	settingsA.Log = NewNoopLogger()
	settingsB.Log = NewNoopLogger()
	// No external ICE servers: host candidates are enough for two peers in
	// one process, and a STUN gather that times out only delays or fails the
	// connect for reasons outside this test.
	settingsA.IceServerUrls = nil
	settingsB.IceServerUrls = nil
	settingsA.IceServerPoolUrls = nil
	settingsB.IceServerPoolUrls = nil
	// Restrict gathering to loopback. The unrestricted view floods the pair
	// list on a multihomed host (docker bridges, tailscale, VM interfaces)
	// with unroutable pairs, and ICE check pacing can then push the local
	// connect past the deadline.
	settingsA.UseLoopbackOnlyIceInterfaces = true
	settingsB.UseLoopbackOnlyIceInterfaces = true

	// each manager sends signals to each other
	signalPipeA := newSignalPipe(nil)
	signalPipeB := newSignalPipe(nil)

	webRtcManagerA := NewWebRtcManager(ctx, signalPipeA, settingsA)
	webRtcManagerB := NewWebRtcManager(ctx, signalPipeB, settingsB)

	signalPipeA.signalReceiver = webRtcManagerB
	signalPipeB.signalReceiver = webRtcManagerA

	peerIdA := NewId()
	peerIdB := NewId()
	streamId := NewId()

	// Register the passive endpoint before the active side emits its offer.
	// The in-memory signal pipe delivers synchronously and does not queue
	// signals for a stream the receiver has not registered yet, so an offer
	// sent first would be dropped.
	connB, err := webRtcManagerB.NewP2pConnPassive(ctx, NewTransferPath(peerIdB, peerIdA, streamId))
	AssertEqual(t, err, nil)
	defer connB.Close()

	connA, err := webRtcManagerA.NewP2pConnActive(ctx, NewTransferPath(peerIdA, peerIdB, streamId))
	AssertEqual(t, err, nil)
	defer connA.Close()

	connectedDeadline := time.Now().Add(20 * time.Second)
	for !connA.Connected() || !connB.Connected() {
		if time.Now().After(connectedDeadline) {
			t.Fatalf(
				"local peer setup stalled: active_connected=%t passive_connected=%t",
				connA.Connected(),
				connB.Connected(),
			)
		}
		time.Sleep(time.Millisecond)
	}

	b := make([]byte, 1024*1024)
	mathrand.Read(b)

	received := make(chan []byte, 2)
	sendErr := make(chan error, 2)
	recvErr := make(chan error, 2)

	// send/receive take an error-returning conn and report result on the
	// provided channels. Avoids panic-ing inside a goroutine (which would
	// crash the whole `go test` process under the CI retry harness) and
	// serializes per-direction traffic so the same conn is never read and
	// written concurrently — a concurrent read+write+Close on one p2pConn
	// races the underlying SCTP data channel into "file already closed".
	send := func(conn net.Conn) {
		n, err := conn.Write(b)
		if err != nil {
			sendErr <- fmt.Errorf("write %d: %w", n, err)
			return
		}
		sendErr <- nil
	}
	receive := func(conn net.Conn) {
		b2 := make([]byte, len(b))
		n, err := io.ReadFull(conn, b2)
		if err != nil {
			recvErr <- fmt.Errorf("read %d: %w", n, err)
			return
		}
		recvErr <- nil
		b2 = b2[:n]
		select {
		case <-ctx.Done():
			recvErr <- ctx.Err()
		default:
			received <- b2
		}
	}

	// A->B: write on connA, read on connB
	go send(connA)
	go receive(connB)
	if e := <-sendErr; e != nil {
		t.Fatalf("A->B send: %v", e)
	}
	// Read the receive result, then ALWAYS wait for the payload: receive
	// signals recvErr before received, so a select on both can consume the
	// error and skip the assertion, leaving the payload for the NEXT
	// direction to pick up (cross-direction contamination).
	if e := <-recvErr; e != nil {
		t.Fatalf("A->B recv: %v", e)
	}
	select {
	case <-ctx.Done():
		t.Fatal("timeout A->B payload")
	case b2 := <-received:
		assert.Equal(t, b, b2)
	}

	// B->A: write on connB, read on connA (reverse direction)
	go send(connB)
	go receive(connA)
	if e := <-sendErr; e != nil {
		t.Fatalf("B->A send: %v", e)
	}
	if e := <-recvErr; e != nil {
		t.Fatalf("B->A recv: %v", e)
	}
	select {
	case <-ctx.Done():
		t.Fatal("timeout B->A payload")
	case b2 := <-received:
		assert.Equal(t, b, b2)
	}
}

// TestPeerConnStaleWaitingForSdpOfferKeepsNegotiatedConnection pins the
// signaling race that made the local transport smoke test flaky. The passive
// peer's Run goroutine can be scheduled after its signal receiver has already
// processed our offer and sent an answer, so its initial WaitingForSdpOffer
// reaches us with an answer already recorded. That duplicate carries the
// generation we negotiated with, so it must not cancel a working connection.
// A peer that restarted (a new generation), or an older peer that sends no
// generation, still cancels so a fresh negotiation can start.
func TestPeerConnStaleWaitingForSdpOfferKeepsNegotiatedConnection(t *testing.T) {
	newNegotiatedConn := func() (*peerConn, context.Context) {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		return &peerConn{
			ctx:    ctx,
			cancel: cancel,
			log:    NewNoopLogger(),
			active: true,
			answer: &protocol.ExchangeSignal{SignalType: protocol.SignalType_SdpAnswer},
		}, ctx
	}
	// negotiate replaces the preset answer with one from the given generation.
	negotiate := func(t *testing.T, conn *peerConn, generation Id, set bool) {
		answer := conn.answer
		conn.answer = nil
		AssertEqual(t, conn.setNegotiatedAnswer(answer, generation, set), true)
	}
	waitingForOffer := func(t *testing.T, conn *peerConn, generation Id, set bool) {
		err := conn.ReceiveSignalFromPeer(
			&protocol.ExchangeSignal{SignalType: protocol.SignalType_WaitingForSdpOffer},
			generation,
			set,
		)
		AssertEqual(t, err, nil)
	}
	assertCanceled := func(t *testing.T, ctx context.Context, want bool, message string) {
		select {
		case <-ctx.Done():
			if !want {
				t.Fatal(message)
			}
		default:
			if want {
				t.Fatal(message)
			}
		}
	}

	t.Run("same generation is a stale duplicate", func(t *testing.T) {
		conn, ctx := newNegotiatedConn()
		negotiated := NewId()
		negotiate(t, conn, negotiated, true)
		waitingForOffer(t, conn, negotiated, true)
		assertCanceled(t, ctx, false,
			"a delayed WaitingForSdpOffer from the negotiated generation canceled the connection")
	})

	t.Run("restarted peer cancels for a fresh negotiation", func(t *testing.T) {
		conn, ctx := newNegotiatedConn()
		negotiate(t, conn, NewId(), true)
		waitingForOffer(t, conn, NewId(), true)
		assertCanceled(t, ctx, true,
			"a WaitingForSdpOffer from a restarted peer did not cancel")
	})

	t.Run("restarted peer whose answer arrives first still cancels", func(t *testing.T) {
		conn, ctx := newNegotiatedConn()
		negotiate(t, conn, NewId(), true)
		restarted := NewId()
		// An answer that arrives after one is recorded is dropped.
		err := conn.ReceiveSignalFromPeer(
			&protocol.ExchangeSignal{SignalType: protocol.SignalType_SdpAnswer},
			restarted,
			true,
		)
		AssertEqual(t, err, nil)
		waitingForOffer(t, conn, restarted, true)
		assertCanceled(t, ctx, true,
			"a dropped answer from a restarted peer made its WaitingForSdpOffer look stale")
	})

	t.Run("peer without a generation keeps the legacy cancel", func(t *testing.T) {
		conn, ctx := newNegotiatedConn()
		waitingForOffer(t, conn, Id{}, false)
		assertCanceled(t, ctx, true,
			"a WaitingForSdpOffer from an older peer without a generation did not cancel")
	})

	t.Run("waiting while the offer is outstanding resends the offer", func(t *testing.T) {
		sender := &captureSignalSender{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		offer := &protocol.ExchangeSignal{SignalType: protocol.SignalType_SdpOffer, Sdp: []byte("cached-offer")}
		conn := &peerConn{
			ctx:          ctx,
			cancel:       cancel,
			log:          NewNoopLogger(),
			active:       true,
			generation:   NewId(),
			signalSender: sender,
			offer:        offer,
		}
		waitingForOffer(t, conn, NewId(), true)
		AssertEqual(t, len(sender.frames), 1)
		message, err := FromFrame(sender.frames[0])
		AssertEqual(t, err, nil)
		signals := message.(*protocol.ExchangeSignals)
		AssertEqual(t, len(signals.Signals), 1)
		AssertEqual(t, signals.Signals[0].SignalType, protocol.SignalType_SdpOffer)
		if !bytes.Equal(signals.Signals[0].Sdp, offer.Sdp) {
			t.Fatal("the resent signal is not the cached offer")
		}
		assertCanceled(t, ctx, false, "an outstanding offer was canceled instead of re-sent")
	})
}

// TestPeerConnSignalsCarrySenderGeneration pins the wire field the restart
// detection depends on. Older peers omit and ignore it.
func TestPeerConnSignalsCarrySenderGeneration(t *testing.T) {
	sender := &captureSignalSender{}
	conn := &peerConn{
		key:          peerConnKey{PeerId: NewId(), StreamId: NewId()},
		sourceId:     NewId(),
		generation:   NewId(),
		signalSender: sender,
		log:          NewNoopLogger(),
	}
	conn.sendSignal(&protocol.ExchangeSignal{SignalType: protocol.SignalType_WaitingForSdpOffer})

	AssertEqual(t, len(sender.frames), 1)
	message, err := FromFrame(sender.frames[0])
	AssertEqual(t, err, nil)
	signals := message.(*protocol.ExchangeSignals)
	senderGenerationId, err := IdFromBytes(signals.SenderGenerationId)
	AssertEqual(t, err, nil)
	AssertEqual(t, senderGenerationId, conn.generation)
}

type captureSignalSender struct {
	paths  []TransferPath
	frames []*protocol.Frame
}

func (self *captureSignalSender) SendSignal(path TransferPath, frame *protocol.Frame) {
	self.paths = append(self.paths, path)
	self.frames = append(self.frames, frame)
}

// TestWebRtcMessageRoundTrip verifies the P2P transport's native message
// framing: the detached data channel is message-oriented (one Write becomes one
// SCTP message the peer reads back whole), so consecutive TransferFrames of
// varied sizes must each arrive intact and in order with no length prefix. The
// receive side mirrors P2pReceiveTransport: read each whole message into one
// reused buffer, then copy out the exact bytes.
func TestWebRtcMessageRoundTrip(t *testing.T) {
	// Real ICE negotiation against the public STUN servers in
	// DefaultWebRtcSettings, so this depends on third-party network reachability
	// from the runner. Skipped in short mode like the package's other
	// integration tests; it failed intermittently in CI and was masked by the
	// test job's blanket retry.
	if testing.Short() {
		t.Skip("skipping testing in short mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	settingsA := DefaultWebRtcSettings()
	// same-host: untrusted private candidates are refused
	settingsA.UseLoopbackOnlyIceInterfaces = true
	settingsB := DefaultWebRtcSettings()
	// same-host: untrusted private candidates are refused
	settingsB.UseLoopbackOnlyIceInterfaces = true

	signalPipeA := newSignalPipe(nil)
	signalPipeB := newSignalPipe(nil)

	webRtcManagerA := NewWebRtcManager(ctx, signalPipeA, settingsA)
	webRtcManagerB := NewWebRtcManager(ctx, signalPipeB, settingsB)

	signalPipeA.signalReceiver = webRtcManagerB
	signalPipeB.signalReceiver = webRtcManagerA

	peerIdA := NewId()
	peerIdB := NewId()
	streamId := NewId()

	connA, err := webRtcManagerA.NewP2pConnActive(ctx, NewTransferPath(peerIdA, peerIdB, streamId))
	assert.Equal(t, err, nil)
	defer connA.Close()

	connB, err := webRtcManagerB.NewP2pConnPassive(ctx, NewTransferPath(peerIdB, peerIdA, streamId))
	assert.Equal(t, err, nil)
	defer connB.Close()

	sizes := []int{1, 100, 255, 256, 257, 1000, int(kib(4))}
	messages := make([][]byte, len(sizes))
	for i, size := range sizes {
		m := make([]byte, size)
		for j := range m {
			m[j] = byte((i*31 + j) % 256)
		}
		messages[i] = m
	}

	readErr := make(chan error, 1)
	go func() {
		// mirror the receive transport: one reused read buffer, copy out the
		// exact bytes of each whole message.
		readBuf := make([]byte, int(kib(4)))
		for i := range messages {
			n, err := connB.Read(readBuf)
			if err != nil {
				readErr <- fmt.Errorf("read %d: %w", i, err)
				return
			}
			got := make([]byte, n)
			copy(got, readBuf[:n])
			if !bytes.Equal(got, messages[i]) {
				readErr <- fmt.Errorf("frame %d mismatch (got %d bytes, want %d)", i, n, len(messages[i]))
				return
			}
		}
		readErr <- nil
	}()

	for i := range messages {
		if _, err := connA.Write(messages[i]); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	select {
	case <-ctx.Done():
		t.Fatal("timeout waiting for frames")
	case err := <-readErr:
		assert.Equal(t, err, nil)
	}
}

func TestClientSignalReceiverCoalescesAdjacentCandidatesOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	source := SourceId(NewId())
	streamId := NewId()
	receiver := &clientSignalReceiver{
		ctx:          ctx,
		cancel:       cancel,
		queueLimit:   8,
		queueMonitor: NewMonitor(),
		spaceMonitor: NewMonitor(),
	}

	candidateFrame := func(candidate string) *protocol.Frame {
		messageBytes, err := ProtoMarshal(&protocol.ExchangeSignals{
			StreamId: streamId.Bytes(),
			Signals: []*protocol.ExchangeSignal{
				{
					SignalType:   protocol.SignalType_IceCandidate,
					IceCandidate: []byte(candidate),
				},
			},
		})
		assert.Equal(t, err, nil)
		return &protocol.Frame{
			MessageType:  protocol.MessageType_TransferExchangeSignals,
			MessageBytes: messageBytes,
		}
	}

	sdpFrame := func(sdp string) *protocol.Frame {
		messageBytes, err := ProtoMarshal(&protocol.ExchangeSignals{
			StreamId: streamId.Bytes(),
			Signals: []*protocol.ExchangeSignal{
				{
					SignalType: protocol.SignalType_SdpOffer,
					Sdp:        []byte(sdp),
				},
			},
		})
		assert.Equal(t, err, nil)
		return &protocol.Frame{
			MessageType:  protocol.MessageType_TransferExchangeSignals,
			MessageBytes: messageBytes,
		}
	}

	frames := []*protocol.Frame{
		candidateFrame("c1"),
		sdpFrame("sdp"),
		candidateFrame("c2"),
	}
	defer func() {
		for _, frame := range frames {
			MessagePoolReturn(frame.MessageBytes)
		}
	}()

	for _, frame := range frames {
		received, err := newReceivedSignalFrame(source, frame)
		assert.Equal(t, err, nil)
		assert.Equal(t, receiver.enqueue(received), true)
	}

	readSignals := func() []*protocol.ExchangeSignal {
		received := receiver.dequeue()
		assert.NotEqual(t, received, nil)
		defer received.Close()
		err := received.prepareFrame()
		assert.Equal(t, err, nil)
		exchangeSignals := &protocol.ExchangeSignals{}
		err = ProtoUnmarshal(received.frame.MessageBytes, exchangeSignals)
		assert.Equal(t, err, nil)
		return exchangeSignals.Signals
	}

	signals := readSignals()
	assert.Equal(t, len(signals), 1)
	assert.Equal(t, signals[0].SignalType, protocol.SignalType_IceCandidate)
	assert.Equal(t, string(signals[0].IceCandidate), "c1")

	signals = readSignals()
	assert.Equal(t, len(signals), 1)
	assert.Equal(t, signals[0].SignalType, protocol.SignalType_SdpOffer)
	assert.Equal(t, string(signals[0].Sdp), "sdp")

	signals = readSignals()
	assert.Equal(t, len(signals), 1)
	assert.Equal(t, signals[0].SignalType, protocol.SignalType_IceCandidate)
	assert.Equal(t, string(signals[0].IceCandidate), "c2")
}

func TestClientSignalReceiverCoalescesAdjacentCandidates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	source := SourceId(NewId())
	streamId := NewId()
	receiver := &clientSignalReceiver{
		ctx:          ctx,
		cancel:       cancel,
		queueLimit:   8,
		queueMonitor: NewMonitor(),
		spaceMonitor: NewMonitor(),
	}

	candidateFrame := func(candidate string) *protocol.Frame {
		messageBytes, err := ProtoMarshal(&protocol.ExchangeSignals{
			StreamId: streamId.Bytes(),
			Signals: []*protocol.ExchangeSignal{
				{
					SignalType:   protocol.SignalType_IceCandidate,
					IceCandidate: []byte(candidate),
				},
			},
		})
		assert.Equal(t, err, nil)
		return &protocol.Frame{
			MessageType:  protocol.MessageType_TransferExchangeSignals,
			MessageBytes: messageBytes,
		}
	}

	frames := []*protocol.Frame{
		candidateFrame("c1"),
		candidateFrame("c2"),
	}
	defer func() {
		for _, frame := range frames {
			MessagePoolReturn(frame.MessageBytes)
		}
	}()

	for _, frame := range frames {
		received, err := newReceivedSignalFrame(source, frame)
		assert.Equal(t, err, nil)
		assert.Equal(t, receiver.enqueue(received), true)
	}

	received := receiver.dequeue()
	assert.NotEqual(t, received, nil)
	defer received.Close()
	err := received.prepareFrame()
	assert.Equal(t, err, nil)
	exchangeSignals := &protocol.ExchangeSignals{}
	err = ProtoUnmarshal(received.frame.MessageBytes, exchangeSignals)
	assert.Equal(t, err, nil)
	assert.Equal(t, len(exchangeSignals.Signals), 2)
	assert.Equal(t, string(exchangeSignals.Signals[0].IceCandidate), "c1")
	assert.Equal(t, string(exchangeSignals.Signals[1].IceCandidate), "c2")
}

type signalPipe struct {
	stateLock      sync.Mutex
	signalReceiver SignalReceiver
}

func newSignalPipe(signalReceiver SignalReceiver) *signalPipe {
	return &signalPipe{
		signalReceiver: signalReceiver,
	}
}

func (self *signalPipe) SetSignalReceiver(signalReceiver SignalReceiver) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.signalReceiver = signalReceiver
}

func (self *signalPipe) SignalReceiver() SignalReceiver {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.signalReceiver
}

func (self *signalPipe) SendSignal(path TransferPath, signal *protocol.Frame) {
	signalReceiver := self.SignalReceiver()
	if signalReceiver != nil {
		fmt.Printf("[signal]%s (%s)\n", path, signal.MessageType)
		signalReceiver.ReceiveSignal(path.SourceMask(), signal)
	} else {
		fmt.Printf("[signal]drop %s (%s)\n", path, signal.MessageType)

	}
}

type chanSignalSender chan *protocol.Frame

func (self chanSignalSender) SendSignal(path TransferPath, frame *protocol.Frame) {
	self <- frame
}

// A restarted passive peer can receive a delayed copy of the active side's
// offer before its own Run starts. It still has to announce itself: its answer
// is dropped by an active side that already holds one, so the announcement is
// what makes that side start over.
func TestPeerConnPassiveAnnouncesEvenWithAnEarlyOffer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sender := make(chanSignalSender, 16)
	settings := DefaultWebRtcSettings()
	settings.IceServerPoolUrls = nil
	settings.UseLoopbackOnlyIceInterfaces = true
	conn, err := newPeerConn(ctx, peerConnKey{PeerId: NewId(), StreamId: NewId()}, NewId(), false, sender, settings)
	AssertEqual(t, err, nil)
	conn.setOfferSignal(&protocol.ExchangeSignal{SignalType: protocol.SignalType_SdpOffer})
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn.Run()
	}()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case frame := <-sender:
		message, err := FromFrame(frame)
		AssertEqual(t, err, nil)
		signals := message.(*protocol.ExchangeSignals)
		AssertEqual(t, signals.Signals[0].SignalType, protocol.SignalType_WaitingForSdpOffer)
	case <-time.After(5 * time.Second):
		t.Fatal("a passive peer with an early offer did not announce itself")
	}
}

// pionTestLog records every line routed through the shared Logger, tagged by
// the level it arrived on, so tests can assert what a peer connection emits.
type pionTestLog struct {
	mu    sync.Mutex
	lines []string
}

func (self *pionTestLog) add(line string) {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.lines = append(self.lines, line)
}

func (self *pionTestLog) snapshot() []string {
	self.mu.Lock()
	defer self.mu.Unlock()
	return append([]string(nil), self.lines...)
}

func (self *pionTestLog) Info(args ...any) { self.add("info " + fmt.Sprint(args...)) }
func (self *pionTestLog) Infof(format string, args ...any) {
	self.add("info " + fmt.Sprintf(format, args...))
}
func (self *pionTestLog) Warningf(format string, args ...any) {
	self.add("warn " + fmt.Sprintf(format, args...))
}
func (self *pionTestLog) Errorf(format string, args ...any) {
	self.add("error " + fmt.Sprintf(format, args...))
}
func (self *pionTestLog) V(level int32) Verbose {
	return &pionTestVerbose{log: self, prefix: fmt.Sprintf("v%d ", level)}
}

type pionTestVerbose struct {
	log    *pionTestLog
	prefix string
}

func (self *pionTestVerbose) Enabled() bool    { return true }
func (self *pionTestVerbose) Info(args ...any) { self.log.add(self.prefix + fmt.Sprint(args...)) }
func (self *pionTestVerbose) Infof(format string, args ...any) {
	self.log.add(self.prefix + fmt.Sprintf(format, args...))
}

func TestPionLoggerErrorOnlyHidesCandidateLogs(t *testing.T) {
	log := &pionTestLog{}
	full := &pionLeveledLogger{log: log, scope: "ice"}
	full.Trace("trace 198.51.100.7:443")
	full.Debug("debug 198.51.100.7:443")
	full.Info("info 198.51.100.7:443")
	full.Warn("warn 198.51.100.7:443")
	full.Error("error kept")
	if lines := log.snapshot(); len(lines) != 5 {
		t.Fatalf("normal logger emitted %d lines, want 5: %v", len(lines), lines)
	}

	quietLog := &pionTestLog{}
	quiet := &pionLeveledLogger{log: quietLog, scope: "ice", errorOnly: true}
	quiet.Trace("trace 198.51.100.7:443")
	quiet.Tracef("trace %s", "198.51.100.7:443")
	quiet.Debug("debug 198.51.100.7:443")
	quiet.Debugf("debug %s", "198.51.100.7:443")
	quiet.Info("info 198.51.100.7:443")
	quiet.Infof("info %s", "198.51.100.7:443")
	quiet.Warn("warn 198.51.100.7:443")
	quiet.Warnf("warn %s", "198.51.100.7:443")
	quiet.Error("error kept")
	quiet.Errorf("error %s", "kept")
	lines := quietLog.snapshot()
	if len(lines) != 2 {
		t.Fatalf("error-only logger emitted %d lines, want the 2 errors: %v", len(lines), lines)
	}
	for _, line := range lines {
		if strings.Contains(line, "198.51.100.7") {
			t.Fatalf("error-only logger emitted a candidate address: %q", line)
		}
	}
}

func TestExtenderCarrierPeerConnectionHidesPionBelowError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	gather := func(t *testing.T, settings *WebRtcSettings, options ...webRtcPeerConnectionOption) {
		pc, cancelResolve, err := createWebRtcPeerConnection(ctx, false, settings, options...)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			cancelResolve()
			_ = pc.Close()
		}()
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			t.Fatal(err)
		}
		gatherComplete := webrtc.GatheringCompletePromise(pc)
		if err := pc.SetLocalDescription(offer); err != nil {
			t.Fatal(err)
		}
		<-gatherComplete
	}

	quietLog := &pionTestLog{}
	quietSettings := DefaultWebRtcExtenderSettings()
	quietSettings.Log = quietLog
	quietSettings.UseLoopbackOnlyIceInterfaces = true
	quietSettings.IceServerUrls = nil
	quietSettings.IceServerPoolUrls = nil
	carrier := NewWebRtcExtenderCarrier(ctx, quietSettings, nil)
	defer carrier.Close()
	pc, cancelResolve, err := carrier.newPeerConnection()
	if err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gatherComplete := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gatherComplete
	cancelResolve()
	_ = pc.Close()
	if lines := quietLog.snapshot(); len(lines) != 0 {
		t.Fatalf("the extender carrier emitted pion logs below error: %v", lines)
	}

	controlLog := &pionTestLog{}
	controlSettings := DefaultWebRtcExtenderSettings()
	controlSettings.Log = controlLog
	controlSettings.UseLoopbackOnlyIceInterfaces = true
	controlSettings.IceServerUrls = nil
	controlSettings.IceServerPoolUrls = nil
	gather(t, controlSettings)
	if lines := controlLog.snapshot(); len(lines) == 0 {
		t.Fatal("the control peer connection emitted no pion logs; the test cannot observe them")
	}
}
