package pay

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

type ledger struct {
	mu      sync.Mutex
	credits map[nostr.PubKey]int64
}

func (l *ledger) Credit(pk nostr.PubKey, msat int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.credits == nil {
		l.credits = map[nostr.PubKey]int64{}
	}
	l.credits[pk] += msat
}

func (l *ledger) Known(pk nostr.PubKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.credits[pk] > 0
}

func (l *ledger) get(pk nostr.PubKey) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.credits[pk]
}

func newBook(t *testing.T) (*Book, *Fake, *ledger) {
	f := &Fake{}
	l := &ledger{}
	b := &Book{Backend: f, Ledger: l, Path: filepath.Join(t.TempDir(), "invoices.json"), Relay: "test",
		MinSats: 10, MaxSats: 100_000, Expiry: time.Hour, PerMinute: 100}
	if err := b.Load(); err != nil {
		t.Fatal(err)
	}
	return b, f, l
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for range 200 {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestPaymentCreditsOnce(t *testing.T) {
	b, f, l := newBook(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.Run(ctx, time.Hour)
	pk := nostr.GetPublicKey(nostr.Generate())
	inv, err := b.Invoice(ctx, pk, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := b.Invoice(ctx, pk, 1000); again.Hash != inv.Hash {
		t.Fatal("an open invoice for the same key and amount was not reused")
	}
	waitFor(t, "watcher", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.watches) > 0 })
	f.Settle(inv.Hash)
	waitFor(t, "credit", func() bool { return l.get(pk) == 1_000_000 })
	// a repeated push, a poll and a restart credit nothing more
	f.Settle(inv.Hash)
	b.Settle(ctx, inv.Hash)
	b2 := &Book{Backend: f, Ledger: l, Path: b.Path}
	if err := b2.Load(); err != nil {
		t.Fatal(err)
	}
	if ok, err := b2.Settle(ctx, inv.Hash); !ok || err != nil {
		t.Fatalf("reloaded book: %v %v", ok, err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := l.get(pk); got != 1_000_000 {
		t.Fatalf("credited %d msat, want 1000000", got)
	}
}

func TestUnpaidOrForeignPushCreditsNothing(t *testing.T) {
	b, f, l := newBook(t)
	ctx := context.Background()
	pk := nostr.GetPublicKey(nostr.Generate())
	inv, _ := b.Invoice(ctx, pk, 500)
	// a push the node did not confirm (forged webhook, early poll)
	if ok, _ := b.Settle(ctx, inv.Hash); ok || l.get(pk) != 0 {
		t.Fatal("credited an unpaid invoice")
	}
	if _, err := b.Settle(ctx, "beef"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("foreign hash: %v", err)
	}
	other, _ := f.Create(ctx, 99, "", "", time.Hour) // paid to the node, not through the book
	f.Settle(other.Hash)
	if _, err := b.Settle(ctx, other.Hash); !errors.Is(err, ErrUnknown) {
		t.Fatalf("payment the book never issued: %v", err)
	}
}

func TestPollingCatchesAMissedPush(t *testing.T) {
	b, f, l := newBook(t)
	ctx := context.Background()
	pk := nostr.GetPublicKey(nostr.Generate())
	inv, _ := b.Invoice(ctx, pk, 200)
	f.mu.Lock()
	f.paid[inv.Hash] = true // paid while nobody watched
	f.mu.Unlock()
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go b.Run(rctx, 20*time.Millisecond)
	waitFor(t, "polled credit", func() bool { return l.get(pk) == 200_000 })
}

func TestClosedSignupsStillTakeTopUps(t *testing.T) {
	b, _, l := newBook(t)
	b.Closed = func(time.Time) (bool, time.Time) { return true, time.Now().Add(time.Hour) }
	ctx := context.Background()
	member, stranger := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	l.Credit(member, 1)
	if _, err := b.Invoice(ctx, stranger, 1000); !errors.Is(err, ErrClosed) {
		t.Fatalf("new key while closed: %v", err)
	}
	if _, err := b.Invoice(ctx, member, 1000); err != nil {
		t.Fatalf("member top-up while closed: %v", err)
	}
}

func TestInvoiceLimits(t *testing.T) {
	b, _, _ := newBook(t)
	ctx := context.Background()
	pk := nostr.GetPublicKey(nostr.Generate())
	if _, err := b.Invoice(ctx, pk, 5); !errors.Is(err, ErrAmount) {
		t.Fatalf("below min: %v", err)
	}
	if _, err := b.Invoice(ctx, pk, 200_000); !errors.Is(err, ErrAmount) {
		t.Fatalf("above max: %v", err)
	}
	b.PerMinute = 3
	for i := range 3 {
		if _, err := b.Invoice(ctx, nostr.GetPublicKey(nostr.Generate()), 100); err != nil {
			t.Fatalf("invoice %d: %v", i, err)
		}
	}
	if _, err := b.Invoice(ctx, nostr.GetPublicKey(nostr.Generate()), 100); !errors.Is(err, ErrBusy) {
		t.Fatalf("over the per-minute cap: %v", err)
	}
}
