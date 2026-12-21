//go:build linux || darwin

// The chain's runtime is named by the authority document, not by a compiled
// spec-version table, so runtime 600 is admitted by its document alone and the
// runtime 508 document refuses it by name.
package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/urfoundation/sn/crv4"
)

// Finney's tuple from block 9751811 (2026-12-18), when subtensor v600 was enacted.
var fleetRuntimeTest600Version = crv4.RuntimeVersionIdentity{SpecName: "node-subtensor", SpecVersion: 600, TransactionVersion: 3, StateVersion: 1}

// A document naming 600/3/1 admits all seven fleet runtime purposes on a chain
// running runtime 600: the fleet path validates the consumed metadata shape and
// lets the reviewed authority document select the runtime identity.
func TestFleetMainnetRuntime600DocumentAdmitsTheChainRuntime(t *testing.T) {
	fixture := newFleetMainnetTestFixture(t)
	fixture.stateLock.Lock()
	fixture.version = fleetRuntimeTest600Version
	fixture.stateLock.Unlock()
	authority := reviseFleetRuntimeCatalogFixture(t, fixture, func(value *fleetMainnetRuntimeAuthority) {
		value.RuntimeVersion = fleetRuntimeTest600Version
	})
	chain, err := crv4.DialChainContext(t.Context(), fixture.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.API.Client.Close()
	for _, purpose := range []crv4.FleetRuntimePurpose{
		crv4.FleetRegistrationRead,
		crv4.FleetRegistrationWrite,
		crv4.FleetCommitmentRead,
		crv4.FleetCommitmentWrite,
		crv4.FleetDispatchRead,
		crv4.FleetFrontierRead,
		crv4.FleetFrontierWrite,
	} {
		artifact, err := authority.authenticateFor(t.Context(), chain, fixture.head, purpose)
		if err != nil {
			t.Fatalf("runtime600 document refused a runtime600 chain for %s: %v", purpose, err)
		}
		if artifact.Version != fleetRuntimeTest600Version {
			t.Fatalf("admitted identity %+v for %s, want %+v", artifact.Version, purpose, fleetRuntimeTest600Version)
		}
		if artifact.Metadata == nil || artifact.CodeHash != authority.RuntimeCodeHash || artifact.MetadataHash != authority.RuntimeMetadataHash {
			t.Fatalf("runtime600 admission for %s did not carry its exact-block artifact", purpose)
		}
	}
}

// The same chain with the runtime 508 document refuses, names both runtimes and
// the document the operator needs.
func TestFleetMainnetRuntime508DocumentRefusesTheRuntime600Chain(t *testing.T) {
	fixture := newFleetMainnetTestFixture(t)
	fixture.stateLock.Lock()
	fixture.version = fleetRuntimeTest600Version
	fixture.stateLock.Unlock()
	authority := reviseFleetRuntimeCatalogFixture(t, fixture, func(value *fleetMainnetRuntimeAuthority) {
		value.RuntimeVersion = crv4.RuntimeVersionIdentity{SpecName: "node-subtensor", SpecVersion: 508, TransactionVersion: 3, StateVersion: 1}
	})
	chain, err := crv4.DialChainContext(t.Context(), fixture.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.API.Client.Close()
	_, err = authority.authenticateFor(t.Context(), chain, fixture.head, crv4.FleetCommitmentRead)
	var mismatch *fleetRuntimeDocumentMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("runtime508 document admitted a runtime600 chain: %v", err)
	}
	reason := mismatch.reason()
	for _, want := range []string{"node-subtensor 508", "node-subtensor 600", "--mainnet-runtime-authority"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("refusal %q does not carry %q", reason, want)
		}
	}
}
