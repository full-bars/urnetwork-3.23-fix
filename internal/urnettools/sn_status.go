package urnettools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/urfoundation/sn/ss58"
	"github.com/urnetwork/connect"
)

// SnStatusInfo captures Subnet 25 and network performance telemetry.
type SnStatusInfo struct {
	ProviderUnit      string  `json:"provider_unit,omitempty"`
	ProviderUser      string  `json:"provider_user,omitempty"`
	StateDir          string  `json:"state_dir"`
	NetworkName       string  `json:"network_name"`
	NetworkID         string  `json:"network_id"`
	LeaderboardRank   int     `json:"leaderboard_rank"`
	LeaderboardPublic bool    `json:"leaderboard_public"`
	NetMibCount       float64 `json:"net_mib_count"`
	ColdkeySs58       string  `json:"coldkey_ss58,omitempty"`
	ColdkeyHex        string  `json:"coldkey_hex,omitempty"`
	// where the coldkey above came from: consent, login-proof, file or claim
	ColdkeySource   string `json:"coldkey_source,omitempty"`
	ColdkeyNote     string `json:"coldkey_note,omitempty"`
	Top200Eligible  bool   `json:"top200_eligible"`
	TierDescription string `json:"tier_description"`
	CurrentEpoch    uint64 `json:"current_epoch,omitempty"`
	StartBlock      uint64 `json:"start_block,omitempty"`
	FinalizeBlock   uint64 `json:"finalize_block,omitempty"`
	ContractAddress string `json:"contract_address,omitempty"`
	ChainID         uint64 `json:"chain_id,omitempty"`
	PayoutShareBps  int    `json:"payout_share_bps,omitempty"`
	ClaimEpoch      uint64 `json:"claim_epoch,omitempty"`
	// the network wallet consent as the platform reports it (the same read as
	// `provider wallet status`): what release settlement actually pays
	WalletConsent *SnWalletConsentSummary `json:"wallet_consent,omitempty"`
	// legacy login-proof wallets: NOT consents; settlement does not pay them
	WalletLoginProofColdkeys []string `json:"wallet_login_proof_coldkeys,omitempty"`
	// why the consent state could not be read, when that fetch failed
	WalletConsentUnavailable string `json:"wallet_consent_unavailable,omitempty"`
	Error                    string `json:"error,omitempty"`
}

// SnWalletConsentSummary is the effective network consent entry: the coldkey,
// the epoch interval it pays, and where the current epoch sits in it.
type SnWalletConsentSummary struct {
	ColdkeySs58       string `json:"coldkey_ss58,omitempty"`
	FromEpoch         int64  `json:"from_epoch,omitempty"`
	ThroughEpoch      int64  `json:"through_epoch,omitempty"`
	MappingGeneration int64  `json:"mapping_generation,omitempty"`
	// "in effect now", "starts in N epoch(s)" or "ended"; empty when the
	// current epoch is unknown
	State string `json:"state,omitempty"`
}

// snStatusAPI is the subset of BringYourApi used by FetchSnStatus, testable with a mock.
type snStatusAPI interface {
	SetByJwt(string)
	NetworkGetRankingSync() (*connect.NetworkRankingResult, error)
	SnEpochSync() (*connect.SnEpochResult, error)
	SnPoolClaimSync(*connect.SnPoolClaimArgs) (*connect.SnPoolClaimResult, error)
	SnGetWalletSync() (*connect.SnGetWalletResult, error)
}

// The strategy sn status sends the provider's token on.
func newSnStatusStrategy(apiUrl string, stateDir string) *connect.ClientStrategy {
	settings := connect.DefaultClientStrategySettings()
	settings.SetPlatformNames(apiUrl)
	usePlatformAuth(settings, apiUrl, stateDir)
	useAltApiRoute(settings, apiUrl)
	return connect.NewClientStrategy(context.Background(), settings)
}

// useAltApiRoute gives a command's api requests the provider's two alt routes
// (connect net_http_alt.go), unless URNETWORK_ALT turns them off as it does in
// the provider.
func useAltApiRoute(settings *connect.ClientStrategySettings, apiUrl string) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("URNETWORK_ALT"))) {
	case "off", "0", "false", "no":
		return
	}
	settings.AltUrl = connect.AltUrlFromPlatformUrl(apiUrl)
}

// newSnStatusAPI is a seam for testing; overridden in tests to inject a mock.
var newSnStatusAPI = func(_ context.Context, apiUrl string, byJwt string, stateDir string) snStatusAPI {
	// this command runs outside the provider, so the hello follows
	// URNETWORK_TLS_HELLO and the Chrome default
	switch strings.ToLower(strings.TrimSpace(os.Getenv("URNETWORK_TLS_HELLO"))) {
	case "go", "off", "0", "false", "no":
		connect.SetTlsClientHelloChrome(false)
	default:
		connect.SetTlsClientHelloChrome(true)
	}
	strategy := newSnStatusStrategy(apiUrl, stateDir)
	api := connect.NewBringYourApi(context.Background(), strategy, apiUrl)
	api.SetByJwt(byJwt)
	return api
}

// cmdSnStatus queries and displays Subnet 25 telemetry for a targeted provider.
func cmdSnStatus(args []string) error {
	jsonMode := false
	var filtered []string
	for _, a := range args {
		if a == "--json" || a == "-j" {
			jsonMode = true
		} else {
			filtered = append(filtered, a)
		}
	}

	t, _, err := parseTargetFlagsLenient(filtered)
	if err != nil {
		return err
	}

	var p Provider
	if t.StateDir != "" {
		if _, err := os.Stat(filepath.Join(t.StateDir, "jwt")); err == nil {
			p = Provider{
				StateDir: t.StateDir,
				Unit:     "state-dir",
			}
		}
	}

	if p.StateDir == "" {
		providers := Discover()
		if len(providers) == 0 {
			docker := DiscoverDocker()
			if len(docker) > 0 {
				return fmt.Errorf("no systemd providers found on this box; running in docker (use 'urnet-docker sn-status')")
			}
			// Fallback check for local home dir
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("no providers discovered and cannot determine home dir: %w", err)
			}
			candidate := filepath.Join(home, ".urnetwork")
			if _, err := os.Stat(filepath.Join(candidate, "jwt")); err == nil {
				p = Provider{
					StateDir: candidate,
					Unit:     "manual",
				}
			} else {
				return fmt.Errorf("no active providers found on this box")
			}
		} else {
			selected, narrowed, err := selectTargetOrSoleAccessible(providers, t, false)
			if err != nil {
				return err
			}
			if narrowed && !jsonMode {
				printNarrowedNote(len(providers), selected, "sn-status")
			}
			p = selected
		}
	}

	info, err := FetchSnStatus(p)
	if err != nil {
		return err
	}

	if jsonMode {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(info)
	}

	renderSnStatusDashboard(info)
	return nil
}

// FetchSnStatus gathers telemetry from the local state and URNetwork API.
func FetchSnStatus(p Provider) (*SnStatusInfo, error) {
	stateDir := p.StateDir
	if stateDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("cannot resolve home directory: %w", err)
		}
		stateDir = filepath.Join(home, ".urnetwork")
	}

	jwtPath := filepath.Join(stateDir, "jwt")
	jwtBytes, err := readStateFileNoFollow(stateDir, "jwt")
	if errors.Is(err, os.ErrNotExist) {
		// Do NOT fall back to os.UserHomeDir — under sudo that resolves
		// to /root, so a missing target JWT would silently send the
		// OPERATOR's (root's) credential to whatever api_url the target's
		// state dir names (possibly attacker-controlled). Credentials must
		// only ever travel with the provider identity they belong to.
		return nil, fmt.Errorf("no authentication JWT found at %s: %w. Run 'urnet-tools auth' first", jwtPath, err)
	}
	if err != nil {
		return nil, fmt.Errorf("no authentication JWT found at %s: %w. Run 'urnet-tools auth' first", jwtPath, err)
	}
	byJwt := strings.TrimSpace(string(jwtBytes))

	apiUrl := "https://api.bringyour.com"
	// api_url decides where the JWT is sent, so read it without following a
	// planted symlink too.
	if urlBytes, err := readStateFileNoFollow(stateDir, "api_url"); err == nil {
		if trimmed := strings.TrimSpace(string(urlBytes)); trimmed != "" {
			apiUrl = trimmed
		}
	}

	info := &SnStatusInfo{
		ProviderUnit: p.Unit,
		ProviderUser: p.User,
		StateDir:     stateDir,
		NetworkName:  p.netLabel(),
		NetworkID:    p.NetworkID,
	}

	// Check local coldkey cache if available. Nothing in the tree writes this
	// file, so it can only be an explicit pin; a wallet consent below still
	// outranks it, because the consent is what the server pays.
	for _, fn := range []string{"coldkey", ".coldkey"} {
		if ckBytes, err := os.ReadFile(filepath.Join(stateDir, fn)); err == nil {
			trimmed := strings.TrimSpace(string(ckBytes))
			if trimmed != "" {
				info.ColdkeySs58 = trimmed
				info.ColdkeySource = "file"
				info.ColdkeyNote = "local state file"
				if pubkey, err := ss58.DecodeWithPrefix(trimmed, ss58.BittensorPrefix); err == nil {
					info.ColdkeyHex = fmt.Sprintf("0x%x", pubkey)
				}
				break
			}
		}
	}

	var errs []string
	var warnings []string
	epochKnown := false
	if err := applyDnsSettings(stateDir); err != nil {
		warnings = append(warnings, err.Error())
	}
	api := newSnStatusAPI(context.Background(), apiUrl, byJwt, stateDir)

	// 1. Fetch Network Ranking
	rankingRes, err := api.NetworkGetRankingSync()
	if err != nil {
		errs = append(errs, fmt.Sprintf("network ranking: %v", err))
	} else if rankingRes != nil && rankingRes.Error != nil && rankingRes.Error.Message != "" {
		errs = append(errs, fmt.Sprintf("network ranking: %s", rankingRes.Error.Message))
	} else if rankingRes != nil && rankingRes.NetworkRanking != nil {
		info.LeaderboardRank = rankingRes.NetworkRanking.LeaderboardRank
		info.NetMibCount = rankingRes.NetworkRanking.NetMibCount
		info.LeaderboardPublic = rankingRes.NetworkRanking.LeaderboardPublic

		rank := info.LeaderboardRank
		if rank > 0 && rank <= 10 {
			info.Top200Eligible = true
			info.TierDescription = fmt.Sprintf("Tier 1 Elite (Rank #%d Globally)", rank)
		} else if rank > 10 && rank <= 50 {
			info.Top200Eligible = true
			info.TierDescription = fmt.Sprintf("Tier 2 High-Volume (Rank #%d Globally)", rank)
		} else if rank > 50 && rank <= 200 {
			info.Top200Eligible = true
			info.TierDescription = fmt.Sprintf("Tier 3 Active (Rank #%d Globally)", rank)
		} else if rank > 200 {
			info.Top200Eligible = false
			info.TierDescription = fmt.Sprintf("Rank #%d (%d below Top 200 cutoff)", rank, rank-200)
		} else {
			info.TierDescription = "Unranked / Processing"
		}
	}

	// 2. Fetch Subnet Epoch
	epochRes, err := api.SnEpochSync()
	if err != nil {
		errs = append(errs, fmt.Sprintf("subnet epoch: %v", err))
	} else if epochRes != nil {
		epochKnown = true
		info.CurrentEpoch = epochRes.Epoch
		info.StartBlock = epochRes.StartBlock
		info.FinalizeBlock = epochRes.FinalizeBlock
		info.ContractAddress = epochRes.ContractAddress
		info.ChainID = epochRes.ChainId

		// 3. Fetch Payout Claim for latest finalized epoch (current - 1 if current > 0)
		if epochRes.Epoch > 0 {
			targetEpoch := epochRes.Epoch - 1
			coldkeyBeforeClaim := info.ColdkeySs58
			if claimRes, err := api.SnPoolClaimSync(&connect.SnPoolClaimArgs{Epoch: targetEpoch}); err == nil && claimRes != nil {
				info.ClaimEpoch = claimRes.Epoch
				info.PayoutShareBps = claimRes.ShareBps
				if len(claimRes.Coldkey) == 32 {
					var ck [32]byte
					copy(ck[:], claimRes.Coldkey)
					claimHex := fmt.Sprintf("0x%x", ck)
					if info.ColdkeyHex == "" {
						info.ColdkeyHex = claimHex
					}
					if encoded, err := ss58.Encode(ck, ss58.BittensorPrefix); err == nil && info.ColdkeySs58 == "" {
						info.ColdkeySs58 = encoded
					}
				}
				if coldkeyBeforeClaim == "" && info.ColdkeySs58 != "" {
					info.ColdkeySource = "claim"
					info.ColdkeyNote = fmt.Sprintf("previous epoch claim, epoch %d", claimRes.Epoch)
				}
			}
		}
	}

	// Network wallet consent: the same GET /sn/wallet read as the provider's
	// `wallet status`, so this shows what release settlement actually pays,
	// apart from any legacy login-proof wallet. A failure here degrades the
	// wallet section only; it never feeds the ranking/epoch error tally. With
	// both core reads failed there is nothing left to show, so the wallet is
	// not queried at all.
	if len(errs) < 2 {
		if walletRes, walletErr := api.SnGetWalletSync(); walletErr != nil {
			info.WalletConsentUnavailable = walletErr.Error()
		} else if walletRes != nil && walletRes.Error != nil && walletRes.Error.Message != "" {
			info.WalletConsentUnavailable = walletRes.Error.Message
		} else if walletRes != nil {
			for _, entry := range snWalletEntries(walletRes) {
				if entry != nil && entry.ConsentScope == "" && entry.ColdkeySs58 != "" {
					// a login-proof wallet is not a consent
					info.WalletLoginProofColdkeys = append(info.WalletLoginProofColdkeys, entry.ColdkeySs58)
				}
			}
			if payee := SnPayeeAt(walletRes, info.CurrentEpoch, epochKnown); payee != nil {
				applySnStatusPayee(info, payee)
				if payee.Kind == SnPayeeKindConsent {
					info.WalletConsent = &SnWalletConsentSummary{
						ColdkeySs58:       payee.ColdkeySs58,
						FromEpoch:         payee.FromEpoch,
						ThroughEpoch:      payee.ThroughEpoch,
						MappingGeneration: payee.MappingGeneration,
						State:             snPayeeState(payee),
					}
				}
			}
		}
	}

	all := append(append([]string{}, errs...), warnings...)
	if len(all) > 0 {
		info.Error = strings.Join(all, "; ")
		// Return error when both independent API calls failed (ranking + epoch).
		// Claim is nested inside epoch success, so 2 errors = total failure.
		// Partial failure: info has some data, info.Error explains what went wrong, nil error.
		if len(errs) >= 2 {
			return info, fmt.Errorf("all API calls failed: %s", info.Error)
		}
	}

	return info, nil
}

// applySnStatusPayee sets the coldkey from the wallet consent. A consent
// outranks the local file and the previous claim because it is what the server
// pays now; a login-proof wallet fills in only when nothing else named a
// coldkey, and is labelled so it cannot pass for a payee.
func applySnStatusPayee(info *SnStatusInfo, payee *SnPayee) {
	if payee.Kind != SnPayeeKindConsent && info.ColdkeySs58 != "" {
		return
	}
	info.ColdkeySs58 = payee.ColdkeySs58
	info.ColdkeyHex = ""
	if pubkey, err := ss58.DecodeWithPrefix(payee.ColdkeySs58, ss58.BittensorPrefix); err == nil {
		info.ColdkeyHex = fmt.Sprintf("0x%x", pubkey)
	}
	info.ColdkeySource = payee.Kind
	info.ColdkeyNote = payee.Describe()
}

// snPayeeState says where the current epoch sits in the consent's window.
func snPayeeState(payee *SnPayee) string {
	if !payee.EpochKnown || payee.FromEpoch <= 0 {
		return ""
	}
	switch {
	case int64(payee.Epoch) < payee.FromEpoch:
		return fmt.Sprintf("starts in %d epoch(s)", payee.FromEpoch-int64(payee.Epoch))
	case payee.ThroughEpoch > 0 && int64(payee.Epoch) > payee.ThroughEpoch:
		return "ended"
	default:
		return "in effect now"
	}
}

func renderSnStatusDashboard(s *SnStatusInfo) {
	fmt.Println("\x1b[1m════════════════════════════════════════════════════════════════════════════════\x1b[0m")
	fmt.Println("  \x1b[1;36mURNetwork Subnet 25 — Node & Miner Status\x1b[0m")
	fmt.Println("\x1b[1m════════════════════════════════════════════════════════════════════════════════\x1b[0m")

	unit := s.ProviderUnit
	if unit == "" {
		unit = "urnetwork"
	}
	fmt.Printf("  \x1b[1mProvider:\x1b[0m         %s (State: %s)\n", unit, s.StateDir)

	netDisplay := s.NetworkName
	if netDisplay == "" || netDisplay == "-" {
		netDisplay = "default"
	}
	if s.NetworkID != "" {
		netDisplay = fmt.Sprintf("%s (%s)", netDisplay, s.NetworkID)
	}
	fmt.Printf("  \x1b[1mNetwork:\x1b[0m          %s\n", netDisplay)

	// Global Rank & Eligibility
	if s.LeaderboardRank > 0 {
		eligibilityColor := "\x1b[32m" // green
		if !s.Top200Eligible {
			eligibilityColor = "\x1b[33m" // yellow
		}
		pubBadge := ""
		if s.LeaderboardPublic {
			pubBadge = " [Public]"
		}
		fmt.Printf("  \x1b[1mGlobal Rank:\x1b[0m      %s#%d%s\x1b[0m — %s%s\n",
			eligibilityColor, s.LeaderboardRank, pubBadge, s.TierDescription, "\x1b[0m")
	} else {
		fmt.Printf("  \x1b[1mGlobal Rank:\x1b[0m      \x1b[90mUnranked or pending initial telemetry\x1b[0m\n")
	}

	// Bandwidth
	if s.NetMibCount > 0 {
		fmt.Printf("  \x1b[1mNet Bandwidth:\x1b[0m    \x1b[1;32m%.2f MiB\x1b[0m (%.2f GiB) provided\n",
			s.NetMibCount, s.NetMibCount/1024.0)
	} else {
		fmt.Printf("  \x1b[1mNet Bandwidth:\x1b[0m    0.00 MiB\n")
	}

	// Coldkey. The value is already resolved by FetchSnStatus: the wallet
	// consent pays, so it outranks the local file and the previous claim.
	if s.ColdkeySs58 != "" {
		fmt.Printf("  \x1b[1mColdkey (SS58):\x1b[0m   \x1b[33m%s\x1b[0m\n", s.ColdkeySs58)
		if s.ColdkeyHex != "" {
			fmt.Printf("  \x1b[1mColdkey (Hex):\x1b[0m    \x1b[90m%s\x1b[0m\n", s.ColdkeyHex)
		}
		if s.ColdkeyNote != "" {
			fmt.Printf("  \x1b[1mColdkey source:\x1b[0m   \x1b[90m%s\x1b[0m\n", s.ColdkeyNote)
		}
	} else if s.ColdkeyHex != "" {
		fmt.Printf("  \x1b[1mColdkey (Hex):\x1b[0m    \x1b[33m%s\x1b[0m\n", s.ColdkeyHex)
		if s.ColdkeyNote != "" {
			fmt.Printf("  \x1b[1mColdkey source:\x1b[0m   \x1b[90m%s\x1b[0m\n", s.ColdkeyNote)
		}
	} else {
		fmt.Printf("  \x1b[1mColdkey:\x1b[0m          \x1b[90m(Not configured. Register with 'provider wallet sign <coldkey_ss58>')\x1b[0m\n")
	}

	// Wallet consent, apart from any legacy login-proof wallet
	switch {
	case s.WalletConsent != nil:
		wc := s.WalletConsent
		state := ""
		if wc.State != "" {
			state = ", " + wc.State
		}
		fmt.Printf("  \x1b[1mWallet consent:\x1b[0m    \x1b[32m%s\x1b[0m (epochs %d through %d%s)\n", wc.ColdkeySs58, wc.FromEpoch, wc.ThroughEpoch, state)
		if len(s.WalletLoginProofColdkeys) > 0 {
			fmt.Printf("  \x1b[90m                    login-proof wallet(s) %s are not a consent; settlement does not pay them\x1b[0m\n", strings.Join(s.WalletLoginProofColdkeys, ", "))
		}
	case len(s.WalletLoginProofColdkeys) > 0:
		fmt.Printf("  \x1b[1mWallet consent:\x1b[0m    \x1b[33mno consent: only a login-proof wallet (%s); settlement does not pay it\x1b[0m\n", strings.Join(s.WalletLoginProofColdkeys, ", "))
		fmt.Printf("  \x1b[90m                   sign the consent with 'urnet-tools wallet sign'\x1b[0m\n")
	case s.WalletConsentUnavailable != "":
		fmt.Printf("  \x1b[1mWallet consent:\x1b[0m    \x1b[90munavailable (%s); check it with 'urnet-tools wallet status'\x1b[0m\n", s.WalletConsentUnavailable)
	default:
		fmt.Printf("  \x1b[1mWallet consent:\x1b[0m    \x1b[90mno consent stored; sign one with 'urnet-tools wallet sign'\x1b[0m\n")
	}

	// Subnet Epoch & Contract
	if s.CurrentEpoch > 0 {
		fmt.Printf("  \x1b[1mSubnet Epoch:\x1b[0m     #%d (Start: #%d, Finalize: #%d)\n",
			s.CurrentEpoch, s.StartBlock, s.FinalizeBlock)
	}
	if s.ContractAddress != "" {
		fmt.Printf("  \x1b[1mContract:\x1b[0m         %s (Chain ID: %d)\n", s.ContractAddress, s.ChainID)
	}
	if s.PayoutShareBps > 0 {
		sharePct := float64(s.PayoutShareBps) / 100.0
		fmt.Printf("  \x1b[1mPayout Share:\x1b[0m     \x1b[32m%.2f%%\x1b[0m (%d bps in Epoch #%d)\n",
			sharePct, s.PayoutShareBps, s.ClaimEpoch)
	}
	if s.Error != "" {
		fmt.Printf("  \x1b[33;1mWarning:\x1b[0m          \x1b[33m%s\x1b[0m\n", s.Error)
	}

	fmt.Println("\x1b[1m════════════════════════════════════════════════════════════════════════════════\x1b[0m")
}
