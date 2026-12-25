package connect

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/connect/protocol"
)

// registerEndpointContract signs a contract that names both ends of the receive
// path, lets the caller change it, and registers it on a new receive sequence.
func registerEndpointContract(t *testing.T, companion bool, change func(*protocol.StoredContract)) error {
	t.Helper()
	settings := DefaultClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.Log = NewNoopLogger()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	t.Cleanup(client.Cancel)
	manager := client.ContractManager()
	manager.SetProvideModes(map[protocol.ProvideMode]bool{
		protocol.ProvideMode_Public: true,
	})

	source := NewId()
	stored := &protocol.StoredContract{
		ContractId:        NewId().Bytes(),
		TransferByteCount: 64 * 1024,
		SourceId:          source.Bytes(),
		DestinationId:     client.ClientId().Bytes(),
	}
	change(stored)
	storedBytes, err := ProtoMarshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	secret := manager.RequireProvideSecretKey(protocol.ProvideMode_Public)
	frame, err := ToFrame(&protocol.Contract{
		StoredContractBytes: storedBytes,
		StoredContractHmac:  SignStoredContract(manager.settings, secret, storedBytes),
		ProvideMode:         protocol.ProvideMode_Public,
	}, DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}

	receiveSettings := DefaultReceiveBufferSettings()
	sequence := NewReceiveSequence(ctx, client, SourceId(source), NewId(), sequenceTlsRoleServer, companion, receiveSettings)
	t.Cleanup(sequence.Cancel)
	sequence.peerAudit = NewSequencePeerAudit(client, SourceId(source), receiveSettings.MaxPeerAuditDuration)
	return sequence.registerContracts(&receiveItem{contractFrame: frame})
}

// A contract is good only for the two clients it names.
func TestReceiveContractForAnotherPathIsRefused(t *testing.T) {
	for name, change := range map[string]func(*protocol.StoredContract){
		"another source":      func(c *protocol.StoredContract) { c.SourceId = NewId().Bytes() },
		"another destination": func(c *protocol.StoredContract) { c.DestinationId = NewId().Bytes() },
		"no ends":             func(c *protocol.StoredContract) { c.SourceId, c.DestinationId = nil, nil },
	} {
		t.Run(name, func(t *testing.T) {
			err := registerEndpointContract(t, false, change)
			if err == nil || !strings.Contains(err.Error(), "does not match receive path") {
				t.Errorf("want a path mismatch, got %v", err)
			}
		})
	}
}

// A stream contract names both ends and adds a stream id, which the receive
// sequence's source does not carry.
func TestReceiveContractForThisPathIsAccepted(t *testing.T) {
	for name, c := range map[string]struct {
		companion bool
		change    func(*protocol.StoredContract)
	}{
		"ordinary":  {false, func(*protocol.StoredContract) {}},
		"companion": {true, func(*protocol.StoredContract) {}},
		"stream":    {false, func(s *protocol.StoredContract) { s.StreamId = NewId().Bytes() }},
	} {
		t.Run(name, func(t *testing.T) {
			if err := registerEndpointContract(t, c.companion, c.change); err != nil {
				t.Errorf("refused: %v", err)
			}
		})
	}
}
