package connect

import (
	"testing"
	"time"
)

// A provider's flow table is shared by all of its clients. Before each owner had
// a bounded share of it, one client could take the whole table, and every other
// client's new mail connection on that provider was dropped.

func newSmtpShareGuard() *smtpEgressGuard {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	return &smtpEgressGuard{timeNow: func() time.Time { return now }}
}

// openSmtpTestConnections opens count mail connections for the owner.
func openSmtpTestConnections(t *testing.T, guard *smtpEgressGuard, ownerId Id, count int) {
	t.Helper()
	for index := 0; index < count; index++ {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
			ownerId, smtpTestSyn(10000+index, smtpImplicitTlsPort, uint32(index)), nil,
		))
	}
}

// refuseSmtpTestConnections has the owner, at its connection limit, try count
// more connections, each from its own tuple.
func refuseSmtpTestConnections(t *testing.T, guard *smtpEgressGuard, ownerId Id, count int) {
	t.Helper()
	for index := 0; index < count; index++ {
		requireSmtpVerdict(t, smtpEgressConnectionLimit, guard.inspectForOwner(
			ownerId, smtpTestSyn(20000+index, smtpImplicitTlsPort, 1), nil,
		))
	}
}

// One client past its connection limit keeps trying, from as many tuples as the
// whole table holds. Each refusal leaves a marker for up to an hour. The other
// client connects, and the refused one keeps the session it has open.
func TestSmtpGuardRefusedConnectionsLeaveRoomForOthers(t *testing.T) {
	guard := newSmtpShareGuard()
	refusedOwner, otherOwner := NewId(), NewId()

	openSmtpTestConnections(t, guard, refusedOwner, smtpMaxConnectionsPerHour)
	sessionPath := smtpTestPath(10000, smtpImplicitTlsPort, 1)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(refusedOwner, sessionPath, smtpTestClientHello))
	refuseSmtpTestConnections(t, guard, refusedOwner, smtpMaxFlowCount)

	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
		otherOwner, smtpTestSyn(40000, smtpImplicitTlsPort, 1), nil,
	))
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
		otherOwner, smtpTestPath(40000, smtpImplicitTlsPort, 2), smtpTestClientHello,
	))
	sessionPath.SequenceNumber += uint32(len(smtpTestClientHello))
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(refusedOwner, sessionPath, []byte("opaque TLS")))
}

// The connection limit counts SYNs only, so a client can also open flows with
// payloads alone. The same share bounds those.
func TestSmtpGuardOwnerPayloadFlowsLeaveRoomForOthers(t *testing.T) {
	guard := newSmtpShareGuard()
	busyOwner, otherOwner := NewId(), NewId()

	for index := 0; index < smtpMaxFlowCount; index++ {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
			busyOwner, smtpTestPath(20000+index, smtpImplicitTlsPort, 1), smtpTestClientHello,
		))
	}
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
		otherOwner, smtpTestSyn(40000, smtpImplicitTlsPort, 1), nil,
	))
}

// Several clients past their limit can fill the table together, each within its
// share. A refusal marker holds no session, so a new connection takes the place
// of one, and of nothing else.
func TestSmtpGuardRefusalMarkersYieldToConnections(t *testing.T) {
	guard := newSmtpShareGuard()
	const refusedOwnerCount = 8
	markersPerOwner := smtpMaxFlowCount/refusedOwnerCount - smtpMaxConnectionsPerHour

	for ownerIndex := 0; ownerIndex < refusedOwnerCount; ownerIndex++ {
		refusedOwner := Id{1, byte(ownerIndex)}
		openSmtpTestConnections(t, guard, refusedOwner, smtpMaxConnectionsPerHour)
		refuseSmtpTestConnections(t, guard, refusedOwner, markersPerOwner)
	}
	if len(guard.flows) != smtpMaxFlowCount {
		t.Fatalf("the table holds %d flows, want it full with %d", len(guard.flows), smtpMaxFlowCount)
	}

	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
		NewId(), smtpTestSyn(40000, smtpImplicitTlsPort, 1), nil,
	))
	if len(guard.flows) != smtpMaxFlowCount {
		t.Fatalf("the table holds %d flows, want %d", len(guard.flows), smtpMaxFlowCount)
	}
	markers := 0
	for _, flow := range guard.flows {
		if !flow.limitUntil.IsZero() {
			markers += 1
		}
	}
	if want := refusedOwnerCount*markersPerOwner - 1; markers != want {
		t.Fatalf("%d refusal markers left, want %d: only a marker may make room", markers, want)
	}
}

func TestSmtpRefusalCannotDisplaceFullShareOfLiveFlows(t *testing.T) {
	guard := newSmtpShareGuard()
	owner := Id{1}
	openSmtpTestConnections(t, guard, owner, smtpMaxConnectionsPerHour)
	for i := 0; i < smtpMaxOwnerFlowCount; i++ {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(owner, smtpTestPath(10000+i, smtpImplicitTlsPort, uint32(i+1)), smtpTestClientHello))
	}
	requireSmtpVerdict(t, smtpEgressRejectLatched, guard.inspectForOwner(owner, smtpTestSyn(30000, smtpImplicitTlsPort, 1), nil))
	for i := 0; i < smtpMaxOwnerFlowCount; i++ {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(owner, smtpTestPath(10000+i, smtpImplicitTlsPort, uint32(i+1+len(smtpTestClientHello))), []byte("opaque TLS")))
	}
}

func TestSmtpFullTablePrefersMarkerToReturningOwnersSession(t *testing.T) {
	guard := newSmtpShareGuard()
	owner := Id{1}
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(owner, smtpTestPath(10000, smtpImplicitTlsPort, 1), smtpTestClientHello))
	for i := 0; i < smtpMaxFlowCount/smtpMaxOwnerFlowCount; i++ {
		other := Id{2, byte(i)}
		openSmtpTestConnections(t, guard, other, smtpMaxConnectionsPerHour)
		refuseSmtpTestConnections(t, guard, other, min(smtpMaxOwnerFlowCount-smtpMaxConnectionsPerHour, smtpMaxFlowCount-len(guard.flows)))
	}
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(owner, smtpTestSyn(10001, smtpImplicitTlsPort, 1), nil))
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(owner, smtpTestPath(10000, smtpImplicitTlsPort, 1+uint32(len(smtpTestClientHello))), []byte("opaque TLS")))
}
