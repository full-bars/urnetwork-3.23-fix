package main

import (
	"bytes"
	"context"
	"testing"

	"github.com/urnetwork/connect/portmap"
)

// The router lets a restarted provider take its ports back only when the
// mapper gets a nonce key that outlives the process.
func TestExtenderPortMappingNonceKeyOutlivesTheProcess(t *testing.T) {
	withTempHome(t)
	if key := portMappingNonceKey(); key != nil {
		t.Fatalf("nonce key without a provider key = %x, want none", key)
	}
	seed := bytes.Repeat([]byte{7}, 32)
	if err := writeProviderClientKeySeed(seed); err != nil {
		t.Fatal(err)
	}
	var keys [][]byte
	for range 2 {
		config := testExtenderRoleConfig(t)
		newPortMapTestRouter().configure(&config)
		configure := config.configurePortMapper
		config.configurePortMapper = func(settings *portmap.PortMapperSettings) {
			keys = append(keys, settings.PcpNonceKey)
			configure(settings)
		}
		role, err := startExtenderRole(context.Background(), config)
		if err != nil {
			t.Fatal(err)
		}
		waitExtenderRoleReady(t, role)
		waitPortMapperAnswered(t, role)
		closeExtenderRole(t, role)
	}
	if len(keys) != 2 || len(keys[0]) == 0 || !bytes.Equal(keys[0], keys[1]) {
		t.Fatalf("nonce keys = %x, want the same key in both runs", keys)
	}
	if bytes.Contains(keys[0], seed) {
		t.Fatal("the nonce key is the provider key itself")
	}
	if err := writeProviderClientKeySeed(bytes.Repeat([]byte{8}, 32)); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(portMappingNonceKey(), keys[0]) {
		t.Fatal("two providers share a nonce key")
	}
}
