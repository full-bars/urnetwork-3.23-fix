package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
)

// The extender role's webrtc carrier (extender_webrtc.go): it is served and
// listed only while the direct slot's client can receive offers.

// Routes carrier signals between managers by client id, as the exchange does.
type testWebRtcBridge struct {
	lock     sync.Mutex
	managers map[connect.Id]*connect.WebRtcManager
}

type testWebRtcBridgeSender struct {
	bridge *testWebRtcBridge
	selfId connect.Id
}

func (self *testWebRtcBridgeSender) SendSignal(path connect.TransferPath, signal *protocol.Frame) {
	self.bridge.lock.Lock()
	manager := self.bridge.managers[path.DestinationId]
	self.bridge.lock.Unlock()
	if manager != nil {
		_ = manager.ReceiveSignal(connect.TransferPath{SourceId: self.selfId, DestinationId: path.DestinationId}, signal)
	}
}

func (self *testWebRtcBridge) newManager(ctx context.Context) (*connect.WebRtcManager, connect.Id) {
	id := connect.NewId()
	settings := connect.DefaultWebRtcSettings()
	settings.IceServerPoolUrls = nil
	manager := connect.NewWebRtcManager(ctx, &testWebRtcBridgeSender{bridge: self, selfId: id}, settings)
	self.lock.Lock()
	defer self.lock.Unlock()
	if self.managers == nil {
		self.managers = map[connect.Id]*connect.WebRtcManager{}
	}
	self.managers[id] = manager
	return manager, id
}

func testWebRtcLoopbackSettings() *connect.WebRtcSettings {
	settings := connect.DefaultWebRtcExtenderSettings()
	settings.UseLoopbackOnlyIceInterfaces = true
	settings.IceServerPoolUrls = nil
	return settings
}

func waitWebRtcSnapshot(t *testing.T, role *extenderRole, what string, ok func(extenderRoleSnapshot) bool) extenderRoleSnapshot {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		snapshot := role.snapshot()
		if ok(snapshot) {
			return snapshot
		}
		select {
		case <-deadline:
			t.Fatalf("%s: state=%s carriers=%v", what, snapshot.State, snapshot.Carriers)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestExtenderWebRtcIsOnByDefaultAndCanBeTurnedOff(t *testing.T) {
	for value, expected := range map[string]bool{"": true, "on": true, "off": false, "0": false, "FALSE": false, "no": false} {
		if got := extenderWebRtcEnabled(func(string) string { return value }); got != expected {
			t.Fatalf("%q = %t, want %t", value, got, expected)
		}
	}
}

func TestExtenderRoleListsWebRtcOnlyWithAClient(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	config := testExtenderRoleConfig(t)
	config.webRtc = true
	config.webRtcSettings = testWebRtcLoopbackSettings()
	config.allowedHosts = []string{"127.0.0.1"}
	role, err := startExtenderRole(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer role.CloseAndWait()
	<-role.Ready()
	if carriers := role.snapshot().Carriers; slices.Contains(carriers, connect.ExtenderCarrierWebRtc) {
		t.Fatalf("webrtc listed with no client: %v", carriers)
	}

	bridge := &testWebRtcBridge{}
	extenderManager, extenderId := bridge.newManager(ctx)
	dialerManager, _ := bridge.newManager(ctx)
	role.attachWebRtc(extenderManager)
	waitWebRtcSnapshot(t, role, "attached", func(s extenderRoleSnapshot) bool {
		return slices.Contains(s.Carriers, connect.ExtenderCarrierWebRtc)
	})

	// a dial over the carrier reaches the role's server and forwards
	destination, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	dialerCarrier := connect.NewWebRtcExtenderCarrier(
		ctx,
		testWebRtcLoopbackSettings(),
		func([]byte) (connect.WebRtcExtenderOfferExchanger, bool) {
			return dialerManager.ExtenderCarrierExchanger(extenderId), true
		},
	)
	defer dialerCarrier.Close()
	connectSettings := connect.DefaultConnectSettings()
	connectSettings.WebRtcExtenderCarrier = dialerCarrier
	response, err := connect.ProbeExtenderWebRtcCarrier(
		ctx,
		connectSettings,
		role.identityPublicKey(),
		"127.0.0.1",
		destination.Addr().(*net.TCPAddr).Port,
	)
	if err != nil {
		t.Fatalf("probe the role over webrtc: %v", err)
	}
	if !slices.Contains(response.Carriers, connect.ExtenderCarrierWebRtc) {
		t.Fatalf("response carriers = %v", response.Carriers)
	}
	snapshot := role.snapshot()
	// the stream is counted on webrtc and on no port
	for carrier, count := range snapshot.CarrierServedCounts {
		if count != 0 && carrier != connect.ExtenderCarrierWebRtc {
			t.Fatalf("a webrtc stream was counted on %s", carrier)
		}
	}
	if snapshot.CarrierServedCounts[connect.ExtenderCarrierWebRtc] == 0 {
		t.Fatalf("the webrtc stream was not counted: %v", snapshot.CarrierServedCounts)
	}

	role.detachWebRtc(extenderManager)
	waitWebRtcSnapshot(t, role, "detached", func(s extenderRoleSnapshot) bool {
		return !slices.Contains(s.Carriers, connect.ExtenderCarrierWebRtc)
	})
	if extenderManager.HasExtenderCarrierAnswerer() {
		t.Fatal("the answerer outlived the detach")
	}
}

// With tcp 443 held by another process, nothing is bound until a client can
// receive offers; then the role runs on the other carriers.
func TestExtenderRoleRunsWithoutTcpOnceWebRtcHasAClient(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	config := testExtenderRoleConfig(t)
	config.webRtc = true
	config.webRtcSettings = testWebRtcLoopbackSettings()
	config.retryInterval = time.Hour
	var lock sync.Mutex
	packetCount := 0
	listenPacket := config.listenPacket
	config.listenPacket = func(network string, address string) (net.PacketConn, error) {
		lock.Lock()
		packetCount += 1
		lock.Unlock()
		return listenPacket(network, address)
	}
	config.listen = func(string, string) (net.Listener, error) {
		return nil, errors.Join(syscall.EADDRINUSE)
	}
	role, err := startExtenderRole(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer role.CloseAndWait()
	<-role.Ready()
	if state := role.snapshot().State; state != extenderStateTcpUnavailable {
		t.Fatalf("state = %s", state)
	}
	lock.Lock()
	count := packetCount
	lock.Unlock()
	if count != 0 {
		t.Fatalf("%d udp ports bound with no client", count)
	}

	bridge := &testWebRtcBridge{}
	manager, _ := bridge.newManager(ctx)
	role.attachWebRtc(manager)
	snapshot := waitWebRtcSnapshot(t, role, "attached", func(s extenderRoleSnapshot) bool {
		return s.State == extenderStateServing
	})
	for _, carrier := range []string{connect.ExtenderCarrierQuic, connect.ExtenderCarrierDns, connect.ExtenderCarrierWebRtc} {
		if !slices.Contains(snapshot.Carriers, carrier) {
			t.Fatalf("carriers = %v, want %s", snapshot.Carriers, carrier)
		}
	}
}

// With every socket carrier off and webrtc on by default, the role stays
// armed and lists the webrtc carrier once the direct slot's client attaches,
// rather than taking the all-carriers-disabled off path.
func TestExtenderRoleServesWebRtcWithEverySocketCarrierOff(t *testing.T) {
	withTempHome(t)
	previous := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() {
		globalControlState = previous
		globalExtenderRole.Store(nil)
	})
	t.Setenv(extenderTcp443Env, "")
	t.Setenv(extenderUdp443Env, "")
	t.Setenv(extenderUdp4053Env, "")
	t.Setenv(extenderUdp53Env, "")
	t.Setenv(extenderDns53Env, "on")
	t.Setenv(extenderWebRtcEnv, "")
	for _, key := range []string{"extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53"} {
		if err := globalControlState.set(key, "off"); err != nil {
			t.Fatal(err)
		}
	}
	config := defaultExtenderRoleConfig()
	if len(config.ports) != 0 || !config.webRtc {
		t.Fatalf("config with every socket carrier off: ports=%v webRtc=%t", config.ports, config.webRtc)
	}
	if !(&extenderRole{config: config}).hasConfiguredCarriers() {
		t.Fatal("webrtc is on but the role counts no configured carrier")
	}
	offConfig := config
	offConfig.webRtc = false
	if (&extenderRole{config: offConfig}).hasConfiguredCarriers() {
		t.Fatal("a host with every carrier off counts a configured carrier")
	}

	seams := testExtenderRoleConfig(t)
	config.keyPath = seams.keyPath
	config.retryInterval = time.Hour
	config.webRtcSettings = testWebRtcLoopbackSettings()
	config.listen = func(string, string) (net.Listener, error) {
		t.Error("a webrtc-only role tried to bind tcp")
		return nil, errors.New("unexpected bind")
	}
	config.listenPacket = func(string, string) (net.PacketConn, error) {
		t.Error("a webrtc-only role tried to bind udp")
		return nil, errors.New("unexpected bind")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	role, err := startExtenderRole(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer role.CloseAndWait()
	waitExtenderRoleReady(t, role)
	snapshot := role.snapshot()
	if snapshot.State == extenderStateOff {
		t.Fatalf("all socket carriers off with webrtc on left the role off: %+v", snapshot)
	}
	if len(snapshot.Carriers) != 0 {
		t.Fatalf("carriers before the client attached: %v", snapshot.Carriers)
	}

	manager, _ := (&testWebRtcBridge{}).newManager(ctx)
	role.attachWebRtc(manager)
	waitWebRtcSnapshot(t, role, "webrtc only attached", func(s extenderRoleSnapshot) bool {
		return s.State == extenderStateServing && slices.Contains(s.Carriers, connect.ExtenderCarrierWebRtc)
	})
}

// The direct slot's client opens the directory's webrtc gate for the direct
// network client's dials; a proxied slot's never does.
func TestExtenderProbeManagerDialsWebRtcThroughTheDirectSlotOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	manager, _ := (&testWebRtcBridge{}).newManager(ctx)
	directory := connect.NewExtenderDirectory(ctx, connect.DefaultExtenderDirectorySettings())
	defer directory.Close()
	probes := newExtenderProbeManager()
	probes.configureNetworkClient = func(settings *connect.ExtenderNetworkClientSettings) {
		settings.Log = connect.NewNoopLogger()
		settings.ExtenderDnsName = ""
		settings.Subscribe = false
	}
	defer probes.Close()
	strategy := connect.NewClientStrategy(ctx, connect.DefaultClientStrategySettings())
	defer strategy.Close()
	inputs := func(direct bool) *extenderProbeSlotInputs {
		return &extenderProbeSlotInputs{
			ctx:            ctx,
			slotKey:        map[bool]string{true: "direct", false: "proxy"}[direct],
			direct:         direct,
			clientId:       connect.NewId(),
			sign:           func(data []byte) []byte { return make([]byte, 64) },
			apiUrl:         "http://127.0.0.1:1",
			byJwt:          func() string { return "jwt" },
			clientStrategy: strategy,
			webRtcManager:  manager,
		}
	}

	detachProxy := probes.attach(ctx, "http://127.0.0.1:1", directory, inputs(false))
	defer detachProxy()
	if directory.WebRtcCarrierEnabled() {
		t.Fatal("a proxied slot opened the webrtc gate")
	}
	detachDirect := probes.attach(ctx, "http://127.0.0.1:1", directory, inputs(true))
	if !directory.WebRtcCarrierEnabled() {
		t.Fatal("the direct slot did not open the webrtc gate")
	}
	detachDirect()
	if directory.WebRtcCarrierEnabled() {
		t.Fatal("the gate outlived the direct slot")
	}
}

// webrtc has no port number; it is still marked accepted when the platform took it.
func TestExtenderWebRtcFamilyRowShowsAccepted(t *testing.T) {
	ports := []extenderPortReading{{Name: connect.ExtenderCarrierWebRtc, Up: true}}
	family := &connect.ExtenderFamilyActivationStatus{
		IpVersion: 4,
		Activated: true,
		Carriers:  []string{connect.ExtenderCarrierWebRtc},
		Ip:        netip.MustParseAddr("192.0.2.1"),
	}
	rows := extenderFamilyPorts(ports, family, true)
	if len(rows) != 1 || rows[0].State != "bound, accepted" {
		t.Fatalf("rows = %+v", rows)
	}
}

// A slot that ends takes its webrtc client with it.
func TestExtenderRoleDetachesWebRtcWhenTheSlotEnds(t *testing.T) {
	withTempHome(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	config := testExtenderRoleConfigWithoutRootKeys(t)
	config.webRtc = true
	config.webRtcSettings = testWebRtcLoopbackSettings()
	role, err := startExtenderRole(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer role.CloseAndWait()
	<-role.Ready()

	manager, _ := (&testWebRtcBridge{}).newManager(ctx)
	slotCtx, slotCancel := context.WithCancel(ctx)
	role.StartActivation(&extenderActivationInputs{
		ctx:            slotCtx,
		apiUrl:         "http://127.0.0.1:1",
		byJwt:          func() string { return "jwt" },
		clientStrategy: newExtenderActivationStrategy(slotCtx, "http://127.0.0.1:1"),
		webRtcManager:  manager,
	})
	if !manager.HasExtenderCarrierAnswerer() {
		t.Fatal("the direct slot's client does not answer offers")
	}
	slotCancel()
	waitWebRtcSnapshot(t, role, "slot ended", func(s extenderRoleSnapshot) bool {
		return !slices.Contains(s.Carriers, connect.ExtenderCarrierWebRtc)
	})
	if manager.HasExtenderCarrierAnswerer() {
		t.Fatal("the answerer outlived the slot")
	}
}
