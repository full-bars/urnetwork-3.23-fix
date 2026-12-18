package main

import (
	"encoding/json"
	"testing"

	"github.com/urnetwork/connect/provider/cpuwindow"
)

func TestCPUWindowControlJSON(t *testing.T) {
	old := cpuWindowRead
	t.Cleanup(func() { cpuWindowRead = old })
	cpuWindowRead = func() cpuwindow.Reply { return cpuwindow.Reply{State: "warming", Rows: []cpuwindow.Row{}} }
	b, err := json.Marshal(handleControlRequest(newControlState(), controlRequest{Cmd: "cpu_window"}))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"cpu_window":{"state":"warming","age_ms":0,"samples":0,"lost":0,"truncated":false,"rows":[]},"ok":true}`
	if string(b) != want {
		t.Fatalf("got %s want %s", b, want)
	}
}
