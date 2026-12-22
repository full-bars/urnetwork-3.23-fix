package connect

import (
	"testing"
	"time"
)

// The provider guard shares one flow table across all authenticated sources.
// When the table is full, eviction must spare established secure flows:
// evicting one would reset a validated TLS session, because the recreated
// state would re-inspect opaque TLS data as a fresh negotiation and reject
// it. The eviction must prefer rejected or still-negotiating flows.
func TestSmtpGuardEvictionSparesSecureFlows(t *testing.T) {
	var guard smtpEgressGuard

	// Fill the table to the cap with established secure flows.
	for index := 0; index < smtpMaxFlowCount-1; index++ {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
			smtpTestPath(20000+index, smtpImplicitTlsPort, uint32(index+1)),
			smtpTestClientHello,
		))
	}
	// One still-negotiating flow: SYN only, no ClientHello yet.
	negotiating := smtpTestSyn(30000, smtpImplicitTlsPort, 1)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(negotiating, nil))

	// The table is full; a new flow triggers eviction. The deterministic
	// non-secure pass must remove the negotiating flow and spare the secure
	// ones.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestSyn(31000, smtpImplicitTlsPort, 1), nil,
	))

	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	if len(guard.flows) != smtpMaxFlowCount {
		t.Fatalf("flow table size = %d, want %d", len(guard.flows), smtpMaxFlowCount)
	}
	negotiatingKey, ok := smtpFlowKeyForOwnerPath(Id{}, negotiating)
	if !ok {
		t.Fatal("could not build the negotiating flow key")
	}
	if _, exists := guard.flows[negotiatingKey]; exists {
		t.Fatal("eviction did not remove the negotiating flow")
	}
	firstSecure, ok := smtpFlowKeyForOwnerPath(Id{}, smtpTestPath(20000, smtpImplicitTlsPort, 1))
	if !ok {
		t.Fatal("could not build the first secure flow key")
	}
	if _, exists := guard.flows[firstSecure]; !exists {
		t.Fatal("eviction removed an established secure flow")
	}
}

// A secure flow that has been latched rejected is expendable: it is already
// dead, so evicting it cannot reset a valid session. Eviction must prefer it
// over a still-valid secure flow.
func TestSmtpGuardEvictionPrefersRejectedSecureFlow(t *testing.T) {
	var guard smtpEgressGuard

	// A secure flow that is still valid.
	valid := smtpTestPath(20000, smtpImplicitTlsPort, 1)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(valid, smtpTestClientHello))

	// A secure flow latched rejected by a conflicting retransmission of the
	// validated ClientHello prefix.
	rejected := smtpTestPath(20001, smtpImplicitTlsPort, 1)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(rejected, smtpTestClientHello))
	conflict := append([]byte(nil), smtpTestClientHello...)
	conflict[5] = 0x02
	requireSmtpVerdict(t, smtpEgressReject, guard.inspect(rejected, conflict))

	// Fill the rest of the table with valid secure flows.
	for index := 2; index < smtpMaxFlowCount; index++ {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
			smtpTestPath(20000+index, smtpImplicitTlsPort, uint32(index+1)),
			smtpTestClientHello,
		))
	}

	// The table is full; a new flow triggers eviction. The rejected secure
	// flow must be evicted and the valid secure flow must survive.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestSyn(31000, smtpImplicitTlsPort, 1), nil,
	))

	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	if len(guard.flows) != smtpMaxFlowCount {
		t.Fatalf("flow table size = %d, want %d", len(guard.flows), smtpMaxFlowCount)
	}
	rejectedKey, ok := smtpFlowKeyForOwnerPath(Id{}, rejected)
	if !ok {
		t.Fatal("could not build the rejected flow key")
	}
	if _, exists := guard.flows[rejectedKey]; exists {
		t.Fatal("eviction did not remove the rejected secure flow")
	}
	validKey, ok := smtpFlowKeyForOwnerPath(Id{}, valid)
	if !ok {
		t.Fatal("could not build the valid flow key")
	}
	if _, exists := guard.flows[validKey]; !exists {
		t.Fatal("eviction removed a valid secure flow")
	}
}

// Eviction is scoped to the INSERTING owner. Clients that together fill the
// shared table with secure flows must not have one evicted for another client's
// new flow (which would reset a live TLS session). Owner B's new flow, with no
// expendable flow of its own, must not be stored (the table stays at the cap)
// and must not evict the other owners' flows. No owner can fill the table alone:
// ip_smtp_owner_share_test.go.
func TestSmtpGuardEvictionScopedToOwner(t *testing.T) {
	var guard smtpEgressGuard
	ownerB := Id{0xff}
	fillingOwner := func(index int) Id { return Id{1, byte(index / smtpMaxOwnerFlowCount)} }
	fillingPath := func(index int) *IpPath {
		return smtpTestPath(20000+index, smtpImplicitTlsPort, uint32(index+1))
	}

	// As many owners as have shares in the table fill it to the cap with
	// established secure flows; the last flow is still negotiating (SYN only).
	last := smtpMaxFlowCount - 1
	for index := 0; index < last; index++ {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
			fillingOwner(index), fillingPath(index), smtpTestClientHello,
		))
	}
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
		fillingOwner(last),
		smtpTestSyn(20000+last, smtpImplicitTlsPort, 1), nil,
	))

	// Owner B's flow is silently dropped because its state cannot be retained.
	requireSmtpVerdict(t, smtpEgressRejectLatched, guard.inspectForOwner(
		ownerB,
		smtpTestSyn(31000, smtpImplicitTlsPort, 1), nil,
	))
	requireSmtpVerdict(t, smtpEgressRejectLatched, guard.inspectForOwner(
		ownerB, smtpTestPath(31000, smtpImplicitTlsPort, 2), []byte("plaintext"),
	))

	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	if len(guard.flows) != smtpMaxFlowCount {
		t.Fatalf("flow table size = %d, want %d (cap must stay bounded)", len(guard.flows), smtpMaxFlowCount)
	}
	// Every flow of the other owners, secure or negotiating, is still present,
	// and owner B's was not stored.
	for index := 0; index <= last; index++ {
		key, ok := smtpFlowKeyForOwnerPath(fillingOwner(index), fillingPath(index))
		if !ok {
			t.Fatal("could not build a flow key")
		}
		if _, exists := guard.flows[key]; !exists {
			t.Fatalf("flow %d was evicted by owner B's insert", index)
		}
	}
	ownerBKey, ok := smtpFlowKeyForOwnerPath(ownerB, smtpTestSyn(31000, smtpImplicitTlsPort, 1))
	if !ok {
		t.Fatal("could not build owner B flow key")
	}
	if _, exists := guard.flows[ownerBKey]; exists {
		t.Fatal("owner B's flow was stored past the cap (eviction should not evict another owner to make room)")
	}
}

// requireSmtpOwnerFlowCount checks that an owner holds want flows, and that the
// guard's own count of them agrees with the table.
func requireSmtpOwnerFlowCount(t *testing.T, guard *smtpEgressGuard, ownerId Id, want int) {
	t.Helper()
	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	held := 0
	for key := range guard.flows {
		if key.ownerId == ownerId {
			held += 1
		}
	}
	if held != want || guard.ownerFlowCounts[ownerId] != want {
		t.Fatalf("owner holds %d flows and is counted with %d, want %d", held, guard.ownerFlowCounts[ownerId], want)
	}
}

// A closed or replaced flow gives its place in the owner's share back.
func TestSmtpGuardOwnerShareFollowsItsFlows(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	guard := &smtpEgressGuard{timeNow: func() time.Time { return now }}
	ownerId := NewId()

	openSmtpTestConnections(t, guard, ownerId, 3)
	requireSmtpOwnerFlowCount(t, guard, ownerId, 3)
	// the same tuple with a new sequence replaces its flow
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
		ownerId, smtpTestSyn(10000, smtpImplicitTlsPort, 500), nil,
	))
	requireSmtpOwnerFlowCount(t, guard, ownerId, 3)

	rst := smtpTestPath(10001, smtpImplicitTlsPort, 2)
	rst.Rst = true
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(ownerId, rst, nil))
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(ownerId, rst, nil))
	requireSmtpOwnerFlowCount(t, guard, ownerId, 2)

	fin := smtpTestPath(10002, smtpImplicitTlsPort, 3)
	fin.Fin = true
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(ownerId, fin, nil))
	now = now.Add(smtpFinLinger)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
		ownerId, smtpTestPath(10002, smtpImplicitTlsPort, 4), nil,
	))
	requireSmtpOwnerFlowCount(t, guard, ownerId, 1)
}
