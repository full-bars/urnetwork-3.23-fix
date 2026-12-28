package fleetdevice

// The server's side of the device's half of a Top 200 claim: the wire shapes and
// calls behind SnFleetDevice (device.go). Every answer is checked before anything
// is signed from it. The server chooses devices and carries messages. It decides
// nothing a device signs.

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/urnetwork/connect"
)

// Api is the server as one client sees it: its API url, the strategy that dials
// it and the client JWT in force at each call.
type Api struct {
	apiUrl   string
	strategy *connect.ClientStrategy
	byJwt    func() string
}

func NewApi(apiUrl string, strategy *connect.ClientStrategy, byJwt func() string) *Api {
	return &Api{apiUrl: apiUrl, strategy: strategy, byJwt: byJwt}
}

func (self *Api) httpGetRaw() connect.HttpGetRawFunction {
	return func(ctx context.Context, requestUrl string, byJwt string) ([]byte, error) {
		return connect.HttpGetWithStrategyRaw(ctx, self.strategy, requestUrl, byJwt)
	}
}

func (self *Api) httpPostRaw() connect.HttpPostRawFunction {
	return func(ctx context.Context, requestUrl string, requestBodyBytes []byte, byJwt string) ([]byte, error) {
		return connect.HttpPostWithStrategyRaw(ctx, self.strategy, requestUrl, requestBodyBytes, byJwt)
	}
}

// A text and a wallet's signature over it.
type snFleetSignedMessage struct {
	Message string `json:"message"`
	// 0x hex, 64 bytes
	Signature string `json:"signature"`
}

// What the server asks of a device (GET /sn/fleet/device). Everything but
// BindingOpen and NextCheckSeconds is usually empty: most devices aren't chosen.
type snFleetDeviceWork struct {
	BindingOpen bool `json:"binding_open"`
	// the server's choice of when to ask again, which the device clamps
	NextCheckSeconds int64 `json:"next_check_seconds"`
	// the network's newest consent, sent when the device asked for it
	Consent *snFleetSignedMessage `json:"consent,omitempty"`
	// the coldkey's authorization of the hotkey named in the binding
	Authorization *snFleetSignedMessage `json:"authorization,omitempty"`
	// the binding to sign, as json, with the hotkey's signature over its digest
	BindingJson     string `json:"binding_json,omitempty"`
	HotkeySignature string `json:"hotkey_signature,omitempty"`
	// this device left, and its revocation never reached the chain while its binding
	// still runs: leave once more
	LeaveAgain bool `json:"leave_again,omitempty"`
}

// What a device says of itself when it asks for work. The pins are 0x hex, "" for one
// it hasn't: the server doesn't choose a device whose pins differ from the
// authorization, since it would refuse.
type snFleetDeviceWorkArgs struct {
	// the first sight of the network's consent, or the first after a person reset the
	// device. The server takes it as coming back from a leave
	NeedConsent bool
	Coldkey     string
	Hotkey      string
}

// A device's answer to a binding: its signature, or why it refused.
type snFleetDeviceSignatureArgs struct {
	Digest          string `json:"digest"`
	ClientSignature string `json:"client_signature,omitempty"`
	Refusal         string `json:"refusal,omitempty"`
}

type snFleetDeviceSignatureResult struct {
	Accepted bool     `json:"accepted"`
	Error    *SnError `json:"error,omitempty"`
}

// The device's newest binding on chain, for leaving (GET /sn/fleet/device/binding).
type snFleetDeviceBinding struct {
	Bound          bool   `json:"bound"`
	ChainId        int64  `json:"chain_id"`
	Netuid         int64  `json:"netuid"`
	Coordinator    string `json:"coordinator"`
	Generation     int64  `json:"generation"`
	ValidFromEpoch int64  `json:"valid_from_epoch"`
	ValidToEpoch   int64  `json:"valid_to_epoch"`
	CurrentEpoch   int64  `json:"current_epoch"`
}

type snFleetDeviceLeaveArgs struct {
	Generation      int64  `json:"generation"`
	EffectiveEpoch  int64  `json:"effective_epoch"`
	ClientSignature string `json:"client_signature,omitempty"`
}

// How a Leave went. The server sends the revocation through its relay.
type snFleetDeviceLeaveResult struct {
	Left bool `json:"left"`
	// the first epoch the device is back in the pool; 0 when it was never bound
	EffectiveEpoch int64 `json:"effective_epoch"`
	// the epoch moved on before the request arrived: sign again for this one
	CurrentEpoch int64    `json:"current_epoch"`
	Error        *SnError `json:"error,omitempty"`
}

// An error the server answered with.
type SnError struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// snFleetServer is what the device needs from the server. Api implements it;
// tests supply their own.
type snFleetServer interface {
	snFleetDeviceWork(ctx context.Context, args *snFleetDeviceWorkArgs) (*snFleetDeviceWork, error)
	snFleetDeviceSignature(ctx context.Context, args *snFleetDeviceSignatureArgs) (*snFleetDeviceSignatureResult, error)
	snFleetDeviceBinding(ctx context.Context) (*snFleetDeviceBinding, error)
	snFleetDeviceLeave(ctx context.Context, args *snFleetDeviceLeaveArgs) (*snFleetDeviceLeaveResult, error)
	snFleetByJwt() string
}

func (self *Api) snFleetByJwt() string {
	return self.byJwt()
}

func (self *Api) snFleetDeviceWork(ctx context.Context, args *snFleetDeviceWorkArgs) (*snFleetDeviceWork, error) {
	query := url.Values{}
	if args.NeedConsent {
		query.Set("need_consent", "1")
	}
	if args.Coldkey != "" {
		query.Set("coldkey", args.Coldkey)
	}
	if args.Hotkey != "" {
		query.Set("hotkey", args.Hotkey)
	}
	requestUrl := fmt.Sprintf("%s/sn/fleet/device", self.apiUrl)
	if 0 < len(query) {
		requestUrl += "?" + query.Encode()
	}
	return connect.HttpGetWithRawFunction(
		ctx,
		self.httpGetRaw(),
		requestUrl,
		self.byJwt(),
		&snFleetDeviceWork{},
		connect.NewNoopApiCallback[*snFleetDeviceWork](),
	)
}

func (self *Api) snFleetDeviceSignature(ctx context.Context, args *snFleetDeviceSignatureArgs) (*snFleetDeviceSignatureResult, error) {
	return connect.HttpPostWithRawFunction(
		ctx,
		self.httpPostRaw(),
		fmt.Sprintf("%s/sn/fleet/device/signature", self.apiUrl),
		args,
		self.byJwt(),
		&snFleetDeviceSignatureResult{},
		connect.NewNoopApiCallback[*snFleetDeviceSignatureResult](),
	)
}

func (self *Api) snFleetDeviceBinding(ctx context.Context) (*snFleetDeviceBinding, error) {
	return connect.HttpGetWithRawFunction(
		ctx,
		self.httpGetRaw(),
		fmt.Sprintf("%s/sn/fleet/device/binding", self.apiUrl),
		self.byJwt(),
		&snFleetDeviceBinding{},
		connect.NewNoopApiCallback[*snFleetDeviceBinding](),
	)
}

func (self *Api) snFleetDeviceLeave(ctx context.Context, args *snFleetDeviceLeaveArgs) (*snFleetDeviceLeaveResult, error) {
	return connect.HttpPostWithRawFunction(
		ctx,
		self.httpPostRaw(),
		fmt.Sprintf("%s/sn/fleet/device/leave", self.apiUrl),
		args,
		self.byJwt(),
		&snFleetDeviceLeaveResult{},
		connect.NewNoopApiCallback[*snFleetDeviceLeaveResult](),
	)
}

// errSnFleetNoResult is a server that answered nothing where the flow needs an
// answer: treated like any failed call.
var errSnFleetNoResult = errors.New("the server returned no result")
