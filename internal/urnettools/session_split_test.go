package urnettools

import (
	"strings"
	"testing"
)

func TestEncryptionRows(t *testing.T) {
	pqe, clas, tlsOnly := uint64(2081), uint64(270), uint64(17)
	liveTLSOnly := 3
	s := &NodeSnapshot{Sessions: SnapshotSessions{
		PQE: 200, Classical: 12, TLSOnly: &liveTLSOnly,
		Lifetime: &SnapshotSessionLifetime{PQE: &pqe, Classical: &clas, TLSOnly: &tlsOnly},
	}}
	got := encryptionRows(s)
	if len(got) != 3 {
		t.Fatalf("rows = %d, want 3", len(got))
	}
	want := []struct{ name, unit, now, all string }{
		{"post-quantum", "sessions", "200", "2081"},
		{"classical", "sessions", "12", "270"},
		{"TLS only", "peers", "3", "17"},
	}
	for i, w := range want {
		if got[i].Name != w.name || got[i].Unit != w.unit || got[i].Now != w.now || got[i].AllTime != w.all {
			t.Fatalf("row %d = %+v, want %+v", i, got[i], w)
		}
		if got[i].Uses == "" {
			t.Fatalf("row %d has no uses description", i)
		}
	}
}

// Classical is the provider's counted value: clients minus post-quantum is
// never used as a stand-in, and an unreported figure stays unknown.
func TestEncryptionRowsUseProviderCountsOnly(t *testing.T) {
	s := &NodeSnapshot{
		Clients:  212,
		Sessions: SnapshotSessions{PQE: 200, Classical: 4},
	}
	rows := encryptionRows(s)
	if rows[1].Now != "4" {
		t.Fatalf("classical = %q, want the provider's counted 4, not clients-pqe", rows[1].Now)
	}
	if rows[2].Now != encryptionUnknown || rows[0].AllTime != encryptionUnknown ||
		rows[1].AllTime != encryptionUnknown || rows[2].AllTime != encryptionUnknown {
		t.Fatalf("unreported figures must stay unknown: %+v", rows)
	}
	// A present zero is a real zero, not unknown.
	zeroTLS := 0
	zero := uint64(0)
	s.Sessions.TLSOnly = &zeroTLS
	s.Sessions.Lifetime = &SnapshotSessionLifetime{PQE: &zero, Classical: &zero, TLSOnly: &zero}
	rows = encryptionRows(s)
	if rows[2].Now != "0" || rows[0].AllTime != "0" || rows[1].AllTime != "0" || rows[2].AllTime != "0" {
		t.Fatalf("reported zeros read as unknown: %+v", rows)
	}
}

func TestEncryptionPopupAndCompact(t *testing.T) {
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	// The popup max width is 78: the parameter names fold onto wrapped lines.
	lines := encryptionPopupLines(s, 78, true)
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"ENCRYPTION", "post-quantum sessions", "2081", "TLS only peers", "341", "AES-256-GCM"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("popup lines missing %q:\n%s", want, joined)
		}
	}
	for _, ln := range lines {
		if len([]rune(ln)) > 78 {
			t.Fatalf("popup line %d columns > 78: %q", len([]rune(ln)), ln)
		}
	}

	// Wide lines put the parameters on each row and name a recorded group.
	wide := strings.Join(encryptionPopupLines(s, 200, false), "\n")
	if !strings.Contains(wide, "TLS 1.3, X25519MLKEM768 key exchange; AES-256-GCM session cipher") {
		t.Fatalf("wide popup missing per-row parameters:\n%s", wide)
	}
	s.Sessions.Handshake = &SnapshotHandshake{Curves: []SnapshotHandshakeCurve{{Curve: "SecP256r1MLKEM768", Count: new(int64(4))}}}
	recorded := strings.Join(encryptionPopupLines(s, 200, false), "\n")
	if !strings.Contains(recorded, "recorded group SecP256r1MLKEM768 (4)") {
		t.Fatalf("wide popup missing the recorded group:\n%s", recorded)
	}

	if got := encryptionShortCount(&NodeSnapshot{}); got != "?" {
		t.Fatalf("unknown live TLS only = %q, want ?", got)
	}
	live := 3
	if got := encryptionShortCount(&NodeSnapshot{Sessions: SnapshotSessions{TLSOnly: &live}}); got != "3" {
		t.Fatalf("live TLS only = %q, want 3", got)
	}
}

func TestRecordedOtherCurves(t *testing.T) {
	z, n, other := int64(0), int64(9), int64(4)
	s := &NodeSnapshot{Sessions: SnapshotSessions{Handshake: &SnapshotHandshake{Curves: []SnapshotHandshakeCurve{
		{Curve: "X25519MLKEM768", Count: &n},
		{Curve: "X25519", Count: &n},
		{Curve: "none", Count: &n},
		{Curve: "SecP256r1MLKEM768", Count: &other},
		{Curve: "X25519", Count: &z},
	}}}}
	got := recordedOtherCurves(s)
	if len(got) != 1 || got[0] != "SecP256r1MLKEM768 (4)" {
		t.Fatalf("recordedOtherCurves = %v", got)
	}
	if !strings.Contains(encryptionDetailLine(s), "recorded group SecP256r1MLKEM768 (4)") {
		t.Fatal("the detail line must name an unexpected recorded group")
	}

	standard := &NodeSnapshot{Sessions: SnapshotSessions{Handshake: &SnapshotHandshake{Curves: []SnapshotHandshakeCurve{
		{Curve: "X25519MLKEM768", Count: &n},
		{Curve: "X25519", Count: &n},
	}}}}
	if got := recordedOtherCurves(standard); len(got) != 0 {
		t.Fatalf("standard groups must not be reported as other: %v", got)
	}
	if strings.Contains(encryptionDetailLine(standard), "recorded group") {
		t.Fatal("standard groups must not add a recorded group note")
	}
}

// The names must not promise more than the counters show.
func TestEncryptionWordingSaysWhatIsCounted(t *testing.T) {
	detail := encryptionDetailLine(&NodeSnapshot{})
	for _, want := range []string{"plaintext is still accepted", "all time counts finished visits"} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail line lacks %q: %s", want, detail)
		}
	}
	if rows := encryptionRows(&NodeSnapshot{}); !strings.Contains(rows[2].Uses, "finished visits") {
		t.Errorf("TLS only row = %q", rows[2].Uses)
	}
}
