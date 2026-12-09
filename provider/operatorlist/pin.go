package operatorlist

// Pinning an operator's endpoints. A client keeps the endpoints it first used
// for an operator beside that operator's credentials. A later list may move
// them only if it is signed. A list that is not signed (a cache written before
// lists were signed) cannot, so an operator's credentials never go to
// endpoints that only an unsigned list names.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/urnetwork/connect/internal/durablesync"
)

const pinFileName = "operator-endpoints.json"

// ErrEndpointsMoved is an unsigned list that names other endpoints for an
// operator than the ones pinned for it.
var ErrEndpointsMoved = errors.New("the operator's endpoints changed in an operator list that is not signed")

type pinnedEndpoints struct {
	ApiUrl     string `json:"api_url"`
	ConnectUrl string `json:"connect_url"`
}

// Where an operator's pinned endpoints live, beside its credentials in its
// state directory below base.
func PinPath(base string, domain string) string {
	return filepath.Join(DomainStateDir(base, domain), pinFileName)
}

// CheckPin compares an operator's listed endpoints with the ones pinned in its
// state directory below base, and pins them at the first use. From a signed
// list a change replaces the pin, and previous is the operator as it was
// pinned. From an unsigned list a change is refused with ErrEndpointsMoved and
// the pin stays, so the caller must not send the operator's credentials.
func CheckPin(base string, operator Operator, signed bool) (previous *Operator, err error) {
	return CheckPinIn(DomainStateDir(base, operator.Domain), operator, signed)
}

// CheckPin for an operator whose state directory is directory.
func CheckPinIn(directory string, operator Operator, signed bool) (previous *Operator, err error) {
	path := filepath.Join(directory, pinFileName)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, writePin(path, operator)
	}
	if err != nil {
		return nil, fmt.Errorf("operator %s: read its endpoint pin: %w", operator.Domain, err)
	}
	var pinned pinnedEndpoints
	if err := json.Unmarshal(raw, &pinned); err != nil || pinned.ApiUrl == "" || pinned.ConnectUrl == "" {
		if !signed {
			return nil, fmt.Errorf("operator %s: its endpoint pin %s is unreadable and the operator list is not signed; a signed list pins the endpoints again", operator.Domain, path)
		}
		return nil, writePin(path, operator)
	}
	if pinned.ApiUrl == operator.ApiUrl && pinned.ConnectUrl == operator.ConnectUrl {
		return nil, nil
	}
	if !signed {
		return nil, fmt.Errorf("%w: operator %s is pinned to api %s and connect %s, and the list names api %s and connect %s; its credentials are sent only to the pinned endpoints until a signed list names new ones (pin %s)", ErrEndpointsMoved, operator.Domain, pinned.ApiUrl, pinned.ConnectUrl, operator.ApiUrl, operator.ConnectUrl, path)
	}
	if err := writePin(path, operator); err != nil {
		return nil, err
	}
	return &Operator{Domain: operator.Domain, ApiUrl: pinned.ApiUrl, ConnectUrl: pinned.ConnectUrl}, nil
}

// A private temporary beside the pin, synced and renamed over it.
func writePin(path string, operator Operator) (returnErr error) {
	raw, err := json.Marshal(pinnedEndpoints{ApiUrl: operator.ApiUrl, ConnectUrl: operator.ConnectUrl})
	if err != nil {
		return err
	}
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return fmt.Errorf("operator %s: pin its endpoints: %w", operator.Domain, err)
	}
	temporary, err := os.CreateTemp(directory, "."+pinFileName+".tmp-*")
	if err != nil {
		return fmt.Errorf("operator %s: pin its endpoints: %w", operator.Domain, err)
	}
	defer func() {
		if returnErr != nil {
			_ = temporary.Close()
			_ = os.Remove(temporary.Name())
		}
	}()
	if err := temporary.Chmod(0600); err != nil {
		return err
	}
	if _, err := temporary.Write(append(raw, '\n')); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return err
	}
	return durablesync.SyncDir(directory)
}
