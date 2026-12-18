package cpuwindow

import "testing"

func TestAggregate(t *testing.T) {
	d := RuntimeDelta{TotalSec: 10, IdleSec: 2, GCSec: 1, ScavengeSec: 1, UserSec: 6}
	s := []Sample{{[]string{"x.PlatformTransport).runH3"}, 3}, {[]string{"crypto/tls.(*Conn).Write"}, 1}, {[]string{"runtime.gcAssistAlloc"}, 100}}
	r := Aggregate(s, d, 2, true)
	if !r.Valid || r.Rows[H3] != 450 || r.Rows[TLS] != 150 || r.Rows[GC] != 200 || r.Rows[Idle] != 200 || r.Lost != 2 || !r.Truncated {
		t.Fatalf("%+v", r)
	}
	if Aggregate(nil, RuntimeDelta{}, 0, false).Valid || Aggregate(nil, RuntimeDelta{TotalSec: 1, UserSec: -1}, 0, false).Valid || Aggregate(nil, RuntimeDelta{TotalSec: 1, UserSec: .1}, 0, false).Valid {
		t.Fatal("invalid deltas accepted")
	}
}
