package connect

import (
	"context"
	"crypto/ed25519"
	"errors"

	"github.com/urnetwork/connect/protocol"
)

type clientKeyRegistrationGeneration struct {
	publicKey  [ed25519.PublicKeySize]byte
	generation uint64
}

// WaitForRegistration waits for the platform to process the current key.
func (self *ClientKeyManager) WaitForRegistration(ctx context.Context) error {
	if ctx == nil || self == nil || self.registrationReady == nil {
		return errors.New("processed key registration is not enabled")
	}
	for {
		ready, changed := self.registrationReady.Get()
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := self.ctx.Err(); err != nil {
			return err
		}
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-self.ctx.Done():
			return self.ctx.Err()
		case <-changed:
		}
	}
}

// One publisher serializes processed registrations, including rotations, so
// a delayed old request cannot overwrite a newer key on the platform.
func (self *ClientKeyManager) publishRegisteredClientKey() {
	defer self.registrationSync.Close()
	select {
	case <-self.client.ReadyNotify():
	case <-self.ctx.Done():
		return
	}
	for {
		generation, _ := self.registrationUpdates.Get()
		frame, err := ToFrame(&protocol.ClientKey{PublicKey: generation.publicKey[:]}, self.client.settings.ProtocolVersion)
		if err != nil {
			self.client.log.Errorf("[key] cannot build registration: %s", err)
			return
		}
		completed := make(chan struct{}, 1)
		self.registrationSync.Send(frame, func(err error) {
			if err == nil {
				select {
				case completed <- struct{}{}:
				default:
				}
			}
		})
		select {
		case <-self.ctx.Done():
			return
		case <-completed:
		}
		self.stateLock.Lock()
		if self.ctx.Err() == nil && self.registrationUpdates.Value() == generation {
			self.registrationReady.Set(true)
		}
		self.stateLock.Unlock()
		for {
			current, changed := self.registrationUpdates.Get()
			if current != generation {
				break
			}
			select {
			case <-self.ctx.Done():
				return
			case <-changed:
			}
		}
	}
}
