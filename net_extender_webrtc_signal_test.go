//go:build !js

package connect

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/urnetwork/connect/protocol"
)

// Tests of the carrier's exchange signaling (EXTENDER.md S,
// net_extender_webrtc_signal.go): two managers bridged by an in-memory signal
// sender that delivers each frame to the destination manager's receive path,
// exactly as the exchange does, so what is proved is the manager's own
// routing of flagged frames. The pure tests use a fake answerer and no pion;
// the last one runs the real carrier over the virtual network.

// testSignalBridge routes frames between managers by client id.
type testSignalBridge struct {
	lock     sync.Mutex
	managers map[Id]*WebRtcManager
	// runs after each delivery, with the frame already applied
	afterDeliver func(fromId Id, toId Id)
	undelivered  atomic.Int32
}

func newTestSignalBridge() *testSignalBridge {
	return &testSignalBridge{managers: map[Id]*WebRtcManager{}}
}

func (self *testSignalBridge) manager(id Id) *WebRtcManager {
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.managers[id]
}

// Installation and delivery can overlap when an earlier offer is answering.
func (self *testSignalBridge) setAfterDeliver(afterDeliver func(fromId Id, toId Id)) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.afterDeliver = afterDeliver
}

// A manager that gathers from no public STUN server.
func newTestWebRtcManager(t *testing.T, ctx context.Context, signalSender SignalSender, settings *WebRtcSettings) *WebRtcManager {
	t.Helper()
	settings.IceServerPoolUrls = nil
	return NewWebRtcManager(ctx, signalSender, settings)
}

// Builds one manager on the bridge under its own id.
func (self *testSignalBridge) newManager(t *testing.T, ctx context.Context, configure func(settings *WebRtcSettings)) (*WebRtcManager, Id) {
	t.Helper()
	id := NewId()
	settings := DefaultWebRtcSettings()
	settings.Log = NewNoopLogger()
	if configure != nil {
		configure(settings)
	}
	manager := newTestWebRtcManager(t, ctx, &testSignalSender{bridge: self, selfId: id}, settings)
	func() {
		self.lock.Lock()
		defer self.lock.Unlock()
		self.managers[id] = manager
	}()
	return manager, id
}

// testSignalSender is one manager's SignalSender on the bridge. It consumes
// the frame as the client sender does.
type testSignalSender struct {
	bridge *testSignalBridge
	selfId Id
}

func (self *testSignalSender) SendSignal(path TransferPath, signal *protocol.Frame) {
	self.sendExtenderSignal(path.DestinationId, signal)
}

func (self *testSignalSender) sendExtenderSignal(destinationId Id, signal *protocol.Frame, opts ...any) {
	defer MessagePoolReturn(signal.MessageBytes)
	manager := self.bridge.manager(destinationId)
	if manager == nil {
		self.bridge.undelivered.Add(1)
		return
	}
	_ = manager.ReceiveSignal(
		TransferPath{SourceId: self.selfId, DestinationId: destinationId},
		signal,
	)
	afterDeliver := func() func(Id, Id) {
		self.bridge.lock.Lock()
		defer self.bridge.lock.Unlock()
		return self.bridge.afterDeliver
	}()
	if afterDeliver != nil {
		afterDeliver(self.selfId, destinationId)
	}
}

// testOfferAnswerer answers with a fixed description, optionally holding
// each answer until released.
type testOfferAnswerer struct {
	answer  webrtc.SessionDescription
	err     error
	offers  chan webrtc.SessionDescription
	release chan struct{}
	// when set, each answer holds its session slot until this closes
	done  chan struct{}
	calls atomic.Int32
}

func newTestOfferAnswerer() *testOfferAnswerer {
	return &testOfferAnswerer{
		answer: webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: "v=0\r\ns=answer\r\n"},
		offers: make(chan webrtc.SessionDescription, 8),
	}
}

func (self *testOfferAnswerer) AnswerWebRtcExtenderOffer(
	ctx context.Context,
	offer webrtc.SessionDescription,
) (webrtc.SessionDescription, <-chan struct{}, error) {
	self.calls.Add(1)
	self.offers <- offer
	if self.release != nil {
		select {
		case <-self.release:
		case <-ctx.Done():
			return webrtc.SessionDescription{}, nil, ctx.Err()
		}
	}
	if self.err != nil {
		return webrtc.SessionDescription{}, nil, self.err
	}
	if self.done != nil {
		return self.answer, self.done, nil
	}
	done := make(chan struct{})
	close(done)
	return self.answer, done, nil
}

var testOffer = webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: "v=0\r\ns=offer\r\n"}

// Root cause: without a rendezvous the carrier has no way to reach an
// extender. Observable: an offer sent to the extender's id through the
// exchange path comes back answered, and the extender saw exactly the offer
// the dialer sent.
func TestWebRtcExtenderSignalingAnswersAFlaggedOffer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bridge := newTestSignalBridge()
	dialer, _ := bridge.newManager(t, ctx, nil)
	extender, extenderId := bridge.newManager(t, ctx, nil)
	answerer := newTestOfferAnswerer()
	extender.SetExtenderCarrierAnswerer(answerer)

	answer, err := dialer.ExtenderCarrierExchanger(extenderId).ExchangeOffer(ctx, testOffer)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if answer.Type != webrtc.SDPTypeAnswer || answer.SDP != answerer.answer.SDP {
		t.Fatalf("answer = %+v, want the extender's", answer)
	}
	offer := <-answerer.offers
	if offer.Type != webrtc.SDPTypeOffer || offer.SDP != testOffer.SDP {
		t.Fatalf("the extender saw offer %+v", offer)
	}
	if stats := extender.ExtenderCarrierSignalingStats(); stats != (WebRtcExtenderSignalingStats{}) {
		t.Fatalf("extender stats = %+v, want nothing refused", stats)
	}
	if stats := dialer.ExtenderCarrierSignalingStats(); stats != (WebRtcExtenderSignalingStats{}) {
		t.Fatalf("dialer stats = %+v, want nothing refused", stats)
	}
	if bridge.undelivered.Load() != 0 {
		t.Fatalf("undelivered frames = %d", bridge.undelivered.Load())
	}
}

// A client that is not an extender declines every offer: nothing is sent
// back, the refusal is counted, and the dialer ends on its own context.
func TestWebRtcExtenderSignalingDeclinesWithoutAnAnswerer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bridge := newTestSignalBridge()
	dialer, _ := bridge.newManager(t, ctx, nil)
	extender, extenderId := bridge.newManager(t, ctx, nil)

	dialCtx, dialCancel := context.WithCancel(ctx)
	defer dialCancel()
	bridge.setAfterDeliver(func(fromId Id, toId Id) {
		if toId == extenderId {
			// the offer has been applied and declined; nothing will answer
			dialCancel()
		}
	})
	_, err := dialer.ExtenderCarrierExchanger(extenderId).ExchangeOffer(dialCtx, testOffer)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the dialer's cancellation", err)
	}
	stats := extender.ExtenderCarrierSignalingStats()
	if stats.UnansweredOfferCount != 1 || stats.DroppedOfferCount != 0 {
		t.Fatalf("extender stats = %+v, want one unanswered offer", stats)
	}
}

// Root cause: an answer gathers candidates for seconds, so unbounded offers
// would pile up goroutines and peer connections on an extender. Observable:
// past the concurrency bound an offer is dropped and counted while the
// admitted one still completes.
func TestWebRtcExtenderSignalingBoundsTheAnswersInFlight(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bridge := newTestSignalBridge()
	dialer, _ := bridge.newManager(t, ctx, nil)
	extender, extenderId := bridge.newManager(t, ctx, func(settings *WebRtcSettings) {
		settings.ExtenderCarrierAnswerConcurrency = 1
	})
	answerer := newTestOfferAnswerer()
	answerer.release = make(chan struct{})
	extender.SetExtenderCarrierAnswerer(answerer)

	firstDone := make(chan error, 1)
	go func() {
		_, err := dialer.ExtenderCarrierExchanger(extenderId).ExchangeOffer(ctx, testOffer)
		firstDone <- err
	}()
	// the first offer holds the one worker
	<-answerer.offers

	secondCtx, secondCancel := context.WithCancel(ctx)
	defer secondCancel()
	bridge.setAfterDeliver(func(fromId Id, toId Id) {
		if toId == extenderId {
			secondCancel()
		}
	})
	_, err := dialer.ExtenderCarrierExchanger(extenderId).ExchangeOffer(secondCtx, testOffer)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("second offer err = %v, want the dialer's cancellation", err)
	}
	if stats := extender.ExtenderCarrierSignalingStats(); stats.DroppedOfferCount != 1 {
		t.Fatalf("extender stats = %+v, want one dropped offer", stats)
	}
	if answerer.calls.Load() != 1 {
		t.Fatalf("answerer calls = %d, want the admitted offer only", answerer.calls.Load())
	}

	close(answerer.release)
	if err := <-firstDone; err != nil {
		t.Fatalf("the admitted offer failed: %v", err)
	}
}

// Root cause: the answer concurrency only bounded the CPU spent producing an
// answer, not live peer connections, so offers past a session bound could
// pile up hundreds of open peer connections and sockets. Observable: with one
// answered session allowed, a second offer is dropped while the first
// session's peer connection is still held, and admitted again once it is
// released.
func TestWebRtcExtenderSignalingHoldsAnsweredSessionsUntilReleased(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bridge := newTestSignalBridge()
	dialer, _ := bridge.newManager(t, ctx, nil)
	extender, extenderId := bridge.newManager(t, ctx, func(settings *WebRtcSettings) {
		settings.ExtenderCarrierMaxAnsweredSessions = 1
	})
	answerer := newTestOfferAnswerer()
	answerer.done = make(chan struct{})
	extender.SetExtenderCarrierAnswerer(answerer)

	if _, err := dialer.ExtenderCarrierExchanger(extenderId).ExchangeOffer(ctx, testOffer); err != nil {
		t.Fatalf("first offer: %v", err)
	}
	if count := testAnsweredSessionCount(extender); count != 1 {
		t.Fatalf("answered sessions after the reply = %d, want the held session", count)
	}

	secondCtx, secondCancel := context.WithCancel(ctx)
	defer secondCancel()
	bridge.setAfterDeliver(func(fromId Id, toId Id) {
		if toId == extenderId {
			secondCancel()
		}
	})
	if _, err := dialer.ExtenderCarrierExchanger(extenderId).ExchangeOffer(secondCtx, testOffer); !errors.Is(err, context.Canceled) {
		t.Fatalf("second offer err = %v, want the dialer's cancellation", err)
	}
	bridge.setAfterDeliver(nil)
	if stats := extender.ExtenderCarrierSignalingStats(); stats.DroppedOfferCount != 1 {
		t.Fatalf("extender stats = %+v, want one dropped offer", stats)
	}
	if calls := answerer.calls.Load(); calls != 1 {
		t.Fatalf("answerer calls = %d, want the held session only", calls)
	}

	close(answerer.done)
	waitForTestAnsweredSessionCount(t, extender, 0)
	if _, err := dialer.ExtenderCarrierExchanger(extenderId).ExchangeOffer(ctx, testOffer); err != nil {
		t.Fatalf("offer after release: %v", err)
	}
	if calls := answerer.calls.Load(); calls != 2 {
		t.Fatalf("answerer calls = %d, want the released offer admitted", calls)
	}
}

// Root cause: one source could fill the whole answer bound and starve every
// other dialer. Observable: with one session per source, a second offer from
// the same source is dropped while another source's offer is admitted.
func TestWebRtcExtenderSignalingBoundsAnsweredSessionsPerSource(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bridge := newTestSignalBridge()
	dialerA, _ := bridge.newManager(t, ctx, nil)
	dialerB, _ := bridge.newManager(t, ctx, nil)
	extender, extenderId := bridge.newManager(t, ctx, func(settings *WebRtcSettings) {
		settings.ExtenderCarrierMaxAnsweredSessions = 2
		settings.ExtenderCarrierMaxAnsweredSessionsPerSource = 1
	})
	answerer := newTestOfferAnswerer()
	answerer.done = make(chan struct{})
	extender.SetExtenderCarrierAnswerer(answerer)

	if _, err := dialerA.ExtenderCarrierExchanger(extenderId).ExchangeOffer(ctx, testOffer); err != nil {
		t.Fatalf("source A first offer: %v", err)
	}
	dropCtx, dropCancel := context.WithCancel(ctx)
	defer dropCancel()
	bridge.setAfterDeliver(func(fromId Id, toId Id) {
		if toId == extenderId {
			dropCancel()
		}
	})
	if _, err := dialerA.ExtenderCarrierExchanger(extenderId).ExchangeOffer(dropCtx, testOffer); !errors.Is(err, context.Canceled) {
		t.Fatalf("source A second offer err = %v, want the dialer's cancellation", err)
	}
	bridge.setAfterDeliver(nil)
	if _, err := dialerB.ExtenderCarrierExchanger(extenderId).ExchangeOffer(ctx, testOffer); err != nil {
		t.Fatalf("source B offer: %v", err)
	}
	dropCtxB, dropCancelB := context.WithCancel(ctx)
	defer dropCancelB()
	bridge.setAfterDeliver(func(fromId Id, toId Id) {
		if toId == extenderId {
			dropCancelB()
		}
	})
	if _, err := dialerB.ExtenderCarrierExchanger(extenderId).ExchangeOffer(dropCtxB, testOffer); !errors.Is(err, context.Canceled) {
		t.Fatalf("source B second offer err = %v, want the dialer's cancellation", err)
	}
	bridge.setAfterDeliver(nil)
	if stats := extender.ExtenderCarrierSignalingStats(); stats.DroppedOfferCount != 2 {
		t.Fatalf("extender stats = %+v, want two dropped offers", stats)
	}
	if calls := answerer.calls.Load(); calls != 2 {
		t.Fatalf("answerer calls = %d, want one answered session per source", calls)
	}
	close(answerer.done)
	waitForTestAnsweredSessionCount(t, extender, 0)
}

func testAnsweredSessionCount(manager *WebRtcManager) int {
	manager.extenderCarrier.stateLock.Lock()
	defer manager.extenderCarrier.stateLock.Unlock()
	return manager.extenderCarrier.answeredSessionCount
}

func waitForTestAnsweredSessionCount(t *testing.T, manager *WebRtcManager, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for testAnsweredSessionCount(manager) != want {
		if time.Now().After(deadline) {
			t.Fatalf("answered sessions = %d, want %d", testAnsweredSessionCount(manager), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Root cause: the answer failure log printed the raw answerer error at V(1),
// which can quote a client's candidate address from its offer SDP. Observable:
// a failing answer is logged by its closed class and the address text never
// reaches the log.
func TestWebRtcExtenderSignalingLogsAnAnswerErrorByClass(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	log := &captureLogger{enabled: true}
	bridge := newTestSignalBridge()
	_, dialerId := bridge.newManager(t, ctx, nil)
	extender, _ := bridge.newManager(t, ctx, func(settings *WebRtcSettings) {
		settings.Log = log
	})
	answerer := newTestOfferAnswerer()
	answerer.err = errors.New("set extender offer: candidate 198.51.100.7:443 unreachable")
	extender.SetExtenderCarrierAnswerer(answerer)
	answered := make(chan struct{}, 1)
	extender.extenderCarrier.afterAnswerForTest = func() { answered <- struct{}{} }

	frame := webRtcExtenderSignalFrame(NewId(), protocol.SignalType_SdpOffer, []byte(`{"type":"offer","sdp":"v=0"}`))
	defer MessagePoolReturn(frame.MessageBytes)
	if err := extender.receiveSignalWithKey(TransferPath{SourceId: dialerId}, TransferKey{}, frame); err != nil {
		t.Fatal(err)
	}
	<-answered
	log.mu.Lock()
	lines := append([]string(nil), log.info...)
	log.mu.Unlock()
	if len(lines) == 0 {
		t.Fatal("the failed answer was not logged")
	}
	found := false
	for _, line := range lines {
		if strings.Contains(line, "198.51.100.7") || strings.Contains(line, "candidate") {
			t.Fatalf("the answer error leaked its raw text: %q", line)
		}
		if strings.Contains(line, "[extender-webrtc]answer err = answer failed") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the answer error was not logged by class: %v", lines)
	}
}

func TestWebRtcExtenderAnswerErrorClass(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"deadline", fmt.Errorf("set extender answer: %w", context.DeadlineExceeded), "timeout"},
		{"canceled", context.Canceled, "canceled"},
		{"too large", fmt.Errorf("answer: %w", errWebRtcExtenderOfferTooLarge), "offer too large"},
		{"carrier unavailable", ErrWebRtcExtenderCarrierUnavailable, "carrier unavailable"},
		{"unknown", errors.New("candidate 198.51.100.7:443 unreachable"), "answer failed"},
	} {
		if got := webRtcExtenderAnswerErrorClass(tc.err); got != tc.want {
			t.Errorf("%s: class = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Root cause: offers were decoded and handed to SetRemoteDescription with no
// size bound, letting one client force arbitrary parse and gather work.
// Observable: an offer whose encoded SDP is over the signal cap is dropped
// before decoding and counted as a failed answer, and never reaches the
// answerer.
func TestWebRtcExtenderSignalingDropsAnOversizedOffer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bridge := newTestSignalBridge()
	_, dialerId := bridge.newManager(t, ctx, nil)
	extender, _ := bridge.newManager(t, ctx, nil)
	answerer := newTestOfferAnswerer()
	extender.SetExtenderCarrierAnswerer(answerer)
	answered := make(chan struct{}, 1)
	extender.extenderCarrier.afterAnswerForTest = func() { answered <- struct{}{} }

	oversized := []byte(`{"type":"offer","sdp":"` + strings.Repeat("a", maxWebRtcExtenderOfferSignalByteCount) + `"}`)
	frame := webRtcExtenderSignalFrame(NewId(), protocol.SignalType_SdpOffer, oversized)
	defer MessagePoolReturn(frame.MessageBytes)
	if err := extender.receiveSignalWithKey(TransferPath{SourceId: dialerId}, TransferKey{}, frame); err != nil {
		t.Fatal(err)
	}
	<-answered
	if answerer.calls.Load() != 0 {
		t.Fatal("an oversized offer reached the answerer")
	}
	if stats := extender.ExtenderCarrierSignalingStats(); stats.FailedAnswerCount != 1 || stats.DroppedOfferCount != 0 {
		t.Fatalf("extender stats = %+v, want one failed answer", stats)
	}
}

// An answer for a stream no dial is waiting on is dropped and counted; it
// cannot reach a peer connection or a stale waiter.
func TestWebRtcExtenderSignalingDropsAnAnswerNobodyWaitsFor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bridge := newTestSignalBridge()
	dialer, _ := bridge.newManager(t, ctx, nil)
	_, extenderId := bridge.newManager(t, ctx, nil)

	frame := webRtcExtenderSignalFrame(NewId(), protocol.SignalType_SdpAnswer, []byte(`{"type":"answer","sdp":"v=0"}`))
	defer MessagePoolReturn(frame.MessageBytes)
	if err := dialer.receiveSignalWithKey(TransferPath{SourceId: extenderId}, TransferKey{}, frame); err != nil {
		t.Fatalf("receive: %v", err)
	}
	if stats := dialer.ExtenderCarrierSignalingStats(); stats.UnknownAnswerCount != 1 {
		t.Fatalf("dialer stats = %+v, want one unknown answer", stats)
	}
}

// Root cause: the carrier rides the p2p signaling frames, so without the
// flag a p2p offer for an unknown stream could reach the extender's answerer
// and an extender's answerer could capture p2p negotiation. Observable: an
// unflagged offer never reaches the answerer, the flagged one does.
func TestWebRtcExtenderSignalingLeavesP2pOffersToThePeerConnections(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bridge := newTestSignalBridge()
	_, dialerId := bridge.newManager(t, ctx, nil)
	extender, _ := bridge.newManager(t, ctx, nil)
	answerer := newTestOfferAnswerer()
	extender.SetExtenderCarrierAnswerer(answerer)
	answered := make(chan struct{}, 2)
	extender.extenderCarrier.afterAnswerForTest = func() { answered <- struct{}{} }

	p2pFrame := RequireToFrameWithDefaultProtocolVersion(&protocol.ExchangeSignals{
		StreamId: NewId().Bytes(),
		Signals: []*protocol.ExchangeSignal{
			{SignalType: protocol.SignalType_SdpOffer, Sdp: []byte(`{"type":"offer","sdp":"v=0"}`)},
		},
	})
	defer MessagePoolReturn(p2pFrame.MessageBytes)
	if err := extender.receiveSignalWithKey(TransferPath{SourceId: dialerId}, TransferKey{}, p2pFrame); err != nil {
		t.Fatalf("receive the p2p offer: %v", err)
	}
	if answerer.calls.Load() != 0 {
		t.Fatalf("a p2p offer reached the extender answerer")
	}
	if stats := extender.ExtenderCarrierSignalingStats(); stats != (WebRtcExtenderSignalingStats{}) {
		t.Fatalf("extender stats = %+v, want the p2p offer uncounted", stats)
	}

	carrierFrame := webRtcExtenderSignalFrame(NewId(), protocol.SignalType_SdpOffer, []byte(`{"type":"offer","sdp":"v=0"}`))
	defer MessagePoolReturn(carrierFrame.MessageBytes)
	if err := extender.receiveSignalWithKey(TransferPath{SourceId: dialerId}, TransferKey{}, carrierFrame); err != nil {
		t.Fatalf("receive the carrier offer: %v", err)
	}
	<-answered
	if answerer.calls.Load() != 1 {
		t.Fatalf("answerer calls = %d, want the flagged offer", answerer.calls.Load())
	}
}

// A failed answer is counted and sends nothing back.
func TestWebRtcExtenderSignalingCountsAFailedAnswer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bridge := newTestSignalBridge()
	dialer, dialerId := bridge.newManager(t, ctx, nil)
	extender, _ := bridge.newManager(t, ctx, nil)
	answerer := newTestOfferAnswerer()
	answerer.err = errors.New("no interface")
	extender.SetExtenderCarrierAnswerer(answerer)
	answered := make(chan struct{}, 1)
	extender.extenderCarrier.afterAnswerForTest = func() { answered <- struct{}{} }

	frame := webRtcExtenderSignalFrame(NewId(), protocol.SignalType_SdpOffer, []byte(`{"type":"offer","sdp":"v=0"}`))
	defer MessagePoolReturn(frame.MessageBytes)
	if err := extender.receiveSignalWithKey(TransferPath{SourceId: dialerId}, TransferKey{}, frame); err != nil {
		t.Fatal(err)
	}
	<-answered
	if stats := extender.ExtenderCarrierSignalingStats(); stats.FailedAnswerCount != 1 {
		t.Fatalf("extender stats = %+v, want one failed answer", stats)
	}
	if stats := dialer.ExtenderCarrierSignalingStats(); stats.UnknownAnswerCount != 0 {
		t.Fatalf("a failed answer sent something back: %+v", stats)
	}
}

// A dial waiting on an answer ends when its manager closes, not on its
// context alone.
func TestWebRtcExtenderSignalingEndsADialWhenTheManagerCloses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bridge := newTestSignalBridge()
	dialerCtx, closeDialer := context.WithCancel(ctx)
	defer closeDialer()
	dialer, _ := bridge.newManager(t, dialerCtx, nil)
	extender, extenderId := bridge.newManager(t, ctx, nil)
	answerer := newTestOfferAnswerer()
	answerer.release = make(chan struct{})
	extender.SetExtenderCarrierAnswerer(answerer)

	done := make(chan error, 1)
	go func() {
		_, err := dialer.ExtenderCarrierExchanger(extenderId).ExchangeOffer(ctx, testOffer)
		done <- err
	}()
	<-answerer.offers
	closeDialer()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("a dial outlived its manager")
		}
	case <-ctx.Done():
		t.Fatalf("the dial did not end with its manager")
	}
	// a dial on the closed manager is refused at once
	if _, err := dialer.ExtenderCarrierExchanger(extenderId).ExchangeOffer(ctx, testOffer); err == nil {
		t.Fatalf("a closed manager accepted a dial")
	}
}

// The whole rendezvous: the real carrier on both managers, the offer and
// answer crossing the bridged exchange path, and the hello forwarded over the
// data channel that results, behind the simulated NAT (C2a).
func TestWebRtcExtenderCarrierRendezvousOverTheExchangeSignaling(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	nat := newTestWebRtcNat(t)
	operator := newTestWebRtcOperator(t)
	extender := newTestWebRtcExtender(t, operator.Listener.Addr().String())
	bridge := newTestSignalBridge()
	dialerManager, _ := bridge.newManager(t, ctx, nil)
	extenderManager, extenderId := bridge.newManager(t, ctx, nil)

	extenderCarrier := NewWebRtcExtenderCarrier(ctx, testWebRtcCarrierSettings(nat.extenderNet), nil)
	defer extenderCarrier.Close()
	extenderManager.SetExtenderCarrierAnswerer(extenderCarrier.Answerer(extender))

	// the dial side resolves the extender's rendezvous id, as a device does
	// from the record, and signals through its own manager
	dialerCarrier := NewWebRtcExtenderCarrier(
		ctx,
		testWebRtcCarrierSettings(nat.dialerNet),
		func(extenderPublicKey []byte) (WebRtcExtenderOfferExchanger, bool) {
			return dialerManager.ExtenderCarrierExchanger(extenderId), true
		},
	)
	defer dialerCarrier.Close()
	connectSettings := DefaultConnectSettings()
	connectSettings.WebRtcExtenderCarrier = dialerCarrier

	conn, response, err := DialExtender(ctx, connectSettings, &ExtenderConfig{
		Profile:   ExtenderProfile{ConnectMode: ExtenderConnectModeWebRtc, Port: ExtenderTcpPort},
		PublicKey: extender.publicKey,
	}, &ExtenderDial{DestinationHost: testWebRtcDestinationApi, DestinationPort: 443})
	if err != nil {
		t.Fatalf("dial through the exchange signaling: %v", err)
	}
	defer conn.Close()
	if response == nil || len(response.Carriers) != 1 || response.Carriers[0] != ExtenderCarrierWebRtc {
		t.Fatalf("response = %+v", response)
	}
	if clientAddress := testWebRtcHelloThrough(t, ctx, conn); clientAddress != testWebRtcHelloClientIp {
		t.Fatalf("hello client_address = %q", clientAddress)
	}
	if stats := extenderManager.ExtenderCarrierSignalingStats(); stats != (WebRtcExtenderSignalingStats{}) {
		t.Fatalf("extender stats = %+v", stats)
	}
}
