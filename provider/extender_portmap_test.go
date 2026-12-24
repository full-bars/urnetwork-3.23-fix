package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/portmap"
)

// A router that answers PCP map requests in memory, through the mapper's
// exchange seam. Synthetic addresses only (RFC 5737).
var (
	portMapTestGateway  = netip.MustParseAddr("192.0.2.1")
	portMapTestLocalIp  = netip.MustParseAddr("192.0.2.10")
	portMapTestExternal = netip.MustParseAddr("203.0.113.7")
)

type portMapTestRouter struct {
	stateLock sync.Mutex
	// the external port granted for an internal port, "tcp/443" style keys; the
	// internal port itself when absent
	external map[string]int
	// what the router holds now, by "tcp/443" key
	held map[string]int
	// every map request, a removal as lifetime 0
	requests []string
}

func newPortMapTestRouter() *portMapTestRouter {
	return &portMapTestRouter{external: map[string]int{}, held: map[string]int{}}
}

func (self *portMapTestRouter) heldMappings() map[string]int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	held := map[string]int{}
	for key, port := range self.held {
		held[key] = port
	}
	return held
}

func (self *portMapTestRouter) exchange(
	ctx context.Context,
	server netip.AddrPort,
	localIp netip.Addr,
	request []byte,
	accept func(response []byte) bool,
) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	const headerByteCount, bodyByteCount = 24, 36
	if len(request) < headerByteCount+bodyByteCount || request[0] != 2 || request[1] != 1 {
		return nil, errors.New("no answer")
	}
	body := request[headerByteCount:]
	protocol := map[byte]string{6: "tcp", 17: "udp"}[body[12]]
	internalPort := int(binary.BigEndian.Uint16(body[16:18]))
	suggested := int(binary.BigEndian.Uint16(body[18:20]))
	lifetime := binary.BigEndian.Uint32(request[4:8])
	key := fmt.Sprintf("%s/%d", protocol, internalPort)

	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.requests = append(self.requests, fmt.Sprintf("%s lifetime %d", key, lifetime))
	response := make([]byte, headerByteCount+bodyByteCount)
	response[0] = 2
	response[1] = 0x80 | 1
	copy(response[headerByteCount:], body)
	if lifetime == 0 {
		delete(self.held, key)
	} else {
		externalPort := suggested
		if externalPort == 0 {
			externalPort = internalPort
		}
		if granted, ok := self.external[key]; ok {
			externalPort = granted
		}
		self.held[key] = externalPort
		binary.BigEndian.PutUint32(response[4:8], lifetime)
		binary.BigEndian.PutUint16(response[headerByteCount+18:headerByteCount+20], uint16(externalPort))
		address := portMapTestExternal.As16()
		// an ipv4 address in the 16 byte form of RFC 6887
		copy(response[headerByteCount+20:headerByteCount+36], address[:])
	}
	if !accept(response) {
		return nil, errors.New("no answer")
	}
	return response, nil
}

// The role's port mapping through this router: the settings that make the
// mapper use it, and a host without a public address.
func (self *portMapTestRouter) configure(config *extenderRoleConfig) {
	config.portMapping = true
	config.portMappingPublicAddress = func() bool { return false }
	config.portMapWaitTimeout = 10 * time.Second
	config.configurePortMapper = func(settings *portmap.PortMapperSettings) {
		settings.Methods = []string{portmap.MethodPcp}
		settings.Gateway = func() (netip.Addr, netip.Addr, error) {
			return portMapTestGateway, portMapTestLocalIp, nil
		}
		settings.Exchange = self.exchange
	}
}

func startPortMapTestRole(t *testing.T, config extenderRoleConfig) *extenderRole {
	t.Helper()
	withTempHome(t)
	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { closeExtenderRole(t, role) })
	waitExtenderRoleReady(t, role)
	return role
}

// Waits for the router's first answer to the role's mapper.
func waitPortMapperAnswered(t *testing.T, role *extenderRole) *portmap.PortMapperStatus {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		if mapper := role.currentPortMapper(); mapper != nil {
			select {
			case <-mapper.Ready():
				return mapper.Status()
			case <-deadline:
				t.Fatal("the router's first answer never came")
			}
		}
		select {
		case <-deadline:
			t.Fatal("the role never asked the router")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestPortMappingEnabledByEnvironment(t *testing.T) {
	for value, want := range map[string]bool{
		"":      true,
		"1":     true,
		"on":    true,
		"yes":   true,
		"0":     false,
		"false": false,
		" OFF ": false,
		"No":    false,
	} {
		got := portMappingEnabled(func(key string) string {
			if key != portMappingEnv {
				t.Fatalf("read %q, want %q", key, portMappingEnv)
			}
			return value
		})
		if got != want {
			t.Fatalf("%s=%q enabled = %v, want %v", portMappingEnv, value, got, want)
		}
	}
	// the test binary sets the variable to 0, so a default config is off here
	if defaultExtenderRoleConfig().portMapping {
		t.Fatal("the test binary maps ports")
	}
	t.Setenv(portMappingEnv, "")
	if !defaultExtenderRoleConfig().portMapping {
		t.Fatal("the mapping is not on by default")
	}
}

func TestNoPortMappingFlagReachesTheEnvironment(t *testing.T) {
	for _, argv := range [][]string{
		{"provide", "--no-port-mapping"},
		{"provide", "--all-operators", "--no-port-mapping"},
		{"auth-provide", "abc123", "--no-port-mapping"},
	} {
		t.Setenv(portMappingEnv, "")
		os.Unsetenv(portMappingEnv)
		opts := parseArgsForTest(t, argv)
		applyNoPortMappingFlag(opts)
		if got := os.Getenv(portMappingEnv); got != "0" {
			t.Fatalf("%v left %s = %q, want 0", argv, portMappingEnv, got)
		}
		if portMappingEnabled(os.Getenv) {
			t.Fatalf("%v left the mapping on", argv)
		}
	}
	// without the flag the environment is left alone
	os.Unsetenv(portMappingEnv)
	applyNoPortMappingFlag(parseArgsForTest(t, []string{"provide"}))
	if _, set := os.LookupEnv(portMappingEnv); set {
		t.Fatal("provide without the flag set the variable")
	}
}

func TestOperatorChildrenInheritTheNoPortMappingFlag(t *testing.T) {
	t.Setenv(portMappingEnv, "0")
	env := operatorChildEnv(os.Environ(), t.TempDir())
	if !slices.Contains(env, portMappingEnv+"=0") {
		t.Fatalf("the operator child environment lost %s=0", portMappingEnv)
	}
}

func TestExtenderRoleAsksTheRouterForTheBoundCarriers(t *testing.T) {
	router := newPortMapTestRouter()
	router.external["tcp/443"] = 40443
	router.external["udp/443"] = 40444
	router.external["udp/4053"] = 44053
	config := testExtenderRoleConfig(t)
	router.configure(&config)
	role := startPortMapTestRole(t, config)

	status := waitPortMapperAnswered(t, role)
	if status.State != portmap.StateMapped || status.Method != portmap.MethodPcp {
		t.Fatalf("status = %+v, want mapped by pcp", status)
	}
	// the carriers that bound and nothing else, and never udp 53
	if held := router.heldMappings(); len(held) != 3 ||
		held["tcp/443"] != 40443 || held["udp/443"] != 40444 || held["udp/4053"] != 44053 {
		t.Fatalf("the router holds %v", held)
	}
	if !role.portMapped() {
		t.Fatal("the tcp carrier is not mapped")
	}
	if tcp, udp, dns := role.offeredPorts(); tcp != 40443 || udp != 40444 || dns != 44053 {
		t.Fatalf("offered ports = %d, %d, %d", tcp, udp, dns)
	}
	// ipv4 and the plain url offer the router's ports, ipv6 the bound ones
	for _, ipVersion := range []int{0, 4} {
		if tcp, udp, dns := role.familyOfferedPorts(ipVersion); tcp != 40443 || udp != 40444 || dns != 44053 {
			t.Fatalf("family %d offered %d, %d, %d", ipVersion, tcp, udp, dns)
		}
		if dnsPorts := role.familyOfferedDnsPorts(ipVersion); !slices.Equal(dnsPorts, []int{44053}) {
			t.Fatalf("family %d offered dns ports %v", ipVersion, dnsPorts)
		}
	}
	if tcp, udp, dns := role.familyOfferedPorts(6); tcp != connect.ExtenderTcpPort || udp != connect.ExtenderQuicPort || dns != connect.ExtenderDnsPort {
		t.Fatalf("family 6 offered %d, %d, %d", tcp, udp, dns)
	}
	if dnsPorts := role.familyOfferedDnsPorts(6); !slices.Equal(dnsPorts, []int{connect.ExtenderDnsPort}) {
		t.Fatalf("family 6 offered dns ports %v", dnsPorts)
	}

	reading := role.snapshot().PortMapping
	if reading == nil || !reading.Enabled || reading.State != extenderPortMappingMapped || reading.Method != portmap.MethodPcp ||
		reading.TcpPort != 40443 || reading.UdpPort != 40444 || reading.DnsPort != 44053 {
		t.Fatalf("reading = %+v", reading)
	}
	if text := reading.text(); text != "the router forwards TCP 40443 to 443, UDP 40444 to 443, UDP 44053 to 4053 (pcp)" {
		t.Fatalf("text = %q", text)
	}

	// the control socket carries the wording, which urnet-tools prints as it is
	control := extenderControlReading{PortMapping: role.snapshot().PortMapping}
	encoded, err := json.Marshal(control)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"port_mapping":{"enabled":true,"state":"mapped"`) ||
		!strings.Contains(string(encoded), `"text":"the router forwards TCP 40443 to 443`) {
		t.Fatalf("control reading = %s", encoded)
	}

	// the settings the activation is built from follow the same split
	settings := role.activatorSettings(&extenderActivationInputs{apiUrl: "http://127.0.0.1:1", byJwt: func() string { return "" }})
	if settings.FamilyOfferedPorts == nil || settings.FamilyDnsPorts == nil {
		t.Fatal("the activation does not read the mapped ports")
	}
	if tcp, _, _ := settings.FamilyOfferedPorts(4); tcp != 40443 {
		t.Fatalf("the ipv4 post offers tcp %d", tcp)
	}
}

func TestExtenderRoleRemovesTheMappingsWhenItCloses(t *testing.T) {
	router := newPortMapTestRouter()
	config := testExtenderRoleConfig(t)
	router.configure(&config)
	withTempHome(t)
	role, err := startExtenderRole(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	waitExtenderRoleReady(t, role)
	waitPortMapperAnswered(t, role)
	if held := router.heldMappings(); len(held) != 3 {
		t.Fatalf("the router holds %v before the close", held)
	}
	closeExtenderRole(t, role)
	if held := router.heldMappings(); len(held) != 0 {
		t.Fatalf("the router still holds %v after the role closed", held)
	}
}

func TestExtenderRoleAsksNothingOfAHostWithAPublicAddress(t *testing.T) {
	router := newPortMapTestRouter()
	config := testExtenderRoleConfig(t)
	router.configure(&config)
	config.portMappingPublicAddress = func() bool { return true }
	role := startPortMapTestRole(t, config)

	deadline := time.Now().Add(15 * time.Second)
	for role.snapshot().PortMapping.State != extenderPortMappingNotNeeded {
		if time.Now().After(deadline) {
			t.Fatalf("reading = %+v", role.snapshot().PortMapping)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if role.currentPortMapper() != nil || len(router.requests) != 0 {
		t.Fatal("a host with a public address asked the router")
	}
	if tcp, udp, dns := role.offeredPorts(); tcp != connect.ExtenderTcpPort || udp != connect.ExtenderQuicPort || dns != connect.ExtenderDnsPort {
		t.Fatalf("offered %d, %d, %d", tcp, udp, dns)
	}
	if text := role.snapshot().PortMapping.text(); !strings.Contains(text, "public IPv4") {
		t.Fatalf("text = %q", text)
	}
}

func TestExtenderRoleWithTheMappingOffAsksNothing(t *testing.T) {
	router := newPortMapTestRouter()
	config := testExtenderRoleConfig(t)
	router.configure(&config)
	config.portMapping = false
	role := startPortMapTestRole(t, config)

	reading := role.snapshot().PortMapping
	if reading == nil || reading.Enabled || reading.State != extenderPortMappingOff {
		t.Fatalf("reading = %+v", reading)
	}
	if !strings.Contains(reading.text(), "--no-port-mapping") {
		t.Fatalf("text = %q", reading.text())
	}
	if role.currentPortMapper() != nil || len(router.requests) != 0 {
		t.Fatal("the role asked the router with the mapping off")
	}
	// the activation keeps the bound ports and the settings tests may set
	settings := role.activatorSettings(&extenderActivationInputs{apiUrl: "http://127.0.0.1:1", byJwt: func() string { return "" }})
	if settings.FamilyOfferedPorts != nil || settings.FamilyDnsPorts != nil {
		t.Fatal("the activation reads mapped ports with the mapping off")
	}
}

func TestExtenderRoleKeepsTheBoundPortsWhenTheRouterDoesNotMap(t *testing.T) {
	config := testExtenderRoleConfig(t)
	config.portMapping = true
	config.portMappingPublicAddress = func() bool { return false }
	config.configurePortMapper = func(settings *portmap.PortMapperSettings) {
		settings.Methods = nil
		settings.Gateway = func() (netip.Addr, netip.Addr, error) {
			return portMapTestGateway, portMapTestLocalIp, nil
		}
	}
	role := startPortMapTestRole(t, config)

	status := waitPortMapperAnswered(t, role)
	if status.State != portmap.StateFailed {
		t.Fatalf("status = %+v, want failed", status)
	}
	if role.portMapped() {
		t.Fatal("a failed mapping reads as mapped")
	}
	if tcp, udp, dns := role.familyOfferedPorts(4); tcp != connect.ExtenderTcpPort || udp != connect.ExtenderQuicPort || dns != connect.ExtenderDnsPort {
		t.Fatalf("offered %d, %d, %d", tcp, udp, dns)
	}
	reading := role.snapshot().PortMapping
	if reading.State != extenderPortMappingFailed || reading.Error == "" {
		t.Fatalf("reading = %+v", reading)
	}
	if !strings.HasPrefix(reading.text(), "the router did not open the extender's ports: ") {
		t.Fatalf("text = %q", reading.text())
	}
}

func TestExtenderPortMappingTextNamesEachState(t *testing.T) {
	for _, item := range []struct {
		reading *extenderPortMappingReading
		want    string
	}{
		{&extenderPortMappingReading{Enabled: true}, "on, waiting for the extender"},
		{&extenderPortMappingReading{Enabled: true, State: extenderPortMappingMapping}, "asking the router"},
		{
			&extenderPortMappingReading{Enabled: true, State: extenderPortMappingMapped, Method: "upnp", TcpPort: 443, UdpPort: 443, DnsPort: 4053},
			"the router forwards TCP 443, UDP 443, UDP 4053 (upnp)",
		},
		{
			&extenderPortMappingReading{Enabled: true, State: extenderPortMappingFailed},
			"the router did not open the extender's ports: no answer",
		},
		{
			&extenderPortMappingReading{Enabled: true, State: extenderPortMappingFailed, Error: "no gateway\nsecond line"},
			"the router did not open the extender's ports: no gateway",
		},
	} {
		if got := item.reading.text(); got != item.want {
			t.Fatalf("text = %q, want %q", got, item.want)
		}
	}
}

func TestExtenderHealthLineNamesTheMappingOnlyWhileItIsOn(t *testing.T) {
	reading := extenderControlReading{Known: true, Running: true, RoleState: extenderStateServing}
	if line := formatExtenderHealthLine(reading, time.Now()); strings.Contains(line, "port mapping") {
		t.Fatalf("line = %q", line)
	}
	reading.PortMapping = &extenderPortMappingReading{Enabled: false, State: extenderPortMappingOff}
	if line := formatExtenderHealthLine(reading, time.Now()); strings.Contains(line, "port mapping") {
		t.Fatalf("an off mapping is named: %q", line)
	}
	reading.PortMapping = &extenderPortMappingReading{Enabled: true, State: extenderPortMappingFailed, Error: "no gateway"}
	line := formatExtenderHealthLine(reading, time.Now())
	if !strings.Contains(line, "port mapping: the router did not open the extender's ports: no gateway") {
		t.Fatalf("line = %q", line)
	}
}
