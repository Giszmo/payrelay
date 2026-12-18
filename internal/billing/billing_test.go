package billing

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
)

func key() nostr.PubKey { return nostr.GetPublicKey(nostr.Generate()) }

func newTestLedger() (*Ledger, *time.Time) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	l := NewLedger(testPrices())
	l.Share = 0 // payments are all balance, unless a test is about the pool
	l.Now = func() time.Time { return now }
	return l, &now
}

// testPrices: 2000 nano-dollars per MB served, 10 per query, 1 per ms of
// work, 20000 per MB stored for a period. The tests count in those units.
func testPrices() Prices {
	return Prices{StoredMBMonth: 0.00002, ServedGB: 0.002, CoreHour: 0.0036, QueryCPU: 10 * time.Millisecond, Markup: 1}
}

func TestCostCarriesFractions(t *testing.T) {
	// 100 bytes at 2000 nano-dollars per MB is 0.2 of one
	if f := testPrices().Price(Usage{Served: 100}, 0, 0); f < 0.1999 || f > 0.2001 {
		t.Fatalf("got %v nano-dollars", f)
	}
	l, _ := newTestLedger()
	pk := key()
	l.Credit(pk, 1000)
	for range 10 {
		l.Served(pk, 100)
		l.Flush()
	}
	if a, _ := l.Account(pk); a.Spent != 2 {
		t.Fatalf("ten flushes of 0.2 nano-dollars spent %d, want 2", a.Spent)
	}
}

func TestT1PaysOwnUseAndLapses(t *testing.T) {
	l, _ := newTestLedger()
	pk := key()
	if l.Tier(pk) != gate.T3 {
		t.Fatal("unknown key not T3")
	}
	l.Credit(pk, 50)
	if l.Tier(pk) != gate.T1 {
		t.Fatal("a payment does not make T1 at once")
	}
	l.Queried(pk, 0)         // 10
	l.Served(pk, 10_000_000) // 20000
	cs := l.Flush()
	if len(cs) != 1 || cs[0].Amount != 20_010 || cs[0].Paid[pk] != 20_010 || cs[0].Unpaid != 0 {
		t.Fatalf("charges %+v", cs)
	}
	a, _ := l.Account(pk)
	if a.Balance != 50-20_010 || a.Spent != 20_010 {
		t.Fatalf("account %+v", a)
	}
	if l.Tier(pk) != gate.T3 {
		t.Fatal("overdrawn key still T1")
	}
	// once overdrawn, its use is not debited further
	l.Queried(pk, 0)
	cs = l.Flush()
	if cs[0].Unpaid != 10 {
		t.Fatalf("overdrawn use: %+v", cs[0])
	}
	if b, _ := l.Account(pk); b.Balance != a.Balance {
		t.Fatal("overdrawn balance moved")
	}
}

// Leo's rule: of 1000 sats paid, 500 are the payer's and 500 sponsor its
// follows, none of whom may take more than 50.
func TestPaymentSplitsBetweenBalanceAndPool(t *testing.T) {
	l, _ := newTestLedger()
	l.Share, l.MaxDraw = DefaultShare, DefaultMaxDraw
	alice, f := key(), key()
	l.Credit(alice, 1_000_000)
	a, _ := l.Account(alice)
	if a.Balance != 500_000 || a.Pool != 500_000 || a.PoolIn != 500_000 {
		t.Fatalf("1000 sats paid: %+v", a)
	}
	l.SetSponsors(Sponsors{f: {alice}})
	if l.Tier(f) != gate.T2 {
		t.Fatal("a payer's follow is not T2")
	}
	l.Use(f, Usage{Queries: 4000}) // 40 sats
	if cs := l.Flush(); cs[0].Paid[alice] != 40_000 || cs[0].Unpaid != 0 {
		t.Fatalf("draw %+v", cs[0])
	}
	// the follow's use comes out of the pool, never out of the payer's balance
	if a, _ := l.Account(alice); a.Balance != 500_000 || a.Pool != 460_000 || a.PoolIn != 500_000 {
		t.Fatalf("after the draw: %+v", a)
	}
	l.Use(f, Usage{Queries: 4000}) // 40 more: only 10 are left of its 50
	if cs := l.Flush(); cs[0].Paid[alice] != 10_000 || cs[0].Unpaid != 30_000 {
		t.Fatalf("capped draw %+v", cs[0])
	}
	if l.Tier(f) != gate.T3 {
		t.Fatal("a follow that drew its 10% is not T3")
	}
	// time does not renew the cap, a new payment does: 10% of 1000 in the pool
	l.Now = func() time.Time { return time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC) }
	if l.Tier(f) != gate.T3 {
		t.Fatal("the cap came back with time")
	}
	l.Credit(alice, 1_000_000)
	if l.Tier(f) != gate.T2 {
		t.Fatal("a top-up did not raise the follow's cap")
	}
	l.Use(f, Usage{Queries: 9000}) // 90 sats: 50 more fit
	if cs := l.Flush(); cs[0].Paid[alice] != 50_000 || cs[0].Unpaid != 40_000 {
		t.Fatalf("draw after the top-up %+v", cs[0])
	}
	if fa, _ := l.Account(f); fa.From[alice.Hex()] != 100_000 || fa.Balance != 0 {
		t.Fatalf("follow %+v", fa)
	}
}

// every follow draws on the same pool, and together they cannot take more
// than is in it
func TestAllFollowsShareOnePool(t *testing.T) {
	l, _ := newTestLedger()
	l.Share, l.MaxDraw = 0.5, 0.1
	alice := key()
	l.Credit(alice, 1_000_000) // pool 500 sats, 50 per follow
	fs := make([]nostr.PubKey, 12)
	sp := Sponsors{}
	for i := range fs {
		fs[i] = key()
		sp[fs[i]] = []nostr.PubKey{alice}
	}
	l.SetSponsors(sp)
	for _, f := range fs {
		l.Use(f, Usage{Queries: 6000}) // 60 sats each, 720 in all
	}
	var paid, unpaid int64
	for _, c := range l.Flush() {
		if c.Paid[alice] > 50_000 {
			t.Errorf("one follow drew %d units, over its 10%%", c.Paid[alice])
		}
		paid += c.Paid[alice]
		unpaid += c.Unpaid
	}
	if paid != 500_000 || unpaid != 220_000 {
		t.Fatalf("paid %d unpaid %d", paid, unpaid)
	}
	if a, _ := l.Account(alice); a.Pool != 0 || a.Balance != 500_000 {
		t.Fatalf("payer %+v", a)
	}
	for _, f := range fs {
		if l.Tier(f) != gate.T3 {
			t.Fatal("a follow of an empty pool is not T3")
		}
	}
}

// a key several payers follow draws on all their pools, by the room each
// has for it
func TestT2DrawsFromSeveralPools(t *testing.T) {
	l, _ := newTestLedger()
	l.Share, l.MaxDraw = 0.5, 0.1
	alice, bob, f := key(), key(), key()
	l.Credit(alice, 400_000) // pool 200 sats, 20 for f
	l.Credit(bob, 200_000)   // pool 100 sats, 10 for f
	l.SetSponsors(Sponsors{f: {alice, bob, alice}})
	l.Use(f, Usage{Queries: 900}) // 9 sats
	cs := l.Flush()
	if cs[0].Paid[alice] != 6000 || cs[0].Paid[bob] != 3000 || cs[0].Unpaid != 0 {
		t.Fatalf("split %+v", cs[0])
	}
	l.Use(f, Usage{Queries: 3000}) // 30 sats: 21 are left
	cs = l.Flush()
	if cs[0].Paid[alice] != 14_000 || cs[0].Paid[bob] != 7_000 || cs[0].Unpaid != 9_000 {
		t.Fatalf("capped draw %+v", cs[0])
	}
	if l.Tier(f) != gate.T3 {
		t.Fatal("T2 with its caps drawn is not T3")
	}
}

// odd amounts: nothing is lost to rounding and no pool goes below zero
func TestDrawRoundingStaysInsideTheRooms(t *testing.T) {
	l, _ := newTestLedger()
	l.Share, l.MaxDraw = 0.5, 0.1
	a, b, c, f := key(), key(), key(), key()
	l.Credit(a, 60)  // pool 30, 3 for f
	l.Credit(b, 60)  // pool 30, 3 for f
	l.Credit(c, 140) // pool 70, 7 for f
	l.SetSponsors(Sponsors{f: {a, b, c}})
	l.Served(f, 5000) // 10 units of 13 units room
	cs := l.Flush()
	sum := cs[0].Paid[a] + cs[0].Paid[b] + cs[0].Paid[c]
	if sum != 10 || cs[0].Unpaid != 0 || cs[0].Paid[a] > 3 || cs[0].Paid[b] > 3 || cs[0].Paid[c] > 7 {
		t.Fatalf("%+v", cs[0])
	}
	l.Served(f, 5000) // 10 more: 3 fit
	cs = l.Flush()
	if got := cs[0].Paid[a] + cs[0].Paid[b] + cs[0].Paid[c]; got != 3 || cs[0].Unpaid != 7 {
		t.Fatalf("%+v", cs[0])
	}
	fa, _ := l.Account(f)
	for pk, want := range map[nostr.PubKey]int64{a: 3, b: 3, c: 7} {
		acct, _ := l.Account(pk)
		if fa.From[pk.Hex()] != want || acct.Pool != acct.PoolIn-want {
			t.Fatalf("drew %d of its %d, pool %d of %d", fa.From[pk.Hex()], want, acct.Pool, acct.PoolIn)
		}
	}
}

// the units that rounding leaves over goes to a sponsor that still has room,
// never to one that is full
func TestDrawRemainderSkipsFullSponsors(t *testing.T) {
	for _, draw := range []int{1, 2, 3, 4, 5} {
		l, _ := newTestLedger()
		l.Share, l.MaxDraw = 0.5, 0.1
		a, b, c, f := key(), key(), key(), key()
		l.Credit(a, 20) // pool 10, 1 for f
		l.Credit(b, 20) // 1 for f
		l.Credit(c, 60) // pool 30, 3 for f
		l.SetSponsors(Sponsors{f: {a, b, c}})
		l.Served(f, 500*draw) // draw units
		cs := l.Flush()
		want := int64(min(draw, 5))
		if got := cs[0].Paid[a] + cs[0].Paid[b] + cs[0].Paid[c]; got != want || cs[0].Unpaid != int64(draw)-want {
			t.Fatalf("draw %d: %+v", draw, cs[0])
		}
		if cs[0].Paid[a] > 1 || cs[0].Paid[b] > 1 || cs[0].Paid[c] > 3 {
			t.Fatalf("draw %d overdrew a sponsor's room: %+v", draw, cs[0])
		}
	}
}

func TestCreditRounding(t *testing.T) {
	l, _ := newTestLedger()
	l.Share = 0.5
	pk := key()
	l.Credit(pk, 1001) // the odd units is the payer's
	if a, _ := l.Account(pk); a.Balance != 501 || a.Pool != 500 || a.PoolIn != 500 {
		t.Fatalf("1001 units: %+v", a)
	}
	l.Credit(pk, 1) // too small to share
	if a, _ := l.Account(pk); a.Balance != 502 || a.Pool != 500 {
		t.Fatalf("1 units: %+v", a)
	}
	l.Credit(pk, -100) // a correction comes off the balance alone
	if a, _ := l.Account(pk); a.Balance != 402 || a.Pool != 500 || a.PoolIn != 500 {
		t.Fatalf("-100 units: %+v", a)
	}
}

// a top-up evens out an overdrawn balance before it is split, so the payer
// can write again and does not sponsor others while locked out itself
func TestTopUpCoversDebtFirst(t *testing.T) {
	l, _ := newTestLedger()
	l.Share = 0.5
	pk := key()
	l.Credit(pk, 2)           // 1 units balance, 1 pool
	l.Served(pk, 150_000_000) // 300 sats: balance 1 - 300000
	l.Flush()
	if a, _ := l.Account(pk); a.Balance != 1-300_000 || l.Tier(pk) != gate.T3 {
		t.Fatalf("overdrawn: %+v", a)
	}
	l.Credit(pk, 500_000)
	a, _ := l.Account(pk)
	// 299999 even out the debt; of the other 200001, 100000 go to the pool
	if l.Tier(pk) != gate.T1 || a.Balance != 100_001 || a.Pool != 1+100_000 || a.PoolIn != a.Pool {
		t.Fatalf("after a 500 sat top-up on a 300 sat debt: %+v", a)
	}
	l.Credit(pk, 100) // no debt now: split as usual
	if b, _ := l.Account(pk); b.Pool != a.Pool+50 {
		t.Fatalf("%+v", b)
	}
}

// a pool was paid for, so it sponsors on when its payer's own balance is
// gone; and a payer with a balance pays its own use, never from a pool
func TestPoolOutlastsItsPayersBalance(t *testing.T) {
	l, _ := newTestLedger()
	l.Share, l.MaxDraw = 0.5, 0.1
	alice, bob := key(), key()
	l.Credit(alice, 100_000) // 50 sats balance, 50 pool
	l.Credit(bob, 20)        // 10 units balance
	l.SetSponsors(Sponsors{bob: {alice}, alice: {alice}})
	l.Queried(bob, 0) // 10 units from bob's own balance
	if cs := l.Flush(); cs[0].Paid[bob] != 10 || len(cs[0].Paid) != 1 {
		t.Fatalf("a payer's own use: %+v", cs[0])
	}
	if l.Tier(bob) != gate.T2 {
		t.Fatal("a lapsed payer a member follows is not T2")
	}
	l.Served(alice, 30_000_000) // 60 sats: alice is overdrawn
	l.Flush()
	if l.Tier(alice) != gate.T3 {
		t.Fatal("a key drew on its own pool")
	}
	if l.Tier(bob) != gate.T2 {
		t.Fatal("the pool died with its payer's balance")
	}
	l.Queried(bob, 0)
	cs := l.Flush()
	if len(cs) != 1 || cs[0].Paid[alice] != 10 {
		t.Fatalf("draw on a lapsed payer's pool: %+v", cs)
	}
	if a, _ := l.Account(alice); a.Pool != 50_000-10 || a.Balance >= 0 {
		t.Fatalf("alice %+v", a)
	}
}

// with no share, payments are all balance and nobody is sponsored
func TestNoShareNoSponsoring(t *testing.T) {
	l, _ := newTestLedger()
	l.Share = 0
	alice, f := key(), key()
	l.Credit(alice, 1000)
	l.SetSponsors(Sponsors{f: {alice}})
	if a, _ := l.Account(alice); a.Balance != 1000 || a.Pool != 0 {
		t.Fatalf("%+v", a)
	}
	if l.Tier(f) != gate.T3 {
		t.Fatal("sponsored without a pool")
	}
}

func TestSaveLoadKeepsPoolsAndDraws(t *testing.T) {
	l, _ := newTestLedger()
	l.Share, l.MaxDraw = 0.5, 0.1
	alice, f := key(), key()
	l.Credit(alice, 100_000)
	l.SetSponsors(Sponsors{f: {alice}})
	l.Use(f, Usage{Queries: 300}) // 3 sats
	l.Flush()
	path := filepath.Join(t.TempDir(), "ledger.json")
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	l2, _ := newTestLedger()
	l2.Share, l2.MaxDraw = 0.5, 0.1
	if err := l2.Load(path); err != nil {
		t.Fatal(err)
	}
	l2.SetSponsors(Sponsors{f: {alice}})
	if a, _ := l2.Account(alice); a.Pool != 47_000 || a.PoolIn != 50_000 || a.Balance != 50_000 {
		t.Fatalf("payer %+v", a)
	}
	l2.Use(f, Usage{Queries: 300}) // 3 more: 2 are left of its 5
	if cs := l2.Flush(); cs[0].Paid[alice] != 2000 || cs[0].Unpaid != 1000 {
		t.Fatalf("the cap forgot the draws before the restart: %+v", cs[0])
	}
}

func TestLoadSponsors(t *testing.T) {
	alice, f := key(), key()
	path := filepath.Join(t.TempDir(), "sponsors.json")
	if err := os.WriteFile(path, []byte(`{"`+f.Hex()+`": ["`+alice.Hex()+`"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadSponsors(path)
	if err != nil || len(s) != 1 || len(s[f]) != 1 || s[f][0] != alice {
		t.Fatalf("%v %v", s, err)
	}
	// the format before pools ({follow: {sponsor: sats}}) must not load as nobody
	os.WriteFile(path, []byte(`{"`+f.Hex()+`": {"`+alice.Hex()+`": 20}}`), 0o600)
	if _, err := LoadSponsors(path); err == nil {
		t.Fatal("the old format loaded")
	}
}

func TestStrangerAndCarriedUseCostNothing(t *testing.T) {
	l, _ := newTestLedger()
	pk := key()
	l.Use(pk, Usage{Queries: 5}) // unknown key: metered by mistake, unpaid
	cs := l.Flush()
	if len(cs) != 1 || cs[0].Unpaid != 50 || len(cs[0].Paid) != 0 {
		t.Fatalf("%+v", cs)
	}
	if _, ok := l.Account(pk); ok {
		t.Fatal("a stranger's use created an account")
	}
}

func TestSaveLoadKeepsPaidForTrust(t *testing.T) {
	l, now := newTestLedger()
	pk := key()
	l.Credit(pk, 7000)
	*now = now.Add(-40 * 24 * time.Hour)
	l.Credit(pk, 3000) // outside the period by save time
	*now = now.Add(40 * 24 * time.Hour)
	path := filepath.Join(t.TempDir(), "ledger.json")
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	l2, _ := newTestLedger()
	if err := l2.Load(path); err != nil {
		t.Fatal(err)
	}
	a, _ := l2.Account(pk)
	if a.Balance != 10_000 || a.Paid(*now) != 7000 {
		t.Fatalf("loaded %+v paid %d", a, a.Paid(*now))
	}
	if l2.Tier(pk) != gate.T1 {
		t.Fatal("loaded payer not T1")
	}
}

func TestInviterWording(t *testing.T) {
	l, now := newTestLedger()
	closed := false
	iv := &Inviter{Ledger: l, Relay: "relay.example", JoinURL: "https://relay.example/join", Every: time.Hour,
		Closed: func(time.Time) (bool, time.Time) { return closed, now.Add(24 * time.Hour) }}
	stranger, lapsed, sponsored := key(), key(), key()
	if s := iv.Text(stranger); !strings.Contains(s, "pay-first relay") || !strings.Contains(s, "https://relay.example/join") {
		t.Fatalf("stranger: %q", s)
	}
	if s := iv.Text(stranger); s != "" {
		t.Fatalf("repeat within Every: %q", s)
	}
	l.Credit(lapsed, 1)
	l.Queried(lapsed, 0)
	l.Flush()
	if s := iv.Text(lapsed); !strings.Contains(s, "has run out") {
		t.Fatalf("lapsed: %q", s)
	}
	l.SetSponsors(Sponsors{sponsored: {lapsed}})
	if s := iv.Text(sponsored); !strings.Contains(s, "sponsor") || !strings.Contains(s, "used up") {
		t.Fatalf("sponsored: %q", s)
	}
	// a lapsed payer members follow is told to top up, like any payer
	payer, drew := key(), key()
	l.Share, l.MaxDraw = 0.5, 0.1
	l.Credit(payer, 20)
	l.Queried(payer, 0) // 10 units: balance 0
	l.SetSponsors(Sponsors{payer: {lapsed}, drew: {payer}})
	l.Queried(drew, 0) // 10 units, 1 fits its cap
	l.Flush()
	if s := iv.Text(payer); !strings.Contains(s, "has run out") || strings.Contains(s, "used up") {
		t.Fatalf("lapsed payer who is followed: %q", s)
	}
	// a key that drew on a pool hears "used up" even when the trust job
	// dropped it since, because its only sponsor's pool is empty
	l.SetSponsors(Sponsors{})
	if s := iv.Text(drew); !strings.Contains(s, "used up") {
		t.Fatalf("once sponsored: %q", s)
	}
	l.Share = 0
	if s := iv.Text(key()); strings.Contains(s, "sponsor") {
		t.Fatalf("no share, but the invitation promises sponsoring: %q", s)
	}
	l.Share = 0.5
	closed = true
	*now = now.Add(2 * time.Hour)
	if s := iv.Text(stranger); !strings.Contains(s, "takes no new members until") {
		t.Fatalf("closed, stranger: %q", s)
	}
	if s := iv.Text(lapsed); !strings.Contains(s, "Top up") {
		t.Fatalf("closed, lapsed payer must still be asked to top up: %q", s)
	}
	iv.Invoice = func(nostr.PubKey) (string, error) { return "lnbc1fake", nil }
	*now = now.Add(2 * time.Hour)
	closed = false
	if s := iv.Text(stranger); !strings.Contains(s, "\nlnbc1fake\n") {
		t.Fatalf("invoice line: %q", s)
	}
}

// review fix: Save must not encode maps Flush and Credit are writing (-race)
func TestSaveConcurrentWithFlush(t *testing.T) {
	l, _ := newTestLedger()
	l.Share, l.MaxDraw = 0.5, 1 // the follow's draws write the From map Save encodes
	alice, f := key(), key()
	l.Credit(alice, 1e12)
	l.SetSponsors(Sponsors{f: {alice}})
	path := filepath.Join(t.TempDir(), "ledger.json")
	done := make(chan struct{})
	stop := time.Now().Add(300 * time.Millisecond)
	go func() {
		defer close(done)
		for time.Now().Before(stop) {
			l.Queried(f, 0)
			l.Flush()
			l.Credit(alice, 1)
		}
	}()
	for time.Now().Before(stop) {
		l.Queried(f, 0)
		l.Flush() // keeps the ledger dirty so every Save encodes
		if err := l.Save(path); err != nil {
			t.Fatal(err)
		}
	}
	<-done
}

// review fix: a save that finds the ledger clean waits for one in flight
func TestSaveWaitsForSaveInFlight(t *testing.T) {
	l, _ := newTestLedger()
	l.Credit(key(), 5)
	path := filepath.Join(t.TempDir(), "ledger.json")
	l.saveMu.Lock() // a save "in flight"
	got := make(chan struct{})
	go func() { l.Save(path); close(got) }()
	select {
	case <-got:
		t.Fatal("Save returned while another save held the disk")
	case <-time.After(50 * time.Millisecond):
	}
	l.saveMu.Unlock()
	<-got
}

func TestStorageIsBilledByTheMonth(t *testing.T) {
	l, now := newTestLedger()
	pk := key()
	l.Credit(pk, 1e9)
	l.Flush() // starts the storage clock
	l.Stored(pk, 2_000_000)
	l.Flush() // no time has passed: nothing yet
	*now = now.Add(Period / 2)
	cs := l.Flush() // 2 MB for half a period at 20000 units per MB-period
	if len(cs) != 1 || cs[0].Amount != 20_000 {
		t.Fatalf("half a period of 2 MB: %+v", cs)
	}
	// deleting half of it halves the rate; it never goes below zero
	l.Unstored(pk, 1_000_000)
	l.Flush()
	*now = now.Add(Period / 2)
	if cs := l.Flush(); cs[0].Amount != 10_000 {
		t.Fatalf("after deleting half: %+v", cs)
	}
	l.Unstored(pk, 5_000_000)
	l.Flush()
	if a, _ := l.Account(pk); a.StoredBytes != 0 {
		t.Fatalf("stored bytes %d", a.StoredBytes)
	}
}

func TestQueryWorkIsPriced(t *testing.T) {
	l, _ := newTestLedger()
	pk := key()
	l.Credit(pk, 1e9)
	l.Queried(pk, 0)                    // 10 units base
	l.Queried(pk, 250*time.Millisecond) // 10 + 250
	if cs := l.Flush(); cs[0].Amount != 270 {
		t.Fatalf("%+v", cs)
	}
}

// Use is priced in dollars, so billing needs no BTC price: the ledger has
// none to ask.
func TestUseIsBilledInDollars(t *testing.T) {
	l := NewLedger(DefaultPrices())
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	l.Now = func() time.Time { return now }
	l.Share = 0
	pk := key()
	l.Credit(pk, FromUSD(1))
	l.Use(pk, Usage{Served: 1e9}) // a GB, at 5.5 cents
	cs := l.Flush()
	if len(cs) != 1 || cs[0].Amount != 55_000_000 {
		t.Fatalf("a GB served: %+v", cs)
	}
	if a, _ := l.Account(pk); a.Balance != 945_000_000 || USD(a.Balance) != 0.945 {
		t.Fatalf("balance %d", a.Balance)
	}
}

func TestDollarsAndSats(t *testing.T) {
	if FromUSD(1) != PerUSD || FromUSD(0.005) != 5_000_000 || USD(1_500_000_000) != 1.5 {
		t.Fatal("dollars and nano-dollars")
	}
	// 1000 sats at $60,000 are 60 cents
	if got := FromSats(1000, 60_000); got != 600_000_000 {
		t.Fatalf("1000 sats are %d", got)
	}
	// what pays for an amount is rounded up to a whole sat, and what is
	// exactly so many sats is not one more
	for _, c := range []struct {
		usd  float64
		btc  float64
		sats int64
	}{{1, 60_000, 1667}, {0.6, 60_000, 1000}, {1, 50_960, 1963}, {0.06, 50_960, 118}, {5, 100_000, 5000}} {
		got := Sats(FromUSD(c.usd), c.btc)
		if got != c.sats {
			t.Errorf("$%v at $%v: %d sats, want %d", c.usd, c.btc, got, c.sats)
		}
		if FromSats(got, c.btc) < FromUSD(c.usd)-1 {
			t.Errorf("$%v at $%v: %d sats are worth less", c.usd, c.btc, got)
		}
	}
	// without a price there is no telling
	if FromSats(1000, 0) != 0 || Sats(PerUSD, 0) != 0 || Sats(0, 60_000) != 0 {
		t.Fatal("no price")
	}
}

// A ledger from before it counted in dollars has other field names. Read
// as it is, every balance in it would be nothing and every member a
// visitor, so it is refused.
func TestLoadRefusesALedgerInMillisats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	old := `{"` + key().Hex() + `": {"balance_msat": 500000, "spent_msat": 0}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	l, _ := newTestLedger()
	if err := l.Load(path); !errors.Is(err, ErrMillisats) {
		t.Fatalf("got %v", err)
	}
}

func TestBalanceWarningsOncePerCrossing(t *testing.T) {
	l, now := newTestLedger()
	pk := key()
	var got []string
	l.Warn = func(_ nostr.PubKey, state string, _ Account) { got = append(got, state) }
	l.Credit(pk, 100_000)
	spend := func(amt int64) { l.Use(pk, Usage{Queries: amt / 10}); l.Flush() }
	spend(1000) // 99k left at 1k a week: years
	if len(got) != 0 {
		t.Fatalf("warned early: %v", got)
	}
	spend(30_000) // 69k left at 31k a week: ~15 days
	spend(20_000) // 49k left at 51k a week: < 7 days
	if len(got) != 1 || got[0] != "low" {
		t.Fatalf("low: %v", got)
	}
	spend(10_000)
	if len(got) != 1 {
		t.Fatalf("low warned twice: %v", got)
	}
	spend(50_000) // overdrawn
	if len(got) != 2 || got[1] != "out" {
		t.Fatalf("out: %v", got)
	}
	// a payment clears the warning, so the next crossing is told again
	*now = now.Add(time.Hour)
	l.Credit(pk, 20_000) // 9k
	spend(10_000)
	if len(got) != 3 || got[2] != "out" {
		t.Fatalf("after a top-up: %v", got)
	}
}

// Leo's rule: a 90th-percentile nostr.wine member pays less here than
// nostr.wine's one-time 18,888 sats, counted over three years, at the BTC
// price the defaults were set at (our prices follow USD costs, nostr.wine's is
// in sats); and price follows use.
func TestDefaultPricesUndercutWine(t *testing.T) {
	p := DefaultPrices()
	ps := Profiles()
	for _, btc := range []float64{59_809} {
		sats := func(pr Profile) float64 { return p.MonthUSD(pr) / btc * 1e8 }
		p90 := sats(ps[1])
		if 36*p90 >= 18_888 {
			t.Errorf("at $%.0f a p90 member pays %.0f sats/month, %.0f over 3 years", btc, p90, 36*p90)
		}
		if med := sats(ps[0]); med >= p90 || med <= 0 {
			t.Errorf("median %.1f vs p90 %.1f", med, p90)
		}
	}
}

// at the default costs, an event must be sent about 43 times to bill its
// readers a week of its storage
func TestFreeReads(t *testing.T) {
	if n := DefaultPrices().FreeReads(7); n != 43 {
		t.Fatalf("FreeReads(7) = %d", n)
	}
	if n := (Prices{StoredMBMonth: 1}).FreeReads(7); n != 0 {
		t.Fatalf("free serving: %d", n)
	}
}

// a guess for a key whose inflow is a measured member's comes out as that
// member, and between and beyond them along the line through them
func TestGuessFollowsTheMeasuredProfiles(t *testing.T) {
	for _, pr := range Profiles() {
		g := Guess(pr.StoredBytes, pr.Usage.Served/Refetch)
		if d := g.Usage.Served - pr.Usage.Served; d < -Refetch || d > 0 {
			t.Errorf("%s: served %d, want %d", pr.Name, g.Usage.Served, pr.Usage.Served)
		}
		if q := float64(g.Usage.Queries) / float64(pr.Usage.Queries); q < 0.999 || q > 1.001 || g.StoredBytes != pr.StoredBytes {
			t.Errorf("%s: %+v, want %+v", pr.Name, g, pr)
		}
	}
	p := Profiles()
	if g := Guess(0, 0); g.Usage != (Usage{}) {
		t.Errorf("nothing: %+v", g.Usage)
	}
	half := Guess(0, p[0].Usage.Served/Refetch/2)
	if half.Usage.Queries < p[0].Usage.Queries/2-1 || half.Usage.Queries > p[0].Usage.Queries/2+1 || half.Usage.Conns < p[0].Usage.Conns/2-1 {
		t.Errorf("half a median member: %+v", half.Usage)
	}
	big := Guess(0, 2*p[2].Usage.Served/Refetch)
	if big.Usage.Queries <= p[2].Usage.Queries || big.Usage.Conns <= p[2].Usage.Conns || big.Usage.Work <= p[2].Usage.Work {
		t.Errorf("twice the heaviest: %+v", big.Usage)
	}
}

// SponsorsOf names the members whose pools still have room for a key and
// adds the room up; Paid tells a key that ever paid from one that only draws.
func TestSponsorsOfAndPaid(t *testing.T) {
	l, _ := newTestLedger()
	l.Share, l.MaxDraw = DefaultShare, DefaultMaxDraw
	alice, bob, empty, f, stranger := key(), key(), key(), key(), key()
	l.Credit(alice, 1_000_000) // pool 500 sats, 50 for each follow
	l.Credit(bob, 200_000)     // pool 100 sats, 10 for each follow
	l.SetSponsors(Sponsors{f: {alice, bob, empty, f}})
	sp, room := l.SponsorsOf(f)
	slices.SortFunc(sp, comparePK)
	want := []nostr.PubKey{alice, bob}
	slices.SortFunc(want, comparePK)
	if !slices.Equal(sp, want) || room != 60_000 {
		t.Fatalf("SponsorsOf = %v, %d units; want alice and bob, 60000", sp, room)
	}
	l.Use(f, Usage{Queries: 5500}) // 55 sats, drawn from both in proportion
	l.Flush()
	if sp, room := l.SponsorsOf(f); len(sp) != 2 || room != 5_000 {
		t.Fatalf("after drawing 55 sats: %v, %d units; want both with 5000 together", sp, room)
	}
	l.Use(f, Usage{Queries: 500})
	l.Flush()
	if sp, room := l.SponsorsOf(f); len(sp) != 0 || room != 0 {
		t.Fatalf("after drawing all 60 sats: %v, %d units; want nobody", sp, room)
	}
	if sp, room := l.SponsorsOf(stranger); len(sp) != 0 || room != 0 {
		t.Fatalf("a key nobody follows: %v %d", sp, room)
	}
	if !l.Paid(alice) || l.Paid(f) || l.Paid(stranger) {
		t.Fatalf("Paid: payer %v, sponsored key that drew %v, stranger %v", l.Paid(alice), l.Paid(f), l.Paid(stranger))
	}
}

// A key whose balance ran out is reminded once a week, four times, from
// when the "out" warning went; a payment ends it, and a key warned before
// the time was kept gets none.
func TestDueOut(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	l := NewLedger(DefaultPrices())
	l.Now = func() time.Time { return now }
	pk, old := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	l.Credit(pk, 1000)
	l.Credit(old, 1000)
	l.mu.Lock()
	l.accounts[pk].Balance, l.accounts[pk].Warned, l.accounts[pk].OutAt = 0, "out", now.Unix()
	l.accounts[old].Balance, l.accounts[old].Warned = 0, "out"
	l.mu.Unlock()
	week := 7 * 24 * time.Hour
	var got []int
	for h := 0; h <= 24*7*6; h++ {
		at := now.Add(time.Duration(h) * time.Hour)
		for _, o := range l.DueOut(at, week, 4) {
			if o.Key != pk {
				t.Fatalf("reminded %s", o.Key.Hex())
			}
			if want := now.Add(time.Duration(o.N) * week); !at.Equal(want) {
				t.Fatalf("reminder %d at %v, want %v", o.N, at, want)
			}
			got = append(got, o.N)
		}
	}
	if len(got) != 4 || got[3] != 4 {
		t.Fatalf("reminders %v", got)
	}
	// after a while down, only the latest one that is due
	l.mu.Lock()
	l.accounts[pk].OutNotes = 0
	l.mu.Unlock()
	if d := l.DueOut(now.Add(3*week+time.Hour), week, 4); len(d) != 1 || d[0].N != 3 {
		t.Fatalf("after a gap: %+v", d)
	}
	l.Credit(pk, 100_000)
	if a, _ := l.Account(pk); a.OutAt != 0 || a.OutNotes != 0 || a.Warned != "" {
		t.Fatalf("after a payment: %+v", a)
	}
	if d := l.DueOut(now.Add(100*week), week, 4); len(d) != 0 {
		t.Fatalf("after a payment: %v", d)
	}
}

// The flush that finds a balance spent notes when it said so.
func TestOutWarningNotesItsTime(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	l := NewLedger(DefaultPrices())
	l.Now = func() time.Time { return now }
	pk := nostr.GetPublicKey(nostr.Generate())
	l.Credit(pk, 10)
	var states []string
	l.Warn = func(_ nostr.PubKey, st string, _ Account) { states = append(states, st) }
	l.Use(pk, Usage{Served: 1 << 30})
	l.Flush()
	if a, _ := l.Account(pk); a.Warned != "out" || a.OutAt != now.Unix() || !a.Linked || len(states) != 1 {
		t.Fatalf("%+v %v", a, states)
	}
}

// Warnings sent before they pointed to the member page go out once more:
// an "out" key from before OutAt gets the day of its last use, with the
// reminders since then counted, and a payment makes the next warning new.
func TestUnlinked(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	l := NewLedger(DefaultPrices())
	l.Now = func() time.Time { return now }
	low, out, fresh := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	for _, pk := range []nostr.PubKey{low, out, fresh} {
		l.Credit(pk, 1000)
	}
	week := 7 * 24 * time.Hour
	ranOut := now.Add(-11 * 24 * time.Hour)
	l.mu.Lock()
	l.accounts[low].Warned = "low"
	l.accounts[out].Balance, l.accounts[out].Warned = 0, "out"
	l.accounts[out].Used.Add(ranOut.Add(-2*24*time.Hour), 5)
	l.accounts[out].Used.Add(ranOut, 5)
	l.accounts[fresh].Warned, l.accounts[fresh].Linked = "low", true
	l.mu.Unlock()
	got := l.Unlinked(week, 4)
	if len(got) != 2 {
		t.Fatalf("listed %+v", got)
	}
	for _, o := range got {
		switch o.Key {
		case low:
			if o.Account.Warned != "low" || o.Account.OutAt != 0 {
				t.Fatalf("low: %+v", o.Account)
			}
		case out:
			if day := ranOut.Unix() / 86400 * 86400; o.Account.Warned != "out" || o.Account.OutAt != day || o.Account.OutNotes != 1 {
				t.Fatalf("out: %+v, want OutAt %d and 1 note", o.Account, day)
			}
		default:
			t.Fatalf("listed %s", o.Key.Hex())
		}
	}
	if again := l.Unlinked(week, 4); len(again) != 0 {
		t.Fatalf("twice: %+v", again)
	}
	// the next weekly one is the second, a week after the first was due
	if d := l.DueOut(now, week, 4); len(d) != 0 {
		t.Fatalf("right after: %+v", d)
	}
	a, _ := l.Account(out)
	if d := l.DueOut(time.Unix(a.OutAt, 0).Add(2*week), week, 4); len(d) != 1 || d[0].N != 2 {
		t.Fatalf("two weeks after: %+v", d)
	}
	l.Credit(low, 100)
	if a, _ := l.Account(low); a.Linked || a.Warned != "" {
		t.Fatalf("after a payment: %+v", a)
	}
}
