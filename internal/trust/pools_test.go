package trust

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

// offCurve returns 64 hex digits that are no public key, as about half of
// all secret keys are when read as one.
func offCurve(t *testing.T) string {
	for i := byte(0); ; i++ {
		h := sha256.Sum256([]byte{i})
		s := hex.EncodeToString(h[:])
		if _, err := nostr.PubKeyFromHex(s); err != nil {
			return s
		}
		if i == 255 {
			t.Fatal("no hash off the curve")
		}
	}
}

func TestReportSaysWhatAFollowListIsWorth(t *testing.T) {
	k := keys(6)
	alice, bob, carol, f1, f2, banned := k[0], k[1], k[2], k[3], k[4], k[5]
	l := Ledger{
		alice: {Balance: 500_000, Pool: 500_000},
		bob:   {Balance: 500_000, Pool: 500_000}, // no follow list anywhere
		carol: {Balance: 500_000, Pool: 500_000}, // a list of secret keys
	}
	list := func(pk nostr.PubKey, ps ...string) nostr.Event {
		e := nostr.Event{Kind: 3, PubKey: pk, Tags: nostr.Tags{{"e", f1.Hex()}, {"p"}}} // neither is an entry
		for _, p := range ps {
			e.Tags = append(e.Tags, nostr.Tag{"p", p})
		}
		return e
	}
	lists := map[nostr.PubKey]nostr.Event{
		// two it sponsors; itself, a repeat and a banned key it does not, valid as they are
		alice: list(alice, f1.Hex(), f2.Hex(), alice.Hex(), f1.Hex(), banned.Hex(), "npub1notakey", offCurve(t)),
		carol: list(carol, offCurve(t), "abcd"),
	}
	follows := map[nostr.PubKey][]nostr.PubKey{}
	for pk, e := range lists {
		follows[pk] = Follows(e)
	}
	r := Compute(l, follows, Params{Banned: func(pk nostr.PubKey) bool { return pk == banned }})
	at := time.Unix(1_800_000_000, 999)
	got := Report(at, l.Sponsors(), lists, nil, r)
	if got.Checked != 1_800_000_000 {
		t.Errorf("checked %d", got.Checked)
	}
	want := map[nostr.PubKey]Pool{
		alice: {List: true, Entries: 7, Invalid: 2, Sponsored: 2},
		bob:   {},
		carol: {List: true, Entries: 2, Invalid: 2},
	}
	if len(got.Payers) != len(want) {
		t.Errorf("%d payers, want %d", len(got.Payers), len(want))
	}
	for pk, w := range want {
		if g, ok := got.Payers[pk.Hex()]; !ok || g != w {
			t.Errorf("%s: %+v (%v), want %+v", pk.Hex()[:8], g, ok, w)
		}
	}
	// what Sponsored counts is what Sponsors lists
	n := 0
	for _, sps := range r.Sponsors {
		for _, sp := range sps {
			if sp == alice {
				n++
			}
		}
	}
	if n != 2 {
		t.Errorf("%d keys list alice as sponsor, the report says 2", n)
	}
}

func TestPoolsFileIsReadAgainWhenItChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pools.json")
	pk := keys(1)[0]
	f := &PoolsFile{Path: path}
	if _, _, ok := f.Get(pk); ok {
		t.Fatal("a missing file knows a key")
	}
	write := func(checked int64, p Pool) {
		b, _ := Pools{Checked: checked, Payers: map[string]Pool{pk.Hex(): p}}.JSON()
		if err := WriteAtomic(path, b); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.looked = time.Time{} // not this second again: look now
		f.mu.Unlock()
	}
	write(100, Pool{List: true, Entries: 3, Invalid: 1, Sponsored: 2})
	if p, at, ok := f.Get(pk); !ok || p.Sponsored != 2 || p.Invalid != 1 || at.Unix() != 100 {
		t.Fatalf("first read: %+v %v %v", p, at, ok)
	}
	write(220, Pool{List: true, Entries: 14, Sponsored: 14})
	if p, at, ok := f.Get(pk); !ok || p.Sponsored != 14 || at.Unix() != 220 {
		t.Fatalf("after a change: %+v %v %v", p, at, ok)
	}
	// a file torn or emptied keeps the last good report
	os.WriteFile(path, []byte("{"), 0o600)
	f.mu.Lock()
	f.looked = time.Time{}
	f.mu.Unlock()
	if p, _, ok := f.Get(pk); !ok || p.Sponsored != 14 {
		t.Fatalf("after a bad file: %+v %v", p, ok)
	}
	if _, _, ok := f.Get(keys(1)[0]); ok {
		t.Fatal("a key the job did not cover is known")
	}
	var back Pools
	b, _ := Pools{Checked: 1, Payers: map[string]Pool{"k": {}}}.JSON()
	if json.Unmarshal(b, &back) != nil || back.Checked != 1 || len(back.Payers) != 1 {
		t.Fatalf("round trip: %s", b)
	}
}
