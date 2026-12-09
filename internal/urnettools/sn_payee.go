package urnettools

// sn_payee.go -- which wallet pays this network at a given epoch, picked from
// the wallets GET /sn/wallet returns. `wallet status` lists every entry;
// `sn-status` needs the one coldkey that pays, which before any payout exists
// is only known from the consent. The local coldkey file is never written by
// the tree and the previous epoch's claim is empty until the first
// settlement, so both miss a network that has just signed.

import (
	"fmt"
	"strings"

	"github.com/urnetwork/connect"
)

// The kinds a SnPayee can have. Only a consent pays settlement; a login-proof
// wallet just proves the account and is shown labelled so it cannot be
// mistaken for the payee.
const (
	SnPayeeKindConsent    = "consent"
	SnPayeeKindLoginProof = "login-proof"
)

// SnPayee is the wallet the server holds for this network, chosen for one
// epoch: the consent that pays that epoch, else the newest consent, else the
// login-proof wallet.
type SnPayee struct {
	ColdkeySs58  string
	Kind         string
	ConsentScope string
	FromEpoch    int64
	ThroughEpoch int64
	// the consent chain head, kept for the consent summary
	MappingGeneration int64
	// whether the consent's window covers Epoch, which needs EpochKnown
	InEffect   bool
	Epoch      uint64
	EpochKnown bool
}

// snWalletEntries flattens the wallets one GET /sn/wallet answer carries.
func snWalletEntries(result *connect.SnGetWalletResult) []*connect.SnWalletEntry {
	if result == nil {
		return nil
	}
	entries := result.Wallets
	if len(entries) == 0 && result.Wallet != nil {
		entries = []*connect.SnWalletEntry{result.Wallet}
	}
	return entries
}

// snConsentCovers reports whether the consent's epoch window pays epoch.
// ThroughEpoch 0 means no end epoch.
func snConsentCovers(entry *connect.SnWalletEntry, epoch uint64) bool {
	if int64(epoch) < entry.FromEpoch {
		return false
	}
	return entry.ThroughEpoch == 0 || int64(epoch) <= entry.ThroughEpoch
}

// snPayeePreferred ranks entries so the answer is deterministic when a network
// holds several: the later start epoch, then the network-level entry (it is
// the one a provider client without its own consent uses), then the later
// signature.
func snPayeePreferred(a *connect.SnWalletEntry, b *connect.SnWalletEntry) bool {
	if b == nil {
		return true
	}
	if a.FromEpoch != b.FromEpoch {
		return b.FromEpoch < a.FromEpoch
	}
	if (a.ClientId == "") != (b.ClientId == "") {
		return a.ClientId == ""
	}
	if a.SetAtMillis != b.SetAtMillis {
		return b.SetAtMillis < a.SetAtMillis
	}
	return b.MappingGeneration < a.MappingGeneration
}

// SnPayeeAt picks the wallet that pays epoch. When epochKnown is false the
// newest consent is returned without calling it in effect, so an unknown
// epoch is never presented as settled.
func SnPayeeAt(result *connect.SnGetWalletResult, epoch uint64, epochKnown bool) *SnPayee {
	var inEffect *connect.SnWalletEntry
	var latest *connect.SnWalletEntry
	var loginProof *connect.SnWalletEntry
	for _, entry := range snWalletEntries(result) {
		if entry == nil || entry.ColdkeySs58 == "" {
			continue
		}
		if entry.ConsentScope == "" {
			if snPayeePreferred(entry, loginProof) {
				loginProof = entry
			}
			continue
		}
		if snPayeePreferred(entry, latest) {
			latest = entry
		}
		if epochKnown && snConsentCovers(entry, epoch) && snPayeePreferred(entry, inEffect) {
			inEffect = entry
		}
	}
	switch {
	case inEffect != nil:
		return newSnPayee(inEffect, true, epoch, epochKnown)
	case latest != nil:
		return newSnPayee(latest, false, epoch, epochKnown)
	case loginProof != nil:
		payee := newSnPayee(loginProof, false, epoch, epochKnown)
		payee.Kind = SnPayeeKindLoginProof
		payee.ConsentScope = ""
		return payee
	default:
		return nil
	}
}

func newSnPayee(entry *connect.SnWalletEntry, inEffect bool, epoch uint64, epochKnown bool) *SnPayee {
	return &SnPayee{
		ColdkeySs58:       entry.ColdkeySs58,
		Kind:              SnPayeeKindConsent,
		ConsentScope:      entry.ConsentScope,
		FromEpoch:         entry.FromEpoch,
		ThroughEpoch:      entry.ThroughEpoch,
		MappingGeneration: entry.MappingGeneration,
		InEffect:          inEffect,
		Epoch:             epoch,
		EpochKnown:        epochKnown,
	}
}

// Epochs renders the consent's epoch window; empty for a login-proof wallet.
func (self *SnPayee) Epochs() string {
	if self.Kind != SnPayeeKindConsent {
		return ""
	}
	switch {
	case 0 < self.ThroughEpoch:
		return fmt.Sprintf("epochs %d through %d", self.FromEpoch, self.ThroughEpoch)
	case 0 < self.FromEpoch:
		return fmt.Sprintf("from epoch %d", self.FromEpoch)
	default:
		return "no epoch window reported"
	}
}

// Describe is the line under the coldkey that says where it came from and
// whether it pays now.
func (self *SnPayee) Describe() string {
	if self.Kind != SnPayeeKindConsent {
		return "login-proof, not paid"
	}
	parts := []string{self.ConsentScope + " consent", self.Epochs()}
	switch {
	case !self.EpochKnown:
		parts = append(parts, "current epoch unknown")
	case self.InEffect:
		parts = append(parts, fmt.Sprintf("in effect for epoch %d", self.Epoch))
	default:
		parts = append(parts, fmt.Sprintf("not in effect for epoch %d", self.Epoch))
	}
	return strings.Join(parts, ", ")
}
