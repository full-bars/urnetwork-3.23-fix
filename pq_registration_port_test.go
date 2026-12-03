package connect

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

type pqRegistrationRequest struct {
	key []byte
	ack func([]*protocol.Frame, error)
}
type pqRegistrationOob struct{ requests chan pqRegistrationRequest }

func (o *pqRegistrationOob) SendControl(frames []*protocol.Frame, cb OobResultFunction) {
	for _, frame := range frames {
		msg, err := FromFrame(frame)
		if err == nil {
			if key, ok := msg.(*protocol.ClientKey); ok {
				o.requests <- pqRegistrationRequest{bytes.Clone(key.PublicKey), cb}
				return
			}
		}
	}
	cb(nil, nil)
}
func TestPortRegistrationWaitsForCurrentProcessedKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	oob := &pqRegistrationOob{requests: make(chan pqRegistrationRequest, 8)}
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeRequired
	settings.ClientKeyRegistrationRequired = true
	client := NewClient(ctx, NewId(), oob, settings)
	defer client.Cancel()
	manager := client.ClientKeyManager()
	receive := func() pqRegistrationRequest {
		t.Helper()
		select {
		case r := <-oob.requests:
			return r
		case <-time.After(5 * time.Second):
			t.Fatal("registration not sent")
			return pqRegistrationRequest{}
		}
	}
	first := receive()
	seed := bytes.Repeat([]byte{7}, ed25519.SeedSize)
	waitCtx, waitCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	if err := manager.WaitForRegistration(waitCtx); err == nil {
		waitCancel()
		t.Fatal("registration completed before the platform processed the key")
	}
	waitCancel()
	first.ack(nil, nil)
	readyCtx, readyCancel := context.WithTimeout(ctx, 5*time.Second)
	if err := manager.WaitForRegistration(readyCtx); err != nil {
		readyCancel()
		t.Fatalf("initial registration: %v", err)
	}
	readyCancel()
	if err := manager.SetSeed(seed); err != nil {
		t.Fatalf("rotation after initial registration: %v", err)
	}
	second := receive()
	if !bytes.Equal(second.key, manager.PublicKey()) || bytes.Equal(first.key, second.key) {
		t.Fatal("rotation did not publish new key")
	}
	waitCtx, waitCancel = context.WithTimeout(ctx, 50*time.Millisecond)
	defer waitCancel()
	if err := manager.WaitForRegistration(waitCtx); err == nil {
		t.Fatal("registration completed before the rotated key was processed")
	}
	second.ack(nil, nil)
	readyCtx, readyCancel = context.WithTimeout(ctx, 5*time.Second)
	defer readyCancel()
	if err := manager.WaitForRegistration(readyCtx); err != nil {
		t.Fatalf("current registration: %v", err)
	}
}

func TestPortRegistrationRejectsRotationUntilCurrentProcessed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	oob := &pqRegistrationOob{requests: make(chan pqRegistrationRequest, 8)}
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeRequired
	settings.ClientKeyRegistrationRequired = true
	client := NewClient(ctx, NewId(), oob, settings)
	defer client.Cancel()
	manager := client.ClientKeyManager()
	receive := func() pqRegistrationRequest {
		t.Helper()
		select {
		case r := <-oob.requests:
			return r
		case <-time.After(5 * time.Second):
			t.Fatal("registration not sent")
			return pqRegistrationRequest{}
		}
	}

	first := receive()
	originalKey := bytes.Clone(first.key)
	seed := bytes.Repeat([]byte{7}, ed25519.SeedSize)
	first.ack(nil, errors.New("temporary registration failure"))
	if err := manager.SetSeed(seed); err == nil {
		t.Fatal("rotation succeeded while the previous key was not processed")
	}
	if !bytes.Equal(manager.PublicKey(), originalKey) {
		t.Fatal("rejected rotation changed the active public key")
	}

	retry := receive()
	if !bytes.Equal(retry.key, originalKey) {
		t.Fatal("retry changed keys before the previous registration was processed")
	}
	retry.ack(nil, nil)
	readyCtx, readyCancel := context.WithTimeout(ctx, 5*time.Second)
	if err := manager.WaitForRegistration(readyCtx); err != nil {
		readyCancel()
		t.Fatalf("current registration: %v", err)
	}
	readyCancel()

	if err := manager.SetSeed(seed); err != nil {
		t.Fatalf("rotation after processed registration: %v", err)
	}
	rotated := receive()
	if bytes.Equal(rotated.key, originalKey) || !bytes.Equal(rotated.key, manager.PublicKey()) {
		t.Fatal("new key was not published after the previous registration completed")
	}
	rotated.ack(nil, nil)
	readyCtx, readyCancel = context.WithTimeout(ctx, 5*time.Second)
	defer readyCancel()
	if err := manager.WaitForRegistration(readyCtx); err != nil {
		t.Fatalf("rotated registration: %v", err)
	}
}

func TestRequiredClientWithoutProcessedRegistrationKeepsLegacyPublication(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeRequired
	client := NewClient(ctx, NewId(), &NoContractClientOob{}, settings)
	defer client.Cancel()
	if manager := client.ClientKeyManager(); manager.registrationSync != nil {
		t.Fatal("required client without registration gate was forced to use OOB publication")
	}
}

func TestWaitForRegistrationNilManager(t *testing.T) {
	var manager *ClientKeyManager
	if err := manager.WaitForRegistration(context.Background()); err == nil {
		t.Fatal("nil manager returned success")
	}
}
