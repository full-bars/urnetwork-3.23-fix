package portmap

import (
	"context"
	"testing"
)

// A process that dies leaves its mappings on the router. The next one must be
// able to take them over, which a router allows only with the same nonce.
func TestPortMapperTakesOverTheMappingsOfAKilledProcess(t *testing.T) {
	for _, test := range []struct {
		name     string
		firstKey string
		nextKey  string
		want     string
	}{
		{"same key", "provider key", "provider key", StateMapped},
		{"another key", "provider key", "other key", StateFailed},
		{"no key", "", "", StateFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			gateway := newTestPmpGateway()
			gateway.natPmp = false
			gateway.checkNonce = true
			requests := testExtenderRequests()

			settings := testPortMapperSettings(newTestClock(), gateway, nil)
			settings.PcpNonceKey = []byte(test.firstKey)
			killed := NewPortMapper(context.Background(), requests, settings)
			if status := testWaitReady(t, killed); status.State != StateMapped {
				t.Fatalf("first status = %+v, expected mapped", status)
			}
			// the removal never reaches the router, as after a kill
			gateway.set(func() { gateway.silent = true })
			killed.Close()
			gateway.set(func() { gateway.silent = false })
			if held := gateway.held(); len(held) != len(requests) {
				t.Fatalf("the router holds %v, expected every mapping left behind", held)
			}

			settings = testPortMapperSettings(newTestClock(), gateway, nil)
			settings.PcpNonceKey = []byte(test.nextKey)
			next := NewPortMapper(context.Background(), requests, settings)
			defer next.Close()
			if status := testWaitReady(t, next); status.State != test.want {
				t.Fatalf("next status = %+v, expected %s", status, test.want)
			}
		})
	}
}

// Each mapping has its own nonce, also when they come from one key.
func TestPcpNoncesFromAKeyDifferPerMapping(t *testing.T) {
	mapper := &PortMapper{settings: &PortMapperSettings{PcpNonceKey: []byte("provider key")}}
	seen := map[[12]byte]bool{}
	for _, protocolNumber := range []byte{pcpProtocolTcp, pcpProtocolUdp} {
		for _, internalPort := range []int{443, 4053} {
			nonce, err := mapper.newPcpNonce(protocolNumber, internalPort)
			if err != nil {
				t.Fatal(err)
			}
			if seen[nonce] {
				t.Fatalf("the nonce of protocol %d port %d is used twice", protocolNumber, internalPort)
			}
			seen[nonce] = true
		}
	}
}
