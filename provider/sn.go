package main

// sn.go — subnet (bittensor) subcommands for the provider
// (sn/PLAN.md 7.3): `provider wallet set` registers the claim coldkey
// with the platform (decision D-2), and `provider claim` fetches and
// verifies this network's pool payout claim for an epoch (decision
// D-6). Claim recomputes the merkle leaf and checks the inclusion proof
// with sn/merkle, cross-checks the payout root on-chain via a minimal
// eth_call when --rpc is given, and builds the claimMiner calldata with
// the shared sn/stabi packer. With a --key_file it signs and submits the
// transaction through sn/miner/onchain (go-ethereum); without one it
// prints the ready-to-submit calldata for the offline/air-gapped snclaim
// path. The ABI encoding, keccak, merkle and ss58 all come from the
// shared sn packages — this file owns only the flow and the stdlib
// read-side eth_call transport (sn_rpc.go).

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/urnettools"

	"github.com/urfoundation/sn/merkle"
	"github.com/urfoundation/sn/miner/onchain"
	"github.com/urfoundation/sn/protocol"
	"github.com/urfoundation/sn/ss58"
	"github.com/urfoundation/sn/stabi"
)

// stSubnet holds the shared abigen packers/unpackers for STSubnet: the
// noCommit / headBindDigest read calldata and the receipt event decoders.
var stSubnet = stabi.NewSTSubnet()

// readNetworkJwt loads the network jwt written by `provider auth` from
// ~/.urnetwork/jwt — the same credential provideAuth uses.
func readNetworkJwt() (string, error) {
	jwtPath, err := providerStatePath("jwt")
	if err != nil {
		return "", err
	}
	byJwtBytes, err := os.ReadFile(jwtPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("jwt does not exist at %s. Run `provider auth` first", jwtPath)
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(byJwtBytes)), nil
}

// snSetWallet validates the ss58 coldkey locally and idempotently sets
// it as the network's subnet claim wallet via the authenticated
// `POST /sn/wallet` route. Prints the result on success.
func snSetWallet(ctx context.Context, clientStrategy *connect.ClientStrategy, apiUrl string, coldkeySs58 string) error {
	pubkey, err := ss58.DecodeWithPrefix(coldkeySs58, ss58.BittensorPrefix)
	if err != nil {
		return fmt.Errorf("invalid ss58 coldkey %q: %s", coldkeySs58, err)
	}
	byJwt, err := readNetworkJwt()
	if err != nil {
		return err
	}
	api := connect.NewBringYourApi(ctx, clientStrategy, apiUrl)
	api.SetByJwt(byJwt)
	result, err := api.SnSetWalletSync(&connect.SnSetWalletArgs{
		ColdkeySs58: coldkeySs58,
	})
	if err != nil {
		return err
	}
	if result.Error != nil {
		return fmt.Errorf("%s", result.Error.Message)
	}
	fmt.Printf("subnet wallet set to %s (pubkey 0x%x)\n", coldkeySs58, pubkey)
	return nil
}

// legacyNetworkWalletGate refuses the unsigned network wallet request unless the
// operator opted in. The main network refuses an unsigned wallet set: the
// signed consent needs the coldkey's signature over a server challenge, and
// whether a deployment still accepts an unsigned request is a server-side
// policy this binary cannot see, so the request is sent only on an explicit
// opt-in. Pass --coldkey_seed_file (or --message with --signature) to use the
// signed path, which needs no opt-in.
func legacyNetworkWalletGate(legacyNetwork bool, via string) error {
	if legacyNetwork {
		return nil
	}
	return fmt.Errorf("%s sends the unsigned network wallet request, which the platform may refuse under its signed wallet rules; set the wallet in the URnetwork app or web account, sign it here with --coldkey_seed_file (or --message with --signature), or pass --legacy-network-wallet to send the unsigned request anyway", via)
}

// walletStatus implements `provider wallet status`.
func walletStatus(opts docopt.Opts) {
	apiUrl, err := resolveApiUrl(opts)
	if err != nil {
		fmt.Printf("network config error: %s\n", err)
		os.Exit(1)
	}
	ctx, cancel := walletCommandContext()
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, 30*time.Second)
	defer cancelTimeout()
	clientStrategy := connect.NewClientStrategyWithDefaults(ctx)
	if err := snWalletStatus(ctx, os.Stdout, clientStrategy, apiUrl); err != nil {
		fmt.Printf("%s\n", err)
		os.Exit(1)
	}
}

// walletSign implements `provider wallet sign <coldkey_ss58>`: one local page
// where a browser wallet extension signs the network wallet consent. Run it on
// your own computer, never on a fleet node.
func walletSign(opts docopt.Opts) {
	apiUrl, err := resolveApiUrl(opts)
	if err != nil {
		fmt.Printf("network config error: %s\n", err)
		os.Exit(1)
	}
	proof, err := snWalletProofFromOpts(opts)
	if err != nil {
		fmt.Printf("wallet sign failed: %s\n", err)
		os.Exit(1)
	}
	coldkeySs58, _ := opts.String("<coldkey_ss58>")
	coldkeySs58 = strings.TrimSpace(coldkeySs58)
	port := snSignDefaultPort
	if text, err := opts.String("--port"); err == nil {
		if value, err := strconv.Atoi(text); err == nil && 0 < value && value < 65536 {
			port = value
		}
	}
	noOpen, _ := opts.Bool("--no-open")
	ctx, cancel := walletCommandContext()
	defer cancel()
	clientStrategy := connect.NewClientStrategyWithDefaults(ctx)
	if err := snWalletSignUi(ctx, os.Stdout, clientStrategy, apiUrl, coldkeySs58, proof, port, !noOpen); err != nil {
		fmt.Printf("wallet sign failed: %s\n", err)
		os.Exit(1)
	}
}

// walletSet implements `provider wallet set <coldkey_ss58>
// [--coldkey_seed_file=<path> | --message=<text> --signature=<hex>]`.
func walletSet(opts docopt.Opts) {
	proof, err := snWalletProofFromOpts(opts)
	if err != nil {
		fmt.Printf("subnet wallet not set: %s\n", err)
		os.Exit(1)
	}
	legacyNetwork, _ := opts.Bool("--legacy-network-wallet")
	// An unsigned set is the only form the gate governs; a proof makes the
	// request self-authenticating and needs no opt-in.
	if proof.unsigned() {
		if err := legacyNetworkWalletGate(legacyNetwork, "provider wallet set"); err != nil {
			fmt.Printf("subnet wallet not set: %s\n", err)
			os.Exit(1)
		}
	} else if legacyNetwork {
		fmt.Printf("subnet wallet not set: --legacy-network-wallet is the unsigned mode; drop it to send the signed set\n")
		os.Exit(1)
	}
	apiUrl, err := resolveApiUrl(opts)
	if err != nil {
		fmt.Printf("network config error: %s\n", err)
		os.Exit(1)
	}

	event := connect.NewEventWithContext(context.Background())
	event.SetOnSignals(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM)

	ctx, cancel := context.WithCancel(event.Ctx())
	defer cancel()

	clientStrategy := connect.NewClientStrategyWithDefaults(ctx)

	coldkeySs58, _ := opts.String("<coldkey_ss58>")
	if !proof.unsigned() {
		// a signed set is the network consent; the login challenge is never signed
		if err := snSetNetworkWalletConsent(ctx, clientStrategy, apiUrl, strings.TrimSpace(coldkeySs58), proof); err != nil {
			fmt.Printf("subnet wallet not set: %s\n", err)
			os.Exit(1)
		}
		return
	}
	if proof.fromEpoch != nil {
		fmt.Printf("subnet wallet not set: the unsigned legacy request cannot carry an earning interval\n")
		os.Exit(1)
	}
	if err := snSetWalletSigned(ctx, clientStrategy, apiUrl, coldkeySs58, proof); err != nil {
		fmt.Printf("subnet wallet not set: %s\n", err)
		os.Exit(1)
	}
}

// claim implements `provider claim [--epoch=<epoch>] [--rpc=<rpc_url>]...
// [--key_file=<key_file>] [--dry-run]`.
//
// Default epoch: the platform reports the current epoch e; the payout
// root for e is only committed and finalized after e ends
// (sn/WHITEPAPER.md 5.2), so the default target is e-1 — the most
// recent epoch that can have a committed root. During the first ~48h of
// e that root may still be inside its dispute window; `claim_open_block`
// in the output says when the claim becomes submittable.
//
// Verification requires the payout roots to agree: the inclusion proof
// walked locally from the recomputed leaf must authenticate the leaf
// against the server-provided root, and (when --rpc is given) that root
// must equal the root read from the contract with eth_call — so a
// verified claim does not rest on trusting the platform (decision D-6).
// Exits nonzero on any mismatch. When a --key_file (and --rpc) is given,
// a verified claim is signed and submitted via sn/miner/onchain;
// otherwise the ready-to-submit calldata is printed for snclaim.
func claim(opts docopt.Opts) {
	if err := runClaim(opts); err != nil {
		fmt.Fprintf(os.Stderr, "claim: %s\n", err)
		os.Exit(1)
	}
}

// checkPoolClaim checks the shape of a claim answer before any field is used,
// so a malformed answer stops the command before a claim is built or signed.
func checkPoolClaim(poolClaim *connect.SnPoolClaimResult) error {
	if poolClaim == nil {
		return errors.New("the platform sent an empty claim")
	}
	if len(poolClaim.NoId) == 0 {
		return errors.New("the platform sent a claim with no no_id")
	}
	if 32 < len(poolClaim.NoId) {
		return fmt.Errorf("the platform sent a bad no_id length %d, expected 32 at most", len(poolClaim.NoId))
	}
	if len(poolClaim.Coldkey) != 32 {
		return fmt.Errorf("the platform sent a bad coldkey length %d, expected 32", len(poolClaim.Coldkey))
	}
	if len(poolClaim.PayoutRoot) != 32 {
		return fmt.Errorf("the platform sent a bad payout root length %d, expected 32", len(poolClaim.PayoutRoot))
	}
	if poolClaim.ShareBps < 0 {
		return fmt.Errorf("the platform sent a bad share_bps %d", poolClaim.ShareBps)
	}
	for i, proofElement := range poolClaim.Proof {
		if len(proofElement) != 32 {
			return fmt.Errorf("the platform sent a bad proof element %d length %d, expected 32", i, len(proofElement))
		}
	}
	return nil
}

// runClaim is the body of `provider claim`.
func runClaim(opts docopt.Opts) error {
	apiUrl, err := resolveApiUrl(opts)
	if err != nil {
		fmt.Printf("network config error: %s\n", err)
		os.Exit(1)
	}

	event := connect.NewEventWithContext(context.Background())
	event.SetOnSignals(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM)

	ctx, cancel := context.WithCancel(event.Ctx())
	defer cancel()

	clientStrategy := connect.NewClientStrategyWithDefaults(ctx)

	dryRun, _ := opts.Bool("--dry-run")
	keyFile, _ := opts.String("--key_file")
	if dryRun && keyFile == "" {
		fmt.Printf("note: --dry-run has no effect without --key_file; claim only verifies\n")
	}

	credential, err := resolveClaimCredential(opts)
	if err != nil {
		fmt.Printf("claim: %s\n", err)
		os.Exit(1)
	}
	fmt.Printf("claim: using the %s\n", credential.Source)
	api := connect.NewBringYourApi(ctx, clientStrategy, apiUrl)
	api.SetByJwt(credential.ByJwt)

	var rpcUrls []string
	if rpcAny, ok := opts["--rpc"]; ok && rpcAny != nil {
		rpcUrls = append(rpcUrls, rpcAny.([]string)...)
	}
	// submitting needs an rpc endpoint to broadcast through
	if keyFile != "" && len(rpcUrls) == 0 {
		fmt.Printf("claim: --key_file needs --rpc to submit\n")
		os.Exit(1)
	}

	epoch := uint64(0)
	epochNote := ""
	var epochStatus *snEpochStatus
	if epochStr, epochErr := opts.String("--epoch"); epochErr == nil && epochStr != "" {
		epoch, err = strconv.ParseUint(epochStr, 10, 64)
		if err != nil {
			return fmt.Errorf("--epoch=%s is not an epoch number, for example --epoch=12", epochStr)
		}
	} else {
		epochStatus, err = readSnEpochStatus(ctx, clientStrategy, apiUrl, credential.ByJwt)
		if err != nil {
			return fmt.Errorf("could not read the current epoch: %w", err)
		}
		if epochStatus == nil || epochStatus.Epoch <= 0 {
			for _, line := range noFinishedEpochLines() {
				fmt.Println(line)
			}
			return errors.New("no finished epoch to claim yet")
		}
		epoch = uint64(epochStatus.Epoch) - 1
		epochNote = fmt.Sprintf(" (newest claimable epoch; current epoch is %d. Use --epoch to override)", epochStatus.Epoch)
	}

	poolClaim, err := api.SnPoolClaimSync(&connect.SnPoolClaimArgs{
		Epoch:         epoch,
		LegacyColdkey: credential.LegacyColdkey,
	})
	if err != nil {
		return fmt.Errorf("could not read the claim for epoch %d: %w", epoch, err)
	}

	if poolClaim != nil && poolClaim.Error != nil {
		// say when the claim can open, when the epoch is not final yet
		printClaimWait(ctx, int64(epoch), epochStatus, rpcUrls)
		// a platform refusal is an answer, not a crash: no goroutine trace
		fmt.Printf("claim: the platform refused: %s\n", poolClaim.Error.Message)
		os.Exit(1)
	}

	// decode and sanity-check the claim fields
	if err := checkPoolClaim(poolClaim); err != nil {
		return err
	}
	noId := new(big.Int).SetBytes(poolClaim.NoId)
	var coldkey [32]byte
	copy(coldkey[:], poolClaim.Coldkey)
	var serverRoot [32]byte
	copy(serverRoot[:], poolClaim.PayoutRoot)
	shareBps := uint64(poolClaim.ShareBps)
	shareBpsBig := new(big.Int).SetUint64(shareBps)
	proof := make([][32]byte, len(poolClaim.Proof))
	for i, proofElement := range poolClaim.Proof {
		copy(proof[i][:], proofElement)
	}

	// recompute the leaf and check the inclusion proof against the server
	// root with sn/merkle — the server root is never trusted blindly
	leaf := merkle.PayoutLeaf(coldkey, shareBpsBig)
	proofVerifiesServer := merkle.Verify(serverRoot, leaf, proof)

	// read the on-chain root, trying each --rpc endpoint in order until one
	// answers both eth_chainId and eth_call. The noCommit read calldata is
	// built with sn/stabi; only the http transport is hand-rolled (sn_rpc.go).
	epochBig := new(big.Int).SetUint64(epoch)
	chainChecked := false
	var chainRoot [32]byte
	var chainId uint64
	var chainRpcUrl string
	if 0 < len(rpcUrls) {
		noCommitCalldata := stSubnet.PackNoCommit(epochBig, noId)
		for _, rpcUrl := range rpcUrls {
			chainIdHex, rpcErr := ethRpcHexResult(ctx, rpcUrl, "eth_chainId", []any{})
			if rpcErr != nil {
				fmt.Printf("rpc %s: %s\n", rpcUrl, rpcErr)
				continue
			}
			rpcChainId, rpcErr := parseEthHexQuantity(chainIdHex)
			if rpcErr != nil {
				fmt.Printf("rpc %s: bad eth_chainId %q\n", rpcUrl, chainIdHex)
				continue
			}
			callHex, rpcErr := ethRpcHexResult(ctx, rpcUrl, "eth_call", []any{
				map[string]any{
					"to":   poolClaim.ContractAddress,
					"data": fmt.Sprintf("0x%x", noCommitCalldata),
				},
				"latest",
			})
			if rpcErr != nil {
				fmt.Printf("rpc %s: %s\n", rpcUrl, rpcErr)
				continue
			}
			returnData, rpcErr := parseEthHexBytes(callHex)
			if rpcErr != nil || len(returnData) < 32 {
				fmt.Printf("rpc %s: noCommit returned %d bytes; expected >= 32 (wrong contract address?)\n", rpcUrl, len(returnData))
				continue
			}
			// noCommit returns (bytes32 payoutRoot, bytes off); the first
			// return word is the committed payout root for the pool.
			copy(chainRoot[:], returnData[:32])
			chainId = rpcChainId
			chainRpcUrl = rpcUrl
			chainChecked = true
			break
		}
		if !chainChecked {
			fmt.Printf("status: UNVERIFIED — no --rpc endpoint answered\n")
			os.Exit(1)
		}
	}

	// all roots must agree: the proof must authenticate the leaf against the
	// server root, and (when --rpc is given) the on-chain root must equal the
	// server root and the chain ids must match
	mismatches := []string{}
	if !proofVerifiesServer {
		mismatches = append(mismatches, "the proof does not verify against the server payout root")
	}
	if chainChecked {
		if chainRoot == ([32]byte{}) {
			mismatches = append(mismatches, "the on-chain payout root is zero (epoch not committed on-chain yet?)")
		} else if chainRoot != serverRoot {
			mismatches = append(mismatches, "the server payout root does not match the on-chain root")
		}
		if chainId != poolClaim.ChainId {
			mismatches = append(mismatches, fmt.Sprintf("chain id mismatch: rpc says %d, server says %d", chainId, poolClaim.ChainId))
		}
	}

	fmt.Printf("epoch: %d%s\n", epoch, epochNote)
	fmt.Printf("no_id: 0x%x\n", poolClaim.NoId)
	fmt.Printf("coldkey: 0x%x\n", coldkey)
	fmt.Printf("share_bps: %d (%.2f%%)\n", shareBps, float64(shareBps)/100.0)
	fmt.Printf("payout_root (server): 0x%x\n", serverRoot)
	if proofVerifiesServer {
		fmt.Printf("payout_root (proof): verifies against the server root (%d-element proof)\n", len(proof))
	} else {
		fmt.Printf("payout_root (proof): DOES NOT verify against the server root (%d-element proof)\n", len(proof))
	}
	if chainChecked {
		fmt.Printf("payout_root (chain): 0x%x (via %s, chain id %d)\n", chainRoot, chainRpcUrl, chainId)
	} else {
		fmt.Printf("payout_root (chain): not checked. Pass --rpc=<rpc_url> to verify against the contract\n")
	}
	fmt.Printf("contract: %s (chain id %d)\n", poolClaim.ContractAddress, poolClaim.ChainId)
	fmt.Printf("claim_open_block: %d\n", poolClaim.ClaimOpenBlock)

	// build the ready-to-submit claimMiner calldata with the shared stabi
	// packer — byte-identical to snclaim's own structured path
	claimCalldata, err := onchain.BuildClaimCalldata(onchain.ClaimIntent{
		E:        epochBig,
		NoID:     noId,
		Coldkey:  coldkey,
		ShareBps: shareBpsBig,
		Proof:    proof,
	})
	if err != nil {
		return fmt.Errorf("could not build the claim: %w", err)
	}

	if 0 < len(mismatches) {
		fmt.Printf("claimMiner calldata:\n0x%x\n", claimCalldata)
		for _, mismatch := range mismatches {
			fmt.Printf("mismatch: %s\n", mismatch)
		}
		fmt.Printf("status: MISMATCH — do not submit\n")
		os.Exit(1)
	}

	// verified. With an EVM key, sign+send through onchain.Submit; otherwise
	// print the calldata for the offline/air-gapped snclaim path.
	if keyFile != "" {
		if !common.IsHexAddress(poolClaim.ContractAddress) {
			fmt.Printf("claim: server contract address %q is not a valid EVM address\n", poolClaim.ContractAddress)
			os.Exit(1)
		}
		contract := common.HexToAddress(poolClaim.ContractAddress)
		key, err := onchain.LoadKeyFile(keyFile)
		if err != nil {
			fmt.Printf("claim: %s\n", err)
			os.Exit(1)
		}
		receipt, err := onchain.Submit(ctx, onchain.SubmitParams{
			Contract: contract,
			Rpcs:     rpcUrls,
			Key:      key,
			Calldata: claimCalldata,
			ChainID:  new(big.Int).SetUint64(poolClaim.ChainId),
			DryRun:   dryRun,
		})
		if err != nil {
			fmt.Printf("claim submit failed: %s\n", err)
			os.Exit(1)
		}
		if receipt == nil {
			return nil // dry run; onchain.Submit printed the preflight
		}
		printMinerClaimed(receipt, contract)
		return nil
	}

	fmt.Printf("claimMiner calldata:\n0x%x\n", claimCalldata)
	fmt.Printf("submit with: snclaim submit --rpc=<rpc_url> --contract=%s --calldata=0x%x --key_file=<evm_key_file>\n", poolClaim.ContractAddress, claimCalldata)
	if chainChecked {
		fmt.Printf("status: VERIFIED (proof, server, and on-chain roots agree)\n")
	} else {
		fmt.Printf("status: VERIFIED against the server root only\n")
	}
	return nil
}

// printMinerClaimed decodes and prints the MinerClaimed event(s) that the
// contract emitted for this claim receipt.
func printMinerClaimed(receipt *types.Receipt, contract common.Address) {
	decoded := false
	for _, lg := range receipt.Logs {
		if lg.Address != contract {
			continue
		}
		ev, err := stSubnet.UnpackMinerClaimedEvent(lg)
		if err != nil {
			continue
		}
		fmt.Printf("MinerClaimed: epoch %s, noId %s\n", ev.E, ev.NoId)
		fmt.Printf("  coldkey:  0x%x\n", ev.Coldkey)
		fmt.Printf("  shareBps: %s\n", ev.ShareBps)
		fmt.Printf("  paid:     %s rao\n", ev.Amount)
		decoded = true
	}
	if !decoded {
		fmt.Printf("warning: no MinerClaimed event decoded from the receipt\n")
	}
}

// ---------------------------------------------------------------------
// Head-tier claim — client_id <-> hotkey binding (WHITEPAPER §8.4/§11.4,
// decisions D-6/D-18). A top-level (head) miner runs its own UID and is
// steered by validators on pure measured quality; to be measured it must
// publish a dual-signed association between the client_id its trails are
// measured under and its subnet hotkey. This binary owns the client key,
// so it produces the client_id signature. The head-bind digest read and
// the bindHead/unbindHead calldata are packed with sn/stabi; with a
// --key_file the transaction is signed and submitted via sn/miner/onchain,
// otherwise the calldata is printed for snclaim.
// ---------------------------------------------------------------------

// snBindHeadIntent is the signed-head-binding bundle: everything needed to
// pack and submit bindHead, plus the digest that was signed (for display).
type snBindHeadIntent struct {
	hotkey      [32]byte
	clientId    [32]byte // the provider's client Ed25519 public key (ckey)
	registrant  common.Address
	digest      [32]byte
	clientIdSig []byte // 64-byte Ed25519 signature (R‖S) by clientId over digest
}

// snLoadClientKey loads the provider's own client identity key (the
// ed25519 key `provider provide` generates).
func snLoadClientKey() (ed25519.PrivateKey, error) {
	seed, err := readProviderClientKeySeed()
	if err != nil {
		return nil, err
	}
	if len(seed) == 0 {
		p, _ := providerStatePath(".provider.key")
		return nil, fmt.Errorf("provider client key not found at %s. Run `provider provide` once to generate the client identity key", p)
	}
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("provider client key seed length %d; expected %d", len(seed), ed25519.SeedSize)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// parseBytes32Arg parses a 0x-optional 32-byte hex argument (hotkey or
// client_id).
func parseBytes32Arg(field string, s string) ([32]byte, error) {
	var out [32]byte
	h := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "0x"), "0X")
	b, err := hex.DecodeString(h)
	if err != nil {
		return out, fmt.Errorf("%s: %s", field, err)
	}
	if len(b) != 32 {
		return out, fmt.Errorf("%s: %d hex bytes; expected 32", field, len(b))
	}
	copy(out[:], b)
	return out, nil
}

// parseEvmAddressArg parses a 0x-optional 20-byte hex EVM address.
func parseEvmAddressArg(field string, s string) ([20]byte, error) {
	var out [20]byte
	h := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "0x"), "0X")
	b, err := hex.DecodeString(h)
	if err != nil {
		return out, fmt.Errorf("%s: %s", field, err)
	}
	if len(b) != 20 {
		return out, fmt.Errorf("%s: %d hex bytes; expected a 20-byte EVM address", field, len(b))
	}
	copy(out[:], b)
	return out, nil
}

// bindHead implements `provider bind-head --manifest=<file>
// --hotkey_seed_file=<file> --valid_from_epoch=<n> --valid_to_epoch=<n>
// [--client_id=<hex16>] [--client_seed_file=<file>]
// [--rpc=<rpc_url>]... [--key_file=<key_file>] [--dry-run]`. The upstream
// fleet model replaced the per-head bind: this builds the many-to-one
// dual-signed fleet binding for this provider's client (sn/miner/fleet.go
// is the reference flow), prints the intent, and - with --key_file -
// submits it through sn/miner/onchain as the relayer; without one it
// prints the calldata for the offline path.
func bindHead(opts docopt.Opts) {
	fail := func(err error) {
		fmt.Printf("bind-head failed: %s\n", err)
		os.Exit(1)
	}

	manifest, err := snLoadFleetManifestOpt(opts)
	if err != nil {
		fail(err)
	}
	clientID, err := snClientIdOpt(opts)
	if err != nil {
		fail(err)
	}
	member, err := snFleetMember(manifest, clientID)
	if err != nil {
		fail(err)
	}
	from, err := snUint64Opt(opts, "--valid_from_epoch")
	if err != nil {
		fail(err)
	}
	to, err := snUint64Opt(opts, "--valid_to_epoch")
	if err != nil {
		fail(err)
	}
	clientKey, err := snClientKeyOpt(opts)
	if err != nil {
		fail(err)
	}
	hotkeySeedFile, _ := opts.String("--hotkey_seed_file")
	if strings.TrimSpace(hotkeySeedFile) == "" {
		fail(fmt.Errorf("--hotkey_seed_file: the fleet binding is dual-signed; the hotkey (sr25519) seed file is required"))
	}
	hotkeySeed, err := snLoadHotkeySeed(hotkeySeedFile)
	if err != nil {
		fail(fmt.Errorf("--hotkey_seed_file: %s", err))
	}

	binding, clientSignature, hotkeySignature, err := snFleetBindingAndSign(manifest, member, from, to, clientKey, hotkeySeed)
	if err != nil {
		fail(err)
	}
	digest, err := binding.Digest()
	if err != nil {
		fail(err)
	}
	calldata, err := onchain.BuildFleetBindingCalldata(binding, clientSignature, hotkeySignature)
	if err != nil {
		fail(fmt.Errorf("pack bindFleetMember: %s", err))
	}

	fmt.Printf("fleet binding intent (bindFleetMember)\n")
	fmt.Printf("client_id: 0x%x\n", binding.ClientID)
	fmt.Printf("client_key (ckey): 0x%x\n", binding.ClientKey)
	fmt.Printf("hotkey: 0x%x\n", binding.Hotkey)
	fmt.Printf("fleet_id: 0x%x generation=%d epochs=[%d,%d]\n", binding.FleetID, binding.Generation, binding.ValidFromEpoch, binding.ValidToEpoch)
	fmt.Printf("coordinator: %s (chain id %d, netuid %d)\n", common.Address(binding.Coordinator).Hex(), binding.ChainID, binding.Netuid)
	fmt.Printf("digest: 0x%x (fleet-binding-v1, dual-signed by client_key and hotkey)\n", digest)

	dryRun, _ := opts.Bool("--dry-run")
	keyFile, _ := opts.String("--key_file")
	if keyFile != "" {
		var rpcUrls []string
		if rpcAny, ok := opts["--rpc"]; ok && rpcAny != nil {
			rpcUrls = append(rpcUrls, rpcAny.([]string)...)
		}
		if len(rpcUrls) == 0 {
			fail(fmt.Errorf("--rpc: at least one endpoint required to submit"))
		}
		event := connect.NewEventWithContext(context.Background())
		event.SetOnSignals(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM)
		ctx, cancel := context.WithCancel(event.Ctx())
		defer cancel()

		receipt, err := snFleetSubmit(ctx, manifest, rpcUrls, keyFile, calldata, dryRun)
		if err != nil {
			fail(err)
		}
		if receipt == nil {
			return // dry run
		}
		decoded := false
		for _, lg := range receipt.Logs {
			if bound, unpackErr := stCoordinator.UnpackFleetBoundEvent(lg); unpackErr == nil {
				fmt.Printf("FleetMemberBound: client=0x%x fleet=0x%x hotkey=0x%x uid=%d generation=%d epochs=[%d,%d]\n", bound.ClientId, bound.FleetId, bound.Hotkey, bound.Uid, bound.Generation, bound.ValidFromEpoch, bound.ValidToEpoch)
				decoded = true
			}
		}
		if !decoded {
			fmt.Printf("warning: no FleetMemberBound event decoded from the receipt\n")
		}
		return
	}

	fmt.Printf("bindFleetMember calldata:\n0x%x\n", calldata)
	fmt.Printf("submit with: provider bind-head --manifest=<file> --hotkey_seed_file=<file> --valid_from_epoch=%d --valid_to_epoch=%d --client_id=0x%x --rpc=<rpc_url> --key_file=<evm_key_file>\n", binding.ValidFromEpoch, binding.ValidToEpoch, binding.ClientID)
}

// unbindHead implements `provider unbind-head --manifest=<file>
// --effective_epoch=<n> [--client_id=<hex16>] [--client_seed_file=<file>]
// [--rpc=<rpc_url>]... [--key_file=<key_file>] [--dry-run]`. Upstream
// replaced unbindHead with the client-signed fleet revoke: this reads the
// coordinator's canonical revoke digest, verifies it against the local
// signing domain, signs it with the client key, and - with --key_file -
// submits; without one it prints the calldata.
func unbindHead(opts docopt.Opts) {
	fail := func(err error) {
		fmt.Printf("unbind-head failed: %s\n", err)
		os.Exit(1)
	}

	manifest, err := snLoadFleetManifestOpt(opts)
	if err != nil {
		fail(err)
	}
	clientID, err := snClientIdOpt(opts)
	if err != nil {
		fail(err)
	}
	member, err := snFleetMember(manifest, clientID)
	if err != nil {
		fail(err)
	}
	effective, err := snUint64Opt(opts, "--effective_epoch")
	if err != nil {
		fail(err)
	}

	var rpcUrls []string
	if rpcAny, ok := opts["--rpc"]; ok && rpcAny != nil {
		rpcUrls = append(rpcUrls, rpcAny.([]string)...)
	}
	if len(rpcUrls) == 0 {
		fail(fmt.Errorf("--rpc: at least one endpoint required to read the fleet revoke digest"))
	}

	event := connect.NewEventWithContext(context.Background())
	event.SetOnSignals(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM)
	ctx, cancel := context.WithCancel(event.Ctx())
	defer cancel()

	coordinatorHex := common.Address(manifest.Coordinator).Hex()
	readCalldata := stCoordinator.PackFleetRevokeDigest(clientID, manifest.Generation, effective)
	digest, rpcUrl, err := snReadFleetRevokeDigest(ctx, rpcUrls, coordinatorHex, readCalldata)
	if err != nil {
		fail(err)
	}
	want, err := (protocol.FleetRevoke{ChainID: manifest.ChainID, Netuid: manifest.Netuid, Coordinator: manifest.Coordinator, ClientID: clientID, Generation: manifest.Generation, EffectiveEpoch: effective}).Digest()
	if err != nil {
		fail(err)
	}
	if digest != want {
		fail(errors.New("fleet revoke digest differs from the local signing domain"))
	}

	clientKey, err := snClientKeyOpt(opts)
	if err != nil {
		fail(err)
	}
	if !bytesEqualConst(clientKey.Public().(ed25519.PublicKey), member.ClientKey[:]) {
		fail(errors.New("client key does not match the manifest member"))
	}
	signature := ed25519.Sign(clientKey, digest[:])

	calldata, err := stCoordinator.TryPackRevokeFleetBinding(clientID, manifest.Generation, effective, signature)
	if err != nil {
		fail(fmt.Errorf("pack revokeFleetBinding: %s", err))
	}

	fmt.Printf("fleet revoke intent (revokeFleetBinding)\n")
	fmt.Printf("client_id: 0x%x generation=%d effective_epoch=%d\n", clientID, manifest.Generation, effective)
	fmt.Printf("coordinator: %s (chain id %d, netuid %d)\n", coordinatorHex, manifest.ChainID, manifest.Netuid)
	fmt.Printf("digest: 0x%x (fleet-revoke-v1, via %s)\n", digest, rpcUrl)

	dryRun, _ := opts.Bool("--dry-run")
	keyFile, _ := opts.String("--key_file")
	if keyFile != "" {
		receipt, err := snFleetSubmit(ctx, manifest, rpcUrls, keyFile, calldata, dryRun)
		if err != nil {
			fail(err)
		}
		if receipt == nil {
			return // dry run
		}
		fmt.Printf("fleet revoke submitted: tx %s\n", receipt.TxHash.Hex())
		return
	}

	fmt.Printf("revokeFleetBinding calldata:\n0x%x\n", calldata)
	fmt.Printf("submit with: provider unbind-head --manifest=<file> --effective_epoch=%d --client_id=0x%x --rpc=<rpc_url> --key_file=<evm_key_file>\n", effective, clientID)
}

// SnStatusOutput is the --json document and the source of the banner lines.
type SnStatusOutput struct {
	LeaderboardRank   int     `json:"leaderboard_rank"`
	LeaderboardPublic bool    `json:"leaderboard_public"`
	NetMibCount       float64 `json:"net_mib_count"`
	Top200Eligible    bool    `json:"top200_eligible"`
	TierDescription   string  `json:"tier_description"`
	ColdkeySs58       string  `json:"coldkey_ss58,omitempty"`
	ColdkeyHex        string  `json:"coldkey_hex,omitempty"`
	// where the coldkey above came from: consent, login-proof or claim
	ColdkeySource   string `json:"coldkey_source,omitempty"`
	ColdkeyNote     string `json:"coldkey_note,omitempty"`
	CurrentEpoch    uint64 `json:"current_epoch,omitempty"`
	StartBlock      uint64 `json:"start_block,omitempty"`
	FinalizeBlock   uint64 `json:"finalize_block,omitempty"`
	ClaimableFrom   string `json:"claimable_from,omitempty"`
	ContractAddress string `json:"contract_address,omitempty"`
	ChainID         uint64 `json:"chain_id,omitempty"`
	PayoutShareBps  int    `json:"payout_share_bps,omitempty"`
	ClaimEpoch      uint64 `json:"claim_epoch,omitempty"`
	Error           string `json:"error,omitempty"`
}

// snStatusCmd implements `provider sn-status [--json]`.
func snStatusCmd(opts docopt.Opts) {
	apiUrl, err := resolveApiUrl(opts)
	if err != nil {
		fmt.Printf("network config error: %s\n", err)
		os.Exit(1)
	}
	jsonMode, _ := opts.Bool("--json")

	byJwt, err := readNetworkJwt()
	if err != nil {
		fmt.Printf("authentication error: %s\n", err)
		os.Exit(1)
	}

	event := connect.NewEventWithContext(context.Background())
	event.SetOnSignals(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM)
	ctx, cancel := context.WithTimeout(event.Ctx(), 15*time.Second)
	defer cancel()

	clientStrategy := connect.NewClientStrategyWithDefaults(ctx)
	api := connect.NewBringYourApi(ctx, clientStrategy, apiUrl)
	api.SetByJwt(byJwt)

	out := SnStatusOutput{}
	var errs []string
	epochKnown := false

	rankingRes, err := api.NetworkGetRankingSync()
	if err != nil {
		errs = append(errs, fmt.Sprintf("network ranking: %v", err))
	} else if rankingRes != nil && rankingRes.Error != nil && rankingRes.Error.Message != "" {
		errs = append(errs, fmt.Sprintf("network ranking: %s", rankingRes.Error.Message))
	} else if rankingRes != nil && rankingRes.NetworkRanking != nil {
		out.LeaderboardRank = rankingRes.NetworkRanking.LeaderboardRank
		out.NetMibCount = rankingRes.NetworkRanking.NetMibCount
		out.LeaderboardPublic = rankingRes.NetworkRanking.LeaderboardPublic

		rank := out.LeaderboardRank
		if rank > 0 && rank <= 10 {
			out.Top200Eligible = true
			out.TierDescription = fmt.Sprintf("Tier 1 Elite (Rank #%d Globally)", rank)
		} else if rank > 10 && rank <= 50 {
			out.Top200Eligible = true
			out.TierDescription = fmt.Sprintf("Tier 2 High-Volume (Rank #%d Globally)", rank)
		} else if rank > 50 && rank <= 200 {
			out.Top200Eligible = true
			out.TierDescription = fmt.Sprintf("Tier 3 Active (Rank #%d Globally)", rank)
		} else if rank > 200 {
			out.Top200Eligible = false
			out.TierDescription = fmt.Sprintf("Rank #%d (%d below Top 200 cutoff)", rank, rank-200)
		} else {
			out.TierDescription = "Unranked / Processing"
		}
	}

	epochRes, err := readSnEpochStatus(ctx, clientStrategy, apiUrl, byJwt)
	if err != nil {
		errs = append(errs, fmt.Sprintf("subnet epoch: %v", err))
	} else if epochRes != nil {
		epochKnown = true
		out.CurrentEpoch = uint64(epochRes.Epoch)
		out.StartBlock = uint64(epochRes.StartBlock)
		out.FinalizeBlock = uint64(epochRes.FinalizeBlock)
		out.ContractAddress = epochRes.ContractAddress
		out.ChainID = uint64(epochRes.ChainID)

		// Date this epoch's payout, from the settlement endpoint the epoch
		// route publishes. A read that fails leaves the date out; the block
		// numbers above are still exact.
		if 0 < out.FinalizeBlock && epochRes.RpcUrl != "" {
			now := time.Now()
			// the date is optional, so a slow settlement endpoint must not
			// hold up the claim and wallet reads that follow
			readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			currentBlock := claimBlockNumber(readCtx, nil, epochRes.RpcUrl, out.ChainID)
			cancel()
			if open, ok := claimOpenTime(out.FinalizeBlock, currentBlock, now); ok && open.After(now) {
				out.ClaimableFrom = open.UTC().Format(time.RFC3339)
			}
		}

		if epochRes.Epoch > 0 {
			targetEpoch := uint64(epochRes.Epoch - 1)
			coldkeyBeforeClaim := out.ColdkeySs58
			if claimRes, err := api.SnPoolClaimSync(&connect.SnPoolClaimArgs{Epoch: targetEpoch}); err == nil && claimRes != nil {
				out.ClaimEpoch = claimRes.Epoch
				out.PayoutShareBps = claimRes.ShareBps
				if len(claimRes.Coldkey) == 32 {
					var ck [32]byte
					copy(ck[:], claimRes.Coldkey)
					claimHex := fmt.Sprintf("0x%x", ck)
					if out.ColdkeyHex == "" {
						out.ColdkeyHex = claimHex
					}
					if encoded, err := ss58.Encode(ck, ss58.BittensorPrefix); err == nil && out.ColdkeySs58 == "" {
						out.ColdkeySs58 = encoded
					}
				}
				if coldkeyBeforeClaim == "" && out.ColdkeySs58 != "" {
					out.ColdkeySource = "claim"
					out.ColdkeyNote = fmt.Sprintf("previous epoch claim, epoch %d", claimRes.Epoch)
				}
			}
		}
	}

	// The wallet consent is the only source that knows the paying coldkey
	// before the first payout: the previous claim is empty until then. A
	// consent in effect outranks it; a login-proof wallet fills in only when
	// nothing else named a coldkey.
	if len(errs) < 2 {
		walletRes, walletErr := api.SnGetWalletSync()
		switch {
		case walletErr != nil:
			errs = append(errs, fmt.Sprintf("wallet consent: %v", walletErr))
		case walletRes == nil:
			errs = append(errs, "wallet consent: the platform returned no answer")
		case walletRes.Error != nil && walletRes.Error.Message != "":
			errs = append(errs, fmt.Sprintf("wallet consent: %s", snPlain(walletRes.Error.Message)))
		default:
			if payee := urnettools.SnPayeeAt(walletRes, out.CurrentEpoch, epochKnown); payee != nil {
				applySnStatusPayee(&out, payee)
			}
		}
	}

	if len(errs) > 0 {
		out.Error = strings.Join(errs, "; ")
	}

	if jsonMode {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			fmt.Fprintf(os.Stderr, "json encode error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	fmt.Println("\x1b[1m════════════════════════════════════════════════════════════════════════════════\x1b[0m")
	fmt.Println("  \x1b[1;36mURNetwork Subnet 25 — Node & Miner Status\x1b[0m")
	fmt.Println("\x1b[1m════════════════════════════════════════════════════════════════════════════════\x1b[0m")

	if out.LeaderboardRank > 0 {
		color := "\x1b[32m"
		if !out.Top200Eligible {
			color = "\x1b[33m"
		}
		pubBadge := ""
		if out.LeaderboardPublic {
			pubBadge = " [Public]"
		}
		fmt.Printf("  \x1b[1mGlobal Rank:\x1b[0m      %s#%d%s\x1b[0m — %s\n",
			color, out.LeaderboardRank, pubBadge, out.TierDescription)
	} else {
		fmt.Printf("  \x1b[1mGlobal Rank:\x1b[0m      \x1b[90mUnranked or pending initial telemetry\x1b[0m\n")
	}

	if out.NetMibCount > 0 {
		fmt.Printf("  \x1b[1mNet Bandwidth:\x1b[0m    \x1b[1;32m%.2f MiB\x1b[0m (%.2f GiB) provided\n",
			out.NetMibCount, out.NetMibCount/1024.0)
	} else {
		fmt.Printf("  \x1b[1mNet Bandwidth:\x1b[0m    0.00 MiB\n")
	}

	if out.ColdkeySs58 != "" {
		fmt.Printf("  \x1b[1mColdkey (SS58):\x1b[0m   \x1b[33m%s\x1b[0m\n", out.ColdkeySs58)
		if out.ColdkeyHex != "" {
			fmt.Printf("  \x1b[1mColdkey (Hex):\x1b[0m    \x1b[90m%s\x1b[0m\n", out.ColdkeyHex)
		}
		if out.ColdkeyNote != "" {
			fmt.Printf("  \x1b[1mColdkey source:\x1b[0m   \x1b[90m%s\x1b[0m\n", out.ColdkeyNote)
		}
	} else if out.ColdkeyHex != "" {
		fmt.Printf("  \x1b[1mColdkey (Hex):\x1b[0m    \x1b[33m%s\x1b[0m\n", out.ColdkeyHex)
		if out.ColdkeyNote != "" {
			fmt.Printf("  \x1b[1mColdkey source:\x1b[0m   \x1b[90m%s\x1b[0m\n", out.ColdkeyNote)
		}
	} else {
		fmt.Printf("  \x1b[1mColdkey:\x1b[0m          \x1b[90m(Not configured. Register with 'provider wallet sign <coldkey_ss58>')\x1b[0m\n")
	}

	if out.CurrentEpoch > 0 {
		fmt.Printf("  \x1b[1mSubnet Epoch:\x1b[0m     #%d (Start: #%d, Finalize: #%d)\n",
			out.CurrentEpoch, out.StartBlock, out.FinalizeBlock)
		if out.ClaimableFrom != "" {
			claimableFrom, err := time.Parse(time.RFC3339, out.ClaimableFrom)
			if err == nil {
				fmt.Printf("  \x1b[1mClaimable From:\x1b[0m  about %s UTC\n", claimableFrom.UTC().Format("2006-01-02 15:04"))
			}
		}
	}
	if out.ContractAddress != "" {
		fmt.Printf("  \x1b[1mContract:\x1b[0m         %s (Chain ID: %d)\n", out.ContractAddress, out.ChainID)
	}
	if out.PayoutShareBps > 0 {
		fmt.Printf("  \x1b[1mPayout Share:\x1b[0m     \x1b[32m%.2f%%\x1b[0m (%d bps in Epoch #%d)\n",
			float64(out.PayoutShareBps)/100.0, out.PayoutShareBps, out.ClaimEpoch)
	}
	if out.Error != "" {
		fmt.Printf("  \x1b[33;1mWarning:\x1b[0m          \x1b[33m%s\x1b[0m\n", out.Error)
	}
	fmt.Println("\x1b[1m════════════════════════════════════════════════════════════════════════════════\x1b[0m")
}

// applySnStatusPayee sets the coldkey from the wallet consent. A consent
// outranks the previous claim because it is what the server pays now; a
// login-proof wallet fills in only when no other source named a coldkey, and
// is labelled so it cannot pass for a payee.
func applySnStatusPayee(out *SnStatusOutput, payee *urnettools.SnPayee) {
	// a consent whose window does not cover the epoch keeps the known coldkey
	if (payee.Kind != urnettools.SnPayeeKindConsent || !payee.InEffect) && out.ColdkeySs58 != "" {
		return
	}
	out.ColdkeySs58 = payee.ColdkeySs58
	out.ColdkeyHex = ""
	if pubkey, err := ss58.DecodeWithPrefix(payee.ColdkeySs58, ss58.BittensorPrefix); err == nil {
		out.ColdkeyHex = fmt.Sprintf("0x%x", pubkey)
	}
	out.ColdkeySource = payee.Kind
	out.ColdkeyNote = payee.Describe()
}
