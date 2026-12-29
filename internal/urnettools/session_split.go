package urnettools

import (
	"fmt"
	"strconv"
	"strings"
)

// What each encryption kind uses, verified against the connect session code:
// transfer_encrypt.go requires TLS 1.3 and offers X25519MLKEM768 then X25519
// (DefaultSequencePostQuantumCurves), and derives an
// AES-256-GCM session cipher from the TLS exporter. The provider runs in
// opportunistic mode and still accepts plaintext frames from a verified peer. A peer with no verified end
// to end session only has the transport TLS to the platform.
const (
	encryptionPQEUses       = "TLS 1.3, X25519MLKEM768 key exchange; AES-256-GCM session cipher"
	encryptionClassicalUses = "TLS 1.3, X25519 key exchange; AES-256-GCM session cipher"
	encryptionTLSOnlyUses   = "no verified end to end session now; all time counts finished visits"
)

// encryptionUnknown is shown when the provider does not report a figure. It
// stays unknown rather than reading as a zero count.
const encryptionUnknown = "unknown"

// encryptionRow is one row of the provider-counted encryption breakdown.
type encryptionRow struct {
	Name    string
	Unit    string
	Now     string
	AllTime string
	Uses    string
}

// encryptionRows is the provider's counted breakdown: active end to end
// sessions by key-exchange family, live peers with no verified end to end
// session, and the persisted all-time totals. Classical is the provider's
// counted value, never inferred from clients minus post-quantum. PQE and
// classical count sessions. TLS only counts peers now, and finished visits for
// all time: a visit is added when the peer leaves, and a peer that comes back is
// added again, so all time can be lower than now.
func encryptionRows(s *NodeSnapshot) []encryptionRow {
	if s == nil {
		return nil
	}
	rows := []encryptionRow{
		{Name: "post-quantum", Unit: "sessions", Now: strconv.Itoa(s.Sessions.PQE), AllTime: encryptionUnknown, Uses: encryptionPQEUses},
		{Name: "classical", Unit: "sessions", Now: strconv.Itoa(s.Sessions.Classical), AllTime: encryptionUnknown, Uses: encryptionClassicalUses},
		{Name: "TLS only", Unit: "peers", Now: encryptionUnknown, AllTime: encryptionUnknown, Uses: encryptionTLSOnlyUses},
	}
	if s.Sessions.TLSOnly != nil {
		rows[2].Now = strconv.Itoa(*s.Sessions.TLSOnly)
	}
	if lt := s.Sessions.Lifetime; lt != nil {
		if lt.PQE != nil {
			rows[0].AllTime = strconv.FormatUint(*lt.PQE, 10)
		}
		if lt.Classical != nil {
			rows[1].AllTime = strconv.FormatUint(*lt.Classical, 10)
		}
		if lt.TLSOnly != nil {
			rows[2].AllTime = strconv.FormatUint(*lt.TLSOnly, 10)
		}
	}
	return rows
}

// recordedOtherCurves lists the key-exchange groups the provider's handshake
// histogram recorded that are not the two the code offers by default, so the
// names above never claim a group when another one answered.
func recordedOtherCurves(s *NodeSnapshot) []string {
	if s == nil || s.Sessions.Handshake == nil {
		return nil
	}
	var out []string
	for _, c := range s.Sessions.Handshake.Curves {
		if c.Curve == "" || c.Curve == "none" || c.Count == nil || *c.Count <= 0 {
			continue
		}
		if c.Curve == "X25519MLKEM768" || c.Curve == "X25519" {
			continue
		}
		out = append(out, fmt.Sprintf("%s (%d)", c.Curve, *c.Count))
	}
	return out
}

// encryptionDetailLine is the compact naming line for narrow screens.
func encryptionDetailLine(s *NodeSnapshot) string {
	line := "post-quantum TLS 1.3 X25519MLKEM768, classical TLS 1.3 X25519, both with an AES-256-GCM session cipher (plaintext is still accepted from these peers); TLS only no verified e2e now, all time counts finished visits"
	if extra := recordedOtherCurves(s); len(extra) > 0 {
		line += "; recorded group " + strings.Join(extra, ", ")
	}
	return line
}

// encryptionShortCount is the compact sidebar value for live TLS-only peers:
// the count, or "?" when the provider does not report it.
func encryptionShortCount(s *NodeSnapshot) string {
	if s == nil || s.Sessions.TLSOnly == nil {
		return "?"
	}
	return strconv.Itoa(*s.Sessions.TLSOnly)
}

// maxEncryptionCellWidth is the widest value in a column, for alignment.
func maxEncryptionCellWidth(cells []string) int {
	w := 0
	for _, c := range cells {
		w = max(w, len(c))
	}
	return w
}
