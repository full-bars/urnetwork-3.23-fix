package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
)

// One verified borrowed name, so a role has a key to publish without a network.
func verifyTestCamouflageNames(t *testing.T) {
	t.Helper()
	t.Cleanup(connect.Testing_SetExtenderCamouflageBorrowLists([]*connect.ExtenderBorrowList{{
		Version:           1,
		Measured:          true,
		MeasuredAt:        time.Now(),
		MaxMeasurementAge: 24 * time.Hour,
		Names:             []connect.ExtenderBorrowName{{Name: "borrow.example"}},
	}}))
	previous := configureExtenderCamouflageRole
	configureExtenderCamouflageRole = func(settings *extender.ExtenderCamouflageRoleSettings) {
		settings.VerifyBorrowName = func(context.Context, string, string) bool { return true }
		settings.IpVersionSupported = func(ipVersion int) bool { return ipVersion == 4 }
		settings.After = func(time.Duration) <-chan time.Time { return nil }
	}
	t.Cleanup(func() { configureExtenderCamouflageRole = previous })
}

// A standard direct provider posts its camouflage key with the activation and
// recognizes the camouflaged hello that key is for. The splice stays off.
func TestExtenderRoleCamouflageIsAdvertisedAndRecognized(t *testing.T) {
	withTempHome(t)
	verifyTestCamouflageNames(t)

	bodies := make(chan string, 16)
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hello":
			fmt.Fprint(w, `{"client_address":"203.0.113.9:4321"}`)
		case "/network/extender-activate":
			body, _ := io.ReadAll(r.Body)
			select {
			case bodies <- string(body):
			default:
			}
			fmt.Fprint(w, `{"activated":false,"error":"test"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer platform.Close()

	config := testExtenderRoleConfig(t)
	config.camouflage = true
	tcpPort := make(chan int, 1)
	config.listen = func(string, string) (net.Listener, error) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			tcpPort <- listener.Addr().(*net.TCPAddr).Port
		}
		return listener, err
	}
	config.configureActivator = func(s *connect.ExtenderActivatorSettings) {
		s.IpVersionSupported = func(ipVersion int) bool { return ipVersion == 4 }
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	role, err := startExtenderRole(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer closeExtenderRole(t, role)
	waitExtenderRoleReady(t, role)

	role.StartActivation(&extenderActivationInputs{
		ctx:            ctx,
		apiUrl:         platform.URL,
		byJwt:          newJwtHolder("jwt").Get,
		clientStrategy: newExtenderActivationStrategy(ctx, platform.URL),
	})
	cam := role.currentCamouflage()
	if cam == nil {
		t.Fatal("the role runs no camouflage")
	}
	cam.WaitFirstVerification(ctx)
	camouflageKey := cam.PublishedRealityPublicKey()
	if len(camouflageKey) == 0 {
		t.Fatal("no camouflage key to publish")
	}
	select {
	case body := <-bodies:
		want := fmt.Sprintf(`"reality_public_key_hex":"%s"`, hex.EncodeToString(camouflageKey))
		if !strings.Contains(body, want) {
			t.Fatalf("the activation posted no camouflage key: %s", body)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("no activation was posted")
	}

	role.mu.Lock()
	publicKey, err := connect.ExtenderPublicKeyFromSeed(role.keySeed)
	server := role.servers[0]
	role.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	probeCtx, probeCancel := context.WithTimeout(ctx, 15*time.Second)
	defer probeCancel()
	if _, err := connect.ProbeExtenderLatency(probeCtx, connect.DefaultConnectSettings(), &connect.ExtenderConfig{
		Ip: netip.MustParseAddr("127.0.0.1"),
		Profile: connect.ExtenderProfile{
			ConnectMode: connect.ExtenderConnectModeTcpTls,
			ServerName:  "borrow.example",
			Port:        <-tcpPort,
		},
		PublicKey:        publicKey,
		RealityPublicKey: camouflageKey,
	}, nil); err != nil {
		t.Fatalf("camouflaged probe: %v", err)
	}
	if count := server.CamouflageStats().AuthenticatedCount; count != 1 {
		t.Fatalf("authenticated hellos = %d, want 1", count)
	}
	if status := server.CamouflageStatus(); status.VerifiedTargetCount != 1 || status.Phase != extender.ExtenderCamouflagePhaseAuthenticatedRollout {
		t.Fatalf("status %+v, want one verified name in the authenticated rollout phase", status)
	}
}

// The setting is on by default, `off` turns it off, and a change replaces the
// running role.
func TestExtenderCamouflageSetting(t *testing.T) {
	previous := globalControlState
	t.Cleanup(func() { globalControlState = previous })
	withTempHome(t)
	globalControlState = newControlState()

	if !defaultExtenderRoleConfig().camouflage {
		t.Fatal("camouflage is not on by default")
	}
	if err := globalControlState.set("extender_camouflage", "off"); err != nil {
		t.Fatal(err)
	}
	if defaultExtenderRoleConfig().camouflage {
		t.Fatal("extender_camouflage off left camouflage on")
	}
	if err := validateControlValue("extender_camouflage", "maybe"); err == nil {
		t.Fatal("an invalid value was accepted")
	}
	if !controlKeys["extender_camouflage"] || needsRestart("extender_camouflage") {
		t.Fatal("extender_camouflage is not a live control key")
	}
	if !carrierChangeOnSet("extender_camouflage", "off", "", false) {
		t.Fatal("turning camouflage off does not replace the role")
	}
	if !carrierChangeOnClear("extender_camouflage", "off", true) {
		t.Fatal("clearing an off camouflage does not replace the role")
	}
}

// Every strategy that reaches the platform reads the camouflage clock from the
// platform's own api hosts.
func TestProviderStrategiesNameThePlatformApiHosts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const apiUrl = "https://api.example.com"
	want := []string{"api.example.com", "api-v4.example.com", "api-v6.example.com"}

	activation := newExtenderActivationStrategy(ctx, apiUrl)
	defer activation.Close()
	slot := connect.NewClientStrategy(ctx, providerClientStrategySettings(apiUrl))
	defer slot.Close()
	for name, strategy := range map[string]*connect.ClientStrategy{"activation": activation, "slot": slot} {
		if got := strategy.PlatformApiHosts(); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s strategy platform hosts = %v, want %v", name, got, want)
		}
	}
}

// The list this build bundles names nothing to borrow, so the role publishes no
// key and says why. A sync that fills the list changes this test.
func TestExtenderRoleCamouflageWithTheBundledListPublishesNoKey(t *testing.T) {
	config := testExtenderRoleConfig(t)
	config.camouflage = true
	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer closeExtenderRole(t, role)
	waitExtenderRoleReady(t, role)
	camouflage := role.currentCamouflage()
	if camouflage == nil {
		t.Fatal("the role runs no camouflage")
	}
	camouflage.WaitFirstVerification(context.Background())
	if key := camouflage.PublishedRealityPublicKey(); key != nil {
		t.Fatalf("published a key with no borrowed name: %x", key)
	}
	role.mu.Lock()
	server := role.servers[0]
	role.mu.Unlock()
	if status := server.CamouflageStatus(); status.DegradedReason != "no_verified_target" {
		t.Fatalf("degraded reason = %q, want no_verified_target", status.DegradedReason)
	}
}

// Turning camouflage off replaces the running role with one that has none, and
// closing a role ends its camouflage.
func TestExtenderCamouflageOffReplacesTheRole(t *testing.T) {
	previous := globalControlState
	t.Cleanup(func() { globalControlState = previous })
	withTempHome(t)
	globalControlState = newControlState()

	m := newExtenderManager()
	m.environ = func(string) string { return "" }
	m.directEnabled = func() bool { return true }
	m.newConfig = func() extenderRoleConfig {
		config := testExtenderRoleConfig(t)
		config.camouflage = defaultExtenderRoleConfig().camouflage
		return config
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.ctx = ctx
	m.Reconcile("startup")
	first := m.Role()
	if first == nil {
		t.Fatal("no role")
	}
	defer m.stop("test over")
	waitExtenderRoleReady(t, first)
	if first.currentCamouflage() == nil {
		t.Fatal("the role runs no camouflage")
	}

	if err := globalControlState.set("extender_camouflage", "off"); err != nil {
		t.Fatal(err)
	}
	if err := m.restartCarriersIfChanged(); err != nil {
		t.Fatal(err)
	}
	second := m.Role()
	if second == nil || second == first {
		t.Fatal("the role was not replaced")
	}
	if first.currentCamouflage() != nil {
		t.Fatal("the stopped role kept its camouflage")
	}
	waitExtenderRoleReady(t, second)
	if second.currentCamouflage() != nil {
		t.Fatal("camouflage off still runs one")
	}
}
