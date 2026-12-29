package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

func signedExtenderHeader(secret string) *protocol.ExtenderHeader {
	header := &protocol.ExtenderHeader{
		Timestamp: 1700000000,
		Nonce:     []byte("synthetic-nonce-0001"),
	}
	mac := hmac.New(sha256.New, []byte(secret))
	timestampBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(timestampBytes, header.Timestamp)
	mac.Write(timestampBytes)
	mac.Write(header.Nonce)
	header.Signature = mac.Sum(nil)
	return header
}

// The operator's secrets reach the ExtenderServer that actually serves
// requests: a matching signature is admitted and an unsigned request is
// refused, while an unconfigured role stays open.
func TestExtenderRolePrivateServerUsesAllowedSecrets(t *testing.T) {
	withTempHome(t)
	config := testExtenderRoleConfig(t)
	config.allowedSecrets = []string{testExtenderSecretA, testExtenderSecretB}
	config.secretSource = "test"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	role, err := startExtenderRole(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	waitExtenderRoleReady(t, role)
	defer closeExtenderRole(t, role)

	if !role.isPrivate() || role.secretCount() != 2 || role.secretSourceName() != "test" {
		t.Fatalf("role private=%v count=%d source=%q", role.isPrivate(), role.secretCount(), role.secretSourceName())
	}
	// The config held by the running role must not retain the secret values.
	if len(role.config.allowedSecrets) != 0 {
		t.Fatalf("role.config still holds %d allowed secrets", len(role.config.allowedSecrets))
	}

	server, _, err := role.newServer(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	if server.IsAllowedSecret(&protocol.ExtenderHeader{Timestamp: 1, Nonce: []byte("unsigned")}) {
		t.Fatal("unsigned request admitted by a private extender")
	}
	if server.IsAllowedSecret(signedExtenderHeader("wrong-secret")) {
		t.Fatal("wrong signature admitted by a private extender")
	}
	if !server.IsAllowedSecret(signedExtenderHeader(testExtenderSecretA)) {
		t.Fatal("request signed with the first configured secret was refused")
	}
	if !server.IsAllowedSecret(signedExtenderHeader(testExtenderSecretB)) {
		t.Fatal("request signed with the second configured secret was refused")
	}

	// The default (no configured secrets) is still an open extender.
	openConfig := testExtenderRoleConfig(t)
	openRole, err := startExtenderRole(ctx, openConfig)
	if err != nil {
		t.Fatal(err)
	}
	waitExtenderRoleReady(t, openRole)
	defer closeExtenderRole(t, openRole)
	if openRole.isPrivate() {
		t.Fatal("a role without secrets reports private mode")
	}
	openServer, _, err := openRole.newServer(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer openServer.Close()
	if !openServer.IsAllowedSecret(&protocol.ExtenderHeader{Timestamp: 1, Nonce: []byte("unsigned")}) {
		t.Fatal("default open extender refused an unsigned request")
	}
}

// Public discovery stays off on a private extender even if a live control
// command asks for it.
func TestPrivateExtenderRefusesDiscoveryOn(t *testing.T) {
	withTempHome(t)
	config := testExtenderRoleConfigWithoutRootKeys(t)
	config.allowedSecrets = []string{testExtenderSecretA}
	config.secretSource = "test"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	role, err := startExtenderRole(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	waitExtenderRoleReady(t, role)
	defer closeExtenderRole(t, role)

	if !role.isPrivate() {
		t.Fatal("role is not private")
	}
	for _, mode := range []string{"on", "feed-only", "ON"} {
		if err := role.setDiscoveryMode(mode); err == nil {
			t.Fatalf("private extender accepted discovery mode %q", mode)
		}
		if got := role.discoverySnapshot(); got.Requested != extenderDiscoveryOff || got.State != extenderDiscoveryStateOff {
			t.Fatalf("after refused %q snapshot = %+v", mode, got)
		}
	}
	if err := applyExtenderDiscoveryMode("on"); err == nil {
		t.Fatal("the control path turned public discovery on for a private extender")
	}
	if err := role.setDiscoveryMode(extenderDiscoveryOff); err != nil {
		t.Fatalf("off was refused on a private extender: %v", err)
	}
}

// A secret-protected extender skips public activation: the platform's
// unauthenticated activation probe is refused by the server (above), so the
// loop is never attached and the host is never listed.
func TestExtenderRolePrivateSkipsPublicActivation(t *testing.T) {
	withTempHome(t)
	var logged []string
	importantLogHook = func(line string) { logged = append(logged, line) }
	t.Cleanup(func() { importantLogHook = nil })

	config := testExtenderRoleConfigWithoutRootKeys(t)
	config.allowedSecrets = []string{testExtenderSecretA}
	config.secretSource = "test"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	role, err := startExtenderRole(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	waitExtenderRoleReady(t, role)
	defer closeExtenderRole(t, role)

	slotCtx, cancelSlot := context.WithCancel(context.Background())
	defer cancelSlot()
	role.StartActivation(&extenderActivationInputs{
		ctx:            slotCtx,
		apiUrl:         "http://127.0.0.1:1",
		byJwt:          newJwtHolder("jwt").Get,
		clientStrategy: newExtenderActivationStrategy(slotCtx),
	})
	if role.currentActivator() != nil {
		t.Fatal("private extender attached a public activation loop")
	}
	joined := strings.Join(logged, "")
	if !strings.Contains(joined, "private mode") || !strings.Contains(joined, "public activation is skipped") {
		t.Fatalf("private activation skip was not logged:\n%s", joined)
	}
	for _, secret := range []string{testExtenderSecretA} {
		if strings.Contains(joined, secret) {
			t.Fatalf("log leaked a secret value:\n%s", joined)
		}
	}
}

// The control socket reload commands the CLI sends after writing its state
// files answer OK, and status exposes the private extender address only.
func TestExtenderSecretsReloadControlCommands(t *testing.T) {
	withTempHome(t)
	prev := globalControlState
	state := newControlState()
	globalControlState = state
	t.Cleanup(func() { globalControlState = prev })

	prevManager := globalExtenderManager
	globalExtenderManager = newExtenderManager()
	t.Cleanup(func() { globalExtenderManager = prevManager })
	prevPrivate := globalPrivateExtenders
	globalPrivateExtenders = newPrivateExtenderManager(os.Getenv, providerStatePath)
	t.Cleanup(func() { globalPrivateExtenders = prevPrivate })

	if resp := handleControlRequest(state, controlRequest{Cmd: "extender_secrets_reload"}); !resp.OK {
		t.Fatalf("extender_secrets_reload failed: %s", resp.Error)
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "extender_private_reload"}); !resp.OK {
		t.Fatalf("extender_private_reload failed: %s", resp.Error)
	}

	privatePath, err := providerStatePath(privateExtenderFileName)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(privatePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privatePath, []byte("203.0.113.5 "+testPrivateExtenderSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "extender_private_reload"}); !resp.OK {
		t.Fatalf("extender_private_reload after write failed: %s", resp.Error)
	}
	m := newExtenderManager()
	m.environ = func(string) string { return "" }
	reading := m.Reading()
	if len(reading.PrivateExtenders) != 1 || reading.PrivateExtenders[0] != "203.0.113.5" {
		t.Fatalf("reading private extenders = %v", reading.PrivateExtenders)
	}
	if !strings.Contains(reading.PrivateExtendersSource, "urnet-tools") {
		t.Fatalf("reading private extender source = %q", reading.PrivateExtendersSource)
	}
	raw, err := json.Marshal(reading)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), testPrivateExtenderSecret) {
		t.Fatalf("status JSON leaked the private extender secret: %s", raw)
	}
}

func TestExtenderRoleSecretsErrorFailsClosed(t *testing.T) {
	withTempHome(t)
	config := testExtenderRoleConfig(t)
	config.secretsErr = errors.New("extender secrets state file contains no secrets")
	if _, err := startExtenderRole(context.Background(), config); err == nil {
		t.Fatal("a secrets configuration error did not stop the role from starting")
	}
}

// Status and metrics describe private mode without ever carrying a secret.
func TestExtenderPrivateStatusAndMetricsNeverCarrySecrets(t *testing.T) {
	withTempHome(t)
	prev := globalControlState
	state := newControlState()
	globalControlState = state
	t.Cleanup(func() { globalControlState = prev })

	config := testExtenderRoleConfig(t)
	config.allowedSecrets = []string{testExtenderSecretA, testExtenderSecretB}
	config.secretSource = "urnet-tools (state file)"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	role, err := startExtenderRole(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	waitExtenderRoleReady(t, role)
	defer closeExtenderRole(t, role)

	m := newExtenderManager()
	m.ctx = ctx
	m.role = role
	reading := m.Reading()
	if !reading.Private || reading.SecretCount != 2 || reading.SecretSource == "" {
		t.Fatalf("reading private=%v count=%d source=%q", reading.Private, reading.SecretCount, reading.SecretSource)
	}
	raw, err := json.Marshal(reading)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{testExtenderSecretA, testExtenderSecretB} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("status JSON leaked a secret: %s", raw)
		}
	}

	metrics := renderExtenderRoleMetrics(role.snapshot())
	if !strings.Contains(metrics, "urnet_extender_private 1") {
		t.Fatalf("metrics missing the private gauge:\n%s", metrics)
	}
	for _, secret := range []string{testExtenderSecretA, testExtenderSecretB} {
		if strings.Contains(metrics, secret) {
			t.Fatalf("metrics leaked a secret:\n%s", metrics)
		}
	}
	if open := renderExtenderRoleMetrics(extenderRoleSnapshot{Enabled: true}); !strings.Contains(open, "urnet_extender_private 0") {
		t.Fatalf("open metrics private gauge is not 0:\n%s", open)
	}

	health := formatExtenderHealthLine(reading, time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
	if !strings.Contains(health, "private mode") || !strings.Contains(health, "2 shared secret(s)") {
		t.Fatalf("health line does not name private mode: %s", health)
	}
	for _, secret := range []string{testExtenderSecretA, testExtenderSecretB} {
		if strings.Contains(health, secret) {
			t.Fatalf("health line leaked a secret: %s", health)
		}
	}
}

// ReloadSecrets restarts the role only when the configured secret set changed,
// and fails closed when the new configuration is invalid.
func TestExtenderManagerReloadSecrets(t *testing.T) {
	withTempHome(t)
	prev := globalControlState
	state := newControlState()
	globalControlState = state
	t.Cleanup(func() { globalControlState = prev })

	secretPath, err := providerStatePath(extenderSecretsFileName)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(secretPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretPath, []byte(testExtenderSecretA+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	m := newExtenderManager()
	m.environ = func(string) string { return "" }
	m.directEnabled = func() bool { return true }
	m.newConfig = func() extenderRoleConfig {
		cfg := testExtenderRoleConfig(t)
		secrets, source, err := loadExtenderAllowedSecrets(m.environ, providerStatePath)
		cfg.allowedSecrets = secrets
		cfg.secretSource = source
		cfg.secretsErr = err
		return cfg
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.ctx = ctx

	m.Reconcile("test")
	first := m.Role()
	if first == nil {
		t.Fatal("private role did not start")
	}
	waitExtenderRoleReady(t, first)
	defer m.stop("test over")

	if err := m.ReloadSecrets(); err != nil {
		t.Fatal(err)
	}
	if m.Role() != first {
		t.Fatal("ReloadSecrets restarted the role although the secrets did not change")
	}

	if err := os.WriteFile(secretPath, []byte(testExtenderSecretB+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.ReloadSecrets(); err != nil {
		t.Fatal(err)
	}
	second := m.Role()
	if second == nil || second == first {
		t.Fatal("ReloadSecrets did not replace the role after the secrets changed")
	}
	waitExtenderRoleReady(t, second)
	want := 0
	for _, s := range second.allowedSecretsCopy() {
		if s == testExtenderSecretB {
			want++
		}
		if s == testExtenderSecretA {
			t.Fatal("the old secret survived the reload")
		}
	}
	if want != 1 {
		t.Fatalf("reloaded secrets = %v", second.allowedSecretsCopy())
	}

	// An empty state file fails closed: the role stops and does not come back.
	if err := os.WriteFile(secretPath, []byte("# no secrets\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.ReloadSecrets(); err != nil {
		// the reload reports success because reconcile failed to start and
		// recorded the reason; either way the role must be down
		t.Logf("ReloadSecrets returned %v", err)
	}
	if m.Role() != nil {
		t.Fatal("role stayed running after its secret file became invalid")
	}
	if reason := m.OffReason(); !strings.Contains(reason, "no secrets") {
		t.Fatalf("off reason %q does not explain the invalid secret file", reason)
	}
}
