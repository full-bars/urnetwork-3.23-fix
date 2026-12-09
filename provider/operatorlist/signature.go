package operatorlist

// Signing the operator list.
//
// A signed list is the YAML every reader already parses, with two comment
// lines at its end. Readers from before signed lists skip them, so one file
// serves both:
//
//	# serial: 3
//	# signature: 0x…
//
// The signature is the price sheet's scheme: an EIP-191 personal signature by
// the subnet owner's pinned key over one line of plain text that names
// everything the list binds, so a person signing on a hardware wallet reads
// exactly what they approve:
//
//	UR operator list v1: chain 964, sn 25, serial 3, operator bringyour.com api https://api.bringyour.com connect wss://connect.bringyour.com
//
// The serial orders lists. A reader that holds a signed list refuses one with
// a lower serial, so an old list cannot be served again to move an operator
// back to endpoints it has left.

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	// The deployment the published list is for. The file does not name it;
	// the signed line does, so a signature over another deployment's list never
	// verifies here.
	MainnetChainID uint64 = 964
	MainnetNetuid  uint16 = 25

	messagePrefix          = "UR operator list v1: "
	serialCommentPrefix    = "# serial: "
	signatureCommentPrefix = "# signature: "
	// what marks either trailer line, malformed or not
	serialMarker    = "# serial:"
	signatureMarker = "# signature:"
)

var (
	serialText = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	// a signature exactly as cast prints it
	signatureText = regexp.MustCompile(`^0x[0-9a-fA-F]{130}$`)
)

// ErrUnsigned is a list with no signature trailer.
var ErrUnsigned = errors.New("the operator list is unsigned")

// MainnetSigner is the key that signs the published list: the price sheet's,
// the sole owner of the Safe that owns the coordinator. The address is the
// bytes that key pins; it is repeated here because this fork does not carry
// the price sheet package. A test asserts it, so it cannot drift.
func MainnetSigner() common.Address {
	return common.HexToAddress("0x16C372dbBb24cd8473345ab13971E40814C8658F")
}

// The trailer of a signed list.
type Signature struct {
	// From 1; a later list has a higher serial.
	Serial uint64
	// 65 bytes, with the recovery id as 0/1 or as 27/28, as a hardware wallet
	// returns it.
	Bytes []byte
}

// Message is the line the owner signs for this list at serial, for a
// deployment. Every operator is named, in list order, with both endpoints as
// the file writes them.
func (self List) Message(chainID uint64, netuid uint16, serial uint64) string {
	var line strings.Builder
	fmt.Fprintf(&line, "%schain %d, sn %d, serial %d", messagePrefix, chainID, netuid, serial)
	for _, operator := range self.Operators {
		fmt.Fprintf(&line, ", operator %s api %s connect %s", operator.Domain, operator.ApiUrl, operator.ConnectUrl)
	}
	return line.String()
}

// The same schema and operators in the same order.
func (self List) Equal(other List) bool {
	return self.Schema == other.Schema && slices.Equal(self.Operators, other.Operators)
}

// Verify checks that signature is signer's over this list's line for the
// deployment. A list edited after signing reads as another line, which the
// signature does not recover to signer.
func (self List) Verify(signature *Signature, chainID uint64, netuid uint16, signer common.Address) error {
	if signature == nil {
		return ErrUnsigned
	}
	if len(signature.Bytes) != crypto.SignatureLength {
		return fmt.Errorf("the operator list signature is %d bytes, not %d", len(signature.Bytes), crypto.SignatureLength)
	}
	raw := slices.Clone(signature.Bytes)
	if raw[crypto.RecoveryIDOffset] >= 27 {
		raw[crypto.RecoveryIDOffset] -= 27
	}
	public, err := crypto.SigToPub(accounts.TextHash([]byte(self.Message(chainID, netuid, signature.Serial))), raw)
	if err != nil {
		return fmt.Errorf("the operator list signature does not recover: %w", err)
	}
	if recovered := crypto.PubkeyToAddress(*public); recovered != signer {
		return fmt.Errorf("the operator list (serial %d) is not signed by %s: the signature recovers %s, so the list was changed after signing or signed by another key", signature.Serial, signer, recovered)
	}
	return nil
}

// ParseSigned is Parse and the signature trailer, nil for an unsigned list.
// It does not verify the signature: Verify does.
func ParseSigned(raw []byte) (List, *Signature, error) {
	list, err := Parse(raw)
	if err != nil {
		return List{}, nil, err
	}
	body, signature, err := splitTrailer(raw)
	if err != nil {
		return List{}, nil, err
	}
	if signature == nil {
		return list, nil, nil
	}
	// the trailer must be comments only: the list without it reads the same
	if bodyList, err := Parse(body); err != nil || !list.Equal(bodyList) {
		return List{}, nil, errors.New("the operator list signature trailer must be two comment lines at the end of the list")
	}
	return list, signature, nil
}

// WithSignature is raw with its trailer, if it has one, replaced by
// signature's. Every other byte stays as it is.
func WithSignature(raw []byte, signature Signature) ([]byte, error) {
	if len(signature.Bytes) != crypto.SignatureLength || signature.Serial == 0 {
		return nil, errors.New("a list signature is a serial from 1 and 65 bytes")
	}
	body, _, err := splitTrailer(raw)
	if err != nil {
		return nil, err
	}
	out := slices.Clip(slices.Clone(body))
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	return fmt.Appendf(out, "%s%d\n%s0x%s\n", serialCommentPrefix, signature.Serial, signatureCommentPrefix, hex.EncodeToString(signature.Bytes)), nil
}

// The list without its trailer and the trailer, or (raw, nil) for a list
// with none. A "# serial:" or "# signature:" line anywhere else, or one of the
// two alone, is refused, so a file is never half signed.
func splitTrailer(raw []byte) ([]byte, *Signature, error) {
	text := string(raw)
	lines := strings.Split(text, "\n")
	var marked []int
	for index, line := range lines {
		if strings.HasPrefix(line, serialMarker) || strings.HasPrefix(line, signatureMarker) {
			marked = append(marked, index)
		}
	}
	if len(marked) == 0 {
		return raw, nil, nil
	}
	// a file ending in a newline splits into a last empty line
	last := len(lines) - 1
	if !strings.HasSuffix(text, "\n") || len(marked) != 2 || marked[0] != last-2 || marked[1] != last-1 {
		return nil, nil, fmt.Errorf("a signed operator list ends with exactly two lines, %q then %q, and has no other such line", serialCommentPrefix+"N", signatureCommentPrefix+"0x…")
	}
	if bytes.IndexByte(raw, '\r') >= 0 {
		return nil, nil, errors.New("a signed operator list uses plain newlines")
	}
	serialLine, signatureLine := lines[last-2], lines[last-1]
	serialValue, ok := strings.CutPrefix(serialLine, serialCommentPrefix)
	if !ok || !serialText.MatchString(serialValue) {
		return nil, nil, fmt.Errorf("the operator list serial line %q must be %q and a whole number from 1", serialLine, serialCommentPrefix)
	}
	serial, err := strconv.ParseUint(serialValue, 10, 64)
	if err != nil {
		return nil, nil, fmt.Errorf("the operator list serial %q is out of range", serialValue)
	}
	signatureValue, ok := strings.CutPrefix(signatureLine, signatureCommentPrefix)
	if !ok || !signatureText.MatchString(signatureValue) {
		return nil, nil, fmt.Errorf("the operator list signature line must be %q and 0x with 65 bytes of hex", signatureCommentPrefix)
	}
	signature, err := hex.DecodeString(signatureValue[2:])
	if err != nil {
		return nil, nil, fmt.Errorf("the operator list signature: %w", err)
	}
	body := []byte(strings.Join(lines[:last-2], "\n") + "\n")
	return body, &Signature{Serial: serial, Bytes: signature}, nil
}
