// Package pay is phase 4: lightning top-ups. It issues invoices for a key,
// remembers which key each one is for, and credits the ledger once when the
// backend reports it paid, whether it hears that pushed (phoenixd's
// websocket) or by polling the invoices still open.
package pay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/billing"
)

// Invoice is one bolt11 invoice the backend issued.
type Invoice struct {
	Bolt11 string `json:"bolt11"`
	Hash   string `json:"hash"`
	Sats   int64  `json:"sats"`
	// Value is what the ledger credits when the invoice is paid, in
	// nano-dollars (billing.PerUSD): set by the book when the invoice is
	// made, so the payer gets the dollars it was shown, whatever the BTC
	// price does until the payment arrives.
	Value   int64     `json:"nusd,omitempty"`
	Expires time.Time `json:"expires"`
}

// Backend is a lightning node that can receive.
type Backend interface {
	Create(ctx context.Context, sats int64, description, externalID string, expiry time.Duration) (Invoice, error)
	// Lookup reports whether the invoice was paid, and how much arrived.
	Lookup(ctx context.Context, hash string) (paid bool, receivedSats int64, err error)
	// Watch calls paid for each payment the node receives until ctx ends.
	// A backend that cannot push returns at once; the book polls instead.
	Watch(ctx context.Context, paid func(hash string)) error
}

// Crediter is the ledger's side of a payment.
type Crediter interface {
	// CreditInvoice credits value nano-dollars once per hash; false if it
	// was before.
	CreditInvoice(pk nostr.PubKey, value int64, hash string) bool
	Known(pk nostr.PubKey) bool
}

var (
	ErrClosed = errors.New("the relay is full and takes no new members right now; existing members can still top up")
	ErrAmount = errors.New("amount out of range")
	// ErrNoValue: an invoice from before invoices had a dollar value was
	// paid while the BTC price is not known. The next poll tries again.
	ErrNoValue = errors.New("no BTC price to value the payment with")
	ErrBusy    = errors.New("too many invoices requested; try again in a minute")
	// ErrCapacity: the node could not receive the payment now, or made no
	// invoice. Book.Full heard why.
	ErrCapacity = errors.New("the lightning node cannot receive this payment right now")
	ErrUnknown  = errors.New("unknown invoice")
)

type entry struct {
	Hash     string    `json:"hash"`
	Key      string    `json:"key"` // hex pubkey credited
	Invoice  Invoice   `json:"invoice"`
	Created  time.Time `json:"created"`
	Credited bool      `json:"credited,omitempty"`
	// At is when the credit was saved. Invoices credited before this field
	// existed have none.
	At time.Time `json:"credited_at,omitzero"`
	// Invite: made for a pay invitation, and never asked for on the member page.
	Invite bool `json:"invite,omitempty"`
}

// Stats count, since the process started, the invoices handed out and the
// payments credited, by where the invoice was asked for: [0] the member page,
// [1] a pay invitation.
type Stats struct {
	Asked, Paid, PaidSats [2]atomic.Int64
}

// Book issues invoices and credits the ledger when they are paid. Every
// change is appended to Path (one JSON line per invoice state), so a restart
// neither forgets an open invoice nor credits a paid one twice; the file is
// compacted on load and when old invoices are pruned.
type Book struct {
	Backend Backend
	Ledger  Crediter
	Path    string
	Relay   string // name in the invoice description
	MinSats int64
	MaxSats int64
	Expiry  time.Duration
	// PerMinute caps the invoices the member page gets per minute, and
	// InvitePerMinute those for NOTIFY invitations, which go to any key that
	// AUTHs: separate budgets, so a flood of throwaway keys cannot take the
	// invoices real payers ask for.
	PerMinute       int
	InvitePerMinute int
	// Closed reports whether new members are refused (capacity).
	Closed func(now time.Time) (bool, time.Time)
	// Full, when set, is told about each invoice not issued because the
	// node could not receive its payment or made no invoice; why is worded
	// for the operator.
	Full func(sats int64, why string)
	// Paid, when set, is told about each credited payment: the sats that
	// arrived and the nano-dollars credited for them.
	Paid func(pk nostr.PubKey, sats, value int64)
	// BTCUSD, when set, is the BTC price in USD now: an invoice saved
	// without a value (made before invoices had one) is credited at it.
	BTCUSD func() float64
	// Name, when set, looks up pk's profile name for the invoice
	// description; ctx ends after NameTimeout. "" falls back to a short npub.
	Name func(ctx context.Context, pk nostr.PubKey) string
	// Commit, when set, makes a credit durable (saves the ledger) before
	// the book records the invoice as credited, so a crash in between
	// loses nothing and the ledger's own record stops a second credit.
	Commit func() error
	Now    func() time.Time
	Stats  Stats

	mu      sync.Mutex
	entries map[string]*entry // by payment hash
	window  time.Time
	issued  [2]int // page, invite
	// compacted is when the file was last rewritten
	compacted time.Time
	// late holds the expired invoices this process asked the backend about
	// once more: see Run
	late map[string]bool
}

func (b *Book) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

// Load reads the saved book (the last line per invoice wins) and compacts
// it; a missing file is an empty book.
func (b *Book) Load() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = map[string]*entry{}
	f, err := os.Open(b.Path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var e entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil || e.Hash == "" {
			continue // a line torn by a crash mid-append
		}
		if old := b.entries[e.Hash]; old != nil && old.Credited {
			continue // never un-credit
		}
		b.entries[e.Hash] = &e
	}
	f.Close()
	if err := sc.Err(); err != nil {
		return err
	}
	return b.compactLocked()
}

// appendLocked records e's current state.
func (b *Book) appendLocked(e *entry) {
	if b.Path == "" {
		return
	}
	line, _ := json.Marshal(e)
	f, err := os.OpenFile(b.Path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err == nil {
		if _, err = f.Write(append(line, '\n')); err == nil {
			err = f.Sync()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		log.Printf("pay: append %s: %v", b.Path, err)
	}
}

// compactLocked rewrites the file with one line per invoice.
func (b *Book) compactLocked() error {
	if b.Path == "" {
		return nil
	}
	var buf bytes.Buffer
	for _, e := range b.entries {
		line, _ := json.Marshal(e)
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return billing.WriteAtomic(b.Path, buf.Bytes())
}

// Invoice returns an invoice for sats that credits pk value nano-dollars
// when it is paid, for the member page. An open invoice for the same key,
// amount and value with at least half its time left is handed out again. A
// backend that is a Receiver is asked first whether the payment would
// arrive; if not, the answer is ErrCapacity.
func (b *Book) Invoice(ctx context.Context, pk nostr.PubKey, sats, value int64) (Invoice, error) {
	return b.invoice(ctx, pk, sats, value, 0, b.PerMinute)
}

// InviteInvoice is Invoice for a NOTIFY invitation, on its own budget.
func (b *Book) InviteInvoice(ctx context.Context, pk nostr.PubKey, sats, value int64) (Invoice, error) {
	return b.invoice(ctx, pk, sats, value, 1, b.InvitePerMinute)
}

func (b *Book) invoice(ctx context.Context, pk nostr.PubKey, sats, value int64, budget, perMinute int) (Invoice, error) {
	if sats < b.MinSats || (b.MaxSats > 0 && sats > b.MaxSats) || value <= 0 {
		return Invoice{}, fmt.Errorf("%w: %d to %d sats", ErrAmount, b.MinSats, b.MaxSats)
	}
	now := b.now()
	if b.Closed != nil && !b.Ledger.Known(pk) {
		if closed, _ := b.Closed(now); closed {
			return Invoice{}, ErrClosed
		}
	}
	b.mu.Lock()
	if b.entries == nil {
		b.entries = map[string]*entry{}
	}
	var open *entry
	for _, e := range b.entries {
		if e.Key == pk.Hex() && e.Invoice.Sats == sats && e.Invoice.Value == value && !e.Credited && e.Invoice.Expires.Sub(now) > b.Expiry/2 {
			open = e
			break
		}
	}
	if now.Sub(b.window) >= time.Minute {
		b.window, b.issued = now, [2]int{}
	}
	// the budget also bounds how often the node is asked what it can receive
	if perMinute > 0 && b.issued[budget] >= perMinute {
		b.mu.Unlock()
		return Invoice{}, ErrBusy
	}
	b.issued[budget]++
	b.mu.Unlock()

	// asked for every invoice, an open one handed out again included: what
	// the node could receive when it was made may be gone
	if r, ok := b.Backend.(Receiver); ok {
		if err := r.Receivable(ctx, sats); err != nil {
			return Invoice{}, b.full(ctx, sats, err)
		}
	}
	if open != nil {
		b.mu.Lock()
		// an invitation's invoice asked for again on the member page is the
		// page's from here on: that is where its payer went
		if open.Invite && budget == 0 && !open.Credited {
			open.Invite = false
			b.appendLocked(open)
		}
		inv := open.Invoice
		b.mu.Unlock()
		b.Stats.Asked[budget].Add(1)
		return inv, nil
	}
	desc := fmt.Sprintf("%s: $%.2f prepaid for %s", b.Relay, billing.USD(value), b.label(ctx, pk))
	inv, err := b.Backend.Create(ctx, sats, desc, pk.Hex(), b.Expiry)
	if err != nil {
		return Invoice{}, b.full(ctx, sats, fmt.Errorf("the lightning node made no invoice: %w", err))
	}
	inv.Value = value
	b.mu.Lock()
	e := &entry{Hash: inv.Hash, Key: pk.Hex(), Invoice: inv, Created: now, Invite: budget == 1}
	b.entries[inv.Hash] = e
	b.appendLocked(e)
	b.mu.Unlock()
	b.Stats.Asked[budget].Add(1)
	return inv, nil
}

// full reports an invoice the node's state refused and returns ErrCapacity.
// A request its caller gave up on says nothing about the node; one that ran
// out of time does, since it was the node that took too long.
func (b *Book) full(ctx context.Context, sats int64, why error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	if b.Full != nil {
		b.Full(sats, why.Error())
	}
	return fmt.Errorf("%w: %v", ErrCapacity, why)
}

// Status reports whether the invoice was credited.
func (b *Book) Status(hash string) (Invoice, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.entries[hash]
	if e == nil {
		return Invoice{}, false, ErrUnknown
	}
	return e.Invoice, e.Credited, nil
}

// Credit reports the key a credited invoice went to and when its credit
// was saved; ok is false for an invoice that is unknown or not credited.
func (b *Book) Credit(hash string) (pk nostr.PubKey, at time.Time, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.entries[hash]
	if e == nil || !e.Credited {
		return pk, at, false
	}
	pk, err := nostr.PubKeyFromHex(e.Key)
	return pk, e.At, err == nil
}

// Settle checks the invoice with the backend and credits it if it is paid
// and not credited yet. The backend's word decides, never the caller's, so a
// forged push or a replayed one changes nothing.
func (b *Book) Settle(ctx context.Context, hash string) (bool, error) {
	b.mu.Lock()
	e := b.entries[hash]
	if e == nil {
		b.mu.Unlock()
		return false, ErrUnknown // not ours: a payment to the node for something else
	}
	if e.Credited {
		b.mu.Unlock()
		return true, nil
	}
	b.mu.Unlock()
	paid, _, err := b.Backend.Lookup(ctx, hash)
	if err != nil || !paid {
		return false, err
	}
	pk, err := nostr.PubKeyFromHex(e.Key)
	if err != nil {
		return false, err
	}
	b.mu.Lock()
	if e.Credited { // a concurrent Settle won
		b.mu.Unlock()
		return true, nil
	}
	// what the invoice was worth when it was made: the node's receive fees
	// and what the BTC price did since are the operator's
	value := e.Invoice.Value
	if value <= 0 && b.BTCUSD != nil {
		value = billing.FromSats(e.Invoice.Sats, b.BTCUSD())
	}
	if value <= 0 {
		b.mu.Unlock()
		return false, ErrNoValue
	}
	e.Invoice.Value = value
	fresh := b.Ledger.CreditInvoice(pk, value, hash)
	if b.Commit != nil {
		if err := b.Commit(); err != nil {
			b.mu.Unlock()
			return false, fmt.Errorf("saving the credit: %w", err) // retried by the next poll; the ledger will not credit twice
		}
	}
	e.Credited, e.At = true, b.now()
	b.appendLocked(e)
	from := 0
	if e.Invite {
		from = 1
	}
	b.mu.Unlock()
	if fresh {
		b.Stats.Paid[from].Add(1)
		b.Stats.PaidSats[from].Add(e.Invoice.Sats)
		log.Printf("pay: credited $%.4f for %d sats to %s (%s)", billing.USD(value), e.Invoice.Sats, e.Key, hash)
		if b.Paid != nil {
			b.Paid(pk, e.Invoice.Sats, value)
		}
	}
	return true, nil
}

// Run settles invoices as the backend reports them and polls the open ones
// every poll, which catches payments a dropped websocket missed. Invoices
// that expired unpaid are dropped an hour later.
//
// An invoice can be paid in time and the relay not hear of it before it
// expired: the relay was down, or its node did not answer. So an expired
// invoice is asked about once more by every process that finds it in the
// book, and again before it is dropped, and it is only dropped on the
// backend's word that it was not paid, or after a day without an answer.
func (b *Book) Run(ctx context.Context, poll time.Duration) {
	go func() {
		for ctx.Err() == nil {
			err := b.Backend.Watch(ctx, func(hash string) {
				if _, err := b.Settle(ctx, hash); err != nil && !errors.Is(err, ErrUnknown) {
					log.Printf("pay: settle %s: %v", hash, err)
				}
			})
			if err == nil {
				return // the backend does not push
			}
			if ctx.Err() == nil {
				log.Printf("pay: watch: %v (reconnecting)", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}()
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := b.now()
		var open, last []string
		giveUp := map[string]bool{}
		b.mu.Lock()
		if b.late == nil {
			b.late = map[string]bool{}
		}
		n := len(b.entries)
		for h, e := range b.entries {
			switch {
			case e.Credited && now.Sub(e.Created) > 30*24*time.Hour:
				delete(b.entries, h) // kept a while so a late duplicate push is still recognized
				delete(b.late, h)
			case e.Credited:
			case now.Sub(e.Invoice.Expires) > time.Hour:
				last = append(last, h)
				// a backend that has no answer for a day will not have one
				giveUp[h] = now.Sub(e.Invoice.Expires) > 25*time.Hour
			case now.Before(e.Invoice.Expires.Add(5 * time.Minute)):
				open = append(open, h) // an expired invoice cannot be paid any more
			case !b.late[h]:
				b.late[h] = true
				open = append(open, h)
			}
		}
		b.mu.Unlock()
		// before an unpaid invoice is dropped: was it paid after all?
		for _, h := range last {
			paid, err := b.Settle(ctx, h)
			if err != nil && !giveUp[h] {
				log.Printf("pay: last look at %s: %v (kept)", h, err)
				continue
			}
			if !paid {
				b.mu.Lock()
				if e := b.entries[h]; e != nil && !e.Credited {
					delete(b.entries, h)
					delete(b.late, h)
				}
				b.mu.Unlock()
			}
		}
		b.mu.Lock()
		if len(b.entries) < n && now.Sub(b.compacted) > 10*time.Minute {
			b.compacted = now
			if err := b.compactLocked(); err != nil {
				log.Printf("pay: compact %s: %v", b.Path, err)
			}
		}
		b.mu.Unlock()
		for _, h := range open {
			if _, err := b.Settle(ctx, h); err != nil {
				log.Printf("pay: poll %s: %v", h, err)
			}
		}
	}
}
