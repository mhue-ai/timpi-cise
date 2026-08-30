package desk

import (
	"errors"
	"fmt"
	"strings"
)

// Payout networks the desk can send USDC on. The customer picks one and gives
// an address for it; the operator sends from their own wallet on that network.
const (
	NetEthereum = "ethereum"
	NetBase     = "base"
	NetArbitrum = "arbitrum"
	NetPolygon  = "polygon"
	NetSolana   = "solana"
	NetNoble    = "noble"
)

// PayoutNetwork describes one supported USDC destination.
type PayoutNetwork struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Note is shown next to the choice in the UI — mostly to stop people
	// pasting an exchange deposit address for the wrong chain.
	Note string `json:"note"`
}

// PayoutNetworks is the ordered list offered in the UI.
var PayoutNetworks = []PayoutNetwork{
	{ID: NetEthereum, Label: "Ethereum", Note: "Native USDC on Ethereum mainnet"},
	{ID: NetBase, Label: "Base", Note: "Native USDC on Base"},
	{ID: NetArbitrum, Label: "Arbitrum One", Note: "Native USDC (not USDC.e)"},
	{ID: NetPolygon, Label: "Polygon PoS", Note: "Native USDC (not USDC.e)"},
	{ID: NetSolana, Label: "Solana", Note: "USDC SPL token"},
	{ID: NetNoble, Label: "Noble", Note: "Native USDC in Cosmos — noble1… address"},
}

// KnownNetwork reports whether id is one of the supported payout networks.
func KnownNetwork(id string) bool {
	for _, n := range PayoutNetworks {
		if n.ID == id {
			return true
		}
	}
	return false
}

// ValidatePayoutAddress checks that addr is well-formed for the given network.
//
// This is a format check, not proof that the address is the customer's or that
// it can receive USDC — no offline check can establish either. It exists to
// catch the everyday mistakes (a truncated paste, a Bitcoin address, a Cosmos
// address in the Ethereum box) before they reach the payout step, where the
// operator confirms the address again against their own wallet.
func ValidatePayoutAddress(network, addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return errors.New("payout address is required")
	}
	switch network {
	case NetEthereum, NetBase, NetArbitrum, NetPolygon:
		return validateEVMAddress(addr)
	case NetSolana:
		return validateSolanaAddress(addr)
	case NetNoble:
		_, err := DecodeBech32(addr, "noble")
		return err
	default:
		return fmt.Errorf("unsupported network %q", network)
	}
}

// validateEVMAddress accepts the 0x-prefixed 20-byte hex form.
//
// EIP-55 mixed-case checksums are NOT verified: that needs Keccak-256, which
// the standard library does not provide, and pulling in a hashing dependency to
// re-check something every wallet already checks at send time is a poor trade.
// The operator's wallet rejects a bad checksum when they paste it.
func validateEVMAddress(addr string) error {
	if !strings.HasPrefix(addr, "0x") && !strings.HasPrefix(addr, "0X") {
		return errors.New("an EVM address must start with 0x")
	}
	body := addr[2:]
	if len(body) != 40 {
		return fmt.Errorf("an EVM address must be 40 hex characters after 0x, got %d", len(body))
	}
	for _, r := range body {
		isHex := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
		if !isHex {
			return errors.New("an EVM address must be hexadecimal")
		}
	}
	if strings.Trim(body, "0") == "" {
		return errors.New("refusing the zero address")
	}
	return nil
}

// b58Alphabet is the Bitcoin/Solana base58 alphabet (no 0, O, I or l).
const b58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// validateSolanaAddress checks that addr decodes as a 32-byte base58 value,
// which is what a Solana account address is.
func validateSolanaAddress(addr string) error {
	if len(addr) < 32 || len(addr) > 44 {
		return errors.New("a Solana address is 32-44 base58 characters")
	}
	// Decode base58 into a big-endian byte count. Only the resulting length
	// matters here, so a simple accumulate-and-carry over bytes is enough and
	// avoids a big.Int allocation per character.
	decoded := []byte{0}
	for _, r := range addr {
		idx := strings.IndexRune(b58Alphabet, r)
		if idx < 0 {
			return fmt.Errorf("%q is not a base58 character", string(r))
		}
		carry := idx
		for i := len(decoded) - 1; i >= 0; i-- {
			carry += int(decoded[i]) * 58
			decoded[i] = byte(carry % 256)
			carry /= 256
		}
		for carry > 0 {
			decoded = append([]byte{byte(carry % 256)}, decoded...)
			carry /= 256
		}
	}
	// Leading '1's in base58 are leading zero bytes.
	zeros := 0
	for _, r := range addr {
		if r != '1' {
			break
		}
		zeros++
	}
	// Strip the padding zero the accumulator started with, then re-add the
	// explicit leading zeros the encoding carried.
	for len(decoded) > 1 && decoded[0] == 0 {
		decoded = decoded[1:]
	}
	if len(decoded) == 1 && decoded[0] == 0 {
		decoded = nil
	}
	if len(decoded)+zeros != 32 {
		return fmt.Errorf("a Solana address decodes to 32 bytes, got %d", len(decoded)+zeros)
	}
	return nil
}

// bech32Charset is the BIP-173 data character set.
const bech32Charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// DecodeBech32 verifies a bech32 string and returns its human-readable part.
// If wantHRP is non-empty the prefix must match it exactly, which is how a
// neutaro1… address is told apart from the osmo1… or cosmos1… address that
// people paste by accident — they share an encoding, so only the prefix and
// checksum distinguish them.
//
// Only the original bech32 checksum constant is accepted (bech32m, used for
// Segwit v1+, is not relevant to Cosmos addresses).
func DecodeBech32(addr string, wantHRP string) (string, error) {
	if len(addr) < 8 || len(addr) > 90 {
		return "", fmt.Errorf("address length %d is outside the bech32 range of 8..90", len(addr))
	}
	// Mixed case is invalid per BIP-173; a uniformly upper-case address is
	// legal, so normalise before checking anything else.
	lower, upper := strings.ToLower(addr), strings.ToUpper(addr)
	if addr != lower && addr != upper {
		return "", errors.New("a bech32 address must not mix upper and lower case")
	}
	addr = lower

	sep := strings.LastIndex(addr, "1")
	if sep < 1 || sep+7 > len(addr) {
		return "", errors.New("malformed bech32 address: bad separator position")
	}
	hrp, data := addr[:sep], addr[sep+1:]
	for _, r := range hrp {
		if r < 33 || r > 126 {
			return "", errors.New("malformed bech32 address: bad prefix character")
		}
	}

	values := make([]byte, 0, len(data))
	for _, r := range data {
		idx := strings.IndexRune(bech32Charset, r)
		if idx < 0 {
			return "", fmt.Errorf("%q is not a valid bech32 character", string(r))
		}
		values = append(values, byte(idx))
	}
	if bech32Polymod(append(bech32HRPExpand(hrp), values...)) != 1 {
		return "", errors.New("bech32 checksum failed — the address is mistyped or truncated")
	}
	if wantHRP != "" && hrp != wantHRP {
		return "", fmt.Errorf("expected a %s… address, got a %s… one", wantHRP+"1", hrp+"1")
	}
	return hrp, nil
}

// bech32HRPExpand expands the human-readable part as the checksum requires.
func bech32HRPExpand(hrp string) []byte {
	out := make([]byte, 0, len(hrp)*2+1)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]>>5)
	}
	out = append(out, 0)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]&31)
	}
	return out
}

// bech32Polymod is the BIP-173 checksum function.
func bech32Polymod(values []byte) uint32 {
	gen := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	chk := uint32(1)
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ uint32(v)
		for i := 0; i < 5; i++ {
			if (top>>uint(i))&1 == 1 {
				chk ^= gen[i]
			}
		}
	}
	return chk
}

// ValidateNeutaroAddress checks a neutaro1… address.
func ValidateNeutaroAddress(addr string) error {
	_, err := DecodeBech32(strings.TrimSpace(addr), Bech32Prefix)
	return err
}
