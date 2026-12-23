package connect

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

var replyKeyTestServerKey = TransferKey{EncryptionRole: protocol.SequenceRole_SequenceRoleServer}

// A TransferKey option selects the session, wherever it is in the options, and
// leaves the contract alone. Every other send keeps the session it always had.
func TestDecodeEncryptionSession(t *testing.T) {
	companionKey := replyKeyTestServerKey
	companionKey.EncryptionCompanion = true
	for _, test := range []struct {
		name      string
		opts      []any
		role      sequenceTlsRole
		companion bool
		contract  bool
	}{
		{"none", nil, sequenceTlsRoleClient, false, false},
		{"companion contract", []any{CompanionContract()}, sequenceTlsRoleClient, true, true},
		{"zero key", []any{CompanionContract(), TransferKey{}}, sequenceTlsRoleClient, true, true},
		{"key last", []any{CompanionContract(), replyKeyTestServerKey}, sequenceTlsRoleServer, false, true},
		{"key first", []any{replyKeyTestServerKey, CompanionContract()}, sequenceTlsRoleServer, false, true},
		{"companion key", []any{companionKey}, sequenceTlsRoleServer, true, false},
	} {
		transferOpts := decodeTransferOptions(DefaultTransferOpts(), test.opts, nil)
		role, companion := decodeEncryptionSession(transferOpts, test.opts)
		if role != test.role || companion != test.companion || transferOpts.CompanionContract != test.contract {
			t.Errorf("%s: role %v companion %t contract companion %t, want %v %t %t", test.name,
				role, companion, transferOpts.CompanionContract, test.role, test.companion, test.contract)
		}
	}
}

// A flow answers on the session of its latest packet, and a packet without a
// key does not erase it.
func TestFlowReplyKeyFollowsTheClient(t *testing.T) {
	var replyKey flowReplyKey
	if replyKey.load() != (TransferKey{}) {
		t.Fatal("a new flow has a key")
	}
	replyKey.update(replyKeyTestServerKey)
	replyKey.update(TransferKey{})
	if replyKey.load() != replyKeyTestServerKey {
		t.Fatal("a packet without a key erased the key of the flow")
	}
	next := replyKeyTestServerKey
	next.EncryptionCompanion = true
	if allocs := testing.AllocsPerRun(100, func() { replyKey.update(replyKeyTestServerKey) }); allocs != 0 {
		t.Fatalf("an unchanged key costs %v allocations", allocs)
	}
	replyKey.update(next)
	if replyKey.load() != next {
		t.Fatal("the flow did not follow the client to its new session")
	}
}

// A provider whose handshake frames ride another contract than its replies
// answers on its own session, because the peer keeps one sequence per session.
func TestReplyOptionsNeedTheCompanionCarrier(t *testing.T) {
	for _, useCompanion := range []bool{true, false} {
		settings := DefaultClientSettings()
		settings.EncryptionSettings.EncryptionControlUseCompanion = useCompanion
		client := NewClient(t.Context(), NewId(), NewNoContractClientOob(), settings)
		defer client.Close()
		provider := &RemoteUserNatProvider{client: client}
		for key, wantRole := range map[TransferKey]sequenceTlsRole{
			{}: sequenceTlsRoleClient,
			replyKeyTestServerKey: map[bool]sequenceTlsRole{
				true: sequenceTlsRoleServer, false: sequenceTlsRoleClient,
			}[useCompanion],
		} {
			opts := provider.replyOptions(key)
			transferOpts := decodeTransferOptions(DefaultTransferOpts(), opts, nil)
			role, _ := decodeEncryptionSession(transferOpts, opts)
			if role != wantRole || !transferOpts.CompanionContract {
				t.Errorf("use companion %t, key %+v: role %v companion %t, want %v and a companion",
					useCompanion, key, role, transferOpts.CompanionContract, wantRole)
			}
		}
	}
}

// Both peers seal under one key, so what the peer sealed counts too.
func TestSequenceCipherShouldRekeyCountsBothPeers(t *testing.T) {
	c := newTestSequenceCipher(t)
	sealed, err := c.Seal([]byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	c.openCount.Store(sequenceCipherMaxSeals - 2)
	if c.ShouldRekey() {
		t.Fatal("rekey one message below the bound")
	}
	if _, err := c.Open(append([]byte{1}, sealed[1:]...)); err == nil {
		t.Fatal("a forged message opened")
	}
	if c.ShouldRekey() {
		t.Fatal("a forged message counted")
	}
	if _, err := c.Open(sealed); err != nil {
		t.Fatal(err)
	}
	if !c.ShouldRekey() {
		t.Fatal("no rekey at the bound")
	}
}

// A server-role sequence that is not running, with an established session and
// the given items in its queues.
func newUnreadReplySequence(t *testing.T, items ...*sendItem) (*SendSequence, *peerEncryptionSession) {
	t.Helper()
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOff
	client := NewClient(t.Context(), NewId(), NewNoContractClientOob(), settings)
	t.Cleanup(client.Close)
	sequence := NewSendSequence(client.Ctx(), client, client.sendBuffer, DestinationId(NewId()), MultiHopId{},
		true, false, sequenceTlsRoleServer, false, settings.SendBufferSettings)
	session, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
	t.Cleanup(cleanup)
	epoch := injectTestEpoch(session, true, nil)
	session.stateLock.Lock()
	epoch.derivedTlsCipher = newTestSequenceCipher(t)
	session.establishedEpoch = epoch
	session.stateLock.Unlock()
	sequence.session = session
	for i, item := range items {
		item.messageId = NewId()
		item.sequenceNumber = uint64(i)
		item.resendTime = time.Now().Add(time.Hour)
		item.transferFrameBytes = MessagePoolGet(16)
		sequence.sendItems = append(sequence.sendItems, item)
		sequence.resendQueue.Add(item)
	}
	return sequence, session
}

// A contract-only item is pinned to plaintext once a new handshake is pending,
// also after that handshake failed, and stays pinned. Data never is.
func TestPinContractControl(t *testing.T) {
	control, data := &sendItem{contractControl: true}, &sendItem{}
	sequence, session := newUnreadReplySequence(t, control, data)
	sequence.pinContractControl(control)
	if control.forceUnwrapped || session.contractControlNeedsPlaintext() {
		t.Fatal("a working session pinned its contract")
	}
	established := session.currentEpoch()
	session.stateLock.Lock()
	done := make(chan struct{})
	close(done)
	session.epoch = &tlsHandshakeEpoch{cancel: func() {}, handshakeDone: done, handshakeErr: context.DeadlineExceeded}
	session.stateLock.Unlock()
	sequence.pinContractControl(control)
	sequence.pinContractControl(data)
	if !control.forceUnwrapped || data.forceUnwrapped {
		t.Fatalf("pinned: contract %t, data %t", control.forceUnwrapped, data.forceUnwrapped)
	}
	session.stateLock.Lock()
	session.epoch = established
	session.stateLock.Unlock()
	sequence.pinContractControl(control)
	if !control.forceUnwrapped {
		t.Fatal("the pin did not last")
	}
}
