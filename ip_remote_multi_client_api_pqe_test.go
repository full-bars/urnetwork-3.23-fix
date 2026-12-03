package connect

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestApiMultiClientGeneratorRequiredClientWiring pins the two settings a
// required window client depends on: the processed registration gate and the
// regular-contract reply. Removing either wiring line in
// ApiMultiClientGenerator.NewClient leaves the required client unable to
// receive from public providers.
func TestApiMultiClientGeneratorRequiredClientWiring(t *testing.T) {
	// The oob control treats a successful call as "the platform processed the
	// message", so echoing the pack is enough to ack the provide and key
	// registrations.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var args ConnectControlArgs
		if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&ConnectControlResult{Pack: args.Pack})
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sharedSettings := DefaultClientSettings()
	sharedSettings.ControlPingTimeout = 5 * time.Second
	sharedSettings.SendBufferSettings.MinResendInterval = 10 * time.Millisecond
	sharedSettings.EncryptionSettings.Mode = EncryptionModeRequired
	sharedSettings.EncryptionSettings.EncryptionControlUseCompanion = true

	generator := NewApiMultiClientGenerator(
		ctx,
		nil,
		NewClientStrategyWithDefaults(ctx),
		nil,
		server.URL,
		"test-jwt",
		server.URL,
		"test device",
		"test spec",
		"test",
		nil,
		func() *ClientSettings { return sharedSettings },
		DefaultApiMultiClientGeneratorSettings(),
	)

	args := &MultiClientGeneratorClientArgs{
		ClientId: NewId(),
		ClientAuth: &ClientAuth{
			ByJwt:      "test-jwt",
			InstanceId: NewId(),
			AppVersion: "test",
		},
	}
	client, err := generator.NewClient(ctx, args, generator.NewClientSettings())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Cancel()

	// The server acks every request immediately, so the wait below would pass
	// even if the constructor stopped doing its own: check the gate is already
	// ready at the moment NewClient returned.
	if ready, _ := client.ClientKeyManager().registrationReady.Get(); !ready {
		t.Fatal("NewClient returned before the processed registration was ready")
	}

	// The processed registration gate is on and its oob ack has landed.
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := client.ClientKeyManager().WaitForRegistration(waitCtx); err != nil {
		t.Fatalf("required client did not publish through processed registration: %v", err)
	}

	managerSettings := client.EncryptionSessionManager().Settings()
	if managerSettings.Mode != EncryptionModeRequired {
		t.Fatal("required client did not keep the required encryption mode")
	}
	if managerSettings.EncryptionControlUseCompanion {
		t.Fatal("required client kept the companion reply")
	}

	// The override ran on a copy: the generator's shared settings are unchanged.
	if sharedSettings.ClientKeyRegistrationRequired {
		t.Fatal("NewClient mutated the generator's shared settings")
	}
	if !sharedSettings.EncryptionSettings.EncryptionControlUseCompanion {
		t.Fatal("NewClient mutated the generator's shared encryption settings")
	}
}

// TestApiMultiClientGeneratorOpportunisticClientWiring keeps the other side of
// the same branch honest: a non-required client keeps the legacy publication and
// companion defaults.
func TestApiMultiClientGeneratorOpportunisticClientWiring(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var args ConnectControlArgs
		if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&ConnectControlResult{Pack: args.Pack})
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sharedSettings := DefaultClientSettings()
	sharedSettings.ControlPingTimeout = 5 * time.Second
	sharedSettings.SendBufferSettings.MinResendInterval = 10 * time.Millisecond
	sharedSettings.EncryptionSettings.Mode = EncryptionModeOpportunistic

	generator := NewApiMultiClientGenerator(
		ctx,
		nil,
		NewClientStrategyWithDefaults(ctx),
		nil,
		server.URL,
		"test-jwt",
		server.URL,
		"test device",
		"test spec",
		"test",
		nil,
		func() *ClientSettings { return sharedSettings },
		DefaultApiMultiClientGeneratorSettings(),
	)

	args := &MultiClientGeneratorClientArgs{
		ClientId: NewId(),
		ClientAuth: &ClientAuth{
			ByJwt:      "test-jwt",
			InstanceId: NewId(),
			AppVersion: "test",
		},
	}
	client, err := generator.NewClient(ctx, args, generator.NewClientSettings())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Cancel()

	if err := client.ClientKeyManager().WaitForRegistration(context.Background()); err == nil {
		t.Fatal("non-required client was forced to use processed registration")
	}
	if !client.EncryptionSessionManager().Settings().EncryptionControlUseCompanion {
		t.Fatal("non-required client lost the companion default")
	}
}
