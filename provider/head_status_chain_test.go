//go:build linux || darwin

package main

// The chain read of `provider head-status` against the shared local fixture,
// which builds on the platforms the fixture supports.

import (
	"testing"

	"github.com/centrifuge/go-substrate-rpc-client/v4/types"

	snchain "github.com/urfoundation/sn/chain"
)

// The read path is exercised against the local chain fixture: the native
// commitment, the fleet hotkey's UID and the coordinator's record.
func TestHeadStatusReadsTheFixtureChain(t *testing.T) {
	fixture := newFleetMainnetTestFixture(t)
	clientID := fixture.manifest.Members[0].ClientID
	fixture.putStorage(t, "SubtensorModule", "Uids", types.U16(7), snchain.NetuidArg(fixture.manifest.Netuid), fixture.manifest.Hotkey[:])
	state, err := readHeadStatusState(fixture.durable.Context, fixture.opts, fixture.manifest, clientID)
	if err != nil {
		t.Fatal(err)
	}
	state.ManifestMember = true
	report := newHeadStatusReport(headClientIDHex(clientID), state)
	if !report.HeadTier || !report.SeatRegistered || report.UID == nil || *report.UID != 7 {
		t.Fatalf("seat report = %+v", report)
	}
	if !report.CommitmentCurrent || report.CommitmentBlock != 100 {
		t.Fatalf("commitment report = %+v", report)
	}
	if report.BindingState != headBindingNow || report.CurrentEpoch != 15 || report.ValidToEpoch != 20 {
		t.Fatalf("binding report = %+v", report)
	}
	if report.EpochsRemaining == nil || *report.EpochsRemaining != 5 {
		t.Fatalf("remaining = %v", report.EpochsRemaining)
	}

	// a hotkey with no seat on the subnet
	unseated := newFleetMainnetTestFixture(t)
	state, err = readHeadStatusState(unseated.durable.Context, unseated.opts, unseated.manifest, unseated.manifest.Members[0].ClientID)
	if err != nil {
		t.Fatal(err)
	}
	if state.SeatRegistered {
		t.Fatal("an unregistered hotkey reported a seat")
	}

	// a revoked binding has ended at the coordinator's epoch
	revoked := newFleetMainnetTestFixture(t)
	revoked.revoked = true
	state, err = readHeadStatusState(revoked.durable.Context, revoked.opts, revoked.manifest, revoked.manifest.Members[0].ClientID)
	if err != nil {
		t.Fatal(err)
	}
	report = newHeadStatusReport(headClientIDHex(revoked.manifest.Members[0].ClientID), state)
	if report.BindingState != headBindingEnded || report.HeadTier {
		t.Fatalf("revoked report = %+v", report)
	}
}
