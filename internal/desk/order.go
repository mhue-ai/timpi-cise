package desk

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// Order states. An order only ever moves forward, and only two states are
// terminal: Paid and Cancelled.
const (
	// StateAwaitingDeposit — quote issued, nothing has arrived yet.
	StateAwaitingDeposit = "awaiting_deposit"
	// StateConfirmed — a deposit was verified on-chain and matches the order.
	// The desk owes the customer USDC; the operator now pays by hand.
	StateConfirmed = "confirmed"
	// StateReview — a deposit was found but something does not line up (wrong
	// amount, late arrival, unexpected token). A human decides what happens.
	StateReview = "review"
	// StatePaid — the operator has sent the USDC and recorded the reference.
	StatePaid = "paid"
	// StateExpired — the quote lapsed with no deposit. Harmless: nothing was
	// ever sent. A late deposit against an expired order lands in review.
	StateExpired = "expired"
	// StateCancelled — closed by the operator without payment.
	StateCancelled = "cancelled"
)

// codeAlphabet omits the characters people confuse when copying by hand
// (0/O, 1/I/L) and the vowels that would let a code spell something.
const codeAlphabet = "23456789ACDEFGHJKMNPQRTVWXYZ"

// codeBody is the number of random characters in an order code. 28^7 is about
// 1.4e10 possibilities, which keeps codes both unguessable enough to act as a
// bearer token for the status page and short enough to type into a memo field.
const codeBody = 7

// Order is one customer trade: NTMPI in, USDC out.
type Order struct {
	// Code identifies the order publicly and doubles as the deposit memo and
	// the secret for the status page URL.
	Code string `json:"code"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// QuoteExpiresAt is when the locked rate stops being honoured. A deposit
	// after this point is not lost — it goes to review and the operator
	// re-quotes or refunds.
	QuoteExpiresAt time.Time `json:"quote_expires_at"`

	State string `json:"state"`

	// QuotedNTMPIMicro is what the customer said they would send.
	QuotedNTMPIMicro int64 `json:"quoted_ntmpi_micro"`
	// QuotedUSDCMicro is the payout for exactly that amount at the locked rate.
	QuotedUSDCMicro int64 `json:"quoted_usdc_micro"`
	// Rate is the locked USDC-per-NTMPI price as a decimal string, and
	// SpreadBPS the desk margin applied on top. Both are frozen at creation so
	// a later rate change cannot alter an outstanding quote.
	Rate      string `json:"rate"`
	SpreadBPS int    `json:"spread_bps"`

	// PayoutNetwork and PayoutAddress are where the USDC goes.
	PayoutNetwork string `json:"payout_network"`
	PayoutAddress string `json:"payout_address"`
	// RefundAddress is an optional neutaro1… address for returning funds.
	// When empty, the deposit's sender address is used instead.
	RefundAddress string `json:"refund_address,omitempty"`
	// Contact is an optional way to reach the customer. Free text.
	Contact string `json:"contact,omitempty"`

	// Deposit is the verified on-chain transaction, once one is attached.
	Deposit *Deposit `json:"deposit,omitempty"`
	// ReceivedNTMPIMicro is what actually arrived (may differ from quoted).
	ReceivedNTMPIMicro int64 `json:"received_ntmpi_micro,omitempty"`
	// PayableUSDCMicro is what the desk owes, computed from the amount that
	// actually arrived at the locked rate.
	PayableUSDCMicro int64 `json:"payable_usdc_micro,omitempty"`

	// ReviewReason explains why the order needs a human.
	ReviewReason string `json:"review_reason,omitempty"`
	// Notes are operator annotations, newest last.
	Notes []Note `json:"notes,omitempty"`

	// PaidAt and PayoutRef record the manual USDC payment.
	PaidAt    *time.Time `json:"paid_at,omitempty"`
	PayoutRef string     `json:"payout_ref,omitempty"`
}

// Note is a timestamped operator comment on an order.
type Note struct {
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

// NewCode returns a fresh order code such as "NT-7K3DQF9".
func NewCode() (string, error) {
	b := make([]byte, codeBody)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("could not generate an order code: %w", err)
	}
	var sb strings.Builder
	sb.WriteString("NT-")
	for _, v := range b {
		// The alphabet length (28) does not divide 256 evenly, so this mapping
		// is very slightly biased. For a code whose only job is to be unique
		// and hard to guess in a small ledger, that bias is immaterial.
		sb.WriteByte(codeAlphabet[int(v)%len(codeAlphabet)])
	}
	return sb.String(), nil
}

// NormaliseCode upper-cases a code and tolerates the ways people retype one:
// lower case, missing prefix, or spaces instead of the hyphen.
func NormaliseCode(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	s = strings.NewReplacer(" ", "", "_", "-", "—", "-", "–", "-").Replace(s)
	if !strings.HasPrefix(s, "NT-") && len(s) == codeBody {
		s = "NT-" + s
	}
	return s
}

// Active reports whether the order is still open business.
func (o *Order) Active() bool {
	return o.State == StateAwaitingDeposit || o.State == StateConfirmed || o.State == StateReview
}

// Terminal reports whether the order is finished and needs nothing further.
func (o *Order) Terminal() bool {
	return o.State == StatePaid || o.State == StateCancelled
}

// AwaitingPayout reports whether the operator owes this customer USDC.
func (o *Order) AwaitingPayout() bool { return o.State == StateConfirmed }

// Limits bound what the desk will take on in a single order. They exist to keep
// a fat-fingered or hostile order from creating an obligation the operator
// cannot cover.
type Limits struct {
	MinNTMPIMicro  int64
	MaxNTMPIMicro  int64
	MaxPayoutMicro int64
}

// Settle applies a verified deposit to the order and decides its next state.
//
// The amount that actually arrived — not the amount the customer promised —
// determines the payout, priced at the rate locked when the order was created.
// Anything the desk cannot settle on those terms goes to review rather than
// being auto-confirmed or silently dropped: an order that needs a human is a
// much better outcome than one that pays the wrong number.
func (o *Order) Settle(dep *Deposit, lim Limits, now time.Time) error {
	if dep == nil {
		return fmt.Errorf("no deposit to settle")
	}
	rate, err := ParseDecimal(o.Rate)
	if err != nil {
		return fmt.Errorf("order %s has an unreadable locked rate %q: %w", o.Code, o.Rate, err)
	}

	o.Deposit = dep
	o.ReceivedNTMPIMicro = dep.AmountMicro
	o.UpdatedAt = now

	payable, quoteErr := Quote(dep.AmountMicro, rate, o.SpreadBPS)
	if quoteErr == nil {
		o.PayableUSDCMicro = payable
	}

	// Reasons accumulate: the operator should see every problem at once, not
	// discover the next one after fixing the first.
	var reasons []string
	if !dep.Succeeded {
		reasons = append(reasons, fmt.Sprintf("the transaction failed on-chain with code %d, so no funds moved", dep.Code))
	}
	if dep.AmountMicro <= 0 {
		reasons = append(reasons, "the transaction sent no "+Symbol+" to the deposit address")
	}
	if got := NormaliseCode(dep.Memo); got != o.Code {
		if dep.Memo == "" {
			reasons = append(reasons, "the deposit carried no memo, so it could not be matched automatically")
		} else {
			reasons = append(reasons, fmt.Sprintf("the deposit memo %q does not match the order code", dep.Memo))
		}
	}
	if len(dep.ForeignDenoms) > 0 {
		reasons = append(reasons, "the transaction also sent other tokens ("+strings.Join(dep.ForeignDenoms, ", ")+"), which this desk does not buy")
	}
	if !dep.Time.IsZero() && dep.Time.After(o.QuoteExpiresAt) {
		reasons = append(reasons, "the deposit arrived after the quote expired, so the locked rate no longer applies")
	}
	if dep.AmountMicro > 0 && dep.AmountMicro < lim.MinNTMPIMicro {
		reasons = append(reasons, fmt.Sprintf("the amount received is below the desk minimum of %s %s", FormatMicro(lim.MinNTMPIMicro), Symbol))
	}
	if lim.MaxNTMPIMicro > 0 && dep.AmountMicro > lim.MaxNTMPIMicro {
		reasons = append(reasons, fmt.Sprintf("the amount received is above the desk maximum of %s %s", FormatMicro(lim.MaxNTMPIMicro), Symbol))
	}
	if quoteErr != nil {
		reasons = append(reasons, "the payout could not be priced: "+quoteErr.Error())
	} else if lim.MaxPayoutMicro > 0 && payable > lim.MaxPayoutMicro {
		reasons = append(reasons, fmt.Sprintf("the payout of %s USDC is above the per-order ceiling of %s USDC", FormatMicro(payable), FormatMicro(lim.MaxPayoutMicro)))
	} else if payable <= 0 {
		reasons = append(reasons, "the amount received prices to zero USDC")
	}

	if len(reasons) > 0 {
		o.State = StateReview
		o.ReviewReason = strings.Join(reasons, "; ")
		return nil
	}

	o.State = StateConfirmed
	o.ReviewReason = ""
	if dep.AmountMicro != o.QuotedNTMPIMicro {
		o.addNote(now, fmt.Sprintf("Deposit differed from the quoted amount (quoted %s, received %s %s); the payout was repriced at the locked rate.",
			FormatMicro(o.QuotedNTMPIMicro), FormatMicro(dep.AmountMicro), Symbol))
	}
	return nil
}

// MarkPaid records a completed manual USDC payment.
func (o *Order) MarkPaid(ref string, now time.Time) error {
	if o.State != StateConfirmed && o.State != StateReview {
		return fmt.Errorf("order %s is %s and cannot be marked paid", o.Code, o.State)
	}
	if o.PayableUSDCMicro <= 0 {
		return fmt.Errorf("order %s has no payable amount", o.Code)
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return fmt.Errorf("a payout reference (the USDC transaction hash) is required")
	}
	o.State = StatePaid
	o.PayoutRef = ref
	o.PaidAt = &now
	o.UpdatedAt = now
	return nil
}

// Cancel closes an order without payment.
func (o *Order) Cancel(reason string, now time.Time) error {
	if o.Terminal() {
		return fmt.Errorf("order %s is already %s", o.Code, o.State)
	}
	o.State = StateCancelled
	o.UpdatedAt = now
	if reason = strings.TrimSpace(reason); reason != "" {
		o.addNote(now, "Cancelled: "+reason)
	}
	return nil
}

// addNote appends an operator/system annotation.
func (o *Order) addNote(at time.Time, text string) {
	o.Notes = append(o.Notes, Note{At: at, Text: text})
}

// AddNote appends an operator annotation and stamps the order.
func (o *Order) AddNote(text string, now time.Time) {
	if text = strings.TrimSpace(text); text == "" {
		return
	}
	o.addNote(now, text)
	o.UpdatedAt = now
}

// ExpireIfLapsed moves an untouched quote to expired once its deadline passes.
// It reports whether anything changed.
func (o *Order) ExpireIfLapsed(now time.Time) bool {
	if o.State == StateAwaitingDeposit && now.After(o.QuoteExpiresAt) {
		o.State = StateExpired
		o.UpdatedAt = now
		return true
	}
	return false
}

// RefundTarget is the address funds would be returned to, preferring the
// address the customer nominated and falling back to the deposit's sender.
func (o *Order) RefundTarget() string {
	if o.RefundAddress != "" {
		return o.RefundAddress
	}
	if o.Deposit != nil {
		return o.Deposit.Sender
	}
	return ""
}

// rateRat parses the locked rate, for callers that need it as a number.
func (o *Order) rateRat() (*big.Rat, error) { return ParseDecimal(o.Rate) }
