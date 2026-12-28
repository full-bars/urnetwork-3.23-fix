package fleetdevice

// Parsing a binding or revocation and signing it with the client key. The digest
// and the Ed25519 client signature are urfoundation/sn protocol's.

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/urfoundation/sn/protocol"

	"github.com/urnetwork/connect"
)

// snFlexBytes accepts hex strings ("0x…" or bare), a uuid string (client
// ids) or a json array of byte values.
type snFlexBytes []byte

func (self *snFlexBytes) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if len(s) == 36 && strings.Count(s, "-") == 4 {
			raw, err := connect.ParseId(s)
			if err != nil {
				return err
			}
			*self = append([]byte(nil), raw[:]...)
			return nil
		}
		raw, err := parseHexBytes(s)
		if err != nil {
			return err
		}
		*self = raw
		return nil
	}
	var values []int
	if err := json.Unmarshal(b, &values); err != nil {
		return err
	}
	out := make([]byte, len(values))
	for i, v := range values {
		if v < 0 || v > 255 {
			return errors.New("byte array value out of range")
		}
		out[i] = byte(v)
	}
	*self = out
	return nil
}

// snFlexUint accepts a json number or a decimal/hex string.
type snFlexUint uint64

func (self *snFlexUint) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		v, err := parseUint256(s)
		if err != nil {
			return err
		}
		if !v.IsUint64() {
			return errors.New("value overflows uint64")
		}
		*self = snFlexUint(v.Uint64())
		return nil
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return err
	}
	*self = snFlexUint(v)
	return nil
}

type snFleetBindingJson struct {
	ChainId        snFlexUint  `json:"chain_id"`
	Netuid         snFlexUint  `json:"netuid"`
	Coordinator    snFlexBytes `json:"coordinator"`
	FleetId        snFlexBytes `json:"fleet_id"`
	Hotkey         snFlexBytes `json:"hotkey"`
	ClientId       snFlexBytes `json:"client_id"`
	ClientKey      snFlexBytes `json:"client_key"`
	Generation     snFlexUint  `json:"generation"`
	ValidFromEpoch snFlexUint  `json:"valid_from_epoch"`
	ValidToEpoch   snFlexUint  `json:"valid_to_epoch"`
	CommitmentHash snFlexBytes `json:"commitment_hash"`
}

// the binding's json keys (WHITEPAPER §11.4), matching snFleetBindingJson
var snFleetBindingKeys = []string{
	"chain_id",
	"netuid",
	"coordinator",
	"fleet_id",
	"hotkey",
	"client_id",
	"client_key",
	"generation",
	"valid_from_epoch",
	"valid_to_epoch",
	"commitment_hash",
}

// snCheckFleetBindingKeys requires one json object with exactly the binding
// keys, each once and spelled exactly. encoding/json alone would take the last
// of duplicate keys, match keys case-insensitively and ignore unknown keys, so
// a pasted binding could carry e.g. both "hotkey" and "Hotkey": an app showing
// its own parse for review would show one hotkey while the device signs the
// other. Refusing those leaves one reading for every parser.
func snCheckFleetBindingKeys(bindingJson string) error {
	decoder := json.NewDecoder(strings.NewReader(bindingJson))
	token, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("binding json: %w", err)
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return errors.New("binding must be a json object")
	}
	seenKeys := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("binding json: %w", err)
		}
		key, ok := token.(string)
		if !ok {
			return errors.New("binding json: expected a key")
		}
		if !slices.Contains(snFleetBindingKeys, key) {
			return fmt.Errorf("binding has unknown field %q", key)
		}
		if seenKeys[key] {
			return fmt.Errorf("binding has duplicate field %q", key)
		}
		seenKeys[key] = true
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return fmt.Errorf("binding json: %w", err)
		}
	}
	// the closing brace, then nothing but whitespace
	if _, err := decoder.Token(); err != nil {
		return fmt.Errorf("binding json: %w", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("binding json has trailing data")
	}
	for _, key := range snFleetBindingKeys {
		if !seenKeys[key] {
			return fmt.Errorf("binding is missing field %q", key)
		}
	}
	return nil
}

// snParseFleetBinding parses and validates a binding. Values may use the flex
// forms (hex, uuid or byte-array bytes; decimal or string numbers), which all
// map to one canonical binding; keys must be exact (snCheckFleetBindingKeys).
func snParseFleetBinding(bindingJson string) (*protocol.FleetBinding, error) {
	if err := snCheckFleetBindingKeys(bindingJson); err != nil {
		return nil, err
	}
	var j snFleetBindingJson
	if err := json.Unmarshal([]byte(bindingJson), &j); err != nil {
		return nil, fmt.Errorf("binding json: %w", err)
	}
	if j.Netuid > 0xffff {
		return nil, errors.New("netuid out of range")
	}
	b := &protocol.FleetBinding{
		ChainID:        uint64(j.ChainId),
		Netuid:         uint16(j.Netuid),
		Generation:     uint64(j.Generation),
		ValidFromEpoch: uint64(j.ValidFromEpoch),
		ValidToEpoch:   uint64(j.ValidToEpoch),
	}
	fill := func(name string, dst []byte, src snFlexBytes) error {
		if len(src) != len(dst) {
			return fmt.Errorf("binding %s must be %d bytes, got %d", name, len(dst), len(src))
		}
		copy(dst, src)
		return nil
	}
	if err := fill("coordinator", b.Coordinator[:], j.Coordinator); err != nil {
		return nil, err
	}
	if err := fill("fleet_id", b.FleetID[:], j.FleetId); err != nil {
		return nil, err
	}
	if err := fill("hotkey", b.Hotkey[:], j.Hotkey); err != nil {
		return nil, err
	}
	if err := fill("client_id", b.ClientID[:], j.ClientId); err != nil {
		return nil, err
	}
	if err := fill("client_key", b.ClientKey[:], j.ClientKey); err != nil {
		return nil, err
	}
	if err := fill("commitment_hash", b.CommitmentHash[:], j.CommitmentHash); err != nil {
		return nil, err
	}
	if err := b.Validate(); err != nil {
		return nil, err
	}
	return b, nil
}

// snDevice holds what signing needs: this client's id and its key's seed.
type snDevice struct {
	clientId      connect.Id
	clientKeySeed func() []byte
}

func (self *snDevice) snClientPrivateKey() (ed25519.PrivateKey, error) {
	if self.clientKeySeed == nil {
		return nil, errors.New("client key unavailable")
	}
	seed := self.clientKeySeed()
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("client key unavailable")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// GetSnClientKey returns this device's Ed25519 client public key (0x hex),
// the `client_key` the server puts in a fleet binding for this client.
func (self *snDevice) GetSnClientKey() string {
	key, err := self.snClientPrivateKey()
	if err != nil {
		return ""
	}
	return "0x" + hex.EncodeToString(key.Public().(ed25519.PublicKey))
}

// SignSnFleetBinding signs a fleet binding (json, fields per WHITEPAPER
// §11.4: chain_id, netuid, coordinator, fleet_id, hotkey, client_id,
// client_key, generation, valid_from_epoch, valid_to_epoch,
// commitment_hash) with this device's client key. The binding must name
// this client and its key: apps sign a pasted binding, and a binding for
// another key must never get this device's signature. Only the canonical
// binding digest is signed, never the given bytes. This runs in the process
// that holds the key (DeviceLocal; DeviceRemote forwards the json over rpc).
// Returns the 64-byte signature as 0x hex.
func (self *snDevice) SignSnFleetBinding(bindingJson string) (string, error) {
	b, err := snParseFleetBinding(bindingJson)
	if err != nil {
		return "", err
	}
	if b.ClientID != [16]byte(self.clientId) {
		return "", errors.New("binding client_id is not this device")
	}
	key, err := self.snClientPrivateKey()
	if err != nil {
		return "", err
	}
	// protocol SignClient checks this too; refuse here first so the check
	// does not depend on that layer
	if !bytes.Equal(b.ClientKey[:], key.Public().(ed25519.PublicKey)) {
		return "", errors.New("binding client_key is not this device's client key")
	}
	signature, err := b.SignClient(key)
	if err != nil {
		return "", err
	}
	return "0x" + hex.EncodeToString(signature), nil
}

// snFleetRevokeJson is the wire form of a revocation a device is asked to sign.
type snFleetRevokeJson struct {
	ChainId        snFlexUint  `json:"chain_id"`
	Netuid         snFlexUint  `json:"netuid"`
	Coordinator    snFlexBytes `json:"coordinator"`
	ClientId       snFlexBytes `json:"client_id"`
	Generation     snFlexUint  `json:"generation"`
	EffectiveEpoch snFlexUint  `json:"effective_epoch"`
}

// SignSnFleetRevoke signs a revocation of this client's own fleet binding (json:
// chain_id, netuid, coordinator, client_id, generation, effective_epoch) with this
// device's client key, for Leave. The coordinator needs nothing else, so any device
// can leave by itself. Only the canonical digest is signed, and only for this
// client's id. Returns the 64-byte signature as 0x hex.
func (self *snDevice) SignSnFleetRevoke(revokeJson string) (string, error) {
	decoder := json.NewDecoder(strings.NewReader(revokeJson))
	decoder.DisallowUnknownFields()
	var j snFleetRevokeJson
	if err := decoder.Decode(&j); err != nil {
		return "", fmt.Errorf("revoke json: %w", err)
	}
	if j.Netuid > 0xffff || len(j.Coordinator) != 20 || len(j.ClientId) != 16 {
		return "", errors.New("revoke json has a malformed netuid, coordinator or client_id")
	}
	revoke := protocol.FleetRevoke{
		ChainID:        uint64(j.ChainId),
		Netuid:         uint16(j.Netuid),
		Coordinator:    [20]byte(j.Coordinator),
		ClientID:       [16]byte(j.ClientId),
		Generation:     uint64(j.Generation),
		EffectiveEpoch: uint64(j.EffectiveEpoch),
	}
	if revoke.ClientID != [16]byte(self.clientId) {
		return "", errors.New("revoke client_id is not this device")
	}
	key, err := self.snClientPrivateKey()
	if err != nil {
		return "", err
	}
	signature, err := revoke.SignClient(key)
	if err != nil {
		return "", err
	}
	return "0x" + hex.EncodeToString(signature), nil
}

// The number and hex forms a binding may use.
var maxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

func parseHexBytes(s string) ([]byte, error) {
	s = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "0x"), "0X")
	if len(s)%2 == 1 {
		s = "0" + s
	}
	return hex.DecodeString(s)
}

func parseUint256(s string) (*big.Int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty number")
	}
	v := new(big.Int)
	var ok bool
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		_, ok = v.SetString(s[2:], 16)
	} else {
		_, ok = v.SetString(s, 10)
	}
	if !ok || v.Sign() < 0 || v.Cmp(maxUint256) > 0 {
		return nil, fmt.Errorf("invalid uint256 %q", s)
	}
	return v, nil
}
