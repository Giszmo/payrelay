package trust

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
)

// A member's own list is kept over a restart, read by the job as it was
// saved, and gone when the member drops it.
func TestOwnListIsSavedReadAndDropped(t *testing.T) {
	k := keys(4)
	me, a, b, other := k[0], k[1], k[2], k[3]
	path := filepath.Join(t.TempDir(), "sponsored.json")
	if got, err := LoadOwn(path); err != nil || len(got) != 0 {
		t.Fatalf("no file: %v %v", got, err)
	}
	f, err := OpenOwn(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.Get(me); ok {
		t.Fatal("a list before one was made")
	}
	at := time.Unix(1_800_000_000, 0)
	// b twice: kept once, with the first note; notes are trimmed
	if err := f.Set(me, []OwnEntry{{Key: a.Hex(), Note: "  Alice "}, {Key: b.Hex()}, {Key: b.Hex(), Note: "again"}}, at); err != nil {
		t.Fatal(err)
	}
	if err := f.Set(other, nil, at); err != nil { // nobody: a list all the same
		t.Fatal(err)
	}
	want := OwnList{Keys: []OwnEntry{{Key: a.Hex(), Note: "Alice"}, {Key: b.Hex()}}, At: 1_800_000_000}
	for _, file := range []*OwnFile{f, reopen(t, path)} {
		got, ok := file.Get(me)
		if !ok || got.At != want.At || len(got.Keys) != 2 || got.Keys[0] != want.Keys[0] || got.Keys[1] != want.Keys[1] {
			t.Fatalf("list %+v %v, want %+v", got, ok, want)
		}
		if got, ok := file.Get(other); !ok || len(got.Keys) != 0 {
			t.Fatalf("the empty list: %+v %v", got, ok)
		}
	}
	job, err := LoadOwn(path)
	if err != nil || len(job) != 2 || len(job[me]) != 2 || job[me][0] != a || job[me][1] != b {
		t.Fatalf("the job reads %v %v", job, err)
	}
	if keys, ok := job[other]; !ok || len(keys) != 0 {
		t.Fatalf("the job reads the empty list as %v %v", keys, ok)
	}
	if err := f.Remove(me); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove(me); err != nil { // nothing to drop is no error
		t.Fatal(err)
	}
	if _, ok := reopen(t, path).Get(me); ok {
		t.Fatal("a dropped list is still there after a restart")
	}
	if job, _ := LoadOwn(path); len(job) != 1 {
		t.Fatalf("after the drop the job reads %v", job)
	}
}

func reopen(t *testing.T, path string) *OwnFile {
	t.Helper()
	f, err := OpenOwn(path)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// What is no list is refused, and what was saved before stays.
func TestOwnListRefusals(t *testing.T) {
	k := keys(MaxOwn + 2)
	me := k[0]
	path := filepath.Join(t.TempDir(), "sponsored.json")
	f := reopen(t, path)
	if err := f.Set(me, []OwnEntry{{Key: k[1].Hex(), Note: "kept"}}, time.Unix(5, 0)); err != nil {
		t.Fatal(err)
	}
	full := make([]OwnEntry, 0, MaxOwn+1)
	for _, pk := range k[1:] {
		full = append(full, OwnEntry{Key: pk.Hex()})
	}
	for name, c := range map[string]struct {
		keys []OwnEntry
		says string
	}{
		"no key":         {[]OwnEntry{{Key: k[1].Hex()}, {Key: "npub1notakey"}}, "entry 2 is not a public key"},
		"off the curve":  {[]OwnEntry{{Key: offCurve(t)}}, "entry 1 is not a public key"},
		"the member":     {[]OwnEntry{{Key: me.Hex()}}, "entry 1 is your own key"},
		"a long note":    {[]OwnEntry{{Key: k[1].Hex(), Note: strings.Repeat("ä", MaxOwnNote+1)}}, "longer than 60 characters"},
		"a control char": {[]OwnEntry{{Key: k[1].Hex(), Note: "a\nb"}}, "not plain text"},
		"too many":       {full, "500 keys at most, this one has 501"},
	} {
		err := f.Set(me, c.keys, time.Unix(9, 0))
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want %q", name, err, c.says)
		}
	}
	// as many as fit, with notes as long as they may be
	for i := range full {
		full[i].Note = strings.Repeat("ä", MaxOwnNote)
	}
	if err := f.Set(k[1], full[1:], time.Unix(9, 0)); err != nil {
		t.Fatalf("a full list: %v", err)
	}
	if st, err := os.Stat(path); err != nil || st.Size() > 200<<10 {
		t.Fatalf("a full list takes %v bytes (%v): more than a request may carry", st.Size(), err)
	}
	if got, _ := reopen(t, path).Get(me); len(got.Keys) != 1 || got.Keys[0].Note != "kept" || got.At != 5 {
		t.Fatalf("a refused list changed the saved one: %+v", got)
	}
	// a file that cannot be written: the list stays what it was, also in memory
	f.Path = filepath.Join(t.TempDir(), "no-such-dir", "sponsored.json")
	if err := f.Set(me, nil, time.Unix(9, 0)); err == nil {
		t.Fatal("no error for a list that was not saved")
	}
	if got, _ := f.Get(me); len(got.Keys) != 1 {
		t.Fatalf("a list that was not saved is held: %+v", got)
	}
}

// A file the job cannot read is an error, never "no lists": without its
// list a member would sponsor everyone it follows.
func TestBrokenOwnListsAreAnError(t *testing.T) {
	k := keys(1)
	for name, content := range map[string]string{
		"cut off":     `{"` + k[0].Hex() + `": {"keys": [{"key": "`,
		"no key":      `{"zz": {"keys": [], "at": 1}}`,
		"no list key": `{"` + k[0].Hex() + `": {"keys": [{"key": "abcd"}], "at": 1}}`,
	} {
		path := filepath.Join(t.TempDir(), "sponsored.json")
		os.WriteFile(path, []byte(content), 0o600)
		if got, err := LoadOwn(path); err == nil {
			t.Errorf("%s: read as %v", name, got)
		}
	}
	path := filepath.Join(t.TempDir(), "sponsored.json")
	os.WriteFile(path, []byte("{"), 0o600)
	if _, err := OpenOwn(path); err == nil {
		t.Error("the relay opens a broken file as no lists, and would overwrite it")
	}
}

// With a list of its own a payer sponsors the keys on it and not the keys
// it follows; an empty one sponsors nobody; and the report for the page
// says which of the two counted.
func TestOwnListCountsInsteadOfTheFollowList(t *testing.T) {
	k := keys(8)
	alice, bob, carol, dave, f1, f2, picked, banned := k[0], k[1], k[2], k[3], k[4], k[5], k[6], k[7]
	l := Ledger{
		alice: {Balance: 500_000, Pool: 500_000},  // follows f1 and f2, picked one key and a banned one
		bob:   {Balance: 500_000, Parts: 500_000}, // follows f1, made an empty list
		carol: {Balance: 500_000, Pool: 500_000},  // follows f2, no list of her own
		dave:  {Balance: 500_000, Pool: 500_000},  // no follow list anywhere, picked f1
	}
	follow := func(pk nostr.PubKey, ps ...nostr.PubKey) nostr.Event {
		e := nostr.Event{Kind: 3, PubKey: pk}
		for _, p := range ps {
			e.Tags = append(e.Tags, nostr.Tag{"p", p.Hex()})
		}
		return e
	}
	lists := map[nostr.PubKey]nostr.Event{alice: follow(alice, f1, f2), bob: follow(bob, f1), carol: follow(carol, f2)}
	own := map[nostr.PubKey][]nostr.PubKey{alice: {picked, banned, alice}, bob: {}, dave: {f1}}
	r := Compute(l, Open(lists, own), Params{Banned: func(pk nostr.PubKey) bool { return pk == banned }})
	sponsors := func(pk nostr.PubKey) string {
		var s []string
		for _, sp := range r.Sponsors[pk] {
			for name, key := range map[string]nostr.PubKey{"alice": alice, "bob": bob, "carol": carol, "dave": dave} {
				if key == sp {
					s = append(s, name)
				}
			}
		}
		return strings.Join(s, ",")
	}
	if got := sponsors(picked); got != "alice" {
		t.Errorf("the picked key is sponsored by %q, want alice", got)
	}
	if got := sponsors(f1); got != "dave" { // not alice or bob, who follow it
		t.Errorf("f1 is sponsored by %q, want dave alone", got)
	}
	if got := sponsors(f2); got != "carol" { // not alice, who follows it
		t.Errorf("f2 is sponsored by %q, want carol alone", got)
	}
	if got := sponsors(banned); got != "" {
		t.Errorf("a banned key is sponsored by %q", got)
	}
	if r.Tiers[picked] != gate.T2 || r.Tiers[f1] != gate.T2 || r.Tiers[f2] != gate.T2 {
		t.Errorf("tiers: %v %v %v", r.Tiers[picked], r.Tiers[f1], r.Tiers[f2])
	}
	got := Report(time.Unix(7, 0), l.Sponsors(), lists, own, r)
	want := map[nostr.PubKey]Pool{
		alice: {Own: true, Entries: 3, Sponsored: 1},
		bob:   {Own: true},
		carol: {List: true, Entries: 1, Sponsored: 1},
		dave:  {Own: true, Entries: 1, Sponsored: 1},
	}
	for pk, w := range want {
		if g, ok := got.Payers[pk.Hex()]; !ok || g != w {
			t.Errorf("%s: %+v (%v), want %+v", pk.Hex()[:8], g, ok, w)
		}
	}
	// without own lists nothing changed: alice sponsors whom she follows
	r = Compute(l, Open(lists, nil), Params{})
	if len(r.Sponsors[f1]) != 2 || len(r.Sponsors[f2]) != 2 || len(r.Sponsors[picked]) != 0 {
		t.Errorf("without own lists: f1 %d, f2 %d, picked %d sponsors", len(r.Sponsors[f1]), len(r.Sponsors[f2]), len(r.Sponsors[picked]))
	}
}

// Listed is true for a key with a list, and stays true for a while after
// the list was removed: that long the relay may still sponsor its keys.
func TestListedOutlastsARemovedList(t *testing.T) {
	k := keys(3)
	me, a, other := k[0], k[1], k[2]
	path := filepath.Join(t.TempDir(), "sponsored.json")
	f, err := OpenOwn(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	f.clock = func() time.Time { return now }
	if f.Listed(me) {
		t.Fatal("listed before a list was made")
	}
	if err := f.Remove(me); err != nil || f.Listed(me) {
		t.Fatalf("removing no list made one: %v", err)
	}
	if err := f.Set(me, []OwnEntry{{Key: a.Hex()}}, now); err != nil {
		t.Fatal(err)
	}
	if !f.Listed(me) || f.Listed(other) {
		t.Fatal("a list is not told from none")
	}
	// an empty list is a list
	if err := f.Set(other, nil, now); err != nil || !f.Listed(other) {
		t.Fatalf("an empty list: %v", err)
	}
	if err := f.Remove(me); err != nil {
		t.Fatal(err)
	}
	now = now.Add(ownLinger - time.Second)
	if !f.Listed(me) {
		t.Fatal("a list just removed no longer counts")
	}
	now = now.Add(time.Second)
	if f.Listed(me) {
		t.Fatal("a removed list counts for good")
	}
	// made again and removed again, the time counts from the last removal
	if err := f.Set(me, []OwnEntry{{Key: a.Hex()}}, now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if err := f.Remove(me); err != nil || !f.Listed(me) {
		t.Fatalf("removed again: %v", err)
	}
	// a file that could not be written removed nothing, and says so
	f.Path = filepath.Join(t.TempDir(), "no-such-dir", "sponsored.json")
	if err := f.Remove(other); err == nil || !f.Listed(other) {
		t.Fatalf("a failed removal: %v", err)
	}
}

// The relay reads from the job's report whose keys are from a list.
func TestLoadListed(t *testing.T) {
	k := keys(3)
	path := filepath.Join(t.TempDir(), "pools.json")
	if got, err := LoadListed(path); err != nil || len(got) != 0 {
		t.Fatalf("no file: %v %v", got, err)
	}
	p := Pools{Checked: 1, Payers: map[string]Pool{k[0].Hex(): {Own: true, Entries: 1, Sponsored: 1}, k[1].Hex(): {List: true, Entries: 3, Sponsored: 3}, "nonsense": {Own: true}}}
	b, _ := p.JSON()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadListed(path)
	if err != nil || len(got) != 1 || !got[k[0]] || got[k[1]] || got[k[2]] {
		t.Fatalf("%v %v", got, err)
	}
	if err := os.WriteFile(path, []byte("{half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadListed(path); err == nil {
		t.Fatal("a broken report read as no lists")
	}
}
