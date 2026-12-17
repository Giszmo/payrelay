package billing

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Nobody pays for a key's stored events from the first flush that finds
// neither a balance nor a pool to charge. The clock runs until somebody
// pays again, and a payment stops it at once.
func TestUnpaidSinceCountsFromTheFirstUnpaidFlush(t *testing.T) {
	l, now := newTestLedger()
	pk := key()
	l.Credit(pk, 30_000)
	l.Stored(pk, 50_000_000) // 50 MB: 1,000,000 units a period
	l.Flush()
	if got := l.Unpaid(); len(got) != 0 {
		t.Fatalf("unpaid before anything was charged: %v", got)
	}
	*now = now.Add(12 * time.Hour) // about 16,700 units: paid
	l.Flush()
	if a, _ := l.Account(pk); a.UnpaidSince != 0 || a.Balance <= 0 {
		t.Fatalf("paid use counts as unpaid: %+v", a)
	}
	*now = now.Add(12 * time.Hour) // the balance ends below zero, and paid this once more
	l.Flush()
	if a, _ := l.Account(pk); a.UnpaidSince != 0 || a.Balance > 0 {
		t.Fatalf("the flush that overdrew the balance: %+v", a)
	}
	*now = now.Add(time.Hour)
	first := *now
	l.Flush()
	u, ok := l.Unpaid()[pk]
	if !ok || !u.Since.Equal(first) || !u.Paid || u.StoredBytes != 50_000_000 {
		t.Fatalf("unpaid %+v %v, want since %v, a payer", u, ok, first)
	}
	*now = now.Add(5 * 24 * time.Hour)
	l.Flush()
	if u := l.Unpaid()[pk]; !u.Since.Equal(first) {
		t.Fatalf("the clock moved: %v, want %v", u.Since, first)
	}
	// a payment: not unpaid from that moment, before any flush
	l.Credit(pk, 2_000_000)
	if got := l.Unpaid(); len(got) != 0 {
		t.Fatalf("still unpaid right after a payment: %v", got)
	}
	if a, _ := l.Account(pk); a.UnpaidSince != 0 {
		t.Fatalf("the payment left the clock running: %+v", a)
	}
	*now = now.Add(time.Hour)
	l.Flush()
	if got := l.Unpaid(); len(got) != 0 {
		t.Fatalf("unpaid after a paid flush: %v", got)
	}
	// and when it runs out again the clock starts anew
	*now = now.Add(100 * 24 * time.Hour)
	l.Flush()
	*now = now.Add(time.Hour)
	second := *now
	l.Flush()
	if u := l.Unpaid()[pk]; !u.Since.Equal(second) {
		t.Fatalf("second time unpaid since %v, want %v", u.Since, second)
	}
}

// A payment that does not lift the balance above zero pays a debt and no
// more: the events stay unpaid.
func TestAPaymentThatLeavesADebtDoesNotStopTheClock(t *testing.T) {
	l, now := newTestLedger()
	pk := key()
	l.Credit(pk, 10)
	l.Stored(pk, 50_000_000)
	l.Flush()
	*now = now.Add(24 * time.Hour)
	l.Flush() // overdrawn by about 33,000
	*now = now.Add(time.Hour)
	l.Flush()
	if _, ok := l.Unpaid()[pk]; !ok {
		t.Fatal("not unpaid")
	}
	l.Credit(pk, 5)
	if _, ok := l.Unpaid()[pk]; !ok {
		t.Fatal("5 units on a debt of thousands stopped the clock")
	}
}

// A sponsored key: unpaid when no pool has room for it, paid again when one
// has, and it is told apart from a key that paid itself once.
func TestUnpaidSponsoredKey(t *testing.T) {
	l, now := newTestLedger()
	l.Share, l.MaxDraw = 0.5, 0.1
	alice, carol, bob := key(), key(), key()
	l.Credit(alice, 100_000) // pool 50,000: bob may draw 5,000
	l.SetSponsors(Sponsors{bob: {alice}})
	l.Stored(bob, 50_000_000) // 1,000,000 a period: about 1,390 an hour
	l.Flush()
	*now = now.Add(time.Hour)
	l.Flush()
	if got := l.Unpaid(); len(got) != 0 {
		t.Fatalf("unpaid while the pool pays: %v", got)
	}
	*now = now.Add(4 * time.Hour) // past the 5,000: partly unpaid
	first := *now
	cs := l.Flush()
	if len(cs) != 1 || cs[0].Unpaid == 0 || cs[0].Paid[alice] == 0 {
		t.Fatalf("want a charge paid in part: %+v", cs)
	}
	u, ok := l.Unpaid()[bob]
	if !ok || !u.Since.Equal(first) || u.Paid {
		t.Fatalf("unpaid %+v %v, want since %v, never a payer", u, ok, first)
	}
	if _, ok := l.Unpaid()[alice]; ok {
		t.Fatal("the sponsor counts as unpaid")
	}
	// another member begins to sponsor it: left out at once, and the clock
	// is cleared by the next flush that is covered
	l.Credit(carol, 100_000)
	l.SetSponsors(Sponsors{bob: {alice, carol}})
	if got := l.Unpaid(); len(got) != 0 {
		t.Fatalf("a key a pool has room for is listed: %v", got)
	}
	*now = now.Add(time.Hour)
	l.Flush()
	if a, _ := l.Account(bob); a.UnpaidSince != 0 {
		t.Fatalf("the clock runs on while a pool pays: %+v", a)
	}
	// that room is used up too
	*now = now.Add(24 * time.Hour)
	second := *now
	l.Flush()
	if u := l.Unpaid()[bob]; !u.Since.Equal(second) {
		t.Fatalf("unpaid again since %v, want %v", u.Since, second)
	}
}

// A key with nothing stored is not listed, whatever it owes: there is
// nothing of it to remove.
func TestUnpaidNeedsSomethingStored(t *testing.T) {
	l, _ := newTestLedger()
	pk := key()
	l.Credit(pk, 5)
	l.Queried(pk, 0)
	l.Flush()
	l.Queried(pk, 0)
	l.Flush()
	if a, _ := l.Account(pk); a.UnpaidSince != 0 {
		t.Fatalf("an unpaid query started the clock of a key with nothing stored: %+v", a)
	}
	if got := l.Unpaid(); len(got) != 0 {
		t.Fatalf("a key with nothing stored is listed: %v", got)
	}
}

func TestUnpaidSinceSurvivesSaveAndLoad(t *testing.T) {
	l, now := newTestLedger()
	pk := key()
	l.Credit(pk, 10)
	l.Stored(pk, 50_000_000)
	l.Flush()
	*now = now.Add(24 * time.Hour)
	l.Flush()
	*now = now.Add(time.Hour)
	first := *now
	l.Flush()
	path := filepath.Join(t.TempDir(), "ledger.json")
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	l2, now2 := newTestLedger()
	*now2 = now.Add(time.Hour)
	if err := l2.Load(path); err != nil {
		t.Fatal(err)
	}
	if u, ok := l2.Unpaid()[pk]; !ok || !u.Since.Equal(first) || !u.Paid {
		t.Fatalf("after a restart: %+v %v, want since %v", u, ok, first)
	}
}

func TestEverPaid(t *testing.T) {
	for name, c := range map[string]struct {
		a    Account
		want bool
	}{
		"nothing":            {Account{}, false},
		"only sponsored":     {Account{FromParts: 5, From: map[string]int64{"x": 3}, Drawn: Days{1: 2}, StoredBytes: 9}, false},
		"a balance":          {Account{Balance: 1}, true},
		"spent its own":      {Account{Balance: -3, Spent: 10}, true},
		"paid into a pool":   {Account{PartsIn: 5}, true},
		"an old pool":        {Account{PoolIn: 5}, true},
		"a credited invoice": {Account{Invoices: []string{"h"}}, true},
		"a recent payment":   {Account{Payments: Days{20800: 5}}, true},
	} {
		if got := c.a.EverPaid(); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// When the last of a key's unpaid events is gone, the key is not listed any
// more, though its clock was never cleared: there is nothing left to remove.
func TestUnpaidKeyWithNothingLeftIsNotListed(t *testing.T) {
	l, now := newTestLedger()
	pk := key()
	l.Credit(pk, 10)
	l.Stored(pk, 50_000_000)
	l.Flush()
	*now = now.Add(24 * time.Hour)
	l.Flush()
	*now = now.Add(time.Hour)
	l.Flush()
	if _, ok := l.Unpaid()[pk]; !ok {
		t.Fatal("not unpaid")
	}
	l.Unstored(pk, 50_000_000)
	*now = now.Add(time.Hour)
	l.Flush()
	if got := l.Unpaid(); len(got) != 0 {
		t.Fatalf("a key with nothing stored is listed: %v", got)
	}
}

// A balance that did not come by a payment (the ledger file was edited
// while the relay was stopped, as for a credit the operator gives) stops
// the clock: the key is not listed from the start, and the first flush
// clears the time.
func TestABalanceInTheFileStopsTheClock(t *testing.T) {
	l, now := newTestLedger()
	pk := key()
	l.Credit(pk, 10)
	l.Stored(pk, 50_000_000)
	l.Flush()
	*now = now.Add(24 * time.Hour)
	l.Flush()
	*now = now.Add(time.Hour)
	l.Flush()
	path := filepath.Join(t.TempDir(), "ledger.json")
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]map[string]any
	if err := json.Unmarshal(b, &file); err != nil {
		t.Fatal(err)
	}
	if since, _ := file[pk.Hex()]["unpaid_since"].(float64); since == 0 {
		t.Fatalf("the test wants a running clock in the file: %v", file[pk.Hex()])
	}
	file[pk.Hex()]["balance_nusd"] = 5_000_000
	if b, err = json.Marshal(file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	l2, now2 := newTestLedger()
	*now2 = now.Add(time.Minute)
	if err := l2.Load(path); err != nil {
		t.Fatal(err)
	}
	if a, _ := l2.Account(pk); a.UnpaidSince == 0 || a.Balance != 5_000_000 {
		t.Fatalf("loaded %+v, want the balance of the file and its clock still set", a)
	}
	if got := l2.Unpaid(); len(got) != 0 {
		t.Fatalf("a key with a balance is listed as unpaid: %v", got)
	}
	l2.Flush() // the first flush after a start charges no storage: nothing to clear by
	*now2 = now2.Add(time.Hour)
	l2.Flush()
	if a, _ := l2.Account(pk); a.UnpaidSince != 0 {
		t.Fatalf("a key with a balance is still counted as unpaid after a flush that charged it: %+v", a)
	}
}
