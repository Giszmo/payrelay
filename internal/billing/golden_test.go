package billing

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

var writeGolden = flag.Bool("write-golden", false, "write testdata/ledger-no-life.json instead of comparing with it")

// fixedKey is a key that is the same in every run, so a saved ledger is.
func fixedKey(n byte) nostr.PubKey {
	var sk nostr.SecretKey
	sk[31] = n
	return nostr.GetPublicKey(sk)
}

// goldenRun pays, draws, tops up, corrects and lets time pass on l, with
// sponsoring on, and returns the ledger file it saves at the end.
func goldenRun(t *testing.T, l *Ledger, now *time.Time) []byte {
	l.Share, l.MaxDraw = DefaultShare, DefaultMaxDraw
	alice, bob, f, g, h := fixedKey(1), fixedKey(2), fixedKey(3), fixedKey(4), fixedKey(5)
	l.CreditInvoice(alice, 1_000_000, "aa")
	l.Credit(bob, 333_333)
	l.SetSponsors(Sponsors{f: {alice, bob}, g: {alice}, h: {bob}, bob: {alice}})
	l.Use(f, Usage{Queries: 1234, Served: 5000})
	l.Use(g, Usage{Queries: 7000}) // over its tenth of alice's pool
	l.Use(alice, Usage{Queries: 100, Stored: 2_000_000})
	l.Flush()
	*now = now.Add(26 * time.Hour)
	l.Use(h, Usage{Queries: 900})
	l.Use(bob, Usage{Queries: 40_000}) // more than its balance: bob draws on alice from here
	l.Flush()
	l.Use(bob, Usage{Queries: 100})
	l.Flush()
	*now = now.Add(9 * 24 * time.Hour)
	l.CreditInvoice(alice, 250_000, "bb")
	l.Credit(bob, 100_000) // evens the debt first
	l.Credit(alice, -1_000)
	l.Use(f, Usage{Queries: 9999})
	l.Use(g, Usage{Queries: 3000})
	l.Flush()
	*now = now.Add(45 * 24 * time.Hour) // the first days fall out of the period
	l.Use(f, Usage{Queries: 10})
	l.Flush()
	path := filepath.Join(t.TempDir(), "ledger.json")
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Without a pool life nothing is different: the ledger file comes out byte
// for byte as the relay wrote it before pools could have one. The file in
// testdata was written by that relay's code (commit 6e0f9d7) running this
// same test with -write-golden.
// Since the ledger counts in nano-dollars its fields are named for them
// (_nusd where the file said _msat): only those names were changed in the
// file, by hand. The amounts are the same: the test prices are a thousandth
// of what they were, and a nano-dollar is a thousandth of what a millisat
// was worth at the BTC price the test had ($100,000).
func TestNoPoolLifeSavesTheLedgerAsBefore(t *testing.T) {
	l, now := newTestLedger()
	got := goldenRun(t, l, now)
	const golden = "testdata/ledger-no-life.json"
	if *writeGolden {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the ledger file differs from the one the relay wrote before:\n%s\nwant:\n%s", got, want)
	}
}
