package payers

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/PowerDNS/lmdb-go/lmdb"
)

func open(t *testing.T) *Index {
	t.Helper()
	ix, err := Open(filepath.Join(t.TempDir(), "payers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ix.Close)
	return ix
}

func ids(list []Due) []nostr.ID {
	out := make([]nostr.ID, len(list))
	for i, d := range list {
		out[i] = d.ID
	}
	slices.SortFunc(out, func(a, b nostr.ID) int { return slices.Compare(a[:], b[:]) })
	return out
}

func id(b byte) (i nostr.ID) { i[0] = b; return i }

// The rule the relay removes by: an event goes when its payer is listed,
// it was stored before the moment given, and nobody asked for it on that
// moment's day or later.
func TestUnwantedIsWhatNobodyAskedForSince(t *testing.T) {
	ix := open(t)
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	dry, other := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	// stored 40 days ago by the key that ran dry
	never, lately, longAgo, onTheDay := id(1), id(2), id(3), id(4)
	for _, i := range []nostr.ID{never, lately, longAgo, onTheDay} {
		ix.setAt(i, dry, now.Add(-40*day))
	}
	fresh := id(5) // stored 10 days ago
	ix.setAt(fresh, dry, now.Add(-10*day))
	others := id(6) // somebody else's
	ix.setAt(others, other, now.Add(-40*day))

	ask := func(i nostr.ID, at time.Time) {
		t.Helper()
		ix.Asked(i)
		if err := ix.Flush(at); err != nil {
			t.Fatal(err)
		}
	}
	ask(longAgo, now.Add(-35*day))
	ask(onTheDay, now.Add(-30*day).Add(-14*time.Hour)) // 01:00 of the day the 30 days began on
	ask(lately, now.Add(-2*day))

	list, more, err := ix.Unwanted(map[nostr.PubKey]time.Time{dry: now.Add(-30 * day)}, 0)
	if err != nil || more {
		t.Fatal(err, more)
	}
	if got, want := ids(list), []nostr.ID{never, longAgo}; !slices.Equal(got, want) {
		t.Fatalf("unwanted %v, want %v: never asked for, and last asked for 35 days ago", got, want)
	}
	for _, d := range list {
		if d.Payer != dry {
			t.Fatalf("payer of %v: %v", d.ID, d.Payer)
		}
	}
	// the zero time takes everything the key pays for, and nothing else
	list, _, _ = ix.Unwanted(map[nostr.PubKey]time.Time{dry: {}}, 0)
	if got, want := ids(list), []nostr.ID{never, lately, longAgo, onTheDay, fresh}; !slices.Equal(got, want) {
		t.Fatalf("all of the key: %v, want %v", got, want)
	}
	// a limit stops the list and says so
	list, more, _ = ix.Unwanted(map[nostr.PubKey]time.Time{dry: {}}, 2)
	if len(list) != 2 || !more {
		t.Fatalf("limit 2: %d events, more %v", len(list), more)
	}
	if list, more, _ = ix.Unwanted(map[nostr.PubKey]time.Time{dry: {}}, 5); len(list) != 5 || more {
		t.Fatalf("limit 5 of 5: %d events, more %v", len(list), more)
	}
	if list, _, _ := ix.Unwanted(nil, 0); len(list) != 0 {
		t.Fatalf("nobody listed: %v", list)
	}
}

// Asking again on a later day moves the day; asking for what nobody pays
// for leaves no trace; and an event that goes takes its record with it, so
// that the same id stored again later starts as never asked for.
func TestAskedIsKeptPerDayAndGoesWithTheEvent(t *testing.T) {
	ix := open(t)
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	pk := nostr.GetPublicKey(nostr.Generate())
	a, unknown := id(1), id(2)
	ix.setAt(a, pk, now.Add(-time.Hour))
	if _, ok := ix.LastAsked(a); ok {
		t.Fatal("asked for before anybody asked")
	}
	ix.Asked(a)
	if _, ok := ix.LastAsked(a); ok {
		t.Fatal("asked for before the flush")
	}
	ix.Asked(unknown)
	ix.Flush(now)
	at, ok := ix.LastAsked(a)
	if !ok || !at.Equal(time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("last asked %v %v", at, ok)
	}
	if _, ok := ix.LastAsked(unknown); ok {
		t.Fatal("an event nobody pays for has a day")
	}
	// an older flush does not move the day back
	ix.Asked(a)
	ix.Flush(now.Add(-48 * time.Hour))
	if at, _ := ix.LastAsked(a); at.Day() != 17 {
		t.Fatalf("the day moved back to %v", at)
	}
	ix.Asked(a)
	ix.Flush(now.Add(48 * time.Hour))
	if at, _ := ix.LastAsked(a); at.Day() != 19 {
		t.Fatalf("the day did not move on: %v", at)
	}
	if err := ix.Apply([]Op{{ID: a, Gone: true}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := ix.LastAsked(a); ok {
		t.Fatal("the event went and its day stayed")
	}
	ix.setAt(a, pk, now)
	if _, ok := ix.LastAsked(a); ok {
		t.Fatal("stored again, and asked for already")
	}
}

// A payer recorded before reads were counted has no time of storing: such
// an event is older than any moment the relay asks about.
func TestUnwantedTakesEventsStoredBeforeTimesWereKept(t *testing.T) {
	ix := open(t)
	pk := nostr.GetPublicKey(nostr.Generate())
	old := id(9)
	if err := ix.env.Update(func(txn *lmdb.Txn) error { return txn.Put(ix.dbi, old[:], pk[:], 0) }); err != nil {
		t.Fatal(err)
	}
	list, _, err := ix.Unwanted(map[nostr.PubKey]time.Time{pk: time.Now().Add(-time.Hour)}, 0)
	if err != nil || len(list) != 1 || list[0].ID != old {
		t.Fatalf("%v %v", list, err)
	}
}

// A relay from before the day was kept opens two databases in an
// environment for two. It must go on working with a directory that this
// version wrote, or going back to it would lose who pays for what.
func TestTheOlderRelayReadsWhatThisOneWrote(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "payers")
	ix, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	pk := nostr.GetPublicKey(nostr.Generate())
	a := id(1)
	ix.setAt(a, pk, time.Now().Add(-time.Hour))
	ix.Asked(a)
	ix.Flush(time.Now())
	ix.Close()

	env, err := lmdb.NewEnv()
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	env.SetMaxDBs(2)
	env.SetMapSize(1 << 34)
	if err := env.Open(dir, lmdb.NoTLS, 0o644); err != nil {
		t.Fatal(err)
	}
	err = env.Update(func(txn *lmdb.Txn) error {
		dbi, err := txn.OpenDBI("payers", lmdb.Create)
		if err != nil {
			return err
		}
		if _, err := txn.OpenDBI("reads", lmdb.Create); err != nil {
			return err
		}
		v, err := txn.Get(dbi, a[:])
		if err != nil {
			return err
		}
		if p, ok := decodePayer(v); !ok || p.pk != pk {
			t.Errorf("payer read by the older relay: %v %v", p, ok)
		}
		return txn.Del(dbi, a[:], nil)
	})
	if err != nil {
		t.Fatal(err)
	}
}
