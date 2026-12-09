package operatorlist

import (
	"errors"
	"os"
	"testing"
)

func TestCheckPinPinsAtFirstUseAndMovesOnlyBySignedList(t *testing.T) {
	base := t.TempDir()
	first := Operator{Domain: "operator-one.example", ApiUrl: "https://api.operator-one.example", ConnectUrl: "wss://connect.operator-one.example"}
	if previous, err := CheckPin(base, first, false); err != nil || previous != nil {
		t.Fatalf("first use did not pin: %+v %v", previous, err)
	}
	if info, err := os.Stat(PinPath(base, first.Domain)); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("pin is not private: %v %v", info, err)
	}
	if previous, err := CheckPin(base, first, false); err != nil || previous != nil {
		t.Fatalf("pinned endpoints refused: %+v %v", previous, err)
	}

	moved := first
	moved.ApiUrl = "https://api2.operator-one.example"
	if _, err := CheckPin(base, moved, false); !errors.Is(err, ErrEndpointsMoved) {
		t.Fatalf("an unsigned list moved the endpoints: %v", err)
	}
	if previous, err := CheckPin(base, first, false); err != nil || previous != nil {
		t.Fatalf("a refused move changed the pin: %+v %v", previous, err)
	}

	previous, err := CheckPin(base, moved, true)
	if err != nil || previous == nil || *previous != first {
		t.Fatalf("a signed list did not move the endpoints: %+v %v", previous, err)
	}
	if _, err := CheckPin(base, first, false); !errors.Is(err, ErrEndpointsMoved) {
		t.Fatalf("the signed move was not pinned: %v", err)
	}
}

func TestCheckPinRepairsAnUnreadablePinOnlyBySignedList(t *testing.T) {
	base := t.TempDir()
	operator := Operator{Domain: "operator-one.example", ApiUrl: "https://api.operator-one.example", ConnectUrl: "wss://connect.operator-one.example"}
	if _, err := CheckPin(base, operator, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(PinPath(base, operator.Domain), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckPin(base, operator, false); err == nil {
		t.Fatal("an unreadable pin passed an unsigned list")
	}
	if _, err := CheckPin(base, operator, true); err != nil {
		t.Fatalf("a signed list did not pin again: %v", err)
	}
	if _, err := CheckPin(base, operator, false); err != nil {
		t.Fatalf("the repaired pin refused its endpoints: %v", err)
	}
}
