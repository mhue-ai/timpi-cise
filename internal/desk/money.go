// Package desk implements a small over-the-counter swap desk: a public website
// where a customer sends NTMPI (on the Neutaro chain) to a fixed deposit
// address, the site verifies that deposit on-chain, and the operator then pays
// out USDC by hand from their own wallet.
//
// The desk deliberately holds no keys and signs nothing. It watches the Neutaro
// chain read-only and keeps a ledger of orders; every USDC payout is performed
// by a human in their own wallet and recorded here afterwards. That means a
// compromise of this server cannot move funds.
package desk

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// Micro is the scaling factor for both of the assets this desk handles: NTMPI
// (base denom uneutaro, exponent 6) and USDC (6 decimals). All monetary values
// are carried as integer micro-units — never as floats — so no amount can be
// silently rounded on its way through the system.
const Micro = 1_000_000

// maxDecimalPlaces bounds the precision accepted from a human-entered decimal.
// Anything finer than a micro-unit is meaningless for these two assets, but a
// little headroom is allowed for rates, which are legitimately tiny (NTMPI
// trades in the fractions-of-a-cent range).
const maxDecimalPlaces = 18

// ErrAmountRange is returned when a parsed amount does not fit in the int64
// micro-unit representation.
var ErrAmountRange = errors.New("amount out of range")

// ParseDecimal converts a plain decimal string ("0", "12.5", "0.0000421") into
// an exact rational. Scientific notation, signs and whitespace-padded junk are
// rejected: this parses money typed by a person, and being liberal about the
// input format is how a rate of 4.21e-5 becomes a rate of 4.21.
func ParseDecimal(s string) (*big.Rat, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty amount")
	}
	// Reject anything that is not [digits][.digits]. big.Rat's own parser
	// accepts "1/3" and "1e9"; neither belongs in a price field.
	intPart, fracPart, hasDot := strings.Cut(s, ".")
	if intPart == "" && !hasDot {
		return nil, fmt.Errorf("not a decimal number: %q", s)
	}
	if intPart == "" {
		intPart = "0"
	}
	if hasDot && fracPart == "" {
		return nil, fmt.Errorf("not a decimal number: %q", s)
	}
	if len(fracPart) > maxDecimalPlaces {
		return nil, fmt.Errorf("more than %d decimal places: %q", maxDecimalPlaces, s)
	}
	for _, part := range []string{intPart, fracPart} {
		for _, r := range part {
			if r < '0' || r > '9' {
				return nil, fmt.Errorf("not a decimal number: %q", s)
			}
		}
	}
	if len(intPart) > 30 {
		return nil, ErrAmountRange
	}

	r, ok := new(big.Rat).SetString(intPart + "." + fracPart)
	if !ok {
		return nil, fmt.Errorf("not a decimal number: %q", s)
	}
	return r, nil
}

// ParseMicro converts a human decimal string into integer micro-units, refusing
// any input that would lose precision. "1.5" becomes 1_500_000; "0.0000001"
// (a tenth of a micro-unit) is an error rather than a silent zero, because
// quietly truncating a customer's amount is exactly the kind of rounding that
// turns into a support ticket.
func ParseMicro(s string) (int64, error) {
	r, err := ParseDecimal(s)
	if err != nil {
		return 0, err
	}
	scaled := new(big.Rat).Mul(r, new(big.Rat).SetInt64(Micro))
	if !scaled.IsInt() {
		return 0, fmt.Errorf("more precision than 6 decimal places: %q", s)
	}
	n := scaled.Num()
	if !n.IsInt64() {
		return 0, ErrAmountRange
	}
	return n.Int64(), nil
}

// FormatMicro renders integer micro-units as a decimal string with up to six
// places and no trailing zero noise: 1_500_000 -> "1.5", 1_000_000 -> "1".
func FormatMicro(v int64) string {
	neg := v < 0
	if neg {
		v = -v
	}
	whole := v / Micro
	frac := v % Micro
	out := fmt.Sprintf("%d", whole)
	if frac != 0 {
		out += "." + strings.TrimRight(fmt.Sprintf("%06d", frac), "0")
	}
	if neg {
		out = "-" + out
	}
	return out
}

// FormatMicroFixed renders integer micro-units with exactly `places` decimal
// places, for contexts where a stable column width matters more than brevity
// (the payout amount an operator copies into their wallet, for example).
func FormatMicroFixed(v int64, places int) string {
	if places < 0 {
		places = 0
	}
	if places > 6 {
		places = 6
	}
	neg := v < 0
	if neg {
		v = -v
	}
	whole := v / Micro
	frac := fmt.Sprintf("%06d", v%Micro)[:places]
	out := fmt.Sprintf("%d", whole)
	if places > 0 {
		out += "." + frac
	}
	if neg {
		out = "-" + out
	}
	return out
}

// Quote converts an amount of NTMPI into the USDC owed for it.
//
// Both assets carry six decimals, so micro-units cancel cleanly: micro-USDC =
// micro-NTMPI x rate. The spread is taken off the customer's side, which is the
// desk's margin for doing the trade.
//
// The result is rounded DOWN. Any sub-micro remainder stays with the desk
// rather than being conjured out of thin air on the payout side.
func Quote(ntmpiMicro int64, rate *big.Rat, spreadBPS int) (int64, error) {
	if ntmpiMicro < 0 {
		return 0, ErrAmountRange
	}
	if rate == nil || rate.Sign() <= 0 {
		return 0, errors.New("rate must be greater than zero")
	}
	if spreadBPS < 0 || spreadBPS >= 10_000 {
		return 0, fmt.Errorf("spread of %d bps is out of range (0..9999)", spreadBPS)
	}

	// out = ntmpiMicro * rate * (10000 - spread) / 10000, in exact arithmetic
	// throughout so the multiplication cannot overflow before the divide.
	out := new(big.Rat).Mul(new(big.Rat).SetInt64(ntmpiMicro), rate)
	out.Mul(out, big.NewRat(int64(10_000-spreadBPS), 10_000))

	// Floor the rational: Quo truncates towards zero, which is the same as floor
	// for the non-negative values this function accepts.
	floored := new(big.Int).Quo(out.Num(), out.Denom())
	if !floored.IsInt64() {
		return 0, ErrAmountRange
	}
	return floored.Int64(), nil
}
