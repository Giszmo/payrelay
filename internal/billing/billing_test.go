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
	l := NewLedger(Prices{StoredPerMB: 20_000, ServedPerMB: 2_000, PerQuery: 10})
	l.Now = func() time.Time { return now }
	return l, &now
}

func TestCostCarriesFractions(t *testing.T) {
	p := Prices{ServedPerMB: 2_000}
	// 100 bytes at 2000 msat/MB is 0.2 msat: nothing yet, 200000 millionths carried
	if msat, rest := p.Cost(Usage{Served: 100}, 0); msat != 0 || rest != 200_000 {
		t.Fatalf("got %d msat, rest %d", msat, rest)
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
	l.Queried(pk) // 10
	l.Stored(pk, 1_000_000)
	cs := l.Flush() // 10 + 20000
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
	l.Queried(pk)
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
	l.Queried(alice) // 10 msat: alice is overdrawn
	l.Flush()
	// only bob's 10 sats remain, and only bob pays
	l.Use(f, Usage{Queries: 2000}) // 20000 msat
	cs := l.Flush()
	if cs[0].Paid[bob] != 10_000 || cs[0].Paid[alice] != 0 || cs[0].Unpaid != 10_000 {
		t.Fatalf("draw with alice broke: %+v", cs[0])
	}
	l.Queried(bob)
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
	l.Queried(lapsed)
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
	l.Stored(f, 5_000_000) // 100000 msat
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
			l.Queried(f)
			l.Flush()
			l.Credit(alice, 1)
		}
	}()
	for time.Now().Before(stop) {
		l.Queried(f)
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
