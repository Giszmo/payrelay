package trust

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/billing"
)

// The job reads the ledger file the relay saves. A payer whose pool is all
// in parts that end (pool_msat 0) still sponsors, for as long as a part
// lives, and no longer.
func TestPayerWithOnlyPartsSponsors(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	l := billing.NewLedger(billing.DefaultPrices())
	l.Now = func() time.Time { return now }
	l.BTCUSD = func() float64 { return 60_000 }
	l.PoolLife = 30 * 24 * time.Hour
	k := keys(3)
	parts, old, none := k[0], k[1], k[2]
	l.Credit(parts, 1_000_000)
	l.PoolLife = 0
	l.Credit(old, 1_000_000)
	l.Share = 0
	l.Credit(none, 1_000_000)
	l.Share, l.PoolLife = billing.DefaultShare, 30*24*time.Hour
	path := filepath.Join(t.TempDir(), "ledger.json")
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	led, err := LoadLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	if e := led[parts]; e.Pool != 0 || e.Parts != 500_000 || e.Balance != 500_000 {
		t.Fatalf("payer with a part, as the job reads it: %+v", e)
	}
	want := []nostr.PubKey{parts, old}
	slices.SortFunc(want, comparePK)
	if got := led.Sponsors(); !slices.Equal(got, want) {
		t.Fatalf("sponsors %v, want %v", got, want)
	}
	f := keys(1)[0]
	r := Compute(led, map[nostr.PubKey][]nostr.PubKey{parts: {f}}, Params{})
	if !slices.Equal(r.Sponsors[f], []nostr.PubKey{parts}) || r.Sponsored[parts] != 1 {
		t.Fatalf("the follow of a payer with a part: %+v", r)
	}
	// the part's life is over: the next flush and save take the payer off
	now = now.Add(30 * 24 * time.Hour)
	l.Flush()
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	if led, err = LoadLedger(path); err != nil {
		t.Fatal(err)
	}
	if got := led.Sponsors(); !slices.Equal(got, []nostr.PubKey{old}) {
		t.Fatalf("sponsors after the part's life: %v", got)
	}
}
