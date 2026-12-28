package fleetdevice

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"unicode"

	"github.com/urfoundation/sn/ss58"
	"golang.org/x/crypto/argon2"
)

const (
	// SaltedColdkeyAlgoArgon2id identifies the salted Argon2id hash stored on disk
	// for both the optional payout wallet check and each device's pinned coldkey.
	SaltedColdkeyAlgoArgon2id = "argon2id-v1"

	saltedColdkeyDomainPrefix = "urnetwork-fleet-coldkey-v1:"
	saltedColdkeySaltLen      = 16
	saltedColdkeyHashLen      = 32

	// Deliberately slow, memory-hard parameters bounded for low-memory hosts.
	// A package-level mutex serializes derivations so concurrent slots never
	// allocate more than one 16 MiB Argon2id work buffer at a time.
	saltedColdkeyArgon2Time    uint32 = 3
	saltedColdkeyArgon2Memory  uint32 = 16 * 1024 // 16 MiB in KiB
	saltedColdkeyArgon2Threads uint8  = 1

	saltedColdkeySs58Prefix = 42
)

var (
	saltedColdkeyDeriveMu sync.Mutex
	hex32CandidateRe      = regexp.MustCompile(`0[xX][0-9a-fA-F]{64,}`)
)

// SaltedColdkeyHash stores a salted Argon2id hash of a 32-byte coldkey public key.
// The plain address is never written to disk or logged.
type SaltedColdkeyHash struct {
	Algo    string `json:"algo"`
	Time    uint32 `json:"time"`
	Memory  uint32 `json:"memory_kib"`
	Threads uint8  `json:"threads"`
	Salt    string `json:"salt_hex"`
	Hash    string `json:"hash_hex"`
}

// ParseColdkeyAddress parses a Bittensor SS58 (prefix 42) address or a 32-byte
// 0x-prefixed hex public key. Error messages never echo the input.
func ParseColdkeyAddress(input string) ([32]byte, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return [32]byte{}, errors.New("payout wallet address is empty")
	}
	var out [32]byte
	if strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X") {
		decoded, err := hex.DecodeString(trimmed[2:])
		if err != nil || len(decoded) != len(out) {
			return [32]byte{}, errors.New("invalid payout wallet address: expected a Bittensor SS58 address or 32-byte 0x hex key")
		}
		copy(out[:], decoded)
	} else {
		decoded, err := ss58.DecodeWithPrefix(trimmed, saltedColdkeySs58Prefix)
		if err != nil {
			return [32]byte{}, errors.New("invalid payout wallet address: expected a Bittensor SS58 address or 32-byte 0x hex key")
		}
		out = decoded
	}
	if out == ([32]byte{}) {
		return [32]byte{}, errors.New("payout wallet address cannot be the zero key")
	}
	return out, nil
}

// HashColdkey hashes a 32-byte coldkey with a fresh random 16-byte salt using Argon2id.
func HashColdkey(coldkey [32]byte) (*SaltedColdkeyHash, error) {
	if coldkey == ([32]byte{}) {
		return nil, errors.New("payout wallet address cannot be the zero key")
	}
	salt := make([]byte, saltedColdkeySaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("generate salt: %w", err)
	}
	derived := deriveColdkeyArgon2id(coldkey, salt, saltedColdkeyArgon2Time, saltedColdkeyArgon2Memory, saltedColdkeyArgon2Threads)
	return &SaltedColdkeyHash{
		Algo:    SaltedColdkeyAlgoArgon2id,
		Time:    saltedColdkeyArgon2Time,
		Memory:  saltedColdkeyArgon2Memory,
		Threads: saltedColdkeyArgon2Threads,
		Salt:    hex.EncodeToString(salt),
		Hash:    hex.EncodeToString(derived),
	}, nil
}

// Validate checks that the hash structure and parameters are well-formed.
func (self *SaltedColdkeyHash) Validate() error {
	if self == nil {
		return errors.New("coldkey hash is missing")
	}
	if self.Algo != SaltedColdkeyAlgoArgon2id {
		return errors.New("unsupported coldkey hash algorithm")
	}
	if self.Time == 0 || self.Time > 16 {
		return errors.New("invalid coldkey hash time parameter")
	}
	if self.Memory < 1024 || self.Memory > 262144 {
		return errors.New("invalid coldkey hash memory parameter")
	}
	if self.Threads == 0 || self.Threads > 4 {
		return errors.New("invalid coldkey hash threads parameter")
	}
	salt, err := hex.DecodeString(self.Salt)
	if err != nil || len(salt) != saltedColdkeySaltLen {
		return errors.New("invalid coldkey hash salt")
	}
	hash, err := hex.DecodeString(self.Hash)
	if err != nil || len(hash) != saltedColdkeyHashLen {
		return errors.New("invalid coldkey hash digest")
	}
	return nil
}

// Match reports whether coldkey matches this salted hash using constant-time comparison.
func (self *SaltedColdkeyHash) Match(coldkey [32]byte) bool {
	if self == nil || coldkey == ([32]byte{}) {
		return false
	}
	if err := self.Validate(); err != nil {
		return false
	}
	salt, err := hex.DecodeString(self.Salt)
	if err != nil {
		return false
	}
	expected, err := hex.DecodeString(self.Hash)
	if err != nil {
		return false
	}
	derived := deriveColdkeyArgon2id(coldkey, salt, self.Time, self.Memory, self.Threads)
	return subtle.ConstantTimeCompare(derived, expected) == 1
}

func deriveColdkeyArgon2id(coldkey [32]byte, salt []byte, timeCost uint32, memoryKiB uint32, threads uint8) []byte {
	input := make([]byte, len(saltedColdkeyDomainPrefix)+len(coldkey))
	copy(input, saltedColdkeyDomainPrefix)
	copy(input[len(saltedColdkeyDomainPrefix):], coldkey[:])
	saltedColdkeyDeriveMu.Lock()
	defer saltedColdkeyDeriveMu.Unlock()
	return argon2.IDKey(input, salt, timeCost, memoryKiB, threads, saltedColdkeyHashLen)
}

// RedactColdkeyText strips control characters, caps length at 240 runes, and
// redacts any valid Bittensor SS58 address (prefix 42) or 32-byte 0x hex key
// from text returned by a remote server or written to logs.
func RedactColdkeyText(text string) string {
	return redactWalletText(text, 240, true)
}

// RedactWalletLogText strips control characters, caps length at 1000 runes, and
// redacts any valid Bittensor SS58 address (prefix 42). When keepPublicHex is
// false it also redacts 32-byte 0x hex values. Keep keepPublicHex true only for
// locally formatted messages whose hex values are known public hotkeys.
func RedactWalletLogText(text string, keepPublicHex bool) string {
	return redactWalletText(text, 1000, !keepPublicHex)
}

func redactSs58Candidates(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); {
		if text[i] == '5' {
			matched := 0
			for _, length := range []int{48, 47} {
				if i+length > len(text) {
					continue
				}
				candidate := text[i : i+length]
				if _, err := ss58.DecodeWithPrefix(candidate, saltedColdkeySs58Prefix); err == nil {
					matched = length
					break
				}
			}
			if 0 < matched {
				out.WriteString("[redacted-wallet]")
				i += matched
				continue
			}
		}
		out.WriteByte(text[i])
		i++
	}
	return out.String()
}

func redactWalletText(text string, maxRunes int, redactHex32 bool) string {
	cleaned := strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, text)
	cleaned = redactSs58Candidates(cleaned)
	if redactHex32 {
		cleaned = hex32CandidateRe.ReplaceAllString(cleaned, "[redacted-hex]")
	}
	cleaned = strings.TrimSpace(cleaned)
	if maxRunes > 0 {
		if runes := []rune(cleaned); len(runes) > maxRunes {
			cleaned = string(runes[:maxRunes]) + "..."
		}
	}
	return cleaned
}
