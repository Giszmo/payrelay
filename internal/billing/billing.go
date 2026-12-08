// Package billing is phase 3: it meters what members use, prices it and
// debits it from the ledger, and it decides tiers live from the ledger so a
// key that runs out of funding drops to T3 at its next AUTH.
//
// T1 keys pay their own use from their balance. Half of every payment (Share)
// goes to the payer's sponsor pool instead of its balance, and the keys the
// payer follows (sponsors.json from the trust job) pay their use from that
// pool: each of them a tenth of what the payer put in at most (MaxDraw), all
// of them together what is in it. What they never draw stays with the relay.
// With a PoolLife, the pool share of every payment made from then on is a
// part of its own that the follows can draw on for that long: what is left
// of it then goes to the relay. A part's end is set when it is paid and
// stays what it is, whatever PoolLife is later. Strangers are not metered.
//
// The relay process owns the ledger: it debits it every flush and phase 4's
// pay flow credits it. The trust job only reads the saved copy.
package billing

import (
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
)

// Period is the rolling window the per-day sums (payments, draws, use) cover.
const Period = 30 * 24 * time.Hour

// Prices follow the operator's marginal costs: each resource a key uses is
// priced at what it costs to provide, in USD, times one Markup, and converted
// to millisats at the current BTC price when it is debited. A key pays for
// the bytes it keeps stored per month, the bytes it is sent, and the CPU its
// connections and queries take, so a limit:1 query costs less than a
// limit:1000 one and an unlimited one costs what it scanned and sent.
type Prices struct {
	StoredMBMonth float64       // USD per MB kept stored for 30 days
	ServedGB      float64       // USD per GB sent, stored and live
	CoreHour      float64       // USD per core-hour of CPU
	QueryCPU      time.Duration // CPU per filter besides the measured store work (parsing, matching, framing)
	ConnCPU       time.Duration // CPU per admitted connection (TLS handshake, AUTH)
	Markup        float64       // price = cost x Markup
}

// DefaultPrices are Hetzner costs (PRICING.md): a CCX13's dedicated core,
// volume storage times 3 for LMDB's indexes and slack, and traffic beyond
// the included 20 TB. The markup is set so that what a 90th-percentile
// nostr.wine member uses in three years is priced below nostr.wine's one-time
// 18,888 sats. That is the price of use: with a sponsor share, the top-ups
// that cover it are larger (PRICING.md).
func DefaultPrices() Prices {
	return Prices{
		StoredMBMonth: 0.0002,
		ServedGB:      0.0011,
		CoreHour:      0.032,
		QueryCPU:      200 * time.Microsecond,
		ConnCPU:       600 * time.Microsecond,
		Markup:        50,
	}
}

// MsatPerBTC converts a USD amount at a BTC price to millisats.
const MsatPerBTC = 100_000_000_000

// Usage is what one key used since the last flush.
type Usage struct {
	Stored   int64         // bytes newly stored for the key (priced by the month, not here)
	Unstored int64         // bytes of its stored events deleted or replaced
	Served   int64         // bytes sent
	Queries  int64         // filters run against storage
	Work     time.Duration // measured store time of those queries
	Conns    int64         // connections admitted
}

func (u *Usage) add(o Usage) {
	u.Stored += o.Stored
	u.Unstored += o.Unstored
	u.Served += o.Served
	u.Queries += o.Queries
	u.Work += o.Work
	u.Conns += o.Conns
}

// FreeReads is how many times an event must be sent in a window of days
// for the traffic billed to its readers to cover storing it that long: the
// point at which its readers, not its payer, carry it. Both scale with the
// event's size and the markup, so neither matters. 0 if serving is free.
func (p Prices) FreeReads(days int) int {
	if p.ServedGB <= 0 {
		return 0
	}
	store := p.StoredMBMonth / 1e6 * float64(days) * 24 * float64(time.Hour) / float64(Period)
	return int(math.Ceil(store / (p.ServedGB / 1e9)))
}

// USD is what u costs, with storedBytes kept for dt, before the markup.
func (p Prices) USD(u Usage, storedBytes int64, dt time.Duration) float64 {
	cpu := u.Work + time.Duration(u.Queries)*p.QueryCPU + time.Duration(u.Conns)*p.ConnCPU
	return float64(storedBytes)/1e6*p.StoredMBMonth*float64(dt)/float64(Period) +
		float64(u.Served)/1e9*p.ServedGB +
		cpu.Hours()*p.CoreHour
}

// Msat is the price of u in millisats at btcUSD, as a float so callers can
// carry the fraction: a trickle of small use adds up instead of rounding away
// every flush.
func (p Prices) Msat(u Usage, storedBytes int64, dt time.Duration, btcUSD float64) float64 {
	if btcUSD <= 0 {
		return 0
	}
	return p.USD(u, storedBytes, dt) * p.Markup / btcUSD * MsatPerBTC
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

// SumSince sums the days that start within d before now.
func (d Days) SumSince(now time.Time, span time.Duration) int64 {
	var s int64
	from := day(now.Add(-span))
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
	// Pool is what is left of the key's sponsor pool for the keys it
	// follows, PoolIn all it ever put in: a follow's cap is a share of PoolIn.
	Pool   int64 `json:"pool_msat,omitempty"`
	PoolIn int64 `json:"pool_in_msat,omitempty"`
	// From is what the key drew from each sponsor's pool, all time, by the
	// sponsor's hex key. It never shrinks, so unfollowing and following
	// again does not renew a cap.
	From map[string]int64 `json:"drawn_from,omitempty"`
	// Parts are the pool shares of the payments made while the pool had a
	// life (Ledger.PoolLife), oldest first: each one is drawn on until its
	// end, and what is left of it then goes to the relay. Pool, PoolIn
	// and From know nothing of them: those are the pool without a life.
	Parts []PoolPart `json:"pool_parts,omitempty"`
	// PartsIn is all that ever went into parts, Lapsed what was left of
	// those whose life ended.
	PartsIn int64 `json:"pool_parts_in_msat,omitempty"`
	Lapsed  int64 `json:"pool_lapsed_msat,omitempty"`
	// FromParts is what the key drew from other keys' parts, all time: By
	// goes with its part, and this stays to say the key was sponsored.
	FromParts int64 `json:"drawn_parts_msat,omitempty"`
	Spent     int64 `json:"spent_msat"`     // own use, all time
	Used      Days  `json:"used,omitempty"` // own use per day, for the burn rate
	// StoredBytes is what the key's uploads keep stored, billed by the month.
	StoredBytes int64 `json:"stored_bytes,omitempty"`
	// Warned is the last balance warning sent ("low" or "out"); a payment
	// clears it, so each warning goes out once per crossing.
	Warned string `json:"warned,omitempty"`
	// Invoices are the payment hashes credited lately, so a payment is
	// never credited twice, whatever the invoice book remembers.
	Invoices []string `json:"invoices,omitempty"`
}

const keepInvoices = 200

// PoolPart is the pool share of one payment, in millisats.
type PoolPart struct {
	At int64 `json:"at"` // when it was paid, unix seconds
	// Ends is when its life is over, unix seconds: At and the PoolLife of
	// the day it was paid. A PoolLife set later does not move it.
	Ends int64 `json:"ends"`
	In   int64 `json:"in_msat"`
	Left int64 `json:"left_msat"`
	// By is what each follow drew from this part, by hex key: a follow's
	// cap is a share of every part's In, part by part.
	By map[string]int64 `json:"by,omitempty"`
}

// Live reports whether the part can still be drawn on at now: until its
// end, which is the first moment it cannot.
func (p PoolPart) Live(now time.Time) bool {
	return now.Before(time.Unix(p.Ends, 0))
}

// PoolLeft is what the key's follows can still draw at now, all of them
// together: the pool without a life and every part that is live.
func (a Account) PoolLeft(now time.Time) int64 {
	left := a.Pool
	for _, p := range a.Parts {
		if p.Live(now) {
			left += p.Left
		}
	}
	return left
}

// PoolPutIn is all the key ever put into its sponsor pool, with or without
// a life. It never shrinks, and it grows with every payment that has a pool
// share.
func (a Account) PoolPutIn() int64 { return a.PoolIn + a.PartsIn }

// DaysLeft is how long the balance lasts at the last week's spend; +Inf with
// no spend.
func (a Account) DaysLeft(now time.Time) float64 {
	week := a.Used.SumSince(now, 7*24*time.Hour)
	if week <= 0 {
		return math.Inf(1)
	}
	return float64(a.Balance) / (float64(week) / 7)
}

// Sponsors is the trust job's output: for each followed key, the payers
// following it.
type Sponsors map[nostr.PubKey][]nostr.PubKey

func LoadSponsors(path string) (Sponsors, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m map[string][]string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	s := make(Sponsors, len(m))
	for th, sp := range m {
		t, err := nostr.PubKeyFromHex(th)
		if err != nil {
			return nil, fmt.Errorf("sponsors key %q: %w", th, err)
		}
		for _, ph := range sp {
			p, err := nostr.PubKeyFromHex(ph)
			if err != nil {
				return nil, fmt.Errorf("sponsor key %q: %w", ph, err)
			}
			s[t] = append(s[t], p)
		}
	}
	return s, nil
}

// Leo's rule: of 1000 sats paid, 500 are the payer's and 500 sponsor its
// follows, none of whom may take more than 50.
const (
	DefaultShare   = 0.5
	DefaultMaxDraw = 0.1
)

// Ledger holds every account, the pending meter and who sponsors whom. It
// implements gate.Members and gate.Meter.
type Ledger struct {
	Prices Prices
	// Share of every payment goes to the payer's sponsor pool, the rest to
	// its balance. MaxDraw is the most one follow may draw from a sponsor,
	// as a share of all the sponsor ever put into its pool.
	Share   float64
	MaxDraw float64
	// PoolLife is how long the pool share of a payment can be drawn on,
	// counted from the payment; what is left of it then goes to the relay.
	// 0: no end. It is read when a payment is credited and at no other
	// time: what went into a pool without it stays there without end, and
	// a part keeps the end it got when it was paid, whatever this is
	// changed to later.
	PoolLife time.Duration
	// Lapse, when set, is called after a flush for each part whose life
	// ended with something left in it. It runs without the lock. Without
	// it the flush logs them.
	Lapse func(pk nostr.PubKey, p PoolPart)
	Now   func() time.Time
	// BTCUSD is the current BTC price in USD; a flush with no price (0)
	// keeps the use metered for the next one.
	BTCUSD func() float64
	// LowDays: a T1 balance that lasts less than this at the last week's
	// spend gets a "low" warning.
	LowDays float64
	// Warn, when set, is called after a flush for each key that crossed into
	// "low" or "out" ("out": its balance ran out). It runs without the lock.
	Warn func(pk nostr.PubKey, state string, a Account)

	saveMu   sync.Mutex
	mu       sync.Mutex
	accounts map[nostr.PubKey]*Account
	sponsors Sponsors
	meter    map[nostr.PubKey]*Usage
	carry    map[nostr.PubKey]int64 // sub-millisat remainders, in millionths
	accrued  time.Time              // storage is billed up to here
	dirty    bool
}

func NewLedger(p Prices) *Ledger {
	return &Ledger{
		Prices:   p,
		Share:    DefaultShare,
		MaxDraw:  DefaultMaxDraw,
		Now:      time.Now,
		BTCUSD:   func() float64 { return 0 },
		LowDays:  7,
		accounts: map[nostr.PubKey]*Account{},
		sponsors: Sponsors{},
		meter:    map[nostr.PubKey]*Usage{},
		carry:    map[nostr.PubKey]int64{},
	}
}

// Tier is decided from the live ledger: a key with a positive balance is T1
// whatever the member file says, so a payment counts at once. A key a payer
// follows is T2 while one of its sponsors' pools has room for it. A sponsor
// whose own balance ran out still sponsors: its pool was paid for.
func (l *Ledger) Tier(pk nostr.PubKey) gate.Tier {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.accounts[pk]; a != nil && a.Balance > 0 {
		return gate.T1
	}
	now := l.Now()
	for _, sp := range l.sponsors[pk] {
		if l.roomLocked(pk, sp, now) > 0 {
			return gate.T2
		}
	}
	return gate.T3
}

// MemberKeys are the keys that may be members: those with an account and those a
// payer follows. Tier says which of them are, and in which tier.
func (l *Ledger) MemberKeys() []nostr.PubKey {
	l.mu.Lock()
	defer l.mu.Unlock()
	keys := make([]nostr.PubKey, 0, len(l.accounts)+len(l.sponsors))
	for pk := range l.accounts {
		keys = append(keys, pk)
	}
	for pk := range l.sponsors {
		if l.accounts[pk] == nil {
			keys = append(keys, pk)
		}
	}
	return keys
}

// roomLocked is what pk may still draw from sp's pool at now, in millisats:
// from the pool without a life, and from every part that is live.
func (l *Ledger) roomLocked(pk, sp nostr.PubKey, now time.Time) int64 {
	s := l.accounts[sp]
	if s == nil || sp == pk {
		return 0
	}
	room := l.oldRoomLocked(pk, sp)
	if len(s.Parts) > 0 {
		hex := pk.Hex()
		for i := range s.Parts {
			room += l.partRoom(&s.Parts[i], hex, now)
		}
	}
	return room
}

// oldRoomLocked is what pk may still draw from sp's pool without a life:
// what is left in it, and no more than MaxDraw of all sp put into it, less
// what pk drew from it before.
func (l *Ledger) oldRoomLocked(pk, sp nostr.PubKey) int64 {
	s := l.accounts[sp]
	if s == nil || s.Pool <= 0 || sp == pk {
		return 0
	}
	limit := int64(l.MaxDraw * float64(s.PoolIn))
	if a := l.accounts[pk]; a != nil {
		limit -= a.From[sp.Hex()]
	}
	return max(min(s.Pool, limit), 0)
}

// partRoom is what the key with that hex may still draw from p at now:
// nothing once its life is over, else what is left in it, and no more than
// MaxDraw of what went into it, less what the key drew from it before.
func (l *Ledger) partRoom(p *PoolPart, hex string, now time.Time) int64 {
	if p.Left <= 0 || !p.Live(now) {
		return 0
	}
	return max(min(p.Left, int64(l.MaxDraw*float64(p.In))-p.By[hex]), 0)
}

// SetSponsors takes the trust job's output: who follows whom.
func (l *Ledger) SetSponsors(s Sponsors) {
	sorted := make(Sponsors, len(s))
	for f, sps := range s {
		sps = slices.Clone(sps)
		slices.SortFunc(sps, comparePK) // draws must not depend on the file's order
		sorted[f] = slices.Compact(sps)
	}
	l.mu.Lock()
	l.sponsors = sorted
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

func (l *Ledger) Stored(pk nostr.PubKey, bytes int)   { l.Use(pk, Usage{Stored: int64(bytes)}) }
func (l *Ledger) Unstored(pk nostr.PubKey, bytes int) { l.Use(pk, Usage{Unstored: int64(bytes)}) }
func (l *Ledger) Served(pk nostr.PubKey, bytes int)   { l.Use(pk, Usage{Served: int64(bytes)}) }
func (l *Ledger) Connected(pk nostr.PubKey)           { l.Use(pk, Usage{Conns: 1}) }
func (l *Ledger) Queried(pk nostr.PubKey, work time.Duration) {
	l.Use(pk, Usage{Queries: 1, Work: work})
}

// Credit adds a payment. Phase 4 calls it when an invoice settles.
func (l *Ledger) Credit(pk nostr.PubKey, msat int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.creditLocked(l.accountLocked(pk), msat)
}

// creditLocked splits a payment between the balance and the sponsor pool.
// An overdrawn balance is evened out first and the rest is split, so any
// payment larger than the debt makes its key T1 again. The pool's part is
// rounded down, so the payer never gets less than its share. A negative
// amount (a correction) comes off the balance alone. With a PoolLife the
// pool's part is a part of its own, with its own end.
func (l *Ledger) creditLocked(a *Account, msat int64) {
	var pool int64
	if msat > 0 {
		debt := min(max(-a.Balance, 0), msat)
		pool = int64(l.Share * float64(msat-debt))
		a.Warned = ""
	}
	now := l.Now()
	a.Balance += msat - pool
	if l.PoolLife > 0 && pool > 0 {
		at := now.Unix()
		a.Parts = append(a.Parts, PoolPart{At: at, Ends: time.Unix(at, 0).Add(l.PoolLife).Unix(), In: pool, Left: pool})
		a.PartsIn += pool
	} else {
		a.Pool += pool
		a.PoolIn += pool
	}
	a.Payments.Add(now, msat)
	l.dirty = true
}

// CreditInvoice credits a paid invoice once: false if hash was credited
// before.
func (l *Ledger) CreditInvoice(pk nostr.PubKey, msat int64, hash string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.accountLocked(pk)
	if slices.Contains(a.Invoices, hash) {
		return false
	}
	a.Invoices = append(a.Invoices, hash)
	if len(a.Invoices) > keepInvoices {
		a.Invoices = a.Invoices[len(a.Invoices)-keepInvoices:]
	}
	l.creditLocked(a, msat)
	return true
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
	if a.Used == nil {
		a.Used = Days{}
	}
	return a
}

// Charge is one flush's debit for one key, for the log.
type Charge struct {
	Key    nostr.PubKey
	Usage  Usage
	Msat   int64                  // priced use
	Paid   map[nostr.PubKey]int64 // who paid it: the key itself, or its sponsors' pools
	Unpaid int64                  // what nobody could pay (no balance, and no room in a pool)
}

// Flush prices the meter and the storage kept since the last flush, and
// debits it. A T1 balance may end below zero by one flush's use; a T2 draw
// stops where its sponsors' pools have no more room for it and the rest goes
// unpaid. Either way the key is T3
// at its next AUTH. With no BTC price, nothing is debited and the use waits
// for the next flush.
func (l *Ledger) Flush() []Charge {
	btc := l.BTCUSD()
	l.mu.Lock()
	now := l.Now()
	lapsed := l.lapseLocked(now) // whatever the price: time does not wait for it
	defer l.tellLapsed(lapsed)   // runs after the unlock
	if btc <= 0 {
		l.mu.Unlock()
		return nil
	}
	if l.accrued.IsZero() {
		l.accrued = now // storage before the first priced flush is not billed
	}
	dt := max(now.Sub(l.accrued), 0)
	l.accrued = now
	keys := map[nostr.PubKey]bool{}
	for pk := range l.meter {
		keys[pk] = true
	}
	for pk, a := range l.accounts {
		if a.StoredBytes > 0 {
			keys[pk] = true
		}
	}
	type warning struct {
		pk    nostr.PubKey
		state string
		a     Account
	}
	var warn []warning
	var out []Charge
	for _, pk := range slices.SortedFunc(maps.Keys(keys), comparePK) {
		var u Usage
		if m := l.meter[pk]; m != nil {
			u = *m
			delete(l.meter, pk)
		}
		var stored int64
		if u.Stored != 0 || u.Unstored != 0 {
			a := l.accountLocked(pk)
			a.StoredBytes = max(a.StoredBytes+u.Stored-u.Unstored, 0)
			l.dirty = true
		}
		if a := l.accounts[pk]; a != nil {
			stored = a.StoredBytes
		}
		micro := int64(math.Round(l.Prices.Msat(u, stored, dt, btc)*1e6)) + l.carry[pk]
		msat := micro / 1e6
		if rest := micro % 1e6; rest != 0 {
			l.carry[pk] = rest
		} else {
			delete(l.carry, pk)
		}
		if msat == 0 {
			continue
		}
		l.dirty = true
		c := Charge{Key: pk, Usage: u, Msat: msat, Paid: map[nostr.PubKey]int64{}}
		if a := l.accounts[pk]; a != nil && a.Balance > 0 {
			a.Balance -= msat
			a.Spent += msat
			a.Used.Add(now, msat)
			c.Paid[pk] = msat
			if st := l.warnStateLocked(a, now); st != "" && st != a.Warned {
				a.Warned = st
				warn = append(warn, warning{pk, st, l.copyLocked(a)})
			}
		} else {
			c.Unpaid = msat - l.drawLocked(pk, msat, now, c.Paid)
		}
		out = append(out, c)
	}
	l.mu.Unlock()
	if l.Warn != nil {
		for _, w := range warn {
			l.Warn(w.pk, w.state, w.a)
		}
	}
	return out
}

// lapse is one part whose life ended with something left in it.
type lapse struct {
	pk   nostr.PubKey
	part PoolPart
}

// lapseLocked takes the parts whose life is over at now off their accounts
// and books what was left of them as lapsed: it is the relay's from here.
func (l *Ledger) lapseLocked(now time.Time) []lapse {
	var out []lapse
	for pk, a := range l.accounts {
		if len(a.Parts) == 0 {
			continue
		}
		keep := a.Parts[:0]
		for _, p := range a.Parts {
			if p.Live(now) {
				keep = append(keep, p)
				continue
			}
			l.dirty = true
			if p.Left > 0 {
				a.Lapsed += p.Left
				out = append(out, lapse{pk, p})
			}
		}
		clear(a.Parts[len(keep):]) // let go of the By maps
		a.Parts = keep
		if len(a.Parts) == 0 {
			a.Parts = nil
		}
	}
	slices.SortFunc(out, func(x, y lapse) int { return comparePK(x.pk, y.pk) })
	return out
}

func (l *Ledger) tellLapsed(lapsed []lapse) {
	for _, x := range lapsed {
		if l.Lapse != nil {
			l.Lapse(x.pk, x.part)
			continue
		}
		log.Printf("pool: %d of the %d msat that %s put into its sponsor pool on %s were not drawn in %s and are the relay's now",
			x.part.Left, x.part.In, x.pk.Hex(), time.Unix(x.part.At, 0).UTC().Format("2006-01-02"), time.Duration(x.part.Ends-x.part.At)*time.Second)
	}
}

// warnStateLocked is "out" for a spent balance, "low" for one that lasts less
// than LowDays, else "". "out" is not downgraded to "low" until a payment.
func (l *Ledger) warnStateLocked(a *Account, now time.Time) string {
	switch {
	case a.Balance <= 0:
		return "out"
	case a.Warned == "out":
		return "out"
	case a.DaysLeft(now) < l.LowDays:
		return "low"
	}
	return ""
}

// drawLocked debits up to msat of pk's use from its sponsors' pools, in
// proportion to the room each has for pk, and returns what was debited.
// What one sponsor pays comes out of its pool without a life first, then
// out of its parts, the oldest first.
func (l *Ledger) drawLocked(pk nostr.PubKey, msat int64, now time.Time, paid map[nostr.PubKey]int64) int64 {
	sps := l.sponsors[pk]
	rooms := make([]int64, len(sps))
	var total int64
	for i, sp := range sps {
		rooms[i] = l.roomLocked(pk, sp, now)
		total += rooms[i]
	}
	msat = min(msat, total)
	if msat <= 0 {
		return 0
	}
	parts := make([]int64, len(sps))
	left := msat
	for i := range sps {
		parts[i] = min(int64(float64(msat)*float64(rooms[i])/float64(total)), rooms[i], left)
		left -= parts[i]
	}
	for i := range sps { // what rounding left over, from whoever has room
		more := min(left, rooms[i]-parts[i])
		parts[i] += more
		left -= more
	}
	a := l.accountLocked(pk)
	hex := pk.Hex()
	for i, sp := range sps {
		if parts[i] == 0 {
			continue
		}
		s := l.accounts[sp]
		rest := parts[i]
		if old := min(rest, l.oldRoomLocked(pk, sp)); old > 0 {
			if a.From == nil {
				a.From = map[string]int64{}
			}
			s.Pool -= old
			a.From[sp.Hex()] += old
			rest -= old
		}
		for j := range s.Parts {
			if rest == 0 {
				break
			}
			p := &s.Parts[j]
			take := min(rest, l.partRoom(p, hex, now))
			if take <= 0 {
				continue
			}
			if p.By == nil {
				p.By = map[string]int64{}
			}
			p.Left -= take
			p.By[hex] += take
			a.FromParts += take
			rest -= take
		}
		// rest is 0: parts[i] is no more than the room, which is the sum
		// of what was just taken from
		paid[sp] = parts[i] - rest
		left += rest
	}
	a.Drawn.Add(now, msat-left)
	return msat - left
}

// Account returns a copy of pk's account.
func (l *Ledger) Account(pk nostr.PubKey) (Account, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.accounts[pk]
	if a == nil {
		return Account{}, false
	}
	return l.copyLocked(a), true
}

func (l *Ledger) copyLocked(a *Account) Account {
	c := *a
	c.Payments, c.Drawn, c.Used, c.From = maps.Clone(a.Payments), maps.Clone(a.Drawn), maps.Clone(a.Used), maps.Clone(a.From)
	c.Invoices = slices.Clone(a.Invoices)
	c.Parts = slices.Clone(a.Parts)
	for i := range c.Parts {
		c.Parts[i].By = maps.Clone(c.Parts[i].By)
	}
	return c
}

// Paid is what pk paid in the trailing period.
func (a Account) Paid(now time.Time) int64 { return a.Payments.Sum(now) }

type savedAccount struct {
	Account
	Paid int64 `json:"paid_msat"` // trailing-period payments, for whoever reads the file
	// PartsLeft is what the live parts hold when the file is written: the
	// trust job reads it next to pool_msat to see who sponsors.
	PartsLeft int64 `json:"pool_parts_left_msat,omitempty"`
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
		a.Used.prune(now)
		m[pk.Hex()] = savedAccount{l.copyLocked(a), a.Payments.Sum(now), a.PoolLeft(now) - a.Pool} // maps cloned: encoded after unlock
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

// Funded reports whether pk has a balance of its own to pay with. A key
// that only draws on its sponsors does not.
func (l *Ledger) Funded(pk nostr.PubKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.accounts[pk]
	return a != nil && a.Balance > 0
}

// Known reports whether pk ever paid, so it may top up while new signups
// are closed.
func (l *Ledger) Known(pk nostr.PubKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.accounts[pk]
	return a != nil && (a.Balance != 0 || a.Spent > 0 || len(a.Payments) > 0 || a.PoolPutIn() > 0)
}
