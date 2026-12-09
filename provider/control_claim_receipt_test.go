package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestControlClaimInventoryAndReceipts(t *testing.T) {
	dir := t.TempDir()
	id1 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	id2 := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, name := range []string{
		controlClaimPrefix + "00000000000000000002." + id1,
		controlClaimPrefix + "00000000000000000001." + id2,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("[]"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	claims, err := listControlClaims(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(claims) != 2 || claims[0].Seq != 1 || claims[1].Seq != 2 {
		t.Fatalf("wrong claim order: %#v", claims)
	}
	applied := &controlAppliedClaims{HighWater: 1, Receipts: []controlClaimReceipt{{Seq: 1, ID: id2}}}
	if ok, err := claimApplied(claims[0], applied); !ok || err != nil {
		t.Fatalf("matching receipt: applied=%v err=%v", ok, err)
	}
	if ok, err := claimApplied(claims[1], applied); ok || err != nil {
		t.Fatalf("new claim: applied=%v err=%v", ok, err)
	}
	applied.Receipts[0].ID = id1
	if ok, err := claimApplied(claims[0], applied); ok || err == nil {
		t.Fatalf("mismatched receipt: applied=%v err=%v", ok, err)
	}
}

func TestControlClaimReceiptsSurvivePersistAndReload(t *testing.T) {
	withTempHome(t)
	state := newControlState()
	state.appliedClaims = &controlAppliedClaims{
		HighWater: 7,
		Receipts:  []controlClaimReceipt{{Seq: 7, ID: "claim-id"}},
	}
	if err := state.set("proxy_url_max", "21"); err != nil {
		t.Fatal(err)
	}
	if err := state.persist(); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded.appliedClaims, state.appliedClaims) {
		t.Fatalf("receipts after reload = %#v, want %#v", loaded.appliedClaims, state.appliedClaims)
	}
	if err := loaded.set("proxy_url_max", "22"); err != nil {
		t.Fatal(err)
	}
	if err := loaded.persist(); err != nil {
		t.Fatal(err)
	}
	restarted, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restarted.appliedClaims, state.appliedClaims) {
		t.Fatalf("receipts after second persist = %#v, want %#v", restarted.appliedClaims, state.appliedClaims)
	}
}
