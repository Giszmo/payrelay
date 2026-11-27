// Package billing is phase 3: it meters what members use, prices it and
// debits it from the ledger, and it decides tiers live from the ledger so a
// key that runs out of funding drops to T3 at its next AUTH.
//
// T1 keys pay their own use from their balance. A T2 key's use is split over
// its sponsors' balances in proportion to their shares (sponsors.json from the
// trust job), up to its allowance per period. Strangers are not metered.
//
// The relay process owns the ledger: it debits it every flush and phase 4's
// pay flow credits it. The trust job only reads the saved copy.
package billing

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
)

// Period is the rolling window payments and T2 draws are summed over.
const Period = 30 * 24 * time.Hour

// Prices are in millisats.
type Prices struct {
	StoredPerMB int64 // per MB of events stored for the key
	ServedPerMB int64 // per MB of events sent to the key, stored and live
	PerQuery    int64 // per filter run against storage
}

func DefaultPrices() Prices {
	return Prices{StoredPerMB: 20_000, ServedPerMB: 2_000, PerQuery: 10}
}

// Usage is what one key used since the last flush.
type Usage struct {
	Stored, Served, Queries int64 // bytes, bytes, count
}

func (u *Usage) add(o Usage) {
	u.Stored += o.Stored
	u.Served += o.Served
	u.Queries += o.Queries
}

// Cost in millisats, plus the fraction of a millisat left over, in
// millionths. Callers carry the fraction so a trickle of small use adds up
// instead of rounding away every flush.
func (p Prices) Cost(u Usage, carry int64) (msat, rest int64) {
	micro := u.Stored*p.StoredPerMB + u.Served*p.ServedPerMB + carry
	return micro/1e6 + u.Queries*p.PerQuery, micro % 1e6
}

// Days sums amounts per UTC day; Sum covers the trailing Period.
type Days map[int64]int64

func day(t time.Time) int64 { return t.Unix() / 86400 }

func (d Days) Add(t time.Time, msat int64) { d[day(t)] += msat }

func (d Days) Sum(now time.Time) int64 {
	var s int64
	from := day(now.Add(-Period))
	for k, v := range d {
		if k > from {
			s += v
		}
	}
	return s
}

func (d Days) prune(now time.Time) {
	from := day(now.Add(-Period))
	for k := range d {
		if k <= from {
			delete(d, k)
		}
	}
}

// Account is one key's ledger entry, in millisats.
type Account struct {
	Balance  int64 `json:"balance_msat"`
	Payments Days  `json:"payments,omitempty"` // credited per day
	Drawn    Days  `json:"drawn,omitempty"`    // T2 use paid by sponsors, per day
	Spent    int64 `json:"spent_msat"`         // own use, all time
}

// Sponsors is the trust job's output: for each T2 key, the sats per period
// each sponsor funds.
type Sponsors map[nostr.PubKey]map[nostr.PubKey]float64

func LoadSponsors(path string) (Sponsors, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m map[string]map[string]float64
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	s := make(Sponsors, len(m))
	for th, sp := range m {
		t, err := nostr.PubKeyFromHex(th)
		if err != nil {
			return nil, fmt.Errorf("sponsors key %q: %w", th, err)
		}
		s[t] = map[nostr.PubKey]float64{}
		for ph, v := range sp {
			p, err := nostr.PubKeyFromHex(ph)
			if err != nil {
				return nil, fmt.Errorf("sponsor key %q: %w", ph, err)
			}
			s[t][p] = v
		}
	}
	return s, nil
}

// Ledger holds every account, the pending meter and the sponsor shares. It
// implements gate.Members and gate.Meter.
type Ledger struct {
	Prices Prices
	Now    func() time.Time

	saveMu   sync.Mutex
	mu       sync.Mutex
	accounts map[nostr.PubKey]*Account
	sponsors Sponsors
	t2       map[nostr.PubKey]bool // keys the member file lists as t2
	meter    map[nostr.PubKey]*Usage
	carry    map[nostr.PubKey]int64 // sub-millisat remainders, in millionths
	dirty    bool
}

func NewLedger(p Prices) *Ledger {
	return &Ledger{
		Prices:   p,
		Now:      time.Now,
		accounts: map[nostr.PubKey]*Account{},
		sponsors: Sponsors{},
		t2:       map[nostr.PubKey]bool{},
		meter:    map[nostr.PubKey]*Usage{},
		carry:    map[nostr.PubKey]int64{},
	}
}

// Tier is decided from live balances: a key with a positive balance is T1
// whatever the member file says, so a payment counts at once. A key the
// trust job made T2 stays T2 while its allowance is not drawn down and a
// sponsor still has a balance.
func (l *Ledger) Tier(pk nostr.PubKey) gate.Tier {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.accounts[pk]; a != nil && a.Balance > 0 {
		return gate.T1
	}
	if l.t2[pk] && l.t2RoomLocked(pk, l.Now()) > 0 {
		return gate.T2
	}
	return gate.T3
}

// t2RoomLocked is what pk may still draw this period, in millisats, from
// sponsors that can pay.
func (l *Ledger) t2RoomLocked(pk nostr.PubKey, now time.Time) int64 {
	var allowance float64
	for sp, sats := range l.sponsors[pk] {
		if a := l.accounts[sp]; a != nil && a.Balance > 0 {
			allowance += sats
		}
	}
	var drawn int64
	if a := l.accounts[pk]; a != nil {
		drawn = a.Drawn.Sum(now)
	}
	return int64(allowance*1000) - drawn
}

// SetMembers takes the trust job's output: the t2 keys from the member file
// and their sponsor shares.
func (l *Ledger) SetMembers(t2 []nostr.PubKey, s Sponsors) {
	m := make(map[nostr.PubKey]bool, len(t2))
	for _, pk := range t2 {
		m[pk] = true
	}
	l.mu.Lock()
	l.t2, l.sponsors = m, s
	l.mu.Unlock()
}

// Use records what pk used. The gate calls it on hot paths, so it only adds.
func (l *Ledger) Use(pk nostr.PubKey, u Usage) {
	l.mu.Lock()
	m := l.meter[pk]
	if m == nil {
		m = &Usage{}
		l.meter[pk] = m
	}
	m.add(u)
	l.mu.Unlock()
}

func (l *Ledger) Stored(pk nostr.PubKey, bytes int) { l.Use(pk, Usage{Stored: int64(bytes)}) }
func (l *Ledger) Served(pk nostr.PubKey, bytes int) { l.Use(pk, Usage{Served: int64(bytes)}) }
func (l *Ledger) Queried(pk nostr.PubKey)           { l.Use(pk, Usage{Queries: 1}) }

// Credit adds a payment. Phase 4 calls it when an invoice settles.
func (l *Ledger) Credit(pk nostr.PubKey, msat int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.accountLocked(pk)
	a.Balance += msat
	a.Payments.Add(l.Now(), msat)
	l.dirty = true
}

func (l *Ledger) accountLocked(pk nostr.PubKey) *Account {
	a := l.accounts[pk]
	if a == nil {
		a = &Account{Payments: Days{}, Drawn: Days{}}
		l.accounts[pk] = a
	}
	if a.Payments == nil {
		a.Payments = Days{}
	}
	if a.Drawn == nil {
		a.Drawn = Days{}
	}
	return a
}

// Charge is one flush's debit for one key, for the log.
type Charge struct {
	Key    nostr.PubKey
	Usage  Usage
	Msat   int64                  // priced use
	Paid   map[nostr.PubKey]int64 // who paid it: the key itself, or its sponsors
	Unpaid int64                  // what nobody could pay (allowance or balances ran out)
}

// Flush prices the meter and debits it. A T1 balance may end below zero by
// one flush's use; a T2 draw stops at its allowance and the rest goes unpaid.
// Either way the key is T3 at its next AUTH.
func (l *Ledger) Flush() []Charge {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Now()
	var out []Charge
	for _, pk := range slices.SortedFunc(maps.Keys(l.meter), comparePK) {
		u := *l.meter[pk]
		delete(l.meter, pk)
		msat, rest := l.Prices.Cost(u, l.carry[pk])
		if rest == 0 {
			delete(l.carry, pk)
		} else {
			l.carry[pk] = rest
		}
		if msat == 0 {
			continue
		}
		l.dirty = true
		c := Charge{Key: pk, Usage: u, Msat: msat, Paid: map[nostr.PubKey]int64{}}
		if a := l.accounts[pk]; a != nil && a.Balance > 0 {
			a.Balance -= msat
			a.Spent += msat
			c.Paid[pk] = msat
		} else {
			c.Unpaid = msat - l.drawLocked(pk, msat, now, c.Paid)
		}
		out = append(out, c)
	}
	return out
}

// drawLocked debits up to msat of pk's T2 use from its sponsors that can pay,
// in proportion to their shares, and returns what was debited.
func (l *Ledger) drawLocked(pk nostr.PubKey, msat int64, now time.Time, paid map[nostr.PubKey]int64) int64 {
	if !l.t2[pk] {
		return 0
	}
	msat = min(msat, l.t2RoomLocked(pk, now))
	if msat <= 0 {
		return 0
	}
	var payers []nostr.PubKey
	var total float64
	for sp, sats := range l.sponsors[pk] {
		if a := l.accounts[sp]; a != nil && a.Balance > 0 && sats > 0 {
			payers = append(payers, sp)
			total += sats
		}
	}
	slices.SortFunc(payers, comparePK)
	var debited int64
	for i, sp := range payers {
		part := int64(float64(msat) * l.sponsors[pk][sp] / total)
		if i == len(payers)-1 {
			part = msat - debited // the rounding remainder goes to the last
		}
		a := l.accounts[sp]
		part = min(part, a.Balance) // a sponsor pays at most what it holds; the rest is unpaid
		a.Balance -= part
		paid[sp] = part
		debited += part
	}
	l.accountLocked(pk).Drawn.Add(now, debited)
	return debited
}

// Account returns a copy of pk's account.
func (l *Ledger) Account(pk nostr.PubKey) (Account, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.accounts[pk]
	if a == nil {
		return Account{}, false
	}
	c := *a
	c.Payments, c.Drawn = maps.Clone(a.Payments), maps.Clone(a.Drawn)
	return c, true
}

// Paid is what pk paid in the trailing period, for the trust job's pools.
func (a Account) Paid(now time.Time) int64 { return a.Payments.Sum(now) }

type savedAccount struct {
	Account
	Paid int64 `json:"paid_msat"` // trailing-period payments, for the trust job
}

// Save writes the ledger atomically, {hex: account}, if it changed. Saves are
// serialized, so a save on exit waits for one in flight instead of finding
// the ledger clean and exiting before that one reached the disk.
func (l *Ledger) Save(path string) error {
	l.saveMu.Lock()
	defer l.saveMu.Unlock()
	l.mu.Lock()
	if !l.dirty {
		l.mu.Unlock()
		return nil
	}
	now := l.Now()
	m := make(map[string]savedAccount, len(l.accounts))
	for pk, a := range l.accounts {
		a.Payments.prune(now)
		a.Drawn.prune(now)
		c := *a
		c.Payments, c.Drawn = maps.Clone(a.Payments), maps.Clone(a.Drawn) // encoded after unlock
		m[pk.Hex()] = savedAccount{c, a.Payments.Sum(now)}
	}
	l.dirty = false
	l.mu.Unlock()
	b, err := json.MarshalIndent(m, "", " ")
	if err == nil {
		err = WriteAtomic(path, b)
	}
	if err != nil {
		l.mu.Lock()
		l.dirty = true
		l.mu.Unlock()
	}
	return err
}

// Load replaces the accounts with the saved ledger. A missing file is an
// empty ledger.
func (l *Ledger) Load(path string) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var m map[string]savedAccount
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	accts := make(map[nostr.PubKey]*Account, len(m))
	for h, s := range m {
		pk, err := nostr.PubKeyFromHex(h)
		if err != nil {
			return fmt.Errorf("ledger key %q: %w", h, err)
		}
		a := s.Account
		accts[pk] = &a
	}
	l.mu.Lock()
	l.accounts = accts
	for pk := range accts {
		l.accountLocked(pk) // nil Days maps from omitempty
	}
	l.mu.Unlock()
	return nil
}

// WriteAtomic writes a temp file next to path and renames it over path.
func WriteAtomic(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func comparePK(a, b nostr.PubKey) int {
	for i := range a {
		if a[i] != b[i] {
			return int(a[i]) - int(b[i])
		}
	}
	return 0
}
