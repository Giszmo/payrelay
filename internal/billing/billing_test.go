package billing

import (
	"path/filepath"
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
	l.Now = func() time.Time { return now }
	l.BTCUSD = func() float64 { return 100_000 } // $1 = 1e6 msat
	return l, &now
}

// testPrices: 2000 msat per MB served, 10 msat per query, 1 msat per ms of
// work, 20000 msat per MB stored for a period.
func testPrices() Prices {
	return Prices{StoredMBMonth: 0.02, ServedGB: 2, CoreHour: 3.6, QueryCPU: 10 * time.Millisecond, Markup: 1}
}

func TestCostCarriesFractions(t *testing.T) {
	// 100 bytes at 2000 msat/MB is 0.2 msat
	if f := testPrices().Msat(Usage{Served: 100}, 0, 0, 100_000); f < 0.1999 || f > 0.2001 {
		t.Fatalf("got %v msat", f)
	}
	l, _ := newTestLedger()
	pk := key()
	l.Credit(pk, 1000)
	for range 10 {
		l.Served(pk, 100)
		l.Flush()
	}
	if a, _ := l.Account(pk); a.Spent != 2 {
		t.Fatalf("ten 0.2 msat flushes spent %d msat, want 2", a.Spent)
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
	if len(cs) != 1 || cs[0].Msat != 20_010 || cs[0].Paid[pk] != 20_010 || cs[0].Unpaid != 0 {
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

func TestT2DrawsFromSponsorsProRata(t *testing.T) {
	l, now := newTestLedger()
	alice, bob, f := key(), key(), key()
	l.Credit(alice, 100_000)
	l.Credit(bob, 100_000)
	// 30 sats allowance: 20 from alice, 10 from bob
	l.SetMembers([]nostr.PubKey{f}, Sponsors{f: {alice: 20, bob: 10}})
	if l.Tier(f) != gate.T2 {
		t.Fatal("sponsored follow not T2")
	}
	l.Use(f, Usage{Queries: 900}) // 9000 msat
	cs := l.Flush()
	if cs[0].Paid[alice] != 6000 || cs[0].Paid[bob] != 3000 || cs[0].Unpaid != 0 {
		t.Fatalf("split %+v", cs[0])
	}
	if a, _ := l.Account(alice); a.Balance != 94_000 {
		t.Fatalf("alice %d", a.Balance)
	}
	// the allowance caps the draws: 21000 left of 30000
	l.Use(f, Usage{Queries: 3000}) // 30000 msat
	cs = l.Flush()
	if got := cs[0].Paid[alice] + cs[0].Paid[bob]; got != 21_000 || cs[0].Unpaid != 9_000 {
		t.Fatalf("capped draw %+v", cs[0])
	}
	if l.Tier(f) != gate.T3 {
		t.Fatal("T2 with its allowance drawn is not T3")
	}
	// the draws age out of the period and the allowance comes back
	*now = now.Add(Period + 24*time.Hour)
	if l.Tier(f) != gate.T2 {
		t.Fatal("allowance did not renew after the period")
	}
}

func TestT2LapsesWhenSponsorsAreBroke(t *testing.T) {
	l, _ := newTestLedger()
	alice, bob, f := key(), key(), key()
	l.Credit(alice, 5)
	l.Credit(bob, 100_000)
	l.SetMembers([]nostr.PubKey{f}, Sponsors{f: {alice: 20, bob: 10}})
	l.Queried(alice, 0) // 10 msat: alice is overdrawn
	l.Flush()
	// only bob's 10 sats remain, and only bob pays
	l.Use(f, Usage{Queries: 2000}) // 20000 msat
	cs := l.Flush()
	if cs[0].Paid[bob] != 10_000 || cs[0].Paid[alice] != 0 || cs[0].Unpaid != 10_000 {
		t.Fatalf("draw with alice broke: %+v", cs[0])
	}
	l.Queried(bob, 0)
	l.Credit(bob, -100_000+10_000+10) // bob at 0 after this flush
	l.Flush()
	if l.Tier(f) != gate.T3 {
		t.Fatal("T2 with no sponsor able to pay is not T3")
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
	l.SetMembers([]nostr.PubKey{sponsored}, Sponsors{})
	if s := iv.Text(sponsored); !strings.Contains(s, "sponsor") || !strings.Contains(s, "used up") {
		t.Fatalf("sponsored: %q", s)
	}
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

// review fix: a sponsor pays at most its balance for another key's use
func TestSponsorNotOverdrawn(t *testing.T) {
	l, _ := newTestLedger()
	alice, f := key(), key()
	l.Credit(alice, 1)
	l.SetMembers([]nostr.PubKey{f}, Sponsors{f: {alice: 200}})
	l.Served(f, 50_000_000) // 100000 msat
	cs := l.Flush()
	if cs[0].Paid[alice] != 1 || cs[0].Unpaid != 99_999 {
		t.Fatalf("%+v", cs[0])
	}
	if a, _ := l.Account(alice); a.Balance != 0 {
		t.Fatalf("sponsor balance %d", a.Balance)
	}
}

// review fix: Save must not encode maps Flush and Credit are writing (-race)
func TestSaveConcurrentWithFlush(t *testing.T) {
	l, _ := newTestLedger()
	alice, f := key(), key()
	l.Credit(alice, 1e12)
	l.SetMembers([]nostr.PubKey{f}, Sponsors{f: {alice: 1e9}})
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
	cs := l.Flush() // 2 MB for half a period at 20000 msat per MB-period
	if len(cs) != 1 || cs[0].Msat != 20_000 {
		t.Fatalf("half a period of 2 MB: %+v", cs)
	}
	// deleting half of it halves the rate; it never goes below zero
	l.Unstored(pk, 1_000_000)
	l.Flush()
	*now = now.Add(Period / 2)
	if cs := l.Flush(); cs[0].Msat != 10_000 {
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
	l.Queried(pk, 0)                    // 10 msat base
	l.Queried(pk, 250*time.Millisecond) // 10 + 250
	if cs := l.Flush(); cs[0].Msat != 270 {
		t.Fatalf("%+v", cs)
	}
}

func TestNoPriceKeepsTheMeter(t *testing.T) {
	l, _ := newTestLedger()
	pk := key()
	l.Credit(pk, 1e9)
	price := 0.0
	l.BTCUSD = func() float64 { return price }
	l.Queried(pk, 0)
	if cs := l.Flush(); len(cs) != 0 {
		t.Fatalf("billed with no price: %+v", cs)
	}
	price = 100_000
	if cs := l.Flush(); len(cs) != 1 || cs[0].Msat != 10 {
		t.Fatalf("use lost across a flush without a price: %+v", cs)
	}
}

func TestBalanceWarningsOncePerCrossing(t *testing.T) {
	l, now := newTestLedger()
	pk := key()
	var got []string
	l.Warn = func(_ nostr.PubKey, state string, _ Account) { got = append(got, state) }
	l.Credit(pk, 100_000)
	spend := func(msat int64) { l.Use(pk, Usage{Queries: msat / 10}); l.Flush() }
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
		p90 := p.MonthSats(ps[1], btc)
		if 36*p90 >= 18_888 {
			t.Errorf("at $%.0f a p90 member pays %.0f sats/month, %.0f over 3 years", btc, p90, 36*p90)
		}
		if med := p.MonthSats(ps[0], btc); med >= p90 || med <= 0 {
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
