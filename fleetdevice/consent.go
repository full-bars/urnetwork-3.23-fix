package fleetdevice

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	// the first line of every network consent message (sn protocol
	// NetworkWalletMappingConsentPrefix)
	snNetworkConsentMessagePrefix = "Approve URnetwork network wallet mapping\n"
	snNetworkConsentSchema        = "urnetwork-network-wallet-mapping-consent-v1"
	snNetworkConsentScope         = "network"
	// sn protocol MaxWalletMappingMessageBytes
	snNetworkConsentMaxMessageBytes = 8 * 1024
	// the server accepts a signed message for 300 s after issuing it
	snNetworkConsentChallengeSeconds = 300
)

// The displayed network statement as the server encodes it (sn protocol
// NetworkWalletMappingStatement), field for field and in order, so a message
// decodes and encodes back to exactly its own bytes. The domain and the
// operator's approval stay raw: the server verifies them.
type snNetworkConsentStatement struct {
	Schema       string          `json:"schema"`
	Scope        string          `json:"scope"`
	Domain       json.RawMessage `json:"domain"`
	UserId       [16]byte        `json:"user_id"`
	NetworkId    [16]byte        `json:"network_id"`
	Coldkey      [32]byte        `json:"coldkey"`
	Generation   uint64          `json:"generation"`
	PreviousHash [32]byte        `json:"previous_hash"`
	Nonce        [32]byte        `json:"nonce"`
	IssuedAt     int64           `json:"issued_at"`
	ExpiresAt    int64           `json:"expires_at"`
	FromEpoch    uint64          `json:"from_epoch"`
	ThroughEpoch uint64          `json:"through_epoch"`
	Prospective  json.RawMessage `json:"prospective"`
}

// A network consent message: the prefix, then the canonical statement with
// the network schema and scope and the server's acceptance window.
func decodeSnNetworkConsentStatement(message string) (*snNetworkConsentStatement, error) {
	raw, prefixed := strings.CutPrefix(message, snNetworkConsentMessagePrefix)
	if snNetworkConsentMaxMessageBytes < len(message) || !prefixed {
		return nil, errors.New("the network consent challenge is not a network consent message")
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	statement := &snNetworkConsentStatement{}
	if err := decoder.Decode(statement); err != nil {
		return nil, fmt.Errorf("the network consent challenge does not decode: %w", err)
	}
	// encoding a decoded statement cannot fail, and no bytes never match
	canonical, _ := json.Marshal(statement)
	if string(canonical) != raw || statement.Schema != snNetworkConsentSchema || statement.Scope != snNetworkConsentScope ||
		statement.IssuedAt <= 0 || statement.ExpiresAt <= statement.IssuedAt || snNetworkConsentChallengeSeconds < statement.ExpiresAt-statement.IssuedAt {
		return nil, errors.New("the network consent challenge is not a canonical network statement")
	}
	return statement, nil
}
