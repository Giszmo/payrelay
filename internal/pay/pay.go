// Package pay is phase 4: lightning top-ups. It issues invoices for a key,
// remembers which key each one is for, and credits the ledger once when the
// backend reports it paid, whether it hears that pushed (phoenixd's
// websocket) or by polling the invoices still open.
package pay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/billing"
)

// Invoice is one bolt11 invoice the backend issued.
type Invoice struct {
	Bolt11  string    `json:"bolt11"`
	Hash    string    `json:"hash"`
	Sats    int64     `json:"sats"`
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
	Credit(pk nostr.PubKey, msat int64)
	Known(pk nostr.PubKey) bool
}

var (
	ErrClosed  = errors.New("the relay is full and takes no new members right now; existing members can still top up")
	ErrAmount  = errors.New("amount out of range")
	ErrBusy    = errors.New("too many invoices requested; try again in a minute")
	ErrUnknown = errors.New("unknown invoice")
)

type entry struct {
	Key      string    `json:"key"` // hex pubkey credited
	Invoice  Invoice   `json:"invoice"`
	Created  time.Time `json:"created"`
	Credited bool      `json:"credited,omitempty"`
}

// Book issues invoices and credits the ledger when they are paid. State is
// saved to Path after every change, so a restart neither forgets an open
// invoice nor credits a paid one twice.
type Book struct {
	Backend Backend
	Ledger  Crediter
	Path    string
	Relay   string // name in the invoice description
	MinSats int64
	MaxSats int64
	Expiry  time.Duration
	// PerMinute caps the invoices issued per minute (NOTIFY invitations are
	// sent to any key that AUTHs, so a key flood must not flood the node).
	PerMinute int
	// Closed reports whether new members are refused (capacity).
	Closed func(now time.Time) (bool, time.Time)
	// Paid, when set, is told about each credited payment.
	Paid func(pk nostr.PubKey, sats int64)
	Now  func() time.Time

	mu      sync.Mutex
	entries map[string]*entry // by payment hash
	window  time.Time
	issued  int
}

func (b *Book) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

// Load reads the saved book; a missing file is an empty one.
func (b *Book) Load() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = map[string]*entry{}
	data, err := os.ReadFile(b.Path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &b.entries)
}

func (b *Book) saveLocked() {
	if b.Path == "" {
		return
	}
	data, err := json.MarshalIndent(b.entries, "", " ")
	if err == nil {
		err = billing.WriteAtomic(b.Path, data)
	}
	if err != nil {
		log.Printf("pay: save %s: %v", b.Path, err)
	}
}

// Invoice returns an invoice for sats to credit pk. An open invoice for the
// same key and amount with at least half its time left is handed out again.
func (b *Book) Invoice(ctx context.Context, pk nostr.PubKey, sats int64) (Invoice, error) {
	if sats < b.MinSats || (b.MaxSats > 0 && sats > b.MaxSats) {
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
	for _, e := range b.entries {
		if e.Key == pk.Hex() && e.Invoice.Sats == sats && !e.Credited && e.Invoice.Expires.Sub(now) > b.Expiry/2 {
			b.mu.Unlock()
			return e.Invoice, nil
		}
	}
	if now.Sub(b.window) >= time.Minute {
		b.window, b.issued = now, 0
	}
	if b.PerMinute > 0 && b.issued >= b.PerMinute {
		b.mu.Unlock()
		return Invoice{}, ErrBusy
	}
	b.issued++
	b.mu.Unlock()

	desc := fmt.Sprintf("%s: %d sats prepaid for %s", b.Relay, sats, pk.Hex()[:16])
	inv, err := b.Backend.Create(ctx, sats, desc, pk.Hex(), b.Expiry)
	if err != nil {
		return Invoice{}, err
	}
	b.mu.Lock()
	b.entries[inv.Hash] = &entry{Key: pk.Hex(), Invoice: inv, Created: now}
	b.saveLocked()
	b.mu.Unlock()
	return inv, nil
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
	e.Credited = true
	// the invoiced amount: the node's receive fees are the operator's cost
	b.Ledger.Credit(pk, e.Invoice.Sats*1000)
	b.saveLocked()
	b.mu.Unlock()
	log.Printf("pay: credited %d sats to %s (%s)", e.Invoice.Sats, e.Key, hash)
	if b.Paid != nil {
		b.Paid(pk, e.Invoice.Sats)
	}
	return true, nil
}

// Run settles invoices as the backend reports them and polls the open ones
// every poll, which catches payments a dropped websocket missed. Invoices
// that expired unpaid are checked once more and dropped after a day.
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
		var open []string
		b.mu.Lock()
		for h, e := range b.entries {
			switch {
			case e.Credited && now.Sub(e.Created) > 30*24*time.Hour:
				delete(b.entries, h) // kept a while so a late duplicate push is still recognized
			case !e.Credited && now.Sub(e.Invoice.Expires) > 24*time.Hour:
				delete(b.entries, h)
			case !e.Credited:
				open = append(open, h)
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
