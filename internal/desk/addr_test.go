package desk

import (
	"strings"
	"testing"
)

// Real Neutaro mainnet accounts, read from the chain's own auth module. Using
// live addresses keeps the prefix and checksum checks honest.
const (
	realNeutaro1 = "neutaro1qqqar6vwm5wc64ehfzz7cskzwrhncvpqmcts95"
	realNeutaro2 = "neutaro1qqg9fmvq3slx0rxsgejxq563hrnez60lf5mdy4"
)

func TestDecodeBech32AcceptsRealAddresses(t *testing.T) {
	for _, addr := range []string{realNeutaro1, realNeutaro2} {
		hrp, err := DecodeBech32(addr, Bech32Prefix)
		if err != nil {
			t.Errorf("DecodeBech32(%q): %v", addr, err)
			continue
		}
		if hrp != Bech32Prefix {
			t.Errorf("DecodeBech32(%q) hrp = %q, want %q", addr, hrp, Bech32Prefix)
		}
	}
	// An all-upper-case rendering is legal bech32 and must decode identically.
	if _, err := DecodeBech32(strings.ToUpper(realNeutaro1), Bech32Prefix); err != nil {
		t.Errorf("upper-case address rejected: %v", err)
	}
}

func TestDecodeBech32ChecksumVectors(t *testing.T) {
	// Canonical BIP-173 vectors, which pin the checksum implementation itself
	// rather than anything Cosmos-specific.
	valid := map[string]string{
		"A12UEL5L": "a",
		"a12uel5l": "a",
		"abcdef1qpzry9x8gf2tvdw0s3jn54khce6mua7lmqqqxw": "abcdef",
		"?1ezyfcl": "?",
	}
	for addr, wantHRP := range valid {
		hrp, err := DecodeBech32(addr, "")
		if err != nil {
			t.Errorf("DecodeBech32(%q): %v", addr, err)
			continue
		}
		if hrp != wantHRP {
			t.Errorf("DecodeBech32(%q) hrp = %q, want %q", addr, hrp, wantHRP)
		}
	}
}

func TestDecodeBech32RejectsCorruption(t *testing.T) {
	// A single transposed character must fail the checksum — this is the whole
	// reason the desk validates rather than trusting a paste.
	corrupted := realNeutaro1[:len(realNeutaro1)-2] + "xz"
	if _, err := DecodeBech32(corrupted, Bech32Prefix); err == nil {
		t.Error("a corrupted address passed the checksum")
	}

	bad := []string{
		"",
		"neutaro1",
		"short",
		"NeUtArO1qqqar6vwm5wc64ehfzz7cskzwrhncvpqmcts95", // mixed case
		"neutaro1qqqar6vwm5wc64ehfzz7cskzwrhncvpqmctsb1", // invalid data char
		strings.Repeat("a", 120),
	}
	for _, addr := range bad {
		if _, err := DecodeBech32(addr, ""); err == nil {
			t.Errorf("DecodeBech32(%q) accepted a malformed address", addr)
		}
	}
}

func TestDecodeBech32EnforcesPrefix(t *testing.T) {
	// A valid Cosmos address for the wrong chain is the mistake most likely to
	// lose someone's funds, so the prefix is checked explicitly.
	if _, err := DecodeBech32("abcdef1qpzry9x8gf2tvdw0s3jn54khce6mua7lmqqqxw", Bech32Prefix); err == nil {
		t.Error("an address with the wrong prefix was accepted")
	}
	if err := ValidateNeutaroAddress(realNeutaro1); err != nil {
		t.Errorf("ValidateNeutaroAddress rejected a real address: %v", err)
	}
}

func TestValidateSolanaAddress(t *testing.T) {
	// Well-known mainnet accounts: the SPL token program, the USDC mint, and
	// the system program (32 zero bytes, which exercises the leading-'1' path).
	good := []string{
		"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA",
		"EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
		"11111111111111111111111111111111",
	}
	for _, addr := range good {
		if err := ValidatePayoutAddress(NetSolana, addr); err != nil {
			t.Errorf("ValidatePayoutAddress(solana, %q): %v", addr, err)
		}
	}

	bad := []string{
		"",
		"0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045",   // an EVM address
		"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5D",   // one character short
		"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DAA", // one too long
		"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5D0",  // '0' is not base58
		"IIIIIIIIIIIIIIIIIIIIIIIIIIIIIIII",             // 'I' is not base58
	}
	for _, addr := range bad {
		if err := ValidatePayoutAddress(NetSolana, addr); err == nil {
			t.Errorf("ValidatePayoutAddress(solana, %q) accepted a bad address", addr)
		}
	}
}

func TestValidateEVMAddress(t *testing.T) {
	good := []string{
		"0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045",
		"0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48", // USDC on Ethereum
		"0x1111111111111111111111111111111111111111",
	}
	for _, net := range []string{NetEthereum, NetBase, NetArbitrum, NetPolygon} {
		for _, addr := range good {
			if err := ValidatePayoutAddress(net, addr); err != nil {
				t.Errorf("ValidatePayoutAddress(%s, %q): %v", net, addr, err)
			}
		}
	}

	bad := []string{
		"",
		"d8dA6BF26964aF9D7eEd9e03E53415D37aA96045",     // no 0x
		"0xd8dA6BF26964aF9D7eEd9e03E53415D37aA960",     // too short
		"0xd8dA6BF26964aF9D7eEd9e03E53415D37aA9604567", // too long
		"0xZZdA6BF26964aF9D7eEd9e03E53415D37aA96045",   // not hex
		"0x0000000000000000000000000000000000000000",   // the burn address
		realNeutaro1,
	}
	for _, addr := range bad {
		if err := ValidatePayoutAddress(NetEthereum, addr); err == nil {
			t.Errorf("ValidatePayoutAddress(ethereum, %q) accepted a bad address", addr)
		}
	}
}

func TestValidatePayoutAddressNetworks(t *testing.T) {
	if err := ValidatePayoutAddress("dogecoin", "whatever"); err == nil {
		t.Error("an unsupported network should be rejected")
	}
	// A Neutaro address is valid bech32 but the wrong chain for a Noble payout.
	if err := ValidatePayoutAddress(NetNoble, realNeutaro1); err == nil {
		t.Error("a neutaro address was accepted as a noble payout address")
	}
	for _, n := range PayoutNetworks {
		if !KnownNetwork(n.ID) {
			t.Errorf("KnownNetwork(%q) = false for a listed network", n.ID)
		}
	}
	if KnownNetwork("bitcoin") {
		t.Error("KnownNetwork accepted an unlisted network")
	}
}
