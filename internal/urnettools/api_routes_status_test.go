package urnettools

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestApiRouteLinesNameTheFastestMeasuredRoute(t *testing.T) {
	var snap NodeSnapshot
	if err := json.Unmarshal([]byte(`{"api_routes":[
		{"route":"normal","egress":"direct","ok":10,"latency_sum_nanos":3000000000,"rx_bytes":40,"tx_bytes":2},
		{"route":"normal","egress":"proxy","ok":10,"latency_sum_nanos":9000000000},
		{"route":"alt_h3","egress":"direct","ok":2,"latency_sum_nanos":100000000},
		{"route":"alt_whodis","egress":"direct","errors":3}]}`), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.ApiRoutes[0].LatencySum != 3*time.Second {
		t.Fatalf("rows = %+v", snap.ApiRoutes)
	}
	got := strings.Join(apiRouteLines(snap.ApiRoutes), "\n")
	for _, want := range []string{
		"normal direct", "10 ok, 0 failed, avg 300ms, 40 B received, 2 B sent",
		"normal proxy", "alt_whodis direct", "0 ok, 3 failed, no answer yet",
		// two answers are too few to rank
		"fastest: normal direct (average 300ms)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in\n%s", want, got)
		}
	}
	if apiRouteLines(nil) != nil {
		t.Fatal("a provider that reports no routes got a block")
	}
}
