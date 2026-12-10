//go:build linux || darwin

// The chain's runtime is named by the authority document, not by a compiled
// spec-version table, so runtime 499 is admitted by its document alone and the
// runtime 498 document refuses it by name.
package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/urfoundation/sn/crv4"
)

// Finney's tuple from block 9679903, when subtensor v499 was enacted.
var fleetRuntimeTest499Version = crv4.RuntimeVersionIdentity{SpecName: "node-subtensor", SpecVersion: 499, TransactionVersion: 2, StateVersion: 1}

// A document naming 499/2/1 admits the current read on a chain running it: the
// fleet path holds no compiled runtime list, so the document alone decides.
func TestFleetMainnetRuntime499DocumentAdmitsTheChainRuntime(t *testing.T) {
	fixture := newFleetMainnetTestFixture(t)
	fixture.stateLock.Lock()
	fixture.version = fleetRuntimeTest499Version
	fixture.stateLock.Unlock()
	authority := reviseFleetRuntimeCatalogFixture(t, fixture, func(value *fleetMainnetRuntimeAuthority) {
		value.RuntimeVersion = fleetRuntimeTest499Version
	})
	chain, err := crv4.DialChainContext(t.Context(), fixture.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.API.Client.Close()
	artifact, err := authority.authenticateFor(t.Context(), chain, fixture.head, crv4.FleetCommitmentRead)
	if err != nil {
		t.Fatalf("runtime499 document refused a runtime499 chain: %v", err)
	}
	if artifact.Version != fleetRuntimeTest499Version {
		t.Fatalf("admitted identity %+v, want %+v", artifact.Version, fleetRuntimeTest499Version)
	}
	if artifact.Metadata == nil || artifact.CodeHash != authority.RuntimeCodeHash || artifact.MetadataHash != authority.RuntimeMetadataHash {
		t.Fatal("runtime499 admission did not carry its exact-block artifact")
	}
}

// The same chain with the runtime 498 document refuses, names both runtimes and
// the document the operator needs. Nothing about the build is involved.
func TestFleetMainnetRuntime498DocumentRefusesTheRuntime499Chain(t *testing.T) {
	fixture := newFleetMainnetTestFixture(t)
	fixture.stateLock.Lock()
	fixture.version = fleetRuntimeTest499Version
	fixture.stateLock.Unlock()
	authority := reviseFleetRuntimeCatalogFixture(t, fixture, func(value *fleetMainnetRuntimeAuthority) {
		value.RuntimeVersion = crv4.RuntimeVersionIdentity{SpecName: "node-subtensor", SpecVersion: 498, TransactionVersion: 2, StateVersion: 1}
	})
	chain, err := crv4.DialChainContext(t.Context(), fixture.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer chain.API.Client.Close()
	_, err = authority.authenticateFor(t.Context(), chain, fixture.head, crv4.FleetCommitmentRead)
	var mismatch *fleetRuntimeDocumentMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("runtime498 document added a runtime499 chain: %v", err)
	}
	reason := mismatch.reason()
	for _, want := range []string{"node-subtensor 498", "node-subtensor 499", "--mainnet-runtime-authority"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("refusal %q does not carry %q", reason, want)
		}
	}
}
