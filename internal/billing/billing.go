// Package billing is phase 3: it meters what members use, prices it and
// debits it from the ledger, and it decides tiers live from the ledger so a
// key that runs out of funding drops to T3 at its next AUTH.
//
// T1 keys pay their own use from their balance. Half of every payment (Share)
// goes to the payer's sponsor pool instead of its balance, and the keys the
// payer follows (sponsors.json from the trust job) pay their use from that
// pool: each of them a tenth of what the payer put in at most (MaxDraw), all
// of them together what is in it. With EvenSplit a payer that follows fewer
// keys than that share allows for lets each of them draw an even share
// instead: a half with two follows, all of it with one. A payer that made a
// list of the keys it sponsors does not: each key on it stays at MaxDraw,
// however short the list, so that a list of one does not open the whole
// pool to one key at once. (Every payment that starts the pool over gives
// each key its share again, on a list as for follows.)
// With a PoolLife, the pool share of every payment made from then on is a
// part of its own that the follows can draw on for that long. What is left
// of it then goes to the relay, or with PoolRenews starts over as a new part
// of the same length: every follow can then draw its share of what is left
// again, whatever it drew before. A part's end and what happens at it are
// set when it is paid and stay what they are, whatever the settings are
// later. Strangers are not metered.
//
// The relay process owns the ledger: it debits it every flush and phase 4's
// pay flow credits it. The trust job only reads the saved copy.
package billing

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
)

// Period is the rolling window the per-day sums (payments, draws, use) cover.
const Period = 30 * 24 * time.Hour

// Prices follow the operator's marginal costs: each resource a key uses is
// priced at what it costs to provide, in USD, times one Markup. A key pays for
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

// The ledger counts in nano-dollars, a billionth of a US dollar: every amount
// it holds, debits and credits is one. A payment is turned into them when
// its invoice is made (package pay) and is dollars from then on, so neither
// a price nor a balance moves with the BTC price. PerUSD is how many make a
// dollar.
const PerUSD = 1_000_000_000

// USD is n nano-dollars in dollars.
func USD(n int64) float64 { return float64(n) / PerUSD }

// FromUSD is usd dollars in nano-dollars, rounded to the nearest one.
func FromUSD(usd float64) int64 { return int64(math.Round(usd * PerUSD)) }

// FromSats is what sats are worth in nano-dollars at btcUSD, rounded to the
// nearest one; 0 without a price.
func FromSats(sats int64, btcUSD float64) int64 {
	if btcUSD <= 0 {
		return 0
	}
	return int64(math.Round(float64(sats) / 1e8 * btcUSD * PerUSD))
}

// Sats is how many sats pay for n nano-dollars at btcUSD, rounded up to a
// whole one, so that what arrives is never worth less; 0 without a price.
func Sats(n int64, btcUSD float64) int64 {
	if btcUSD <= 0 || n <= 0 {
		return 0
	}
	return int64(math.Ceil(float64(n)/PerUSD/btcUSD*1e8 - 1e-9))
}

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

// Price is the price of u in nano-dollars, as a float so callers can carry
// the fraction: a trickle of small use adds up instead of rounding away
// every flush.
func (p Prices) Price(u Usage, storedBytes int64, dt time.Duration) float64 {
	return p.USD(u, storedBytes, dt) * p.Markup * PerUSD
}

// Days sums amounts per UTC day; Sum covers the trailing Period.
type Days map[int64]int64

func day(t time.Time) int64 { return t.Unix() / 86400 }

func (d Days) Add(t time.Time, n int64) { d[day(t)] += n }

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

// Account is one key's ledger entry, in nano-dollars.
type Account struct {
	Balance  int64 `json:"balance_nusd"`
	Payments Days  `json:"payments,omitempty"` // credited per day
	Drawn    Days  `json:"drawn,omitempty"`    // T2 use paid by sponsors, per day
	// Pool is what is left of the key's sponsor pool for the keys it
	// follows, PoolIn all it ever put in: a follow's cap is a share of PoolIn.
	Pool   int64 `json:"pool_nusd,omitempty"`
	PoolIn int64 `json:"pool_in_nusd,omitempty"`
	// From is what the key drew from each sponsor's pool, all time, by the
	// sponsor's hex key. It never shrinks, so unfollowing and following
	// again does not renew a cap.
	From map[string]int64 `json:"drawn_from,omitempty"`
	// Parts are the pool shares of the payments made while the pool had a
	// life (Ledger.PoolLife), the one that ends first first: each one is
	// drawn on until its end, and what is left of it then goes to the
	// relay or starts over (PoolPart.ToRelay). Pool, PoolIn and From know
	// nothing of them: those are the pool without a life.
	Parts []PoolPart `json:"pool_parts,omitempty"`
	// PartsIn is all that payments ever put into parts, and what was put
	// into the pool without a life before that was taken over into a part
	// (PoolIn is 0 from there). Lapsed is what was left of the parts whose
	// life ended and that went to the relay. What starts over, at the end
	// of a life or with a payment, counts in neither: it was counted when
	// it was paid.
	PartsIn int64 `json:"pool_parts_in_nusd,omitempty"`
	Lapsed  int64 `json:"pool_lapsed_nusd,omitempty"`
	// FromParts is what the key drew from other keys' parts, all time: By
	// goes with its part, and this stays to say the key was sponsored.
	FromParts int64 `json:"drawn_parts_nusd,omitempty"`
	Spent     int64 `json:"spent_nusd"`     // own use, all time
	Used      Days  `json:"used,omitempty"` // own use per day, for the burn rate
	// StoredBytes is what the key's uploads keep stored, billed by the month.
	StoredBytes int64 `json:"stored_bytes,omitempty"`
	// Warned is the last balance warning sent ("low" or "out"); a payment
	// clears it, so each warning goes out once per crossing.
	Warned string `json:"warned,omitempty"`
	// OutAt is when the "out" warning went out, unix seconds, and OutNotes
	// how many reminders of it followed (see DueOut). A payment clears both.
	OutAt    int64 `json:"out_at,omitempty"`
	OutNotes int   `json:"out_notes,omitempty"`
	// Linked says the last balance warning pointed to the member page's
	// tools for what the key pays for; one sent before they existed is
	// sent once more (Unlinked). A payment clears it with Warned.
	Linked bool `json:"linked,omitempty"`
	// UnpaidSince is when nobody began to pay for what the key keeps
	// stored, unix seconds: the first flush that charged it something
	// neither its balance nor a sponsor's pool covered in full. The first
	// charge that is covered again clears it. A ledger that lost the field,
	// written by a binary that does not know it, starts counting anew,
	// which errs towards keeping the key's events.
	UnpaidSince int64 `json:"unpaid_since,omitempty"`
	// Invoices are the payment hashes credited lately, so a payment is
	// never credited twice, whatever the invoice book remembers.
	Invoices []string `json:"invoices,omitempty"`
}

const keepInvoices = 200

// PoolPart is the pool share of one payment, in nano-dollars.
type PoolPart struct {
	At int64 `json:"at"` // when it was paid, unix seconds
	// Ends is when its life is over, unix seconds: At and the PoolLife of
	// the day it was paid. A PoolLife set later does not move it.
	Ends int64 `json:"ends"`
	In   int64 `json:"in_nusd"`
	Left int64 `json:"left_nusd"`
	// By is what each follow drew from this part, by hex key: a follow's
	// cap is a share of every part's In, part by part.
	By map[string]int64 `json:"by,omitempty"`
	// ToRelay: at its end, what is left of the part goes to the relay.
	// Without it the part starts over: what is left is a new part of the
	// same length, with nothing drawn from it by anybody. Set when it is
	// paid (not Ledger.PoolRenews), like Ends. It is this way round so
	// that a ledger that lost the field, written by a binary that does not
	// know it, errs towards the pool and never towards the relay.
	ToRelay bool `json:"to_relay,omitempty"`
}

// renewed is the part that p turned into by now, its life being over: what
// was left of it, for the same length of time again, counted from p's end
// (and from the end after that, when more than one life went by).
func (p PoolPart) renewed(now time.Time) PoolPart {
	span := p.Ends - p.At
	if span <= 0 {
		span = int64(Period / time.Second)
	}
	at := p.Ends + (max(now.Unix()-p.Ends, 0)/span)*span
	return PoolPart{At: at, Ends: at + span, In: p.Left, Left: p.Left}
}

// Live reports whether the part can still be drawn on at now: until its
// end, which is the first moment it cannot.
func (p PoolPart) Live(now time.Time) bool {
	return now.Before(time.Unix(p.Ends, 0))
}

// PoolLeft is what the key's follows can still draw at now, all of them
// together: the pool without a life, every part that is live, and every
// part that starts over at its end (it is about to, if it ended).
func (a Account) PoolLeft(now time.Time) int64 {
	left := a.Pool
	for _, p := range a.Parts {
		if p.Live(now) || !p.ToRelay {
			left += p.Left
		}
	}
	return left
}

// PoolPutIn is all the key ever put into its sponsor pool, with or without
// a life. It never shrinks, and it grows with every payment that has a pool
// share.
func (a Account) PoolPutIn() int64 { return a.PoolIn + a.PartsIn }

// DaysLeft is how long the balance lasts at the last week's spend as it was
// charged; +Inf with no spend. What a member is told is Ledger.DaysLeft,
// which knows of a change of prices.
func (a Account) DaysLeft(now time.Time) float64 {
	week := a.Used.SumSince(now, 7*24*time.Hour)
	if week <= 0 {
		return math.Inf(1)
	}
	return float64(a.Balance) / (float64(week) / 7)
}

// PricesAt is what use at t is charged: Base, with NextMarkup from NextFrom
// on.
func (l *Ledger) PricesAt(t time.Time) Prices {
	p := l.Base
	if l.NextMarkup > 0 && !l.NextFrom.IsZero() && !t.Before(l.NextFrom) {
		p.Markup = l.NextMarkup
	}
	return p
}

// Prices is what use is charged now.
func (l *Ledger) Prices() Prices { return l.PricesAt(l.Now()) }

// PriceNow is what the given use costs now, in nano-dollars: what public
// reads are reckoned with before they are metered.
func (l *Ledger) PriceNow(served, queries int64, work time.Duration, conns int64) float64 {
	return l.Prices().Price(Usage{Served: served, Queries: queries, Work: work, Conns: conns}, 0, 0)
}

// Step is the announced change of prices that is still ahead of now: when
// it comes, and what every price is multiplied by then. ok is false when
// none is ahead.
func (l *Ledger) Step(now time.Time) (from time.Time, factor float64, ok bool) {
	if l.NextMarkup <= 0 || l.NextFrom.IsZero() || !now.Before(l.NextFrom) || l.Base.Markup <= 0 || l.NextMarkup == l.Base.Markup {
		return time.Time{}, 1, false
	}
	return l.NextFrom, l.NextMarkup / l.Base.Markup, true
}

// Lasts turns the days a balance lasts at the prices of now into the days
// it lasts with the announced change of prices: the days up to the change
// stay, and each day after it uses the balance of factor days. +Inf stays.
func (l *Ledger) Lasts(days float64, now time.Time) float64 {
	from, factor, ok := l.Step(now)
	if !ok {
		return days
	}
	return Stretch(days, from.Sub(now).Hours()/24, factor)
}

// Stretch is Lasts for a change in until days that multiplies prices by
// factor.
func Stretch(days, until, factor float64) float64 {
	if days <= until || factor <= 0 {
		return days
	}
	return until + (days-until)/factor
}

// PlainDays is how long a's balance lasts at its last week's use and the
// prices of now; +Inf with no use. Use from before a change of prices that
// has come is counted at the prices since: left as it was charged, the week
// after a doubling would say twice what is true.
func (l *Ledger) PlainDays(a Account, now time.Time) float64 {
	f, stepDay := 1.0, int64(math.MaxInt64)
	if l.NextMarkup > 0 && !l.NextFrom.IsZero() && !now.Before(l.NextFrom) && l.Base.Markup > 0 {
		f, stepDay = l.NextMarkup/l.Base.Markup, day(l.NextFrom)
	}
	var week float64
	from := day(now.Add(-7 * 24 * time.Hour))
	for k, v := range a.Used {
		switch {
		case k <= from:
		case k < stepDay:
			week += f * float64(v)
		case k == stepDay:
			// the change comes at noon: with even use, half of that day
			// was charged at each price
			week += 2 * f / (1 + f) * float64(v)
		default:
			week += float64(v)
		}
	}
	if week <= 0 {
		return math.Inf(1)
	}
	return float64(a.Balance) / (week / 7)
}

// DaysLeft is PlainDays with an announced change of prices that is still
// ahead counted (Lasts): what the pages and the warnings say.
func (l *Ledger) DaysLeft(a Account, now time.Time) float64 {
	return l.Lasts(l.PlainDays(a, now), now)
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

// Leo's rule: of every $1 paid, 50 cents are the payer's and 50 cents sponsor
// its follows, none of whom may take more than 5.
const (
	DefaultShare   = 0.5
	DefaultMaxDraw = 0.1
)

// Ledger holds every account, the pending meter and who sponsors whom. It
// implements gate.Members and gate.Meter.
type Ledger struct {
	// Base is what use is charged, until NextFrom. Ask Prices or PricesAt
	// for the prices of a moment.
	Base Prices
	// NextMarkup, when set, is the markup from NextFrom on: a change of
	// all prices that was announced with its day. The pages name it while
	// it is ahead, and what they say a balance lasts counts it.
	NextMarkup float64
	NextFrom   time.Time
	// Share of every payment goes to the payer's sponsor pool, the rest to
	// its balance. MaxDraw is the most one follow may draw from a sponsor,
	// as a share of all the sponsor ever put into its pool.
	Share   float64
	MaxDraw float64
	// EvenSplit: a payer that follows fewer keys than 1/MaxDraw lets each
	// of them draw an even share of its pool (1/follows) instead of
	// MaxDraw. The follows are counted in what SetSponsors was last given.
	// Not for a sponsor with a list of its own (SetSponsoring, Listed).
	EvenSplit bool
	// Listed, when set, says whether sp has a list of its own right now, or
	// had one a moment ago: what the relay knows before the trust job's
	// next run says so. Called with the ledger locked. Set before the
	// ledger is used, or with SetListed.
	Listed func(sp nostr.PubKey) bool
	// PoolLife is how long the pool share of a payment can be drawn on,
	// counted from the payment; what is left of it then goes to the relay,
	// or with PoolRenews starts over. 0: no end. A part keeps the end it
	// got when it was paid, whatever this is changed to later.
	PoolLife time.Duration
	// PoolRenews: what is left of a part at its end starts over as a new
	// part of the same length instead of going to the relay, time and
	// again, and nothing ever leaves the pool but by a follow's use. A
	// payment starts it over as well (creditLocked), so a payer has one
	// such part: its pool, with a life that counts from its last payment.
	// It is read when a payment is credited: a part keeps what it was
	// paid with.
	// With it and a PoolLife, what the pools without a life still hold is
	// taken over into such parts at the next flush (adoptLocked), so that
	// they start over like the rest. They still never end.
	PoolRenews bool
	// RenewsUntil, when set, ends PoolRenews for the payments credited from
	// then on: the pool share of such a payment goes to the relay at its
	// end, as without PoolRenews. What was paid before keeps starting over.
	RenewsUntil time.Time
	// Lapse, when set, is called after a flush for each part whose life
	// ended with something left in it that went to the relay. It runs
	// without the lock. Without it the flush logs them.
	Lapse func(pk nostr.PubKey, p PoolPart)
	// Renewed, when set, is called after a flush for each part that
	// started over, with the part as it ended. It runs without the lock.
	// Without it the flush logs them.
	Renewed func(pk nostr.PubKey, p PoolPart)
	Now     func() time.Time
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
	follows  map[nostr.PubKey]int  // how many keys each sponsor's pool is open to
	listed   map[nostr.PubKey]bool // the sponsors whose keys in sponsors are from a list of their own
	meter    map[nostr.PubKey]*Usage
	carry    map[nostr.PubKey]int64 // remainders under a nano-dollar, in millionths
	accrued  time.Time              // storage is billed up to here
	dirty    bool
}

func NewLedger(p Prices) *Ledger {
	return &Ledger{
		Base:     p,
		Share:    DefaultShare,
		MaxDraw:  DefaultMaxDraw,
		Now:      time.Now,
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

// roomLocked is what pk may still draw from sp's pool at now, in nano-dollars:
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
			room += l.partRoom(sp, &s.Parts[i], hex, now)
		}
	}
	return room
}

// capLocked is the most one follow of sp may draw of in nano-dollars that sp
// put into its pool: MaxDraw of it, or with EvenSplit an even share when sp
// follows so few that this is more. A sponsor whose follows are not known
// (yet) gives MaxDraw, and so does one that sponsors the keys on a list of
// its own: according to the trust job's run that named the keys, or to the
// relay, which knows of a list before the job and of its end before the job.
func (l *Ledger) capLocked(sp nostr.PubKey, in int64) int64 {
	limit := int64(l.MaxDraw * float64(in))
	if n := int64(l.follows[sp]); l.EvenSplit && n > 0 && !l.listed[sp] && (l.Listed == nil || !l.Listed(sp)) {
		limit = max(limit, in/n)
	}
	return limit
}

// oldRoomLocked is what pk may still draw from sp's pool without a life:
// what is left in it, and no more than its share (capLocked) of all sp put
// into it, less what pk drew from it before.
func (l *Ledger) oldRoomLocked(pk, sp nostr.PubKey) int64 {
	s := l.accounts[sp]
	if s == nil || s.Pool <= 0 || sp == pk {
		return 0
	}
	limit := l.capLocked(sp, s.PoolIn)
	if a := l.accounts[pk]; a != nil {
		limit -= a.From[sp.Hex()]
	}
	return max(min(s.Pool, limit), 0)
}

// partRoom is what the key with that hex may still draw from sp's part p
// at now: what is left in it, and no more than its share (capLocked) of
// what went into it, less what the key drew from it before. Once its life
// is over that is nothing, unless the part starts over: then it is the
// key's share of what is left, as it will be after the next flush, so that
// nobody is turned away in between. Draws only happen in a flush, after
// the parts whose life is over were dealt with.
func (l *Ledger) partRoom(sp nostr.PubKey, p *PoolPart, hex string, now time.Time) int64 {
	if p.Left <= 0 {
		return 0
	}
	if !p.Live(now) {
		if p.ToRelay {
			return 0
		}
		return min(p.Left, l.capLocked(sp, p.Left))
	}
	return max(min(p.Left, l.capLocked(sp, p.In)-p.By[hex]), 0)
}

// SetListed sets Listed on a ledger that is in use.
func (l *Ledger) SetListed(f func(sp nostr.PubKey) bool) {
	l.mu.Lock()
	l.Listed = f
	l.mu.Unlock()
}

// SetSponsors takes the trust job's output: who follows whom.
func (l *Ledger) SetSponsors(s Sponsors) { l.SetSponsoring(s, nil) }

// SetSponsoring takes the trust job's output: who sponsors whom, and which
// of the sponsors do so by a list of their own instead of by following.
func (l *Ledger) SetSponsoring(s Sponsors, listed map[nostr.PubKey]bool) {
	sorted := make(Sponsors, len(s))
	follows := map[nostr.PubKey]int{}
	for f, sps := range s {
		sps = slices.Clone(sps)
		slices.SortFunc(sps, comparePK) // draws must not depend on the file's order
		sorted[f] = slices.Compact(sps)
		for _, sp := range sorted[f] {
			if sp != f { // nobody draws on its own pool
				follows[sp]++
			}
		}
	}
	l.mu.Lock()
	l.sponsors = sorted
	l.follows = follows
	l.listed = maps.Clone(listed)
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

// Credit adds a payment of n nano-dollars. Phase 4 calls it when an invoice
// settles.
func (l *Ledger) Credit(pk nostr.PubKey, n int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.creditLocked(pk, l.accountLocked(pk), n)
}

// Renews says whether the pool share of a payment credited at now starts
// over at its end instead of going to the relay: PoolRenews, and before
// RenewsUntil.
func (l *Ledger) Renews(now time.Time) bool {
	return l.PoolRenews && (l.RenewsUntil.IsZero() || now.Before(l.RenewsUntil))
}

// creditLocked splits a payment between the balance and the sponsor pool.
// An overdrawn balance is evened out first and the rest is split, so any
// payment larger than the debt makes its key T1 again. The pool's part is
// rounded down, so the payer never gets less than its share. A negative
// amount (a correction) comes off the balance alone. With a PoolLife the
// pool's part is a part of its own, with its own end and its own answer to
// what happens then. With PoolRenews as well the payer has one pool that
// starts over, and the payment starts it over: what is left of it is one
// part with the payment's share, nobody has drawn from it, and its life
// counts from the payment. A payment whose share is less than the most one
// follow can draw of what is left (capLocked) is added to the pool as it
// is instead, and what was drawn stays drawn: anybody can pay into any
// key, and a follow that used up its share must not get a new one for the
// smallest payment. Parts that go to the relay at their end stay what
// they were paid as.
func (l *Ledger) creditLocked(pk nostr.PubKey, a *Account, amt int64) {
	var pool int64
	if amt > 0 {
		debt := min(max(-a.Balance, 0), amt)
		pool = int64(l.Share * float64(amt-debt))
		a.Warned, a.OutAt, a.OutNotes, a.Linked = "", 0, 0, false
	}
	now := l.Now()
	a.Balance += amt - pool
	if a.Balance > 0 {
		a.UnpaidSince = 0 // paid for again from this moment, not from the next flush
	}
	switch {
	case pool <= 0:
	case l.PoolLife <= 0:
		a.Pool += pool
		a.PoolIn += pool
	case !l.Renews(now):
		at := now.Unix()
		a.Parts = append(a.Parts, PoolPart{At: at, Ends: time.Unix(at, 0).Add(l.PoolLife).Unix(), In: pool, Left: pool, ToRelay: true})
		sortParts(a.Parts)
		a.PartsIn += pool
	default:
		l.adoptOneLocked(pk, a, now) // a pool without a life is a part like the rest first
		var left int64
		last := -1
		for i, q := range a.Parts {
			if !q.ToRelay {
				left += q.Left
				last = i
			}
		}
		a.PartsIn += pool
		if last >= 0 && pool < l.capLocked(pk, left) {
			a.Parts[last].In += pool
			a.Parts[last].Left += pool
			break
		}
		at := now.Unix()
		p := PoolPart{At: at, Ends: time.Unix(at, 0).Add(l.PoolLife).Unix(), In: left + pool, Left: left + pool}
		keep := a.Parts[:0]
		for _, q := range a.Parts {
			if q.ToRelay {
				keep = append(keep, q)
			}
		}
		clear(a.Parts[len(keep):]) // let go of the By maps
		a.Parts = append(keep, p)
		sortParts(a.Parts)
	}
	a.Payments.Add(now, amt)
	l.dirty = true
}

// CreditInvoice credits a paid invoice once, with what it was worth in
// nano-dollars when it was made: false if hash was credited before.
func (l *Ledger) CreditInvoice(pk nostr.PubKey, amt int64, hash string) bool {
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
	l.creditLocked(pk, a, amt)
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
	Amount int64                  // priced use, in nano-dollars
	Paid   map[nostr.PubKey]int64 // who paid it: the key itself, or its sponsors' pools
	Unpaid int64                  // what nobody could pay (no balance, and no room in a pool)
}

// Flush prices the meter and the storage kept since the last flush, and
// debits it. A T1 balance may end below zero by one flush's use; a T2 draw
// stops where its sponsors' pools have no more room for it and the rest goes
// unpaid. Either way the key is T3
// at its next AUTH.
func (l *Ledger) Flush() []Charge {
	l.mu.Lock()
	now := l.Now()
	adopted := l.adoptLocked(now)
	lapsed := l.lapseLocked(now)
	defer l.tellLapsed(adopted, lapsed) // runs after the unlock
	if l.accrued.IsZero() {
		l.accrued = now // storage before the first flush is not billed
	}
	dt := max(now.Sub(l.accrued), 0)
	l.accrued = now
	// what was used since the last flush is charged at the prices of when
	// it began: a change of prices never reaches back, not by a minute
	prices := l.PricesAt(now.Add(-dt))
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
		micro := int64(math.Round(prices.Price(u, stored, dt)*1e6)) + l.carry[pk]
		amt := micro / 1e6
		if rest := micro % 1e6; rest != 0 {
			l.carry[pk] = rest
		} else {
			delete(l.carry, pk)
		}
		if amt == 0 {
			continue
		}
		l.dirty = true
		c := Charge{Key: pk, Usage: u, Amount: amt, Paid: map[nostr.PubKey]int64{}}
		if a := l.accounts[pk]; a != nil && a.Balance > 0 {
			a.Balance -= amt
			a.Spent += amt
			a.Used.Add(now, amt)
			a.UnpaidSince = 0
			c.Paid[pk] = amt
			if st := l.warnStateLocked(a, now); st != "" && st != a.Warned {
				a.Warned, a.Linked = st, true
				if st == "out" {
					a.OutAt = now.Unix()
				}
				warn = append(warn, warning{pk, st, l.copyLocked(a)})
			}
		} else {
			c.Unpaid = amt - l.drawLocked(pk, amt, now, c.Paid)
			// the clock is for what the key keeps stored: of a key with
			// nothing stored there is nothing to keep or to remove
			if a := l.accounts[pk]; a != nil {
				switch {
				case c.Unpaid == 0:
					a.UnpaidSince = 0
				case a.UnpaidSince == 0 && a.StoredBytes > 0:
					a.UnpaidSince = now.Unix()
				}
			}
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

// lapse is one part whose life ended with something left in it: it went to
// the relay, or it started over (renewed).
type lapse struct {
	pk      nostr.PubKey
	part    PoolPart
	renewed bool
}

// sortParts puts the part that ends first first: draws take them in that
// order, those that go to the relay before the others (drawLocked). Parts
// with one end stay in the order they were paid in.
func sortParts(parts []PoolPart) {
	slices.SortStableFunc(parts, func(x, y PoolPart) int {
		switch {
		case x.Ends < y.Ends:
			return -1
		case x.Ends > y.Ends:
			return 1
		}
		return 0
	})
}

// lapseLocked deals with the parts whose life is over at now. One that
// renews starts over with what was left of it; any other is taken off its
// account and what was left of it is booked as lapsed: it is the relay's
// from here. A part with nothing left is dropped either way.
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
			switch {
			case p.Left <= 0:
			case p.ToRelay:
				a.Lapsed += p.Left
				out = append(out, lapse{pk, p, false})
			default:
				keep = append(keep, p.renewed(now))
				out = append(out, lapse{pk, p, true})
			}
		}
		clear(a.Parts[len(keep):]) // let go of the By maps
		a.Parts = keep
		if len(a.Parts) == 0 {
			a.Parts = nil
		}
		sortParts(a.Parts)
	}
	slices.SortFunc(out, func(x, y lapse) int { return comparePK(x.pk, y.pk) })
	return out
}

// adoptLocked takes what the pools without a life still hold over into
// parts that start over, when the ledger has a PoolLife and PoolRenews:
// from then on they start over like every other part, and as before they
// never end. It returns how many pools it took over.
func (l *Ledger) adoptLocked(now time.Time) int {
	if l.PoolLife <= 0 || !l.PoolRenews {
		return 0
	}
	n := 0
	for sp, s := range l.accounts {
		if l.adoptOneLocked(sp, s, now) {
			n++
		}
	}
	return n
}

// adoptOneLocked takes sp's pool without a life over into a part that
// starts over. Nothing changes for anybody until its first start: the part
// is what the pool was, with what is left and what was drawn as the measure
// of a follow's share, and what each follow drew counted against it. Its
// life counts from now: nothing this writes ends before a whole life went
// by, which is how long a binary from before parts started over may be put
// back (that one gives what is left at a part's end to the relay). The
// measure moves with the money: PoolIn goes to PartsIn and what the
// follows drew from From to By and FromParts, so that a pool without a
// life that the payer gets later (the life switched off for a time) is
// measured by itself when its turn comes.
func (l *Ledger) adoptOneLocked(sp nostr.PubKey, s *Account, now time.Time) bool {
	if s.Pool <= 0 {
		return false
	}
	at := now.Unix()
	p := PoolPart{At: at, Ends: time.Unix(at, 0).Add(l.PoolLife).Unix(), Left: s.Pool}
	hex := sp.Hex()
	var drawn int64
	for f, a := range l.accounts {
		m := a.From[hex]
		if m <= 0 || f == sp {
			continue
		}
		if p.By == nil {
			p.By = map[string]int64{}
		}
		p.By[f.Hex()] = m
		drawn += m
		a.FromParts += m
		delete(a.From, hex)
		if len(a.From) == 0 {
			a.From = nil
		}
	}
	p.In = max(s.PoolIn, s.Pool+drawn)
	// sum(By) is In-Left for every part: what a correction by hand left
	// unexplained counts as nobody's draw and stays in the measure only
	s.PartsIn += s.PoolIn
	s.PoolIn = 0
	s.Pool = 0
	s.Parts = append(s.Parts, p)
	sortParts(s.Parts)
	l.dirty = true
	return true
}

func (l *Ledger) tellLapsed(adopted int, lapsed []lapse) {
	if adopted > 0 {
		log.Printf("pool: %d sponsor pools without a time limit were taken over: what is left in them is open to every follow again every %s, and none of it goes to the relay", adopted, l.PoolLife)
	}
	for _, x := range lapsed {
		span := time.Duration(x.part.Ends-x.part.At) * time.Second
		if x.renewed {
			if l.Renewed != nil {
				l.Renewed(x.pk, x.part)
				continue
			}
			log.Printf("pool: $%.6f of the $%.6f in a part of the sponsor pool of %s were not drawn in %s: they stay in the pool, and every follow can draw its share of them again",
				USD(x.part.Left), USD(x.part.In), x.pk.Hex(), span)
			continue
		}
		if l.Lapse != nil {
			l.Lapse(x.pk, x.part)
			continue
		}
		log.Printf("pool: $%.6f of the $%.6f that %s put into its sponsor pool on %s were not drawn in %s and are the relay's now",
			USD(x.part.Left), USD(x.part.In), x.pk.Hex(), time.Unix(x.part.At, 0).UTC().Format("2006-01-02"), span)
	}
}

// Out is a key whose balance ran out and that is due a reminder of it: the
// N-th since the "out" warning.
type Out struct {
	Key     nostr.PubKey
	N       int
	Account Account
}

// DueOut lists the keys whose balance ran out and that are due a reminder
// of it: the N-th once N times every passed since the "out" warning, up to
// most. A key that missed some, while the relay was down, gets the latest
// one only. Each one listed counts as reminded from now on, so the caller
// sends it right away. A key whose "out" warning predates OutAt gets none.
func (l *Ledger) DueOut(now time.Time, every time.Duration, most int) []Out {
	if every <= 0 || most <= 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Out
	for pk, a := range l.accounts {
		if a.Warned != "out" || a.OutAt == 0 || a.OutNotes >= most || a.Balance > 0 {
			continue
		}
		due := min(int(now.Sub(time.Unix(a.OutAt, 0))/every), most)
		if due <= a.OutNotes {
			continue
		}
		a.OutNotes = due
		l.dirty = true
		out = append(out, Out{Key: pk, N: a.OutNotes, Account: l.copyLocked(a)})
	}
	slices.SortFunc(out, func(x, y Out) int { return strings.Compare(x.Key.Hex(), y.Key.Hex()) })
	return out
}

// Unlinked lists the keys whose last balance warning went out before the
// warnings pointed to the member page's tools, so that they get it once
// more, and marks them as warned with them: the caller sends each one
// right away. A key whose "out" warning predates OutAt gets the day of its
// last own use, the day it ran out, as OutAt, and the reminders it would
// have had since then count as sent, so DueOut goes on with the next one.
func (l *Ledger) Unlinked(every time.Duration, most int) []Out {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Now()
	var out []Out
	for pk, a := range l.accounts {
		if a.Warned == "" || a.Linked {
			continue
		}
		a.Linked = true
		l.dirty = true
		if a.Warned == "out" && a.OutAt == 0 {
			a.OutAt = now.Unix()
			if len(a.Used) > 0 {
				a.OutAt = min(slices.Max(slices.Collect(maps.Keys(a.Used)))*86400, a.OutAt)
			}
			if every > 0 && most > 0 {
				a.OutNotes = min(int(now.Sub(time.Unix(a.OutAt, 0))/every), most)
			}
		}
		out = append(out, Out{Key: pk, Account: l.copyLocked(a)})
	}
	slices.SortFunc(out, func(x, y Out) int { return strings.Compare(x.Key.Hex(), y.Key.Hex()) })
	return out
}

// warnStateLocked is "out" for a spent balance, "low" for one that lasts less
// than LowDays, else "". "out" is not downgraded to "low" until a payment.
func (l *Ledger) warnStateLocked(a *Account, now time.Time) string {
	switch {
	case a.Balance <= 0:
		return "out"
	case a.Warned == "out":
		return "out"
	case l.DaysLeft(*a, now) < l.LowDays:
		return "low"
	}
	return ""
}

// drawLocked debits up to amt of pk's use from its sponsors' pools, in
// proportion to the room each has for pk, and returns what was debited.
// What one sponsor pays comes out of its pool without a life first, then
// out of its parts: those that go to the relay at their end before those
// that stay in the pool, so that as little as can be goes to the relay, and
// among each kind the one that ends first first.
func (l *Ledger) drawLocked(pk nostr.PubKey, amt int64, now time.Time, paid map[nostr.PubKey]int64) int64 {
	sps := l.sponsors[pk]
	rooms := make([]int64, len(sps))
	var total int64
	for i, sp := range sps {
		rooms[i] = l.roomLocked(pk, sp, now)
		total += rooms[i]
	}
	amt = min(amt, total)
	if amt <= 0 {
		return 0
	}
	parts := make([]int64, len(sps))
	left := amt
	for i := range sps {
		parts[i] = min(int64(float64(amt)*float64(rooms[i])/float64(total)), rooms[i], left)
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
		for _, toRelay := range []bool{true, false} {
			for j := range s.Parts {
				if rest == 0 {
					break
				}
				p := &s.Parts[j]
				if p.ToRelay != toRelay {
					continue
				}
				take := min(rest, l.partRoom(sp, p, hex, now))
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
		}
		// rest is 0: parts[i] is no more than the room, which is the sum
		// of what was just taken from
		paid[sp] = parts[i] - rest
		left += rest
	}
	a.Drawn.Add(now, amt-left)
	return amt - left
}

// EverPaid reports whether the key ever had a balance of its own: it paid,
// or it was credited. A key that only ever used what others sponsored
// did not.
func (a Account) EverPaid() bool {
	return a.Balance > 0 || a.Spent > 0 || a.PoolPutIn() > 0 || len(a.Invoices) > 0 || len(a.Payments) > 0
}

// Unpaid is a key that keeps events stored that nobody pays for.
type Unpaid struct {
	Since       time.Time // nobody paid from here on
	Paid        bool      // the key had a balance of its own once (Account.EverPaid)
	StoredBytes int64
}

// Unpaid lists the keys with stored events that nobody has paid for since
// some flush: neither their balance nor a sponsor's pool. A key drops out
// with the first flush that finds its charge covered again, and it is left
// out here from the moment it has a balance or a sponsor has room for it,
// which may be some flushes earlier: whoever removes events by this list
// must never take those of a key that just paid.
func (l *Ledger) Unpaid() map[nostr.PubKey]Unpaid {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Now()
	out := map[nostr.PubKey]Unpaid{}
keys:
	for pk, a := range l.accounts {
		if a.UnpaidSince <= 0 || a.StoredBytes <= 0 || a.Balance > 0 {
			continue
		}
		for _, sp := range l.sponsors[pk] {
			if l.roomLocked(pk, sp, now) > 0 {
				continue keys
			}
		}
		out[pk] = Unpaid{Since: time.Unix(a.UnpaidSince, 0), Paid: a.EverPaid(), StoredBytes: a.StoredBytes}
	}
	return out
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
	Paid int64 `json:"paid_nusd"` // trailing-period payments, for whoever reads the file
	// PartsLeft is what the live parts hold when the file is written: the
	// trust job reads it next to pool_nusd to see who sponsors.
	PartsLeft int64 `json:"pool_parts_left_nusd,omitempty"`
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

// ErrMillisats is what Load answers for a ledger from before the ledger
// counted in dollars.
var ErrMillisats = errors.New("this ledger counts in millisats: turn it into dollars with cmd/todollars first")

// Load replaces the accounts with the saved ledger. A missing file is an
// empty ledger. A ledger that counts in millisats (written before the
// ledger counted in dollars) is refused: read as it is, every balance in it
// would be nothing.
func (l *Ledger) Load(path string) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if bytes.Contains(b, []byte(`"balance_msat"`)) {
		return fmt.Errorf("%s: %w", path, ErrMillisats)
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
