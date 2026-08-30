package desk

import (
	"math/big"
	"testing"
)

func TestParseMicro(t *testing.T) {
	ok := []struct {
		in   string
		want int64
	}{
		{"0", 0},
		{"1", 1_000_000},
		{"1.5", 1_500_000},
		{"0.000001", 1},
		{"25000", 25_000_000_000},
		{" 12.34 ", 12_340_000},
		{".5", 500_000},
		{"0.123456", 123_456},
	}
	for _, tc := range ok {
		got, err := ParseMicro(tc.in)
		if err != nil {
			t.Errorf("ParseMicro(%q) returned %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseMicro(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}

	// Each of these would, if accepted, silently change the amount a customer
	// meant. They must be errors rather than best-effort interpretations.
	bad := []string{"", "abc", "1e6", "1/3", "-5", "1.2.3", "0.0000001", "1,000", "+1", "1 000"}
	for _, in := range bad {
		if got, err := ParseMicro(in); err == nil {
			t.Errorf("ParseMicro(%q) = %d, want an error", in, got)
		}
	}
}

func TestFormatMicro(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{1_000_000, "1"},
		{1_500_000, "1.5"},
		{1, "0.000001"},
		{25_000_000_000, "25000"},
		{-1_500_000, "-1.5"},
	}
	for _, tc := range cases {
		if got := FormatMicro(tc.in); got != tc.want {
			t.Errorf("FormatMicro(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFormatMicroFixed(t *testing.T) {
	cases := []struct {
		in     int64
		places int
		want   string
	}{
		{1_500_000, 2, "1.50"},
		{1_500_000, 0, "1"},
		{1_234_567, 6, "1.234567"},
		{1_239_999, 2, "1.23"}, // truncates, never rounds up
		{0, 2, "0.00"},
	}
	for _, tc := range cases {
		if got := FormatMicroFixed(tc.in, tc.places); got != tc.want {
			t.Errorf("FormatMicroFixed(%d, %d) = %q, want %q", tc.in, tc.places, got, tc.want)
		}
	}
}

func mustRate(t *testing.T, s string) *big.Rat {
	t.Helper()
	r, err := ParseDecimal(s)
	if err != nil {
		t.Fatalf("ParseDecimal(%q): %v", s, err)
	}
	return r
}

func TestQuote(t *testing.T) {
	cases := []struct {
		name   string
		ntmpi  string
		rate   string
		spread int
		want   string // formatted USDC
	}{
		// Both assets are 6-decimal, so micro-units cancel: 25000 NTMPI at
		// 0.00004 USDC is 1 USDC exactly.
		{"round number, no spread", "25000", "0.00004", 0, "1"},
		{"two percent desk fee", "25000", "0.00004", 200, "0.98"},
		{"tiny amount rounds down", "1", "0.00004", 0, "0.00004"},
		{"sub-micro payout floors to zero", "1", "0.0000000001", 0, "0"},
		{"large order", "1000000", "0.000042", 250, "40.95"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			micro, err := ParseMicro(tc.ntmpi)
			if err != nil {
				t.Fatalf("ParseMicro: %v", err)
			}
			got, err := Quote(micro, mustRate(t, tc.rate), tc.spread)
			if err != nil {
				t.Fatalf("Quote: %v", err)
			}
			if FormatMicro(got) != tc.want {
				t.Errorf("Quote(%s @ %s, %d bps) = %s USDC, want %s", tc.ntmpi, tc.rate, tc.spread, FormatMicro(got), tc.want)
			}
		})
	}
}

func TestQuoteAlwaysRoundsDown(t *testing.T) {
	// A payout must never round up: the desk can only pay what it computed, and
	// a half-micro rounded up on every order is a slow leak.
	rate := mustRate(t, "0.0000335")
	got, err := Quote(1_500_000, rate, 137) // deliberately awkward numbers
	if err != nil {
		t.Fatalf("Quote: %v", err)
	}
	exact := new(big.Rat).Mul(big.NewRat(1_500_000, 1), rate)
	exact.Mul(exact, big.NewRat(10_000-137, 10_000))
	floor := new(big.Int).Quo(exact.Num(), exact.Denom()).Int64()
	if got != floor {
		t.Errorf("Quote = %d, want the floor %d", got, floor)
	}
	if new(big.Rat).SetInt64(got).Cmp(exact) > 0 {
		t.Errorf("Quote paid out more than the exact value")
	}
}

func TestQuoteRejectsBadInput(t *testing.T) {
	rate := mustRate(t, "0.00004")
	if _, err := Quote(-1, rate, 0); err == nil {
		t.Error("a negative amount should be rejected")
	}
	if _, err := Quote(1, nil, 0); err == nil {
		t.Error("a nil rate should be rejected")
	}
	if _, err := Quote(1, mustRate(t, "0"), 0); err == nil {
		t.Error("a zero rate should be rejected")
	}
	for _, spread := range []int{-1, 10_000, 25_000} {
		if _, err := Quote(1_000_000, rate, spread); err == nil {
			t.Errorf("a spread of %d bps should be rejected", spread)
		}
	}
}

func TestQuoteHandlesHugeAmounts(t *testing.T) {
	// The whole NTMPI supply is about 4e14 micro-units. Pricing it must not
	// overflow on the way through, which is why the maths runs in big.Rat.
	const wholeSupplyMicro = 400_000_000 * Micro
	got, err := Quote(wholeSupplyMicro, mustRate(t, "0.000042"), 0)
	if err != nil {
		t.Fatalf("Quote on the full supply: %v", err)
	}
	if want := int64(16_800 * Micro); got != want {
		t.Errorf("Quote on the full supply = %d, want %d", got, want)
	}
}
