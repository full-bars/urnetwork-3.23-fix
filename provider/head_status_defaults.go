package main

// head_status_defaults.go holds the built-in chain endpoints and the
// environment variables that `provider head-status` falls back to when
// --substrate and --rpc are not given. The flags stay and win.

import "strings"

// HeadStatusDefaultEndpoints are the public Bittensor mainnet endpoints that
// head-status tries, in order, when no flag or environment variable names one.
// Both answered eth_chainId with 0x3c4 (964) and system_chain with "Bittensor"
// over https on 2026-12-09. The native (substrate) read goes through the same
// JSON-RPC client as the EVM read, so one list serves both.
var HeadStatusDefaultEndpoints = []string{
	"https://archive.chain.opentensor.ai",
	"https://lite.chain.opentensor.ai",
}

// These env vars let operators set defaults without flags.
// URNETWORK_RPC: comma-separated EVM JSON-RPC endpoints (order is priority)
// URNETWORK_SUBSTRATE: comma-separated Substrate endpoints (order is priority)
const (
	EnvEvmRpc       = "URNETWORK_RPC"
	EnvSubstrateRpc = "URNETWORK_SUBSTRATE"
)

// parseEnvEndpoints splits a comma-separated env var value into a slice,
// trimming whitespace and skipping empty entries.
func parseEnvEndpoints(value string) []string {
	if value == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(value, ",") {
		p := strings.TrimSpace(part)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
