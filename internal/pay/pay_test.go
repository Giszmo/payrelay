package pay

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/billing"
)

type ledger struct {
	mu      sync.Mutex
	credits map[nostr.PubKey]int64
	hashes  map[string]bool
}

func (l *ledger) Credit(pk nostr.PubKey, value int64) { l.CreditInvoice(pk, value, "") }

func (l *ledger) CreditInvoice(pk nostr.PubKey, value int64, hash string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.credits == nil {
		l.credits, l.hashes = map[nostr.PubKey]int64{}, map[string]bool{}
	}
	if hash != "" && l.hashes[hash] {
		return false
	}
	l.hashes[hash] = true
	l.credits[pk] += value
	return true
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
	inv, err := b.Invoice(ctx, pk, 1000, 1000*1000)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := b.Invoice(ctx, pk, 1000, 1000*1000); again.Hash != inv.Hash {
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
		t.Fatalf("credited %d, want the invoice's value of 1000000", got)
	}
}

func TestUnpaidOrForeignPushCreditsNothing(t *testing.T) {
	b, f, l := newBook(t)
	ctx := context.Background()
	pk := nostr.GetPublicKey(nostr.Generate())
	inv, _ := b.Invoice(ctx, pk, 500, 500*1000)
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
	inv, _ := b.Invoice(ctx, pk, 200, 200*1000)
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
	if _, err := b.Invoice(ctx, stranger, 1000, 1000*1000); !errors.Is(err, ErrClosed) {
		t.Fatalf("new key while closed: %v", err)
	}
	if _, err := b.Invoice(ctx, member, 1000, 1000*1000); err != nil {
		t.Fatalf("member top-up while closed: %v", err)
	}
}

func TestInvoiceLimits(t *testing.T) {
	b, _, _ := newBook(t)
	ctx := context.Background()
	pk := nostr.GetPublicKey(nostr.Generate())
	if _, err := b.Invoice(ctx, pk, 5, 5*1000); !errors.Is(err, ErrAmount) {
		t.Fatalf("below min: %v", err)
	}
	if _, err := b.Invoice(ctx, pk, 200_000, 200_000*1000); !errors.Is(err, ErrAmount) {
		t.Fatalf("above max: %v", err)
	}
	b.PerMinute = 3
	for i := range 3 {
		if _, err := b.Invoice(ctx, nostr.GetPublicKey(nostr.Generate()), 100, 100*1000); err != nil {
			t.Fatalf("invoice %d: %v", i, err)
		}
	}
	if _, err := b.Invoice(ctx, nostr.GetPublicKey(nostr.Generate()), 100, 100*1000); !errors.Is(err, ErrBusy) {
		t.Fatalf("over the per-minute cap: %v", err)
	}
}

func TestBookFileSurvivesATornLine(t *testing.T) {
	b, f, l := newBook(t)
	ctx := context.Background()
	pk := nostr.GetPublicKey(nostr.Generate())
	inv, _ := b.Invoice(ctx, pk, 300, 300*1000)
	open2, _ := b.Invoice(ctx, nostr.GetPublicKey(nostr.Generate()), 400, 400*1000)
	f.Settle(inv.Hash)
	b.Settle(ctx, inv.Hash)
	// a crash mid-append leaves half a line
	fh, _ := os.OpenFile(b.Path, os.O_WRONLY|os.O_APPEND, 0)
	fh.WriteString(`{"hash":"` + open2.Hash + `","key":"`)
	fh.Close()
	b2 := &Book{Backend: f, Ledger: l, Path: b.Path}
	if err := b2.Load(); err != nil {
		t.Fatal(err)
	}
	if _, paid, err := b2.Status(inv.Hash); err != nil || !paid {
		t.Fatalf("credited invoice after reload: paid=%v err=%v", paid, err)
	}
	if _, paid, err := b2.Status(open2.Hash); err != nil || paid {
		t.Fatalf("open invoice after reload: paid=%v err=%v", paid, err)
	}
	b2.Settle(ctx, inv.Hash)
	if l.get(pk) != 300_000 {
		t.Fatalf("credited %d", l.get(pk))
	}
}

// review fix: the book's "credited" mark and the ledger were saved at
// different times. Now the ledger records the hash itself, so a book that
// forgot the credit (crash before its append) does not credit again.
func TestBookThatForgotACreditDoesNotCreditTwice(t *testing.T) {
	b, f, l := newBook(t)
	ctx := context.Background()
	pk := nostr.GetPublicKey(nostr.Generate())
	inv, _ := b.Invoice(ctx, pk, 700, 700*1000)
	f.Settle(inv.Hash)
	b.Settle(ctx, inv.Hash)
	// the book file as it was before the credited line reached it
	b2, _, _ := newBook(t)
	b2.Backend, b2.Ledger = f, l
	b2.entries[inv.Hash] = &entry{Hash: inv.Hash, Key: pk.Hex(), Invoice: inv}
	if ok, err := b2.Settle(ctx, inv.Hash); !ok || err != nil {
		t.Fatalf("%v %v", ok, err)
	}
	if l.get(pk) != 700_000 {
		t.Fatalf("credited %d", l.get(pk))
	}
}

func TestCommitFailureLeavesItOpen(t *testing.T) {
	b, f, l := newBook(t)
	ctx := context.Background()
	pk := nostr.GetPublicKey(nostr.Generate())
	inv, _ := b.Invoice(ctx, pk, 100, 100*1000)
	f.Settle(inv.Hash)
	fail := true
	b.Commit = func() error {
		if fail {
			return errors.New("disk full")
		}
		return nil
	}
	if ok, _ := b.Settle(ctx, inv.Hash); ok {
		t.Fatal("reported credited without a durable ledger")
	}
	fail = false
	if ok, _ := b.Settle(ctx, inv.Hash); !ok || l.get(pk) != 100_000 {
		t.Fatalf("retry: %v %d", ok, l.get(pk))
	}
}

// review fix: throwaway keys getting NOTIFY invoices used up the budget the
// member page draws on
func TestInviteFloodDoesNotStarveThePayPage(t *testing.T) {
	b, _, _ := newBook(t)
	b.PerMinute, b.InvitePerMinute = 5, 3
	ctx := context.Background()
	for range 10 {
		b.InviteInvoice(ctx, nostr.GetPublicKey(nostr.Generate()), 100, 100*1000)
	}
	if _, err := b.Invoice(ctx, nostr.GetPublicKey(nostr.Generate()), 100, 100*1000); err != nil {
		t.Fatalf("member page after an invite flood: %v", err)
	}
}

// The member page asks when a credit was saved, to tell whether the trust job
// has seen the payer since. A restart must not forget it.
func TestCreditRemembersWhoAndWhen(t *testing.T) {
	b, f, _ := newBook(t)
	pk := nostr.GetPublicKey(nostr.Generate())
	inv, err := b.Invoice(context.Background(), pk, 1000, 1000*1000)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := b.Credit(inv.Hash); ok {
		t.Fatal("an unpaid invoice has a credit")
	}
	if _, _, ok := b.Credit("nothing"); ok {
		t.Fatal("an unknown invoice has a credit")
	}
	before := time.Now()
	f.Settle(inv.Hash)
	if paid, err := b.Settle(context.Background(), inv.Hash); !paid || err != nil {
		t.Fatalf("settle: %v %v", paid, err)
	}
	who, at, ok := b.Credit(inv.Hash)
	if !ok || who != pk || at.Before(before) || at.After(time.Now()) {
		t.Fatalf("credit: %v %v %v", who.Hex()[:8], at, ok)
	}
	again := &Book{Backend: f, Ledger: b.Ledger, Path: b.Path, Expiry: time.Hour}
	if err := again.Load(); err != nil {
		t.Fatal(err)
	}
	if who, at2, ok := again.Credit(inv.Hash); !ok || who != pk || !at2.Equal(at) {
		t.Fatalf("after a restart: %v %v, want %v", at2, ok, at)
	}
}

// The stats say where a paid invoice was asked for: on the member page or in a
// pay invitation. An invitation's invoice that its key then asks for on the
// page counts for the page.
func TestStatsSayWhereAPaidInvoiceWasAskedFor(t *testing.T) {
	b, f, _ := newBook(t)
	b.InvitePerMinute = 100
	ctx := context.Background()
	page, invited, both, open := nostr.Generate().Public(), nostr.Generate().Public(), nostr.Generate().Public(), nostr.Generate().Public()
	pay := func(bk *Book, inv Invoice, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		f.Settle(inv.Hash)
		if ok, err := bk.Settle(ctx, inv.Hash); !ok || err != nil {
			t.Fatalf("settle: %v %v", ok, err)
		}
	}
	inv, err := b.Invoice(ctx, page, 1000, 1000*1000)
	pay(b, inv, err)
	inv, err = b.InviteInvoice(ctx, invited, 2000, 2000*1000)
	pay(b, inv, err)
	first, err := b.InviteInvoice(ctx, both, 300, 300*1000)
	if err != nil {
		t.Fatal(err)
	}
	inv, err = b.Invoice(ctx, both, 300, 300*1000)
	if inv.Hash != first.Hash {
		t.Fatal("the page did not get the invitation's open invoice")
	}
	pay(b, inv, err)
	// one more invitation nobody pays, yet
	unpaid, err := b.InviteInvoice(ctx, open, 500, 500*1000)
	if err != nil {
		t.Fatal(err)
	}
	s := &b.Stats
	if s.Asked[0].Load() != 2 || s.Asked[1].Load() != 3 {
		t.Fatalf("handed out page %d invitation %d, want 2 and 3", s.Asked[0].Load(), s.Asked[1].Load())
	}
	if s.Paid[0].Load() != 2 || s.PaidSats[0].Load() != 1300 || s.Paid[1].Load() != 1 || s.PaidSats[1].Load() != 2000 {
		t.Fatalf("paid page %d (%d sats) invitation %d (%d sats), want 2 (1300) and 1 (2000)",
			s.Paid[0].Load(), s.PaidSats[0].Load(), s.Paid[1].Load(), s.PaidSats[1].Load())
	}
	// a repeated settle counts nothing more
	b.Settle(ctx, inv.Hash)
	if s.Paid[0].Load() != 2 {
		t.Fatal("a payment was counted twice")
	}
	// where an invoice came from survives a restart
	b2 := &Book{Backend: f, Ledger: b.Ledger, Path: b.Path}
	if err := b2.Load(); err != nil {
		t.Fatal(err)
	}
	pay(b2, unpaid, nil)
	if b2.Stats.Paid[1].Load() != 1 || b2.Stats.Paid[0].Load() != 0 {
		t.Fatalf("after a restart: page %d invitation %d, want 0 and 1", b2.Stats.Paid[0].Load(), b2.Stats.Paid[1].Load())
	}
}

// An invoice credits the dollars it was made for, whatever its sats are
// worth by the time it is paid: the value is kept with the invoice, across
// a restart too.
func TestInvoiceCreditsItsValue(t *testing.T) {
	b, f, l := newBook(t)
	price := 60_000.0
	b.BTCUSD = func() float64 { return price }
	var told [][2]int64
	b.Paid = func(_ nostr.PubKey, sats, value int64) { told = append(told, [2]int64{sats, value}) }
	ctx := context.Background()
	pk := nostr.GetPublicKey(nostr.Generate())
	inv, err := b.Invoice(ctx, pk, 1667, billing.PerUSD) // a dollar at $60,000
	if err != nil || inv.Value != billing.PerUSD || inv.Sats != 1667 {
		t.Fatalf("%+v %v", inv, err)
	}
	// the same sats for another value are another invoice
	if other, _ := b.Invoice(ctx, pk, 1667, billing.PerUSD+1); other.Hash == inv.Hash {
		t.Fatal("an invoice with another value was handed out again")
	}
	if _, err := b.Invoice(ctx, pk, 1667, 0); !errors.Is(err, ErrAmount) {
		t.Fatalf("an invoice worth nothing: %v", err)
	}
	price = 30_000 // the BTC price halves before the payment arrives
	b2 := &Book{Backend: f, Ledger: l, Path: b.Path, BTCUSD: b.BTCUSD, Paid: b.Paid}
	if err := b2.Load(); err != nil {
		t.Fatal(err)
	}
	f.Settle(inv.Hash)
	if ok, err := b2.Settle(ctx, inv.Hash); !ok || err != nil {
		t.Fatalf("%v %v", ok, err)
	}
	if got := l.get(pk); got != billing.PerUSD {
		t.Fatalf("credited %d, want a dollar", got)
	}
	if len(told) != 1 || told[0] != [2]int64{1667, billing.PerUSD} {
		t.Fatalf("told %v", told)
	}
}

// An invoice saved before invoices had a value (by a relay that counted in
// millisats, and not given one by cmd/todollars) is credited with what its
// sats are worth when it is paid, and not at all while nobody knows that.
func TestInvoiceWithoutAValue(t *testing.T) {
	b, f, l := newBook(t)
	ctx := context.Background()
	pk := nostr.GetPublicKey(nostr.Generate())
	inv, err := f.Create(ctx, 1000, "", pk.Hex(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(map[string]any{"hash": inv.Hash, "key": pk.Hex(), "created": time.Now(),
		"invoice": map[string]any{"bolt11": inv.Bolt11, "hash": inv.Hash, "sats": 1000, "expires": inv.Expires}})
	if err := os.WriteFile(b.Path, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Load(); err != nil {
		t.Fatal(err)
	}
	f.Settle(inv.Hash)
	if ok, err := b.Settle(ctx, inv.Hash); ok || !errors.Is(err, ErrNoValue) || l.get(pk) != 0 {
		t.Fatalf("without a price: %v %v, credited %d", ok, err, l.get(pk))
	}
	price := 0.0
	b.BTCUSD = func() float64 { return price }
	if ok, err := b.Settle(ctx, inv.Hash); ok || !errors.Is(err, ErrNoValue) {
		t.Fatalf("with a price of 0: %v %v", ok, err)
	}
	price = 60_000
	if ok, err := b.Settle(ctx, inv.Hash); !ok || err != nil {
		t.Fatalf("%v %v", ok, err)
	}
	if got := l.get(pk); got != 600_000_000 { // 1000 sats at $60,000 are 60 cents
		t.Fatalf("credited %d", got)
	}
}

// An invoice paid while the relay was away is credited when the relay is
// back, also when it expired meanwhile: the payment was in time, and only
// the relay was late to ask. One that was never paid is dropped as before.
func TestPaymentWhileTheRelayWasAwayIsCreditedAfterExpiry(t *testing.T) {
	for name, away := range map[string]time.Duration{
		"back ten minutes after the invoice expired": 70 * time.Minute,
		"back a day later":                           24 * time.Hour,
	} {
		b, f, l := newBook(t)
		now := time.Now()
		b.Now = func() time.Time { return now }
		ctx := context.Background()
		pk, other := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
		inv, _ := b.Invoice(ctx, pk, 200, 200*1000)
		unpaid, _ := b.Invoice(ctx, other, 300, 300*1000)
		f.mu.Lock()
		f.paid[inv.Hash] = true // paid in time, while nobody watched
		f.mu.Unlock()
		// the relay comes back with the book it saved
		now = now.Add(away)
		b2 := &Book{Backend: f, Ledger: l, Path: b.Path, Relay: "test", MinSats: 10, MaxSats: 100_000, Expiry: time.Hour, PerMinute: 100,
			Now: func() time.Time { return now }}
		if err := b2.Load(); err != nil {
			t.Fatal(err)
		}
		rctx, cancel := context.WithCancel(ctx)
		go b2.Run(rctx, 20*time.Millisecond)
		waitFor(t, name+": the credit", func() bool { return l.get(pk) == 200_000 })
		if _, credited, err := b2.Status(inv.Hash); err != nil || !credited {
			t.Errorf("%s: the paid invoice is %v %v in the book", name, credited, err)
		}
		// the unpaid one is dropped an hour after it expired, and not before
		if away > 2*time.Hour {
			waitFor(t, name+": the unpaid invoice dropped", func() bool { _, _, err := b2.Status(unpaid.Hash); return errors.Is(err, ErrUnknown) })
		} else if _, _, err := b2.Status(unpaid.Hash); err != nil {
			t.Errorf("%s: the unpaid invoice is gone ten minutes after it expired: %v", name, err)
		}
		cancel()
		if l.get(other) != 0 {
			t.Errorf("%s: an unpaid invoice was credited", name)
		}
	}
}

// A backend that has no answer keeps an expired invoice in the book for a
// day, so that a node that is down for hours loses nobody's payment, and
// not for longer.
func TestExpiredInvoiceIsKeptWhileTheBackendDoesNotAnswer(t *testing.T) {
	b, f, l := newBook(t)
	now := time.Now()
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	forward := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	b.Now = clock
	down := &downBackend{Fake: f}
	down.set(true)
	b.Backend = down
	ctx := context.Background()
	pk := nostr.GetPublicKey(nostr.Generate())
	inv, _ := b.Invoice(ctx, pk, 200, 200*1000)
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go b.Run(rctx, 10*time.Millisecond)
	forward(3 * time.Hour) // expired two hours ago, and the node does not answer
	time.Sleep(100 * time.Millisecond)
	if _, _, err := b.Status(inv.Hash); err != nil {
		t.Fatalf("dropped without the node's word: %v", err)
	}
	// the node is back and says it was paid
	f.mu.Lock()
	f.paid[inv.Hash] = true
	f.mu.Unlock()
	down.set(false)
	waitFor(t, "the credit once the node answers", func() bool { return l.get(pk) == 200_000 })

	// another one, never paid, with a node that stays down: gone after a day
	inv2, _ := b.Invoice(ctx, pk, 300, 300*1000)
	down.set(true)
	forward(20 * time.Hour)
	time.Sleep(100 * time.Millisecond)
	if _, _, err := b.Status(inv2.Hash); err != nil {
		t.Fatalf("19 hours after it expired: %v", err)
	}
	forward(7 * time.Hour)
	waitFor(t, "the drop after a day", func() bool { _, _, err := b.Status(inv2.Hash); return errors.Is(err, ErrUnknown) })
	if l.get(pk) != 200_000 {
		t.Fatalf("credited %d", l.get(pk))
	}
}

// downBackend is a Fake whose Lookup fails while it is down.
type downBackend struct {
	*Fake
	mu   sync.Mutex
	down bool
}

func (d *downBackend) set(down bool) { d.mu.Lock(); d.down = down; d.mu.Unlock() }

func (d *downBackend) Lookup(ctx context.Context, hash string) (bool, int64, error) {
	d.mu.Lock()
	down := d.down
	d.mu.Unlock()
	if down {
		return false, 0, errors.New("node down")
	}
	return d.Fake.Lookup(ctx, hash)
}
