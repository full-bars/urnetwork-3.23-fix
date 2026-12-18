package cpuwindow

import (
	"encoding/json"
	"testing"
)

func TestReplyJSON(t *testing.T) {
	r := Aggregate(nil, RuntimeDelta{TotalSec: 1, IdleSec: 1}, 0, false)
	b, err := json.Marshal(r.Reply("ok", 12))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"state":"ok","age_ms":12,"samples":0,"lost":0,"truncated":false,"rows":[{"class":"h3","tenths":0},{"class":"h1","tenths":0},{"class":"tls","tenths":0},{"class":"proxy_dial","tenths":0},{"class":"extender","tenths":0},{"class":"contracts","tenths":0},{"class":"gc","tenths":0},{"class":"idle","tenths":1000},{"class":"other","tenths":0}]}`
	if string(b) != want {
		t.Fatalf("got %s", b)
	}
}
