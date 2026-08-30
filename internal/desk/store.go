package desk

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrNotFound is returned when no order matches a code.
var ErrNotFound = errors.New("order not found")

// ErrDuplicateDeposit is returned when a transaction hash has already settled a
// different order. Without this check the same deposit could be presented
// against several orders and be paid out more than once.
var ErrDuplicateDeposit = errors.New("that transaction has already been used for another order")

// Store is the order ledger: an in-memory map persisted to a JSON file.
//
// A file is the right size of tool here. The desk settles by hand, so its write
// rate is a handful of orders a day, and a single human-readable file that can
// be copied, diffed and restored beats a database the operator has to run.
type Store struct {
	mu     sync.RWMutex
	path   string
	orders map[string]*Order
	// byTx maps an uppercase deposit transaction hash to the order code that
	// claimed it.
	byTx map[string]string
}

// ledgerFile is the on-disk shape.
type ledgerFile struct {
	Version int      `json:"version"`
	Saved   string   `json:"saved"`
	Orders  []*Order `json:"orders"`
}

// OpenStore loads the ledger at path, creating an empty one if absent.
func OpenStore(path string) (*Store, error) {
	s := &Store{
		path:   path,
		orders: map[string]*Order{},
		byTx:   map[string]string{},
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read the order ledger %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return s, nil
	}
	var lf ledgerFile
	if err := json.Unmarshal(raw, &lf); err != nil {
		return nil, fmt.Errorf("could not parse the order ledger %s: %w", path, err)
	}
	for _, o := range lf.Orders {
		if o == nil || o.Code == "" {
			continue
		}
		s.orders[o.Code] = o
		if o.Deposit != nil && o.Deposit.Hash != "" {
			s.byTx[strings.ToUpper(o.Deposit.Hash)] = o.Code
		}
	}
	return s, nil
}

// Count returns the number of orders held.
func (s *Store) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.orders)
}

// Create stores a new order, retrying on the vanishingly unlikely event of a
// code collision.
func (s *Store) Create(build func(code string) *Order) (*Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var code string
	for attempt := 0; ; attempt++ {
		c, err := NewCode()
		if err != nil {
			return nil, err
		}
		if _, taken := s.orders[c]; !taken {
			code = c
			break
		}
		if attempt >= 8 {
			return nil, errors.New("could not allocate a free order code")
		}
	}

	o := build(code)
	if o == nil {
		return nil, errors.New("order builder returned nothing")
	}
	o.Code = code
	s.orders[code] = o
	if err := s.saveLocked(); err != nil {
		delete(s.orders, code)
		return nil, err
	}
	return cloneOrder(o), nil
}

// Get returns a copy of one order.
func (s *Store) Get(code string) (*Order, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	o, ok := s.orders[NormaliseCode(code)]
	if !ok {
		return nil, ErrNotFound
	}
	return cloneOrder(o), nil
}

// Update applies mutate to an order under the lock and persists the result.
// A mutate that returns an error leaves the ledger untouched.
func (s *Store) Update(code string, mutate func(*Order) error) (*Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	o, ok := s.orders[NormaliseCode(code)]
	if !ok {
		return nil, ErrNotFound
	}
	// Mutate a copy so a failed update cannot leave a half-applied order in
	// memory, which would then differ from what is on disk.
	draft := cloneOrder(o)
	if err := mutate(draft); err != nil {
		return nil, err
	}
	// A deposit hash may only ever back one order.
	if draft.Deposit != nil && draft.Deposit.Hash != "" {
		hash := strings.ToUpper(draft.Deposit.Hash)
		if owner, taken := s.byTx[hash]; taken && owner != draft.Code {
			return nil, fmt.Errorf("%w (order %s)", ErrDuplicateDeposit, owner)
		}
		s.byTx[hash] = draft.Code
	}
	s.orders[draft.Code] = draft
	if err := s.saveLocked(); err != nil {
		// Roll back in memory so the process and the file agree.
		s.orders[o.Code] = o
		return nil, err
	}
	return cloneOrder(draft), nil
}

// DepositClaimedBy returns the order code that already used a transaction hash,
// or "" if it is unused.
func (s *Store) DepositClaimedBy(hash string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.byTx[strings.ToUpper(strings.TrimSpace(hash))]
}

// Filter selects orders for listing.
type Filter struct {
	// States, when non-empty, restricts the result to these states.
	States []string
	// Query matches the order code, payout address, contact or deposit hash.
	Query string
	// Limit caps the result size (0 = no cap).
	Limit int
}

// List returns matching orders, newest first.
func (s *Store) List(f Filter) []*Order {
	s.mu.RLock()
	defer s.mu.RUnlock()

	want := map[string]bool{}
	for _, st := range f.States {
		want[st] = true
	}
	q := strings.ToUpper(strings.TrimSpace(f.Query))

	out := make([]*Order, 0, len(s.orders))
	for _, o := range s.orders {
		if len(want) > 0 && !want[o.State] {
			continue
		}
		if q != "" && !orderMatches(o, q) {
			continue
		}
		out = append(out, cloneOrder(o))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].Code < out[j].Code
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out
}

// orderMatches reports whether the uppercase query appears in a searchable
// field of the order.
func orderMatches(o *Order, q string) bool {
	fields := []string{o.Code, o.PayoutAddress, o.Contact, o.RefundAddress}
	if o.Deposit != nil {
		fields = append(fields, o.Deposit.Hash, o.Deposit.Sender)
	}
	for _, f := range fields {
		if f != "" && strings.Contains(strings.ToUpper(f), q) {
			return true
		}
	}
	return false
}

// ExpireLapsed marks every awaiting-deposit order whose quote has run out, and
// returns how many changed. Expiring a quote costs nothing: no money has moved
// and a late deposit still lands in review.
func (s *Store) ExpireLapsed(now time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	changed := 0
	for code, o := range s.orders {
		draft := cloneOrder(o)
		if draft.ExpireIfLapsed(now) {
			s.orders[code] = draft
			changed++
		}
	}
	if changed == 0 {
		return 0, nil
	}
	return changed, s.saveLocked()
}

// Totals summarises the ledger for the operator console.
type Totals struct {
	Open             int   `json:"open"`
	AwaitingDeposit  int   `json:"awaiting_deposit"`
	AwaitingPayout   int   `json:"awaiting_payout"`
	InReview         int   `json:"in_review"`
	Paid             int   `json:"paid"`
	OwedUSDCMicro    int64 `json:"owed_usdc_micro"`
	PaidUSDCMicro    int64 `json:"paid_usdc_micro"`
	BoughtNTMPIMicro int64 `json:"bought_ntmpi_micro"`
}

// Totals computes the ledger summary.
func (s *Store) Totals() Totals {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var t Totals
	for _, o := range s.orders {
		if o.Active() {
			t.Open++
		}
		switch o.State {
		case StateAwaitingDeposit:
			t.AwaitingDeposit++
		case StateConfirmed:
			t.AwaitingPayout++
			t.OwedUSDCMicro += o.PayableUSDCMicro
		case StateReview:
			t.InReview++
		case StatePaid:
			t.Paid++
			t.PaidUSDCMicro += o.PayableUSDCMicro
			t.BoughtNTMPIMicro += o.ReceivedNTMPIMicro
		}
	}
	return t
}

// saveLocked persists the ledger. The caller must hold the write lock.
func (s *Store) saveLocked() error {
	lf := ledgerFile{Version: 1, Saved: time.Now().UTC().Format(time.RFC3339), Orders: make([]*Order, 0, len(s.orders))}
	for _, o := range s.orders {
		lf.Orders = append(lf.Orders, o)
	}
	sort.Slice(lf.Orders, func(i, j int) bool { return lf.Orders[i].CreatedAt.Before(lf.Orders[j].CreatedAt) })

	raw, err := json.MarshalIndent(lf, "", "  ")
	if err != nil {
		return fmt.Errorf("could not encode the order ledger: %w", err)
	}
	return writeFileAtomic(s.path, append(raw, '\n'), 0o600)
}

// cloneOrder deep-copies an order so callers can never mutate ledger state by
// holding on to a pointer.
func cloneOrder(o *Order) *Order {
	if o == nil {
		return nil
	}
	c := *o
	if o.Deposit != nil {
		d := *o.Deposit
		d.ForeignDenoms = append([]string(nil), o.Deposit.ForeignDenoms...)
		c.Deposit = &d
	}
	c.Notes = append([]Note(nil), o.Notes...)
	if o.PaidAt != nil {
		t := *o.PaidAt
		c.PaidAt = &t
	}
	return &c
}

// writeFileAtomic writes data to a temporary file in the same directory and
// renames it into place, so a crash mid-write cannot truncate the ledger.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("could not create a temporary file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once the rename succeeds

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	// Flush to disk before the rename: a rename is atomic, but only with
	// respect to data that has actually been written.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
