package fleetdevice

// A device's half of a Top 200 claim.
//
// Signing a binding takes this device out of the earnings pool from the binding's
// first epoch and puts it in a fleet whose hotkey another key holds. A person used
// to decide that. Here no person looks, so the device checks for itself that the
// binding names its own client id and key, carries a valid hotkey signature, and
// names a hotkey the network's coldkey authorized. It pins that coldkey when it
// first sees the network's consent, before there is anything to attack, and pins
// the hotkey when it first sees one authorized. A changed coldkey or hotkey stops
// signing and says why. The server can't change any of that: it chooses devices
// and carries messages.
//
// Everything a device received and signed is saved through SnFleetDeviceStore
// before its signature leaves, so a restart mid-binding sends the same signature
// again rather than signing twice.
//
// The server decides when to ask again, within bounds this code holds. A check
// costs the server almost nothing, since it answers from its short list of
// networks, and the check is slow and jittered because every device asks.

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urfoundation/sn/protocol"
	"github.com/urnetwork/connect"

	"github.com/urnetwork/connect/fleetdevice/fleetauth"
)

// Why a device refused a binding, in SnFleetDeviceCheckResult.RefusalCode.
const (
	SnFleetRefusalOtherClient        = fleetauth.FleetRefusalOtherClient
	SnFleetRefusalOtherClientKey     = fleetauth.FleetRefusalOtherClientKey
	SnFleetRefusalBadBinding         = fleetauth.FleetRefusalBadBinding
	SnFleetRefusalBadHotkeySignature = fleetauth.FleetRefusalBadHotkeySignature
	SnFleetRefusalColdkeyNotPinned   = fleetauth.FleetRefusalColdkeyNotPinned
	SnFleetRefusalBadConsent         = fleetauth.FleetRefusalBadConsent
	SnFleetRefusalColdkeyChanged     = fleetauth.FleetRefusalColdkeyChanged
	SnFleetRefusalHotkeyChanged      = fleetauth.FleetRefusalHotkeyChanged
	SnFleetRefusalBadAuthorization   = fleetauth.FleetRefusalBadAuthorization
	SnFleetRefusalNotAuthorized      = fleetauth.FleetRefusalNotAuthorized
	SnFleetRefusalGenerationReplayed = fleetauth.FleetRefusalGenerationReplayed
	SnFleetRefusalLeft               = fleetauth.FleetRefusalLeft
	SnFleetRefusalStateUnreadable    = fleetauth.FleetRefusalStateUnreadable
)

// What one check did, in SnFleetDeviceCheckResult.Action.
const (
	// nothing asked of this device
	SnFleetDeviceActionNone = "none"
	// first sight of the network's consent: the coldkey is pinned
	SnFleetDeviceActionPinned = "pinned"
	// a binding checked, signed, saved and sent
	SnFleetDeviceActionSigned = "signed"
	// a binding this device already signed, sent again without signing
	SnFleetDeviceActionResent  = "resent"
	SnFleetDeviceActionRefused = "refused"
)

const (
	snFleetDeviceStateSchema = "urnetwork-fleet-device-state-v1"
	// how many signed bindings a device keeps, newest last: a binding lasts up
	// to 12 epochs, so this reaches back years
	snFleetDeviceMaxSigned = 8

	// when there is no answer to go by: the server hasn't this route yet, the
	// network is down, or the request failed
	snFleetDeviceCheckDefault = 24 * time.Hour
	// no server answer moves a check outside these
	snFleetDeviceCheckMin = 10 * time.Minute
	// a week and a day: while binding is closed the server asks for a week
	snFleetDeviceCheckMax = 8 * 24 * time.Hour
	// a run that finds its saved check overdue makes it within this, spread out
	snFleetDeviceCheckOverdue = time.Hour
	// a server without the route yet: it gets one when binding is about to open, and
	// asking daily until then would only be load
	snFleetDeviceCheckNoRoute = 7 * 24 * time.Hour

	snFleetDeviceCheckTimeout = 2 * time.Minute
)

// SnFleetDeviceStore is where a device saves what it pinned, received and signed.
// The app's store, or a file in `provider`'s state directory. It must survive a
// restart, and it must not be readable by another network's session.
type SnFleetDeviceStore interface {
	// the saved text, "" when nothing has ever been saved. On a read failure,
	// any other text: it fails to parse and stops signing, where a "" would pin
	// the next coldkey as if this were a new device.
	LoadSnFleetDeviceState() string
	// true once the text is durably saved
	SaveSnFleetDeviceState(stateJson string) bool
}

// What one check did.
type SnFleetDeviceCheckResult struct {
	Action string `json:"action"`
	// with SnFleetDeviceActionRefused, one of the SnFleetRefusal codes
	RefusalCode string `json:"refusal_code,omitempty"`
	// why, in a sentence for a log or a screen
	RefusalMessage string `json:"refusal_message,omitempty"`
	// true when the refusal came from the optional configured payout wallet check
	ExpectedColdkeyMismatch bool `json:"expected_coldkey_mismatch,omitempty"`
	// the binding's generation, 0 when there was none
	Generation  int64 `json:"generation,omitempty"`
	BindingOpen bool  `json:"binding_open"`
	// when to check next, jittered
	NextCheckSeconds int64 `json:"next_check_seconds"`
	// the server didn't take the signature; the next check sends it again
	SendFailed bool `json:"send_failed,omitempty"`

	// the leave the server asked this device to run once more
	leftAgain *SnFleetDeviceLeaveOutcome
}

// How a Leave went.
type SnFleetDeviceLeaveOutcome struct {
	// the server took it. A device that was never bound has nothing on chain
	Left bool `json:"left"`
	// the first epoch this device is back in the pool; 0 when it was never bound
	EffectiveEpoch int64 `json:"effective_epoch"`
	// true only when GET /sn/fleet/device/binding returned 404 and the device
	// had no local signed binding history: local signing is stopped, remote state
	// is unknown (not confirmed on chain).
	RemoteUnknown bool `json:"remote_unknown,omitempty"`
}

// SnFleetDeviceListener hears each background check of SnFleetDevice.RunWithContext.
type SnFleetDeviceListener interface {
	SnFleetDeviceChecked(result *SnFleetDeviceCheckResult)
}

// One binding this device signed.
type snFleetSignedBinding struct {
	Digest          string `json:"digest"`
	Generation      int64  `json:"generation"`
	BindingJson     string `json:"binding_json"`
	HotkeySignature string `json:"hotkey_signature"`
	ClientSignature string `json:"client_signature"`
	// Legacy field only: stripped on load and never written on new bindings so
	// no plaintext coldkey address is retained on disk.
	Authorization *snFleetSignedMessage `json:"authorization,omitempty"`
	SignedMillis  int64                 `json:"signed_millis"`
}

// What a device remembers. The payout coldkey is stored only as a salted hash.
type snFleetDeviceState struct {
	Schema    string `json:"schema"`
	NetworkId string `json:"network_id"`
	ClientId  string `json:"client_id"`
	// Legacy plaintext coldkey field: migrated to ColdkeyHash on load and never written.
	Coldkey string `json:"coldkey,omitempty"`
	// Salted hash of the coldkey from the network's consent when this device pinned it.
	ColdkeyHash       *SaltedColdkeyHash `json:"coldkey_hash,omitempty"`
	ConsentGeneration int64              `json:"consent_generation,omitempty"`
	// the hotkey that coldkey first authorized
	Hotkey string `json:"hotkey,omitempty"`
	// newest last
	Signed []*snFleetSignedBinding `json:"signed,omitempty"`
	// this device left; it signs nothing until someone resets it
	Left bool `json:"left,omitempty"`
	// when the next check is due, so a restart doesn't ask sooner than the server said
	NextCheckMillis int64 `json:"next_check_millis,omitempty"`
}

func (self *snFleetDeviceState) hasColdkeyPin() bool {
	return self != nil && self.ColdkeyHash != nil
}

func snFleetHex(b []byte) string {
	return "0x" + hex.EncodeToString(b)
}

func snFleetParseHex(value string) ([]byte, error) {
	return hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(value), "0x"))
}

// snFleetDecodeDeviceState reads the schema before the whole state, so a state
// of a newer schema stays a known newer format even when a field's type changed.
func snFleetDecodeDeviceState(saved string) (*snFleetDeviceState, error) {
	header := &struct {
		Schema string `json:"schema"`
	}{}
	if err := json.Unmarshal([]byte(saved), header); err != nil {
		return nil, ErrFleetStateUnreadable
	}
	if header.Schema != snFleetDeviceStateSchema {
		return nil, ErrFleetStateUnknownSchema
	}
	state := &snFleetDeviceState{}
	if err := json.Unmarshal([]byte(saved), state); err != nil {
		return nil, ErrFleetStateUnreadable
	}
	return state, nil
}

// The saved state, or a new one for this identity. Text that isn't a state is an
// error: the device can't tell what it pinned, and a new state would pin whatever
// arrives next. A state of another identity, when a host signs in somewhere else,
// is not this device's history.
//
// Any legacy plaintext coldkey pin or saved authorization text containing a
// coldkey is migrated in place to a salted hash / redacted form, returning
// migrated=true so the caller persists the scrubbed state immediately.
func snFleetLoadDeviceState(saved string, networkId connect.Id, clientId connect.Id) (*snFleetDeviceState, bool, error) {
	fresh := &snFleetDeviceState{Schema: snFleetDeviceStateSchema, NetworkId: networkId.String(), ClientId: clientId.String()}
	if saved == "" {
		return fresh, false, nil
	}
	state, err := snFleetDecodeDeviceState(saved)
	if err != nil {
		if errors.Is(err, ErrFleetStateUnknownSchema) {
			return nil, false, errors.New("the saved fleet state has another format")
		}
		return nil, false, errors.New("the saved fleet state can't be read")
	}
	if state.NetworkId != networkId.String() || state.ClientId != clientId.String() {
		return fresh, false, nil
	}
	migrated := false
	if state.ColdkeyHash != nil {
		if err := state.ColdkeyHash.Validate(); err != nil {
			return nil, false, errors.New("the saved fleet state has an invalid payout wallet hash")
		}
	}
	if state.Coldkey != "" {
		legacyKey, err := ParseColdkeyAddress(state.Coldkey)
		if err != nil {
			return nil, false, errors.New("the saved fleet state has an invalid legacy payout wallet pin")
		}
		if state.ColdkeyHash == nil {
			hashed, err := HashColdkey(legacyKey)
			if err != nil {
				return nil, false, errors.New("could not migrate legacy payout wallet pin")
			}
			state.ColdkeyHash = hashed
		} else if !state.ColdkeyHash.Match(legacyKey) {
			return nil, false, errors.New("the saved fleet state has conflicting payout wallet pins")
		}
		state.Coldkey = ""
		migrated = true
	}
	for _, signed := range state.Signed {
		if signed != nil && signed.Authorization != nil {
			signed.Authorization = nil
			migrated = true
		}
	}
	return state, migrated, nil
}

func snFleetDeviceRefusal(code string, format string, args ...any) *SnFleetDeviceCheckResult {
	return &SnFleetDeviceCheckResult{Action: SnFleetDeviceActionRefused, RefusalCode: code, RefusalMessage: fmt.Sprintf(format, args...)}
}

// What a consent check decided.
func snFleetPinConsent(state *snFleetDeviceState, networkId connect.Id, consent *snFleetSignedMessage, expected *SaltedColdkeyHash, siblingPins []*SaltedColdkeyHash) (*SnFleetDeviceCheckResult, bool) {
	statement, err := decodeSnNetworkConsentStatement(consent.Message)
	if err != nil {
		return snFleetDeviceRefusal(SnFleetRefusalBadConsent, "The network's consent can't be read."), false
	}
	if statement.NetworkId != [16]byte(networkId) {
		return snFleetDeviceRefusal(SnFleetRefusalBadConsent, "The consent names another network."), false
	}
	signature, err := snFleetParseHex(consent.Signature)
	if err != nil || !fleetauth.VerifyWalletSignature(statement.Coldkey, consent.Message, signature) {
		return snFleetDeviceRefusal(SnFleetRefusalBadConsent, "The network's consent isn't signed by its coldkey."), false
	}
	if expected != nil && !expected.Match(statement.Coldkey) {
		r := snFleetDeviceRefusal(SnFleetRefusalColdkeyChanged, "The network's payout wallet does not match the configured payout wallet check, so this device stopped signing. Test an address with urnet-tools fleet wallet check, or update the check with urnet-tools fleet wallet set or clear.")
		r.ExpectedColdkeyMismatch = true
		return r, false
	}
	if !state.hasColdkeyPin() {
		if !siblingPinsMatch(siblingPins, statement.Coldkey) {
			return snFleetDeviceRefusal(SnFleetRefusalColdkeyChanged, "The network's payout wallet does not match the wallet pinned by sibling slots on this provider, so this device stopped signing. Test an address with: urnet-tools fleet wallet check"), false
		}
		hashed, err := HashColdkey(statement.Coldkey)
		if err != nil {
			return snFleetDeviceRefusal(SnFleetRefusalBadConsent, "The network's payout wallet could not be pinned."), false
		}
		state.Coldkey = ""
		state.ColdkeyHash = hashed
		state.ConsentGeneration = int64(statement.Generation)
		return nil, true
	}
	if !state.ColdkeyHash.Match(statement.Coldkey) {
		return snFleetDeviceRefusal(SnFleetRefusalColdkeyChanged, "The network's payout wallet changed from the pinned wallet, so this device stopped signing. Test an address with: urnet-tools fleet wallet check"), false
	}
	if !siblingPinsMatch(siblingPins, statement.Coldkey) {
		return snFleetDeviceRefusal(SnFleetRefusalColdkeyChanged, "The network's payout wallet does not match the wallet pinned by sibling slots on this provider, so this device stopped signing. Test an address with: urnet-tools fleet wallet check"), false
	}
	if state.ConsentGeneration < int64(statement.Generation) {
		state.ConsentGeneration = int64(statement.Generation)
		return nil, true
	}
	return nil, false
}

// Whether an authorization names other keys than this device pinned, with no binding to
// decide about. An authorization that doesn't verify says nothing.
func snFleetCheckPins(state *snFleetDeviceState, networkId connect.Id, signed *snFleetSignedMessage, expected *SaltedColdkeyHash, siblingPins []*SaltedColdkeyHash) *SnFleetDeviceCheckResult {
	if signed == nil || state.Left {
		return nil
	}
	signature, err := snFleetParseHex(signed.Signature)
	if err != nil {
		return nil
	}
	authorization, err := fleetauth.VerifyFleetHotkeyAuthorization(signed.Message, signature)
	if err != nil || authorization.NetworkID != [16]byte(networkId) {
		return nil
	}
	if expected != nil && !expected.Match(authorization.Coldkey) {
		r := snFleetDeviceRefusal(SnFleetRefusalColdkeyChanged, "The hotkey is authorized by a payout wallet that does not match the configured payout wallet check, so this device stopped signing. Test an address with urnet-tools fleet wallet check, or update the check with urnet-tools fleet wallet set or clear.")
		r.ExpectedColdkeyMismatch = true
		return r
	}
	if state.hasColdkeyPin() {
		if refusal := snFleetColdkeyRefusal(state, authorization.Coldkey); refusal != nil {
			return refusal
		}
	}
	if !siblingPinsMatch(siblingPins, authorization.Coldkey) {
		return snFleetDeviceRefusal(SnFleetRefusalColdkeyChanged, "The hotkey is authorized by a different payout wallet than the one pinned by sibling slots on this provider, so this device stopped signing. Test an address with: urnet-tools fleet wallet check")
	}
	return snFleetHotkeyRefusal(state, authorization.Hotkey)
}

// The refusal of a hotkey another coldkey authorized than the one this device pinned.
func snFleetColdkeyRefusal(state *snFleetDeviceState, authorized [32]byte) *SnFleetDeviceCheckResult {
	if state.hasColdkeyPin() && state.ColdkeyHash.Match(authorized) {
		return nil
	}
	return snFleetDeviceRefusal(SnFleetRefusalColdkeyChanged, "The hotkey is authorized by a different payout wallet than the one this device pinned, so it stopped signing. Test an address with: urnet-tools fleet wallet check")
}

// The refusal of another hotkey than the one this device pinned, once it pinned one.
func snFleetHotkeyRefusal(state *snFleetDeviceState, authorized [32]byte) *SnFleetDeviceCheckResult {
	hotkey := snFleetHex(authorized[:])
	if state.Hotkey == "" || hotkey == state.Hotkey {
		return nil
	}
	return snFleetDeviceRefusal(SnFleetRefusalHotkeyChanged, "The fleet's hotkey changed from %s to %s, so this device stopped signing. If that was you, run the reset for this device.", state.Hotkey, hotkey)
}

// A decision about one piece of work. It signs nothing itself: the caller saves
// the state first.
type snFleetBindingDecision struct {
	refusal *SnFleetDeviceCheckResult
	// the checked binding, nil when none was offered or it was refused
	binding *protocol.FleetBinding
	digest  string
	// a binding this device has already signed
	signed *snFleetSignedBinding
}

// snFleetCheckBinding runs every check a device owes a binding, in the order that
// says the most useful thing when several fail. The state's hotkey pin is set only
// when the binding passes all of them, so a refused binding pins nothing.
func snFleetCheckBinding(state *snFleetDeviceState, networkId connect.Id, clientId connect.Id, clientKey []byte, work *snFleetDeviceWork, expected *SaltedColdkeyHash, siblingPins []*SaltedColdkeyHash) *snFleetBindingDecision {
	refuse := func(code string, format string, args ...any) *snFleetBindingDecision {
		return &snFleetBindingDecision{refusal: snFleetDeviceRefusal(code, format, args...)}
	}
	if state.Left {
		return refuse(SnFleetRefusalLeft, "This device left the fleet, so it signs nothing until it's reset.")
	}
	binding, err := snParseFleetBinding(work.BindingJson)
	if err != nil {
		return refuse(SnFleetRefusalBadBinding, "The binding can't be read: %s.", err)
	}
	digest, err := binding.Digest()
	if err != nil {
		return refuse(SnFleetRefusalBadBinding, "The binding can't be read: %s.", err)
	}
	decision := &snFleetBindingDecision{digest: snFleetHex(digest[:])}
	refusedWith := func(refusal *SnFleetDeviceCheckResult) *snFleetBindingDecision {
		decision.refusal = refusal
		decision.refusal.Generation = int64(binding.Generation)
		return decision
	}
	refused := func(code string, format string, args ...any) *snFleetBindingDecision {
		return refusedWith(snFleetDeviceRefusal(code, format, args...))
	}
	if binding.ClientID != [16]byte(clientId) {
		return refused(SnFleetRefusalOtherClient, "The binding names another client, %s.", connect.Id(binding.ClientID))
	}
	if len(clientKey) != ed25519.PublicKeySize || string(binding.ClientKey[:]) != string(clientKey) {
		return refused(SnFleetRefusalOtherClientKey, "The binding names another client key, %s.", snFleetHex(binding.ClientKey[:]))
	}
	if !state.hasColdkeyPin() {
		return refused(SnFleetRefusalColdkeyNotPinned, "This device hasn't seen its network's consent, so it has no payout wallet pinned.")
	}
	if work.Authorization == nil {
		return refused(SnFleetRefusalBadAuthorization, "The binding comes with no authorization from the network's coldkey.")
	}
	authorizationSignature, err := snFleetParseHex(work.Authorization.Signature)
	if err != nil {
		return refused(SnFleetRefusalBadAuthorization, "The authorization's signature can't be read.")
	}
	authorization, err := fleetauth.VerifyFleetHotkeyAuthorization(work.Authorization.Message, authorizationSignature)
	if err != nil {
		return refused(SnFleetRefusalBadAuthorization, "The hotkey's authorization doesn't verify: %s.", err)
	}
	if authorization.NetworkID != [16]byte(networkId) {
		return refused(SnFleetRefusalBadAuthorization, "The authorization names another network.")
	}
	if expected != nil && !expected.Match(authorization.Coldkey) {
		r := snFleetDeviceRefusal(SnFleetRefusalColdkeyChanged, "The hotkey is authorized by a payout wallet that does not match the configured payout wallet check, so this device stopped signing. Test an address with urnet-tools fleet wallet check, or update the check with urnet-tools fleet wallet set or clear.")
		r.ExpectedColdkeyMismatch = true
		return refusedWith(r)
	}
	if refusal := snFleetColdkeyRefusal(state, authorization.Coldkey); refusal != nil {
		return refusedWith(refusal)
	}
	if !siblingPinsMatch(siblingPins, authorization.Coldkey) {
		return refused(SnFleetRefusalColdkeyChanged, "The hotkey is authorized by a different payout wallet than the one pinned by sibling slots on this provider, so this device stopped signing. Test an address with: urnet-tools fleet wallet check")
	}
	if authorization.Hotkey != binding.Hotkey || authorization.ChainID != binding.ChainID || authorization.Netuid != binding.Netuid || authorization.Coordinator != binding.Coordinator {
		return refused(SnFleetRefusalNotAuthorized, "The binding's hotkey or deployment isn't the one the coldkey authorized.")
	}
	if refusal := snFleetHotkeyRefusal(state, binding.Hotkey); refusal != nil {
		return refusedWith(refusal)
	}
	hotkeySignature, err := snFleetParseHex(work.HotkeySignature)
	if err != nil || !fleetauth.VerifyHotkey(*binding, hotkeySignature) {
		return refused(SnFleetRefusalBadHotkeySignature, "The hotkey's signature over the binding doesn't verify.")
	}
	var maxSignedGen uint64
	for _, signed := range state.Signed {
		if uint64(signed.Generation) > maxSignedGen {
			maxSignedGen = uint64(signed.Generation)
		}
	}
	if binding.Generation < maxSignedGen {
		return refused(SnFleetRefusalGenerationReplayed, "This device already signed generation %d, so it won't resend or sign an older binding for generation %d.", maxSignedGen, binding.Generation)
	}
	for _, signed := range state.Signed {
		if signed.Digest == decision.digest {
			decision.binding = binding
			decision.signed = signed
			return decision
		}
	}
	for _, signed := range state.Signed {
		// generations only go up: this device can't have two bindings of one
		// generation, or go back to an older one
		if uint64(signed.Generation) >= binding.Generation {
			return refused(SnFleetRefusalGenerationReplayed, "This device already signed generation %d, so it won't sign a different binding for generation %d.", signed.Generation, binding.Generation)
		}
	}
	decision.binding = binding
	return decision
}

// snFleetDeviceSigner holds the client key. It repeats the client id and key
// checks itself.
type snFleetDeviceSigner interface {
	GetSnClientKey() string
	SignSnFleetBinding(bindingJson string) (string, error)
	SignSnFleetRevoke(revokeJson string) (string, error)
}

// SnFleetDevice runs a device's half of the claim. Safe for concurrent use.
type SnFleetDevice struct {
	server          snFleetServer
	signer          snFleetDeviceSigner
	clientId        connect.Id
	store           SnFleetDeviceStore
	expectedColdkey func() (*SaltedColdkeyHash, error)
	// optional lookup of sibling slots' pins under the same network
	siblingColdkeyPin    func(networkId connect.Id) ([]*SaltedColdkeyHash, error)
	siblingPinLock       *sync.Mutex
	siblingPinCommitLock func(func() error) error
	canSign              func() error
	now                  func() time.Time
	// [0, n)
	random func(n int64) int64
	sleep  func(ctx context.Context, delay time.Duration) bool

	stateLock sync.Mutex
}

// SetExpectedColdkey configures an optional salted-hash payout wallet check.
// When the callback returns (nil, nil), no check is configured and first consent
// is pinned as usual. When it returns an error, signing fails closed.
func (self *SnFleetDevice) SetExpectedColdkey(fn func() (*SaltedColdkeyHash, error)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.expectedColdkey = fn
}

// SetSiblingColdkeyPin configures a lookup for a payout wallet pinned by a
// sibling slot of the same running provider under the same network id.
// When lock is non-nil it is held across the sibling lookup and the save of a
// new pin so two sibling slots cannot race to pin different wallets.
func (self *SnFleetDevice) SetSiblingColdkeyPin(lock *sync.Mutex, fn func(networkId connect.Id) ([]*SaltedColdkeyHash, error)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.siblingPinLock = lock
	self.siblingColdkeyPin = fn
}

// SetSiblingPinCommitLock configures an optional cross-process serializer held
// across the sibling scan and the save of a first pin. When nil, only the
// in-process lock passed to SetSiblingColdkeyPin serializes writers.
func (self *SnFleetDevice) SetSiblingPinCommitLock(withLock func(func() error) error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.siblingPinCommitLock = withLock
}

// SetCanSign configures an optional runtime check called before signing a new
// binding. Returning an error stops the signature from being created or sent.
func (self *SnFleetDevice) SetCanSign(fn func() error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.canSign = fn
}

func (self *SnFleetDevice) loadExpectedColdkey() (*SaltedColdkeyHash, error) {
	if self.expectedColdkey == nil {
		return nil, nil
	}
	h, err := self.expectedColdkey()
	if err != nil {
		return nil, err
	}
	if h != nil {
		if err := h.Validate(); err != nil {
			return nil, errors.New("the configured payout wallet check is unreadable")
		}
	}
	return h, nil
}

func (self *SnFleetDevice) loadSiblingColdkeyPins(networkId connect.Id) ([]*SaltedColdkeyHash, error) {
	if self.siblingColdkeyPin == nil {
		return nil, nil
	}
	pins, err := self.siblingColdkeyPin(networkId)
	if err != nil {
		return nil, err
	}
	for _, h := range pins {
		if h != nil {
			if err := h.Validate(); err != nil {
				return nil, errors.New("a sibling slot's payout wallet pin is unreadable")
			}
		}
	}
	return pins, nil
}

func (self *SnFleetDevice) withSiblingPinLocks(fn func() error) error {
	if self.siblingPinLock != nil {
		self.siblingPinLock.Lock()
		defer self.siblingPinLock.Unlock()
	}
	if self.siblingPinCommitLock != nil {
		return self.siblingPinCommitLock(fn)
	}
	return fn()
}

func siblingPinsMatch(pins []*SaltedColdkeyHash, candidate [32]byte) bool {
	for _, pin := range pins {
		if pin != nil && !pin.Match(candidate) {
			return false
		}
	}
	return true
}

func newSnFleetDevice(server snFleetServer, signer snFleetDeviceSigner, clientId connect.Id, store SnFleetDeviceStore) *SnFleetDevice {
	return &SnFleetDevice{
		server:   server,
		signer:   signer,
		clientId: clientId,
		store:    store,
		now:      time.Now,
		random:   rand.Int64N,
		sleep: func(ctx context.Context, delay time.Duration) bool {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(delay):
				return true
			}
		},
	}
}

// A client key held directly: `provider`, whose key is .provider.key. Slots on one
// host share a key under separate client ids, and each slot has its own.
type snFleetSeedSigner struct {
	snDevice *snDevice
}

func (self *snFleetSeedSigner) GetSnClientKey() string {
	return self.snDevice.GetSnClientKey()
}

func (self *snFleetSeedSigner) SignSnFleetBinding(bindingJson string) (string, error) {
	return self.snDevice.SignSnFleetBinding(bindingJson)
}

func (self *snFleetSeedSigner) SignSnFleetRevoke(revokeJson string) (string, error) {
	return self.snDevice.SignSnFleetRevoke(revokeJson)
}

// NewSnFleetDeviceWithClientKey is for `provider`, which holds its client key
// itself.
func NewSnFleetDeviceWithClientKey(api *Api, clientId connect.Id, clientKeySeed []byte, store SnFleetDeviceStore) *SnFleetDevice {
	seed := append([]byte(nil), clientKeySeed...)
	return newSnFleetDevice(api, &snFleetSeedSigner{snDevice: &snDevice{clientId: clientId, clientKeySeed: func() []byte { return seed }}}, clientId, store)
}

func (self *SnFleetDevice) networkId() (connect.Id, error) {
	networkId, ok := credentialNetworkId(self.server.snFleetByJwt())
	if !ok {
		return connect.Id{}, errors.New("this device isn't signed in")
	}
	return networkId, nil
}

func (self *SnFleetDevice) clientKey() ([]byte, error) {
	key := self.signer.GetSnClientKey()
	if key == "" {
		return nil, errors.New("the client key isn't available right now")
	}
	return snFleetParseHex(key)
}

// The next check's delay: the server's choice, inside the bounds, give or take a
// quarter.
func (self *SnFleetDevice) nextCheck(serverSeconds int64) time.Duration {
	delay := snFleetDeviceCheckDefault
	if 0 < serverSeconds {
		delay = max(snFleetDeviceCheckMin, min(snFleetDeviceCheckMax, time.Duration(serverSeconds)*time.Second))
	}
	spread := int64(delay / 2)
	return delay - delay/4 + time.Duration(self.random(spread))
}

// What's saved for this device and its session's network.
func (self *SnFleetDevice) savedState() (*snFleetDeviceState, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	networkId, err := self.networkId()
	if err != nil {
		return nil, err
	}
	state, _, err := snFleetLoadDeviceState(self.store.LoadSnFleetDeviceState(), networkId, self.clientId)
	return state, err
}

func (self *SnFleetDevice) saveState(state *snFleetDeviceState) bool {
	state.Coldkey = ""
	for _, signed := range state.Signed {
		if signed != nil {
			signed.Authorization = nil
		}
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return false
	}
	return self.store.SaveSnFleetDeviceState(string(encoded))
}

// CheckSync asks the server once and does what it asks, if the checks allow it.
func (self *SnFleetDevice) CheckSync(ctx context.Context) (*SnFleetDeviceCheckResult, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.checkWithLock(ctx)
}

func (self *SnFleetDevice) checkWithLock(ctx context.Context) (*SnFleetDeviceCheckResult, error) {
	networkId, err := self.networkId()
	if err != nil {
		return nil, err
	}
	state, migrated, err := snFleetLoadDeviceState(self.store.LoadSnFleetDeviceState(), networkId, self.clientId)
	if err != nil {
		// no request either: nothing it could answer is usable
		result := snFleetDeviceRefusal(SnFleetRefusalStateUnreadable, "%s, so this device stopped signing.", err)
		result.NextCheckSeconds = int64(self.nextCheck(0) / time.Second)
		return result, nil
	}
	if migrated && !self.saveState(state) {
		return nil, errors.New("the migrated fleet state could not be saved")
	}
	if _, err := self.loadExpectedColdkey(); err != nil {
		result := snFleetDeviceRefusal(SnFleetRefusalStateUnreadable, "The configured payout wallet check can't be read, so this device stopped signing.")
		result.NextCheckSeconds = int64(self.nextCheck(0) / time.Second)
		return result, nil
	}
	work, err := self.server.snFleetDeviceWork(ctx, &snFleetDeviceWorkArgs{
		// asking for the consent says this device wants in, so one that left before it
		// saw a consent doesn't. The coldkey is never sent in query parameters.
		NeedConsent: !state.hasColdkeyPin() && !state.Left,
		Hotkey:      state.Hotkey,
	})
	if err != nil {
		return nil, err
	}
	if work == nil {
		return nil, errSnFleetNoResult
	}
	// The operator can finish a wallet check change while the request is in
	// flight. Re-read the policy before pinning, signing or resending. Working
	// from it under the commit lock happens in applyWork.
	if _, err := self.loadExpectedColdkey(); err != nil {
		result := snFleetDeviceRefusal(SnFleetRefusalStateUnreadable, "The configured payout wallet check can't be read, so this device stopped signing.")
		result.NextCheckSeconds = int64(self.nextCheck(0) / time.Second)
		return result, nil
	}
	result := &SnFleetDeviceCheckResult{Action: SnFleetDeviceActionNone}
	if state.Left && work.LeaveAgain {
		outcome, err := self.leaveWithLock(ctx, true)
		if err != nil {
			return nil, err
		}
		result.leftAgain = outcome
	}
	if err := self.applyWork(ctx, state, networkId, work, result); err != nil {
		return nil, err
	}
	result.BindingOpen = work.BindingOpen
	result.NextCheckSeconds = int64(self.nextCheck(work.NextCheckSeconds) / time.Second)
	return result, nil
}

// applyWork does what the answer asks, if the checks allow it. The payout
// wallet check can change while the work request is out, so it is read again
// inside the commit lock the wallet writer takes: the pin, signature or resend
// decision and the dispatch that follows either see a completed change or
// happen before it.
func (self *SnFleetDevice) applyWork(ctx context.Context, state *snFleetDeviceState, networkId connect.Id, work *snFleetDeviceWork, result *SnFleetDeviceCheckResult) error {
	return self.withSiblingPinLocks(func() error {
		expected, err := self.loadExpectedColdkey()
		if err != nil {
			*result = *snFleetDeviceRefusal(SnFleetRefusalStateUnreadable, "The configured payout wallet check can't be read, so this device stopped signing.")
			return nil
		}
		return self.applyWorkLocked(ctx, state, networkId, work, expected, result)
	})
}

func (self *SnFleetDevice) applyWorkLocked(ctx context.Context, state *snFleetDeviceState, networkId connect.Id, work *snFleetDeviceWork, expected *SaltedColdkeyHash, result *SnFleetDeviceCheckResult) error {
	if work.Consent != nil {
		var siblingPins []*SaltedColdkeyHash
		if self.siblingColdkeyPin != nil {
			var siblingErr error
			siblingPins, siblingErr = self.loadSiblingColdkeyPins(networkId)
			if siblingErr != nil {
				*result = *snFleetDeviceRefusal(SnFleetRefusalStateUnreadable, "A sibling slot's saved fleet state can't be read, so this device stopped signing.")
				return nil
			}
		}
		refusal, changed := snFleetPinConsent(state, networkId, work.Consent, expected, siblingPins)
		if refusal == nil && changed {
			if !self.saveState(state) {
				return errors.New("the fleet state could not be saved")
			}
			result.Action = SnFleetDeviceActionPinned
		}
		if refusal != nil {
			// Any consent refusal stops processing this response immediately,
			// even when a binding accompanies it. When a binding is present,
			// report the refusal for its digest so the server stops offering it,
			// while still signing nothing and saving no pin.
			*result = *refusal
			if work.BindingJson != "" {
				if binding, err := snParseFleetBinding(work.BindingJson); err == nil {
					if digest, err := binding.Digest(); err == nil {
						result.Generation = int64(binding.Generation)
						if _, err := self.server.snFleetDeviceSignature(ctx, &snFleetDeviceSignatureArgs{
							Digest:  snFleetHex(digest[:]),
							Refusal: refusal.RefusalCode,
						}); err != nil {
							result.SendFailed = true
						}
					}
				}
			}
			return nil
		}
	}
	if work.BindingJson == "" {
		var siblingPins []*SaltedColdkeyHash
		if work.Authorization != nil && self.siblingColdkeyPin != nil {
			var siblingErr error
			siblingPins, siblingErr = self.loadSiblingColdkeyPins(networkId)
			if siblingErr != nil {
				*result = *snFleetDeviceRefusal(SnFleetRefusalStateUnreadable, "A sibling slot's saved fleet state can't be read, so this device stopped signing.")
				return nil
			}
		}
		// a device whose pins differ is told the authorization and offered no binding, so
		// it can say why it isn't chosen
		if refusal := snFleetCheckPins(state, networkId, work.Authorization, expected, siblingPins); refusal != nil {
			*result = *refusal
		}
		return nil
	}
	clientKey, err := self.clientKey()
	if err != nil {
		return err
	}
	var siblingPins []*SaltedColdkeyHash
	if self.siblingColdkeyPin != nil {
		var siblingErr error
		siblingPins, siblingErr = self.loadSiblingColdkeyPins(networkId)
		if siblingErr != nil {
			*result = *snFleetDeviceRefusal(SnFleetRefusalStateUnreadable, "A sibling slot's saved fleet state can't be read, so this device stopped signing.")
			return nil
		}
	}
	decision := snFleetCheckBinding(state, networkId, self.clientId, clientKey, work, expected, siblingPins)
	if decision.refusal != nil {
		*result = *decision.refusal
		// the server stops offering it. A device that can't say so still refused
		if _, err := self.server.snFleetDeviceSignature(ctx, &snFleetDeviceSignatureArgs{Digest: decision.digest, Refusal: decision.refusal.RefusalCode}); err != nil {
			result.SendFailed = true
		}
		return nil
	}
	signed := decision.signed
	action := SnFleetDeviceActionResent
	// The runtime check also gates a resend: it is a signature leaving this device.
	if self.canSign != nil {
		if err := self.canSign(); err != nil {
			return err
		}
	}
	stateChanged := false
	if signed == nil {
		signature, err := self.signer.SignSnFleetBinding(work.BindingJson)
		if err != nil {
			return err
		}
		signed = &snFleetSignedBinding{
			Digest:          decision.digest,
			Generation:      int64(decision.binding.Generation),
			BindingJson:     work.BindingJson,
			HotkeySignature: work.HotkeySignature,
			ClientSignature: signature,
			SignedMillis:    self.now().UnixMilli(),
		}
		state.Signed = append(state.Signed, signed)
		if snFleetDeviceMaxSigned < len(state.Signed) {
			state.Signed = state.Signed[len(state.Signed)-snFleetDeviceMaxSigned:]
		}
		state.Hotkey = snFleetHex(decision.binding.Hotkey[:])
		stateChanged = true
		action = SnFleetDeviceActionSigned
	}
	// saved before it leaves: a restart finds it and doesn't sign again
	if stateChanged && !self.saveState(state) {
		return errors.New("the fleet state could not be saved, so the signature was not sent")
	}
	*result = SnFleetDeviceCheckResult{Action: action, Generation: signed.Generation}
	sent, err := self.server.snFleetDeviceSignature(ctx, &snFleetDeviceSignatureArgs{Digest: signed.Digest, ClientSignature: signed.ClientSignature})
	if err != nil || sent == nil || !sent.Accepted {
		result.SendFailed = true
	}
	return nil
}

// RunWithContext checks until the context ends: the first check at a random point
// within the slow interval, so a fleet that restarts together doesn't ask together,
// then when the server said, jittered. A failed check waits as long as the last answer
// asked for, or the whole slow interval without one: this never retries faster because
// something failed.
func (self *SnFleetDevice) RunWithContext(ctx context.Context, listener SnFleetDeviceListener) {
	delay := self.firstCheck()
	// what the server last asked for, which a failure waits too: a device it doesn't hear
	// from for longer than that counts as gone
	answered := time.Duration(0)
	for {
		if !self.sleep(ctx, delay) {
			return
		}
		checkCtx, cancel := context.WithTimeout(ctx, snFleetDeviceCheckTimeout)
		result, err := self.CheckSync(checkCtx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		var status *connect.HttpStatusError
		if errors.As(err, &status) && status.StatusCode == http.StatusNotFound {
			delay = self.nextCheck(int64(snFleetDeviceCheckNoRoute / time.Second))
		} else if err != nil && 0 < answered {
			delay = answered
		} else if err != nil {
			delay = self.nextCheck(0)
		} else {
			delay = time.Duration(result.NextCheckSeconds) * time.Second
			answered = delay
			if listener != nil {
				listener.SnFleetDeviceChecked(result)
			}
		}
		self.saveNextCheck(delay)
	}
}

// When a run's first check is due: when an earlier run's server said, so a restart
// doesn't ask sooner, or a random point within the slow interval, so a fleet that
// restarts together doesn't ask together. An overdue check comes within the hour,
// spread out. A schedule further off than any answer gives is a clock that moved.
func (self *SnFleetDevice) firstCheck() time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if networkId, err := self.networkId(); err == nil {
		state, migrated, err := snFleetLoadDeviceState(self.store.LoadSnFleetDeviceState(), networkId, self.clientId)
		if err == nil {
			if migrated {
				self.saveState(state)
			}
			if 0 < state.NextCheckMillis {
				due := time.UnixMilli(state.NextCheckMillis).Sub(self.now())
				switch {
				case due <= 0:
					return time.Duration(self.random(int64(snFleetDeviceCheckOverdue)))
				case due <= snFleetDeviceCheckMax+snFleetDeviceCheckMax/4:
					return due
				}
			}
		}
	}
	return time.Duration(self.random(int64(snFleetDeviceCheckDefault)))
}

// Saves when the next check is due. A state that can't be read isn't replaced, and
// a save that fails only means the next run picks its own time.
func (self *SnFleetDevice) saveNextCheck(delay time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	networkId, err := self.networkId()
	if err != nil {
		return
	}
	state, _, err := snFleetLoadDeviceState(self.store.LoadSnFleetDeviceState(), networkId, self.clientId)
	if err != nil {
		return
	}
	state.NextCheckMillis = self.now().Add(delay).UnixMilli()
	self.saveState(state)
}

// LeaveSync takes this device out of its fleet from the next epoch. It needs only
// the client key, and the server's relay pays. It first saves that this device
// left, so nothing more gets signed even if the rest fails, and running it again
// finishes the job. A state that can't be read holds nothing leaving needs, and is
// replaced, as Reset does.
func (self *SnFleetDevice) LeaveSync(ctx context.Context) (*SnFleetDeviceLeaveOutcome, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.leaveWithLock(ctx, false)
}

func (self *SnFleetDevice) leaveWithLock(ctx context.Context, requireLocalHistory bool) (*SnFleetDeviceLeaveOutcome, error) {
	networkId, err := self.networkId()
	if err != nil {
		return nil, err
	}
	state, migrated, err := snFleetLoadDeviceState(self.store.LoadSnFleetDeviceState(), networkId, self.clientId)
	if err != nil {
		return nil, fmt.Errorf("the saved fleet state was left in place and leave did not run; back it up before explicit recovery: %w", err)
	}
	if !state.Left || migrated {
		state.Left = true
		if !self.saveState(state) {
			return nil, errors.New("the fleet state could not be saved")
		}
	}
	// one retry: the epoch can turn over between the read and the request
	for range 2 {
		binding, err := self.server.snFleetDeviceBinding(ctx)
		if err != nil {
			var status *connect.HttpStatusError
			if errors.As(err, &status) && status.StatusCode == http.StatusNotFound {
				if len(state.Signed) == 0 {
					return &SnFleetDeviceLeaveOutcome{Left: false, RemoteUnknown: true}, nil
				}
				return nil, errors.New("the server returned 404 for binding lookup, so remote revocation of saved bindings could not be proved; local auto-signing is disabled")
			}
			return nil, err
		}
		if binding == nil {
			return nil, errSnFleetNoResult
		}
		args := &snFleetDeviceLeaveArgs{}
		effective := int64(0)
		if binding.Bound && binding.CurrentEpoch < binding.ValidToEpoch {
			effective = binding.CurrentEpoch + 1
			signature, err := self.signRevoke(state, binding, effective, requireLocalHistory)
			if err != nil {
				return nil, err
			}
			args = &snFleetDeviceLeaveArgs{Generation: binding.Generation, EffectiveEpoch: effective, ClientSignature: signature}
		}
		result, err := self.server.snFleetDeviceLeave(ctx, args)
		if err != nil {
			var status *connect.HttpStatusError
			if errors.As(err, &status) && status.StatusCode == http.StatusNotFound {
				return nil, errors.New("the server returned 404 for the leave request after binding lookup; local auto-signing is disabled, but remote revocation was not accepted")
			}
			return nil, err
		}
		if result == nil {
			return nil, errSnFleetNoResult
		}
		if result.Error != nil {
			return nil, errors.New("the server refused the leave request")
		}
		if result.Left {
			back := result.EffectiveEpoch
			if back == 0 && binding.Bound && binding.CurrentEpoch <= binding.ValidToEpoch {
				// a binding in its last epoch ends by itself, and holds the device
				// until then
				back = binding.ValidToEpoch + 1
			}
			return &SnFleetDeviceLeaveOutcome{Left: true, EffectiveEpoch: back}, nil
		}
		if result.CurrentEpoch == binding.CurrentEpoch {
			break
		}
	}
	return nil, errors.New("the server didn't take the leave; run it again")
}

// The revocation to sign. A deployment this device saved from its own binding is
// used over the one the server names, and if they differ the device says so.
// When requireLocalHistory is true (automatic background retries), a matching
// locally saved binding for the generation is required.
func (self *SnFleetDevice) signRevoke(state *snFleetDeviceState, binding *snFleetDeviceBinding, effective int64, requireLocalHistory bool) (string, error) {
	coordinator := binding.Coordinator
	chainId, netuid := binding.ChainId, binding.Netuid
	matchedSaved := false
	for _, signed := range state.Signed {
		if signed.Generation != binding.Generation {
			continue
		}
		saved, err := snParseFleetBinding(signed.BindingJson)
		if err != nil {
			continue
		}
		if saved.ChainID != uint64(chainId) || int64(saved.Netuid) != netuid || snFleetHex(saved.Coordinator[:]) != strings.ToLower(coordinator) {
			return "", errors.New("the server names another deployment than this device's binding")
		}
		if effective < 0 || uint64(effective) > saved.ValidToEpoch+1 {
			return "", errors.New("the server names an effective epoch beyond this device's saved binding")
		}
		matchedSaved = true
	}
	if requireLocalHistory && !matchedSaved {
		return "", errors.New("automatic leave retry refused: no matching locally saved binding for this generation")
	}
	revoke, err := json.Marshal(map[string]any{
		"chain_id":        chainId,
		"netuid":          netuid,
		"coordinator":     coordinator,
		"client_id":       self.clientId.String(),
		"generation":      binding.Generation,
		"effective_epoch": effective,
	})
	if err != nil {
		return "", err
	}
	return self.signer.SignSnFleetRevoke(string(revoke))
}

// Reset forgets what this device pinned and that it left, after a person decided a
// changed coldkey or hotkey is real or wants back in. The bindings it signed stay,
// so it still won't sign two for one generation. The next consent is a first sight.
func (self *SnFleetDevice) Reset() error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	networkId, err := self.networkId()
	if err != nil {
		return err
	}
	state, _, err := snFleetLoadDeviceState(self.store.LoadSnFleetDeviceState(), networkId, self.clientId)
	if err != nil {
		return fmt.Errorf("the saved fleet state was left in place and reset did not run; back it up before explicit recovery: %w", err)
	}
	state.Coldkey, state.ColdkeyHash, state.ConsentGeneration, state.Hotkey, state.Left = "", nil, 0, "", false
	if !self.saveState(state) {
		return errors.New("the fleet state could not be saved")
	}
	return nil
}

// Saved state problems a caller can tell apart. Text that is not state can be
// moved aside as damaged, while a state of a newer schema is left in place so
// its signer keeps its pins and history.
var (
	ErrFleetStateUnreadable    = errors.New("saved fleet state is unreadable")
	ErrFleetStateUnknownSchema = errors.New("saved fleet state has an unknown schema")
)

// SavedStateNetworkId returns the network a saved fleet-binding state belongs
// to. has is false when the state names no readable network. Text that is not
// state returns ErrFleetStateUnreadable, and a state of an unknown schema
// returns ErrFleetStateUnknownSchema, the same as ClearStatePins.
func SavedStateNetworkId(saved string) (networkId connect.Id, has bool, err error) {
	if saved == "" {
		return connect.Id{}, false, nil
	}
	state, err := snFleetDecodeDeviceState(saved)
	if err != nil {
		return connect.Id{}, false, err
	}
	if state.NetworkId == "" {
		return connect.Id{}, false, nil
	}
	networkId, err = connect.ParseId(state.NetworkId)
	if err != nil || networkId == (connect.Id{}) {
		return connect.Id{}, false, nil
	}
	return networkId, true, nil
}

// DeviceStateSummary describes a saved fleet-binding state file without
// exposing any payout wallet address.
type DeviceStateSummary struct {
	ClientId        string
	Pinned          bool
	LegacyPlaintext bool
	SignedCount     int
	Left            bool
}

// InspectDeviceState parses a saved fleet-binding state JSON string and returns
// its non-sensitive summary.
func InspectDeviceState(saved string) (DeviceStateSummary, error) {
	if saved == "" {
		return DeviceStateSummary{}, nil
	}
	state, err := snFleetDecodeDeviceState(saved)
	if err != nil {
		return DeviceStateSummary{}, err
	}
	if state.ColdkeyHash != nil {
		if err := state.ColdkeyHash.Validate(); err != nil {
			return DeviceStateSummary{}, errors.New("saved fleet state has an invalid payout wallet hash")
		}
	}
	return DeviceStateSummary{
		ClientId:        state.ClientId,
		Pinned:          state.ColdkeyHash != nil || state.Coldkey != "",
		LegacyPlaintext: state.Coldkey != "",
		SignedCount:     len(state.Signed),
		Left:            state.Left,
	}, nil
}

// DeviceStateColdkeyPin returns the salted coldkey hash pinned by a saved
// fleet-binding state when that state belongs to networkId. States saved under
// a different network_id return (nil, nil) so switching accounts does not lock
// the host out. Unreadable or invalid states return an error.
func DeviceStateColdkeyPin(saved string, networkId connect.Id) (*SaltedColdkeyHash, error) {
	if saved == "" {
		return nil, nil
	}
	state, err := snFleetDecodeDeviceState(saved)
	if err != nil {
		return nil, err
	}
	if state.NetworkId != networkId.String() {
		return nil, nil
	}
	if state.ColdkeyHash != nil {
		if err := state.ColdkeyHash.Validate(); err != nil {
			return nil, errors.New("saved fleet state has an invalid payout wallet hash")
		}
		if state.Coldkey != "" {
			legacy, err := ParseColdkeyAddress(state.Coldkey)
			if err != nil || !state.ColdkeyHash.Match(legacy) {
				return nil, errors.New("saved fleet state has conflicting payout wallet pins")
			}
		}
		copyHash := *state.ColdkeyHash
		return &copyHash, nil
	}
	if state.Coldkey != "" {
		legacy, err := ParseColdkeyAddress(state.Coldkey)
		if err != nil {
			return nil, errors.New("saved fleet state has an invalid legacy payout wallet pin")
		}
		return HashColdkey(legacy)
	}
	return nil, nil
}

// MatchDeviceStateColdkey reports whether a saved fleet-binding state has a
// pinned coldkey and whether it matches candidate in constant time.
func MatchDeviceStateColdkey(saved string, candidate [32]byte) (pinned bool, matched bool, err error) {
	if saved == "" {
		return false, false, nil
	}
	state, err := snFleetDecodeDeviceState(saved)
	if err != nil {
		return false, false, err
	}
	if state.ColdkeyHash != nil {
		if err := state.ColdkeyHash.Validate(); err != nil {
			return true, false, errors.New("saved fleet state has an invalid payout wallet hash")
		}
		return true, state.ColdkeyHash.Match(candidate), nil
	}
	if state.Coldkey != "" {
		legacy, err := ParseColdkeyAddress(state.Coldkey)
		if err != nil {
			return true, false, errors.New("saved fleet state has an invalid legacy payout wallet pin")
		}
		// Constant-time compare via a fresh hash or subtle compare.
		h, err := HashColdkey(legacy)
		if err != nil {
			return true, false, err
		}
		return true, h.Match(candidate), nil
	}
	return false, false, nil
}

// MarkStateLeft marks a saved state file's Left flag true without needing
// network access or a client JWT (used when a proxy was removed so local
// signing stays disabled even if the identity later returns).
func MarkStateLeft(saved string) (string, error) {
	if saved == "" {
		return "", errors.New("saved fleet state is empty")
	}
	state, err := snFleetDecodeDeviceState(saved)
	if err != nil {
		return "", err
	}
	if state.Coldkey != "" {
		legacy, err := ParseColdkeyAddress(state.Coldkey)
		if err == nil && state.ColdkeyHash == nil {
			if hashed, hashErr := HashColdkey(legacy); hashErr == nil {
				state.ColdkeyHash = hashed
			}
		}
		state.Coldkey = ""
	}
	for _, signed := range state.Signed {
		if signed != nil {
			signed.Authorization = nil
		}
	}
	state.Left = true
	encoded, err := json.Marshal(state)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// ClearStatePins clears payout wallet and hotkey pins from a saved state file
// without needing network access or a client JWT. Signed binding history and
// the Left flag are preserved. Returns changed=true when any pin or legacy
// authorization field was cleared.
func ClearStatePins(saved string) (string, bool, error) {
	if saved == "" {
		return "", false, nil
	}
	state, err := snFleetDecodeDeviceState(saved)
	if err != nil {
		return "", false, err
	}
	changed := state.Coldkey != "" || state.ColdkeyHash != nil || state.ConsentGeneration != 0 || state.Hotkey != ""
	state.Coldkey = ""
	state.ColdkeyHash = nil
	state.ConsentGeneration = 0
	state.Hotkey = ""
	for _, signed := range state.Signed {
		if signed != nil && signed.Authorization != nil {
			signed.Authorization = nil
			changed = true
		}
	}
	if !changed {
		return saved, false, nil
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return "", false, err
	}
	return string(encoded), true, nil
}

// The network a client JWT names, read unverified: only the server verifies it.
func credentialNetworkId(byJwt string) (connect.Id, bool) {
	claims := gojwt.MapClaims{}
	if _, _, err := gojwt.NewParser().ParseUnverified(byJwt, claims); err != nil {
		return connect.Id{}, false
	}
	value, ok := claims["network_id"].(string)
	if !ok {
		return connect.Id{}, false
	}
	networkId, err := connect.ParseId(value)
	if err != nil || networkId == (connect.Id{}) {
		return connect.Id{}, false
	}
	return networkId, true
}
