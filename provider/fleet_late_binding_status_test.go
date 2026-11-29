package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/urfoundation/sn/crv4"
	"github.com/urfoundation/sn/protocol"
	"github.com/urfoundation/sn/stabi"
)

// A binding that another commitment wrote must be refused before its landing
// block is read: the block read is the slow, sometimes unavailable part.
func TestFleetStatusRefusesAMismatchedBindingBeforeReadingItsBlock(t *testing.T) {
	manifest := &protocol.FleetManifest{
		Schema:      protocol.FleetManifestSchema,
		ChainID:     fleetEpoch8LateBindingChainID,
		Netuid:      25,
		Coordinator: fleetEpoch8LateBindingCoordinator,
		FleetID:     [32]byte{7},
		Hotkey:      [32]byte{8},
		Generation:  3,
		Members:     []protocol.FleetMember{{ClientID: [16]byte{4}, ClientKey: [32]byte{5}}},
	}
	want, err := manifest.CommitmentHash()
	if err != nil {
		t.Fatal(err)
	}
	native := &crv4.FinalizedCommitment{Hash: want, CommitmentBlock: 100, FinalizedAt: 101}
	record := stabi.STCoordinatorBindingRecord{
		FleetId:        manifest.FleetID,
		Hotkey:         manifest.Hotkey,
		CommitmentHash: [32]byte{9},
		Generation:     1,
		ValidFromEpoch: fleetEpoch8LateBindingEpoch + 1,
		ValidToEpoch:   100,
	}
	// A nil authority stands for the block read: reaching it is observable as
	// an unread event, and the counts line is then printed with that failure.
	var out bytes.Buffer
	if err := fleetStatusReport(t.Context(), &out, nil, manifest, "endpoint", "rpc", [16]byte{1}, record, native); err == nil || !strings.Contains(err.Error(), "does not match the canonical manifest") {
		t.Fatalf("mismatched binding: %v", err)
	}
	if strings.Contains(out.String(), "counts_from_epoch") {
		t.Fatalf("mismatched binding read its landing block:\n%s", out.String())
	}
	// A matching binding still receives the count.
	record.CommitmentHash = want
	out.Reset()
	if err := fleetStatusReport(t.Context(), &out, nil, manifest, "endpoint", "rpc", [16]byte{1}, record, native); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "counts_from_epoch") {
		t.Fatalf("matching binding lost its count:\n%s", out.String())
	}
}
