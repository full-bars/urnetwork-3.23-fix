package connect

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sort"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// These tests pin the money accounting on the receive failure paths: close
// reports for each contract, compared with the bytes actually sent and
// delivered. Each contract open charges one byte on both sides (sender
// update(0) and receiver ack(0) both use MinMessageByteCount = 1), so the
// expected report values name that extra byte per contract open explicitly.
//
// Everything runs in a synctest bubble with a simulated clock and a
// deterministic link, so the 60 second send ack timeout, the 90 second receive
// gap timeout and the idle sequence exits are exact.

// moneyOob grants every contract request, signed with the receiver's key.
type moneyOob struct {
	clientId func() Id
	secret   func() []byte
	mu       sync.Mutex
	granted  int
}

func (self *moneyOob) SendControl(frames []*protocol.Frame, callback OobResultFunction) {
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
		stored, err := ProtoMarshal(&protocol.StoredContract{
			ContractId:        NewId().Bytes(),
			TransferByteCount: create.TransferByteCount,
			SourceId:          id.Bytes(),
			DestinationId:     create.DestinationId,
		})
		if err != nil {
			panic(err)
		}
		mac := hmac.New(sha256.New, self.secret())
		mac.Write(stored)
		result, err := ToFrame(&protocol.CreateContractResult{Contract: &protocol.Contract{
			StoredContractBytes: stored,
			StoredContractHmac:  mac.Sum(nil),
			ProvideMode:         protocol.ProvideMode_Network,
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

// moneyTransferFrame decodes a wire TransferFrame in either the current
// TransferFrame.pack/ack form or the legacy Frame carrier form.
func moneyTransferFrame(frameBytes []byte) *protocol.TransferFrame {
	tf := &protocol.TransferFrame{}
	if unmarshalTransferFrame(frameBytes, tf, false) {
		return tf
	}
	if ProtoUnmarshal(frameBytes, tf) == nil {
		return tf
	}
	return nil
}

func moneyTransferPack(tf *protocol.TransferFrame) *protocol.Pack {
	if tf == nil {
		return nil
	}
	if tf.Pack != nil {
		return tf.Pack
	}
	if tf.Frame != nil && tf.Frame.MessageType == protocol.MessageType_TransferPack {
		if p, ok := decodePack(tf.Frame.MessageBytes); ok {
			return p
		}
	}
	return nil
}

func moneyTransferAck(tf *protocol.TransferFrame) *protocol.Ack {
	if tf == nil {
		return nil
	}
	if tf.Ack != nil {
		return tf.Ack
	}
	if tf.Frame != nil && tf.Frame.MessageType == protocol.MessageType_TransferAck {
		a := &protocol.Ack{}
		if ProtoUnmarshal(tf.Frame.MessageBytes, a) == nil {
			return a
		}
	}
	return nil
}

type moneyReport struct {
	acked      ByteCount
	unacked    ByteCount
	checkpoint bool
}

type moneyReports struct {
	mu         sync.Mutex
	seen       map[Id]bool
	byContract map[Id]moneyReport
}

func newMoneyReports() *moneyReports {
	return &moneyReports{
		seen:       map[Id]bool{},
		byContract: map[Id]moneyReport{},
	}
}

// captureMoneyReports reads the close reports a client sends to the platform,
// once per report id, keeping the latest cumulative report per contract.
func captureMoneyReports(ctx context.Context, wg *sync.WaitGroup, client *Client) *moneyReports {
	reports := newMoneyReports()
	sink := make(chan []byte, 1024)
	client.RouteManager().UpdateTransport(newControlBlackholeTransport(), []Route{sink})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case b := <-sink:
				reports.add(b)
			}
		}
	}()
	return reports
}

func (self *moneyReports) add(frameBytes []byte) {
	tf := moneyTransferFrame(frameBytes)
	pack := moneyTransferPack(tf)
	if pack == nil {
		return
	}
	for _, frame := range pack.Frames {
		if frame == nil || frame.MessageType != protocol.MessageType_TransferCloseContract {
			continue
		}
		c := &protocol.CloseContract{}
		if ProtoUnmarshal(frame.MessageBytes, c) != nil {
			continue
		}
		reportId, err := IdFromBytes(c.ReportId)
		if err != nil {
			continue
		}
		contractId, err := IdFromBytes(c.ContractId)
		if err != nil {
			continue
		}
		self.mu.Lock()
		if !self.seen[reportId] {
			self.seen[reportId] = true
			self.byContract[contractId] = moneyReport{
				acked:      ByteCount(c.AckedByteCount),
				unacked:    ByteCount(c.UnackedByteCount),
				checkpoint: c.Checkpoint,
			}
		}
		self.mu.Unlock()
	}
}

func (self *moneyReports) snapshot() map[Id]moneyReport {
	self.mu.Lock()
	defer self.mu.Unlock()
	out := map[Id]moneyReport{}
	for contractId, r := range self.byContract {
		out[contractId] = r
	}
	return out
}

func dumpMoneyReports(reports map[Id]moneyReport) string {
	entries := make(map[string]moneyReport, len(reports))
	keys := make([]string, 0, len(reports))
	for id, report := range reports {
		key := id.String()
		keys = append(keys, key)
		entries[key] = report
	}
	sort.Strings(keys)
	out := ""
	for i, key := range keys {
		if 0 < i {
			out += "; "
		}
		r := entries[key]
		out += fmt.Sprintf("%s acked=%d unacked=%d checkpoint=%v", key, r.acked, r.unacked, r.checkpoint)
	}
	return "{" + out + "}"
}

// moneyClaimInfo is what the up-link observer learned about one sent item.
type moneyClaimInfo struct {
	sequenceId   Id
	isOpen       bool
	isPayload    bool
	contractId   Id
	payloadBytes ByteCount
	tag          uint64
}

// moneyRun is one two-client deterministic run with per-frame filters on the
// up (sender to receiver) and down (receiver to sender) links.
type moneyRun struct {
	t        *testing.T
	ctx      context.Context
	cancel   context.CancelFunc
	wg       *sync.WaitGroup
	sender   *Client
	receiver *Client
	sReports *moneyReports
	rReports *moneyReports

	mu sync.Mutex

	// firstSeqId is the sequence id of the first sender sequence seen.
	firstSeqId  Id
	firstSeqSet bool
	sequenceBy  map[Id]Id // sequence id -> contract id
	items       map[Id]*moneyClaimInfo
	tagContract map[uint64]Id
	tagMessage  map[uint64]Id
	sentPayload map[Id]ByteCount
	delivered   map[Id]ByteCount
	deliveredId map[uint64]bool
	acks        map[Id]bool

	// dropUp returns true when a sender pack is dropped on the up link.
	dropUp func(sequenceId Id, isFirst bool, pack *protocol.Pack) bool
	// dropAck returns true when a receiver ack is dropped on the down link.
	dropAck func(info *moneyClaimInfo) bool
}

func (self *moneyRun) observeUp(frameBytes []byte) {
	pack := moneyTransferPack(moneyTransferFrame(frameBytes))
	if pack == nil {
		return
	}
	messageId, err := IdFromBytes(pack.MessageId)
	if err != nil {
		return
	}
	sequenceId, err := IdFromBytes(pack.SequenceId)
	if err != nil {
		return
	}

	self.mu.Lock()
	defer self.mu.Unlock()

	if !self.firstSeqSet {
		self.firstSeqId = sequenceId
		self.firstSeqSet = true
	}
	if _, ok := self.items[messageId]; ok {
		return
	}

	contractId, hasContract := self.sequenceBy[sequenceId]
	if !hasContract && pack.ContractFrame != nil {
		contract := &protocol.Contract{}
		stored := &protocol.StoredContract{}
		if ProtoUnmarshal(pack.ContractFrame.MessageBytes, contract) == nil &&
			ProtoUnmarshal(contract.StoredContractBytes, stored) == nil {
			if id, err := IdFromBytes(stored.ContractId); err == nil {
				contractId = id
				self.sequenceBy[sequenceId] = contractId
				hasContract = true
			}
		}
	}
	info := &moneyClaimInfo{
		sequenceId: sequenceId,
		contractId: contractId,
	}
	if pack.ContractFrame != nil {
		info.isOpen = true
	}
	var payload ByteCount
	for _, frame := range pack.Frames {
		if frame == nil || frame.MessageType != protocol.MessageType_TestSimpleMessage {
			continue
		}
		info.isPayload = true
		payload += ByteCount(len(frame.MessageBytes))
		if 8 <= len(frame.MessageBytes) {
			tag := binary.BigEndian.Uint64(frame.MessageBytes)
			info.tag = tag
			if hasContract {
				self.tagContract[tag] = contractId
			}
			self.tagMessage[tag] = messageId
		}
	}
	info.payloadBytes = payload
	self.items[messageId] = info
	if payload > 0 && hasContract {
		self.sentPayload[contractId] += payload
	}
}

func (self *moneyRun) shouldDropUp(frameBytes []byte) bool {
	if self.dropUp == nil {
		return false
	}
	pack := moneyTransferPack(moneyTransferFrame(frameBytes))
	if pack == nil {
		return false
	}
	sequenceId, err := IdFromBytes(pack.SequenceId)
	if err != nil {
		return false
	}
	self.mu.Lock()
	isFirst := self.firstSeqSet && sequenceId == self.firstSeqId
	self.mu.Unlock()
	return self.dropUp(sequenceId, isFirst, pack)
}

func (self *moneyRun) shouldDropAck(frameBytes []byte) bool {
	ack := moneyTransferAck(moneyTransferFrame(frameBytes))
	if ack == nil {
		return false
	}
	messageId, err := IdFromBytes(ack.MessageId)
	if err != nil {
		return false
	}
	self.mu.Lock()
	info := self.items[messageId]
	self.acks[messageId] = true
	self.mu.Unlock()
	if info == nil {
		return false
	}
	if self.dropAck == nil {
		return false
	}
	return self.dropAck(info)
}

func (self *moneyRun) sameAsFirstSequence(sequenceId Id) bool {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.firstSeqSet && sequenceId == self.firstSeqId
}

func newMoneyRun(t *testing.T, hold ByteCount) *moneyRun {
	ctx, cancel := context.WithCancel(context.Background())
	wg := &sync.WaitGroup{}
	run := &moneyRun{
		t:           t,
		ctx:         ctx,
		cancel:      cancel,
		wg:          wg,
		sequenceBy:  map[Id]Id{},
		items:       map[Id]*moneyClaimInfo{},
		tagContract: map[uint64]Id{},
		tagMessage:  map[uint64]Id{},
		sentPayload: map[Id]ByteCount{},
		delivered:   map[Id]ByteCount{},
		deliveredId: map[uint64]bool{},
		acks:        map[Id]bool{},
	}

	makeClient := func(oob OutOfBandControl) *Client {
		settings := DefaultClientSettings()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.ControlPingTimeout = 0
		settings.Log = NewNoopLogger()
		settings.SendBufferSettings.ResendQueueMaxByteCount = mib(4)
		settings.SendBufferSettings.IdleTimeout = 20 * time.Second
		settings.SendBufferSettings.AckTimeout = 60 * time.Second
		settings.ReceiveBufferSettings.IdleTimeout = 40 * time.Second
		// longer than the 60 second send ack timeout, so the ack timeout is
		// what ends a stalled sender sequence before the receiver gap does
		settings.ReceiveBufferSettings.GapTimeout = 90 * time.Second
		settings.ReceiveBufferSettings.ReceiveQueueMaxByteCount = hold
		settings.ContractManagerSettings.NetworkEventTimeEnableContracts = time.Time{}
		settings.ContractManagerSettings.NetworkEventTimeChangeHmac = time.Time{}
		settings.ContractManagerSettings.InitialContractTransferByteCount = mib(1)
		settings.ContractManagerSettings.StandardContractTransferByteCount = mib(1)
		return NewClient(ctx, NewId(), oob, settings)
	}

	receiver := makeClient(NewNoContractClientOob())
	receiver.ContractManager().SetProvideModes(map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true})
	oob := &moneyOob{}
	sender := makeClient(oob)
	oob.clientId = sender.ClientId
	oob.secret = func() []byte {
		return receiver.ContractManager().RequireProvideSecretKey(protocol.ProvideMode_Network)
	}
	run.sender = sender
	run.receiver = receiver
	run.sReports = captureMoneyReports(ctx, wg, sender)
	run.rReports = captureMoneyReports(ctx, wg, receiver)

	sIn := make(Route, 1<<16)
	sOut := make(Route, 1<<16)
	rIn := make(Route, 1<<16)
	rOut := make(Route, 1<<16)
	sender.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{sIn})
	receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{rIn})
	receiver.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{rOut})
	destination := DestinationId(receiver.ClientId())
	sender.RouteManager().UpdateTransport(NewSendClientTransport(destination), []Route{sOut})

	startMoneyLink(ctx, wg, sOut, rIn, func(frame []byte) bool {
		run.observeUp(frame)
		return run.shouldDropUp(frame)
	})
	startMoneyLink(ctx, wg, rOut, sIn, run.shouldDropAck)

	receiver.AddReceiveCallback(func(source TransferPath, frames []*protocol.Frame, peer Peer) {
		run.mu.Lock()
		defer run.mu.Unlock()
		for _, frame := range frames {
			if frame == nil || frame.MessageType != protocol.MessageType_TestSimpleMessage {
				continue
			}
			if len(frame.MessageBytes) < 8 {
				continue
			}
			tag := binary.BigEndian.Uint64(frame.MessageBytes)
			if run.deliveredId[tag] {
				continue
			}
			run.deliveredId[tag] = true
			contractId := run.tagContract[tag]
			run.delivered[contractId] += ByteCount(len(frame.MessageBytes))
		}
	})

	return run
}

func (self *moneyRun) send(payload int, tag uint64) {
	b := MessagePoolGet(payload)
	binary.BigEndian.PutUint64(b, tag)
	destination := DestinationId(self.receiver.ClientId())
	self.sender.SendWithTimeout(&protocol.Frame{
		MessageType:  protocol.MessageType_TestSimpleMessage,
		MessageBytes: b,
	}, destination, func(err error) {}, -1)
}

// settle advances virtual time by wait, lets the bubble reach quiescence and
// waits up to a bounded number of virtual seconds for wantContracts reports
// on both sides.
func (self *moneyRun) settle(wait time.Duration, wantContracts int) (map[Id]moneyReport, map[Id]moneyReport) {
	self.t.Helper()
	time.Sleep(wait)
	synctest.Wait()
	for i := 0; i < 50; i++ {
		ss := self.sReports.snapshot()
		rs := self.rReports.snapshot()
		if wantContracts <= len(ss) && wantContracts <= len(rs) {
			return ss, rs
		}
		synctest.Wait()
		time.Sleep(time.Second)
	}
	return self.sReports.snapshot(), self.rReports.snapshot()
}

func (self *moneyRun) close() {
	self.cancel()
	self.sender.Close()
	self.receiver.Close()
	self.wg.Wait()
}

func startMoneyLink(
	ctx context.Context,
	wg *sync.WaitGroup,
	from Route,
	to Route,
	drop func([]byte) bool,
) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case frame := <-from:
				if drop != nil && drop(frame) {
					MessagePoolReturn(frame)
					continue
				}
				select {
				case to <- frame:
				case <-ctx.Done():
					MessagePoolReturn(frame)
					return
				}
			}
		}
	}()
}

func sumBytes(m map[Id]ByteCount) ByteCount {
	total := ByteCount(0)
	for _, b := range m {
		total += b
	}
	return total
}

func (self *moneyRun) snapshotCounts() (map[Id]ByteCount, map[Id]ByteCount, int) {
	self.mu.Lock()
	defer self.mu.Unlock()
	sent := map[Id]ByteCount{}
	delivered := map[Id]ByteCount{}
	for k, v := range self.sentPayload {
		sent[k] = v
	}
	for k, v := range self.delivered {
		delivered[k] = v
	}
	return sent, delivered, len(self.acks)
}

// waitForTagAck advances virtual time in small steps until the item carrying
// tag has an ack observed on the down link.
func (self *moneyRun) waitForTagAck(tag uint64) bool {
	for i := 0; i < 100; i++ {
		self.mu.Lock()
		messageId, ok := self.tagMessage[tag]
		acked := ok && self.acks[messageId]
		self.mu.Unlock()
		if acked {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

func (self *moneyRun) waitForDelivery(want ByteCount) bool {
	for i := 0; i < 100; i++ {
		self.mu.Lock()
		got := sumBytes(self.delivered)
		self.mu.Unlock()
		if want <= got {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

type moneyExpect struct {
	sent          ByteCount
	delivered     ByteCount
	senderAcked   ByteCount
	receiverAcked ByteCount
}

// checkContracts compares each used contract's sender and receiver close
// reports with the bytes actually sent and delivered. A contract the sender
// queued but never used has a zero report on both sides.
func checkContracts(
	t *testing.T,
	sent map[Id]ByteCount,
	delivered map[Id]ByteCount,
	ss map[Id]moneyReport,
	rs map[Id]moneyReport,
	expected map[Id]moneyExpect,
) {
	t.Helper()
	if len(sent) != len(expected) {
		t.Errorf("sent contracts = %d, want %d", len(sent), len(expected))
	}
	reported := map[Id]bool{}
	for id := range ss {
		reported[id] = true
	}
	for id := range rs {
		reported[id] = true
	}
	for contractId, want := range expected {
		reported[contractId] = true
		if sent[contractId] != want.sent {
			t.Errorf("contract %s sent payload = %d, want %d", contractId, sent[contractId], want.sent)
		}
		if delivered[contractId] != want.delivered {
			t.Errorf("contract %s delivered payload = %d, want %d", contractId, delivered[contractId], want.delivered)
		}
		sReport, ok := ss[contractId]
		if !ok {
			t.Errorf("no sender close report for contract %s", contractId)
		} else {
			if sReport.acked != want.senderAcked {
				t.Errorf("contract %s sender reported acked = %d, want %d", contractId, sReport.acked, want.senderAcked)
			}
			if sReport.unacked != 0 {
				t.Errorf("contract %s sender reported unacked = %d, want 0", contractId, sReport.unacked)
			}
		}
		rReport, ok := rs[contractId]
		if !ok {
			t.Errorf("no receiver close report for contract %s", contractId)
		} else {
			if rReport.acked != want.receiverAcked {
				t.Errorf("contract %s receiver reported acked = %d, want %d", contractId, rReport.acked, want.receiverAcked)
			}
			if rReport.unacked != 0 {
				t.Errorf("contract %s receiver reported unacked = %d, want 0", contractId, rReport.unacked)
			}
		}
	}
	// Any other reported contract carried no application bytes, so both sides
	// must report zero (a queued contract the sender never used).
	for contractId := range reported {
		if _, ok := expected[contractId]; ok {
			continue
		}
		if sReport, ok := ss[contractId]; ok {
			if sReport.acked != 0 || sReport.unacked != 0 {
				t.Errorf("unused contract %s sender reported acked=%d unacked=%d, want 0/0",
					contractId, sReport.acked, sReport.unacked)
			}
		}
		if rReport, ok := rs[contractId]; ok {
			if rReport.acked != 0 || rReport.unacked != 0 {
				t.Errorf("unused contract %s receiver reported acked=%d unacked=%d, want 0/0",
					contractId, rReport.acked, rReport.unacked)
			}
		}
	}
}

// TestMoneyAckTimeoutDeliveredAckLost: one payload is delivered and acked, then
// a second payload is delivered but every ack for it is dropped until the
// sender's 60 second ack timeout ends the sequence. The sender reports the
// acknowledged payload plus the one byte contract open; the receiver reports
// both delivered payloads plus the one byte contract open.
func TestMoneyAckTimeoutDeliveredAckLost(t *testing.T) {
	const (
		ackedPayload = 128
		lostPayload  = 256
		lostTag      = 2
	)
	synctest.Test(t, func(t *testing.T) {
		run := newMoneyRun(t, kib(320))
		defer run.close()
		run.dropAck = func(info *moneyClaimInfo) bool {
			return info.tag == lostTag
		}

		run.send(ackedPayload, 1)
		if !run.waitForDelivery(ackedPayload) {
			t.Fatal("acknowledged payload was not delivered")
		}
		if !run.waitForTagAck(1) {
			t.Fatal("acknowledged payload ack did not arrive")
		}

		run.send(lostPayload, lostTag)
		if !run.waitForDelivery(ackedPayload + lostPayload) {
			t.Fatal("lost-ack payload was not delivered")
		}

		// past the 60s ack timeout and the 40s receive idle timeout
		ss, rs := run.settle(120*time.Second, 1)

		sent, delivered, acks := run.snapshotCounts()
		t.Logf("ack_timeout sent=%v delivered=%v sender_reports=%s receiver_reports=%s acks=%d",
			sent, delivered, dumpMoneyReports(ss), dumpMoneyReports(rs), acks)

		if len(sent) != 1 {
			t.Fatalf("sent contracts = %d, want 1", len(sent))
		}
		var contractId Id
		for id := range sent {
			contractId = id
		}
		checkContracts(t, sent, delivered, ss, rs, map[Id]moneyExpect{
			contractId: {
				sent:          ackedPayload + lostPayload,
				delivered:     ackedPayload + lostPayload,
				senderAcked:   1 + ackedPayload,
				receiverAcked: 1 + ackedPayload + lostPayload,
			},
		})
	})
}

// TestMoneyHeldItemsAtSequenceEnd: the first payload is lost, the second
// arrives out of order and the receiver holds it (and selectively acks it)
// until its 90 second gap timeout, after the sender's 60 second ack timeout has
// already ended the send sequence. Neither side may bill the undelivered held
// payload; both report exactly the one byte contract open.
func TestMoneyHeldItemsAtSequenceEnd(t *testing.T) {
	const payload = 128
	synctest.Test(t, func(t *testing.T) {
		run := newMoneyRun(t, kib(320))
		defer run.close()
		run.dropUp = func(sequenceId Id, isFirst bool, pack *protocol.Pack) bool {
			// sequence 0 is the contract open, 1 is the lost head payload,
			// 2 is the held payload
			return pack.SequenceNumber == 1
		}

		run.send(payload, 1)
		run.send(payload, 2)

		// let the receiver hold the out-of-order payload and the sender reach
		// its 60s ack timeout, still inside the 90s receive gap timeout
		time.Sleep(65 * time.Second)
		synctest.Wait()

		// End the receive sequence with the item still held. The gap timeout
		// itself cannot be crossed in a synctest bubble: at the exact boundary
		// the receive loop recomputes a zero remaining time and stays
		// runnable, so the simulated clock cannot advance. Flush is the same
		// cancel open sequences path a buffer state reset takes.
		run.receiver.receiveBuffer.Flush()

		ss, rs := run.settle(30*time.Second, 1)

		sent, delivered, acks := run.snapshotCounts()
		run.mu.Lock()
		heldAcked := run.acks[run.tagMessage[2]]
		run.mu.Unlock()
		t.Logf("held_at_end sent=%v delivered=%v sender_reports=%s receiver_reports=%s acks=%d held_acked=%v",
			sent, delivered, dumpMoneyReports(ss), dumpMoneyReports(rs), acks, heldAcked)
		if !heldAcked {
			t.Error("held payload was not selectively acknowledged before the sequence ended")
		}

		if len(sent) != 1 {
			t.Fatalf("sent contracts = %d, want 1", len(sent))
		}
		var contractId Id
		for id := range sent {
			contractId = id
		}
		checkContracts(t, sent, delivered, ss, rs, map[Id]moneyExpect{
			contractId: {
				sent:          2 * payload,
				delivered:     0,
				senderAcked:   1,
				receiverAcked: 1,
			},
		})
	})
}

// TestMoneyReplacedSequence: the first sequence has an acked payload plus a
// delivered payload whose ack is lost, and a held payload behind a lost pack;
// its ack timeout ends it. A new send opens a second sequence generation,
// which replaces the receiver's old sequence and drops the held item. The old
// contract's receiver report has the delivered payloads plus the one open byte
// while the sender reports only the acknowledged payload plus the open byte;
// the new contract reports the delivered payload plus its open byte on both
// sides.
func TestMoneyReplacedSequence(t *testing.T) {
	const (
		oldAcked     = 64
		oldLost      = 192
		oldDropped   = 128
		oldHeld      = 128
		newDelivered = 320
		oldLostTag   = 2
	)
	synctest.Test(t, func(t *testing.T) {
		run := newMoneyRun(t, kib(320))
		defer run.close()
		run.dropUp = func(sequenceId Id, isFirst bool, pack *protocol.Pack) bool {
			// first generation: seq 0 open, 1 acked payload, 2 lost-ack
			// payload, 3 lost pack, 4 held payload
			return isFirst && pack.SequenceNumber == 3
		}
		run.dropAck = func(info *moneyClaimInfo) bool {
			// drop only the lost-ack payload in the first generation
			return info.tag == oldLostTag
		}

		run.send(oldAcked, 1)
		if !run.waitForDelivery(oldAcked) {
			t.Fatal("old acked payload was not delivered")
		}
		if !run.waitForTagAck(1) {
			t.Fatal("old acked payload ack did not arrive")
		}
		run.send(oldLost, 2)
		if !run.waitForDelivery(oldAcked + oldLost) {
			t.Fatal("old lost-ack payload was not delivered")
		}
		run.send(oldDropped, 3)
		run.send(oldHeld, 4)

		// past the 60s ack timeout so the old send sequence exits, still
		// inside the 90s receive gap timeout for the held item
		time.Sleep(65 * time.Second)
		synctest.Wait()

		// a new send opens a new send sequence with a new sequence id, which
		// replaces the receiver's old sequence
		run.send(newDelivered, 5)

		// past the new sender's 20s idle timeout and the new receiver's 40s
		// idle timeout
		ss, rs := run.settle(70*time.Second, 2)

		sent, delivered, acks := run.snapshotCounts()
		t.Logf("replaced sent=%v delivered=%v sender_reports=%s receiver_reports=%s acks=%d",
			sent, delivered, dumpMoneyReports(ss), dumpMoneyReports(rs), acks)

		if len(sent) != 2 {
			t.Fatalf("sent contracts = %d, want 2", len(sent))
		}
		expected := map[Id]moneyExpect{}
		for contractId, sentBytes := range sent {
			switch sentBytes {
			case oldAcked + oldLost + oldDropped + oldHeld:
				expected[contractId] = moneyExpect{
					sent:          oldAcked + oldLost + oldDropped + oldHeld,
					delivered:     oldAcked + oldLost,
					senderAcked:   1 + oldAcked,
					receiverAcked: 1 + oldAcked + oldLost,
				}
			case newDelivered:
				expected[contractId] = moneyExpect{
					sent:          newDelivered,
					delivered:     newDelivered,
					senderAcked:   1 + newDelivered,
					receiverAcked: 1 + newDelivered,
				}
			default:
				t.Fatalf("unexpected contract %s sent payload = %d", contractId, sentBytes)
			}
		}
		checkContracts(t, sent, delivered, ss, rs, expected)
	})
}
