package main

import (
	"errors"
	"iter"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/payers"
)

// fakeBooks stands in for the ledger, the payers index and the store: who
// is unpaid since when, which events each key pays for and when each was
// last wanted (stored or asked for), and what was removed.
type fakeBooks struct {
	now     time.Time
	unpaid  map[nostr.PubKey]billing.Unpaid
	events  map[nostr.ID]fakeEvent
	removed []nostr.ID
	flushed int
	flushOK error
	// onRemove runs before a chunk is removed
	onRemove func(ids []nostr.ID)
	missing  map[nostr.ID]bool // listed by the index, not in the store
}

type fakeEvent struct {
	payer  nostr.PubKey
	wanted time.Time
}

func (f *fakeBooks) sweeper(keep, keepSponsored time.Duration) *sweeper {
	return &sweeper{Keep: keep, KeepSponsored: keepSponsored,
		Unpaid: func() map[nostr.PubKey]billing.Unpaid { return f.unpaid },
		Flush:  func(time.Time) error { f.flushed++; return f.flushOK },
		Unwanted: func(since map[nostr.PubKey]time.Time, limit int) (list []payers.Due, more bool, err error) {
			var ids []nostr.ID
			for id := range f.events {
				ids = append(ids, id)
			}
			slices.SortFunc(ids, func(a, b nostr.ID) int { return slices.Compare(a[:], b[:]) })
			for _, id := range ids {
				e := f.events[id]
				from, ok := since[e.payer]
				if !ok || (!from.IsZero() && !e.wanted.Before(from)) {
					continue
				}
				list = append(list, payers.Due{ID: id, Payer: e.payer})
			}
			return list, false, nil
		},
		Remove: func(ids []nostr.ID) (int, int64) {
			if f.onRemove != nil {
				f.onRemove(ids)
			}
			n := 0
			for _, id := range ids {
				if f.missing[id] {
					continue
				}
				if _, ok := f.events[id]; ok {
					delete(f.events, id)
					f.removed = append(f.removed, id)
					n++
				}
			}
			return n, int64(n) * 1000
		},
		Now: func() time.Time { return f.now },
	}
}

func eid(b ...byte) (id nostr.ID) { copy(id[:], b); return id }

func pkOf(b byte) (pk nostr.PubKey) { pk[0] = b; return pk }

func sortedIDs(ids []nostr.ID) []nostr.ID {
	out := slices.Clone(ids)
	slices.SortFunc(out, func(a, b nostr.ID) int { return slices.Compare(a[:], b[:]) })
	return out
}

// The rule: a payer's events go when nobody has paid for 30 days and
// nobody wanted them in the last 30; a sponsored key's after 7 and 7.
// A day short of that nothing goes.
func TestSweepRemovesWhatIsUnpaidLongEnoughAndUnwanted(t *testing.T) {
	now := time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	payer, sponsored, early, earlyS, funded := pkOf(1), pkOf(2), pkOf(3), pkOf(4), pkOf(5)
	f := &fakeBooks{now: now,
		unpaid: map[nostr.PubKey]billing.Unpaid{
			payer:     {Since: now.Add(-30 * day), Paid: true},
			sponsored: {Since: now.Add(-7 * day)},
			early:     {Since: now.Add(-30*day + time.Minute), Paid: true}, // a minute short
			earlyS:    {Since: now.Add(-7*day + time.Minute)},
		},
		events: map[nostr.ID]fakeEvent{
			eid(1, 1): {payer, now.Add(-40 * day)},     // goes
			eid(1, 2): {payer, now.Add(-29 * day)},     // wanted 29 days ago: stays
			eid(1, 3): {payer, now.Add(-30*day - 1)},   // wanted just before the 30 days: goes
			eid(2, 1): {sponsored, now.Add(-8 * day)},  // goes
			eid(2, 2): {sponsored, now.Add(-6 * day)},  // stays
			eid(3, 1): {early, now.Add(-90 * day)},     // its key is not due
			eid(4, 1): {earlyS, now.Add(-90 * day)},    // its key is not due
			eid(5, 1): {funded, now.Add(-900 * day)},   // paid for: not listed as unpaid at all
			eid(1, 4): {payer, now.Add(-8 * day)},      // a payer's event is not judged by the 7 days
			eid(2, 3): {sponsored, now.Add(-29 * day)}, // a sponsored key's is
		},
	}
	var told []string
	sw := f.sweeper(30*day, 7*day)
	sw.Tell = func(s string) { told = append(told, s) }
	out := sw.pass()
	want := []nostr.ID{eid(1, 1), eid(1, 3), eid(2, 1), eid(2, 3)}
	if got := sortedIDs(f.removed); !slices.Equal(got, want) {
		t.Fatalf("removed %v, want %v", got, want)
	}
	if f.flushed != 1 {
		t.Fatalf("what was asked for was written %d times before listing, want once", f.flushed)
	}
	if out[payer].events != 2 || out[sponsored].events != 2 || out[payer].bytes != 2000 {
		t.Fatalf("summary %+v %+v", out[payer], out[sponsored])
	}
	if len(told) != 1 {
		t.Fatalf("the admin was told %d times: %v", len(told), told)
	}
	for _, want := range []string{
		"events were removed from the relay.",
		"2 events (2.0 kB) that nostr:" + nip19.EncodeNpub(payer) + " paid for: nobody has paid for them since 2026-12-21 and nobody asked for them in the last 30 days.",
		"2 events (2.0 kB) that nostr:" + nip19.EncodeNpub(sponsored) + " paid for: nobody has paid for them since 2027-01-13 and nobody asked for them in the last 7 days.",
	} {
		if !strings.Contains(told[0], want) {
			t.Errorf("the admin's message lacks %q:\n%s", want, told[0])
		}
	}
	// a second pass finds nothing and tells nobody
	f.removed, told = nil, nil
	sw.pass()
	if len(f.removed) != 0 || len(told) != 0 {
		t.Fatalf("second pass removed %v, told %v", f.removed, told)
	}
	// a minute later the two early keys are due
	f.now = now.Add(time.Minute)
	sw.pass()
	if got, want := sortedIDs(f.removed), []nostr.ID{eid(3, 1), eid(4, 1)}; !slices.Equal(got, want) {
		t.Fatalf("a minute later removed %v, want %v", got, want)
	}
}

// With a time of 0 a kind of key is left alone, and with both 0 nothing is
// ever removed for being unpaid.
func TestSweepOffByDefault(t *testing.T) {
	now := time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC)
	year := 365 * 24 * time.Hour
	payer, sponsored := pkOf(1), pkOf(2)
	mk := func() *fakeBooks {
		return &fakeBooks{now: now,
			unpaid: map[nostr.PubKey]billing.Unpaid{payer: {Since: now.Add(-year), Paid: true}, sponsored: {Since: now.Add(-year)}},
			events: map[nostr.ID]fakeEvent{eid(1): {payer, now.Add(-year)}, eid(2): {sponsored, now.Add(-year)}}}
	}
	f := mk()
	f.sweeper(0, 0).pass()
	if len(f.removed) != 0 || f.flushed != 0 {
		t.Fatalf("off, and removed %v", f.removed)
	}
	f = mk()
	f.sweeper(0, time.Hour).pass()
	if !slices.Equal(f.removed, []nostr.ID{eid(2)}) {
		t.Fatalf("only sponsored keys on: removed %v", f.removed)
	}
	f = mk()
	f.sweeper(time.Hour, 0).pass()
	if !slices.Equal(f.removed, []nostr.ID{eid(1)}) {
		t.Fatalf("only payers on: removed %v", f.removed)
	}
}

// The purge list: everything such a key pays for goes at once, wanted or
// not, paid for or not, and with the rule itself off.
func TestSweepPurgesAKeyWhateverItPaid(t *testing.T) {
	now := time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC)
	spammer, member := pkOf(1), pkOf(2)
	f := &fakeBooks{now: now, unpaid: map[nostr.PubKey]billing.Unpaid{},
		events: map[nostr.ID]fakeEvent{
			eid(1, 1): {spammer, now.Add(-time.Minute)}, // asked for a minute ago
			eid(1, 2): {spammer, now.Add(-time.Hour)},
			eid(2, 1): {member, now.Add(-9000 * time.Hour)},
		}}
	sw := f.sweeper(0, 0)
	sw.Purge = func() []nostr.PubKey { return []nostr.PubKey{spammer} }
	var told string
	sw.Tell = func(s string) { told = s }
	sw.pass()
	if got, want := sortedIDs(f.removed), []nostr.ID{eid(1, 1), eid(1, 2)}; !slices.Equal(got, want) {
		t.Fatalf("removed %v, want %v", got, want)
	}
	if !strings.Contains(told, "2 events (2.0 kB) that nostr:"+nip19.EncodeNpub(spammer)+" paid for: the key is on the purge list.") {
		t.Fatalf("the admin's message: %s", told)
	}
}

// A key that pays while its events are being removed keeps the rest: who
// is due is asked again before every chunk.
func TestSweepStopsForAKeyThatPaysMeanwhile(t *testing.T) {
	now := time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	pk, other := pkOf(1), pkOf(2)
	f := &fakeBooks{now: now,
		unpaid: map[nostr.PubKey]billing.Unpaid{pk: {Since: now.Add(-40 * day), Paid: true}, other: {Since: now.Add(-40 * day), Paid: true}},
		events: map[nostr.ID]fakeEvent{}}
	for i := range 10 {
		f.events[eid(1, byte(i))] = fakeEvent{pk, now.Add(-50 * day)}
		f.events[eid(2, byte(i))] = fakeEvent{other, now.Add(-50 * day)}
	}
	chunks := 0
	f.onRemove = func(ids []nostr.ID) {
		if f.events[ids[0]].payer != pk {
			return
		}
		if chunks++; chunks == 2 {
			// the payment lands while the second chunk is in the works
			f.unpaid = map[nostr.PubKey]billing.Unpaid{other: f.unpaid[other]}
		}
	}
	sw := f.sweeper(30*day, 7*day)
	sw.Chunk = 3
	sw.pass()
	left, leftOther := 0, 0
	for _, e := range f.events {
		if e.payer == pk {
			left++
		} else {
			leftOther++
		}
	}
	if left != 4 {
		t.Fatalf("the key that paid keeps %d of 10 events, want 4: two chunks of 3 were in the works", left)
	}
	if leftOther != 0 {
		t.Fatalf("the key that did not pay keeps %d events", leftOther)
	}
}

// When what was asked for lately cannot be written, the list would be
// stale: nothing is removed.
func TestSweepRemovesNothingWithoutAFreshList(t *testing.T) {
	now := time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC)
	pk := pkOf(1)
	f := &fakeBooks{now: now, flushOK: errors.New("disk full"),
		unpaid: map[nostr.PubKey]billing.Unpaid{pk: {Since: now.Add(-9000 * time.Hour), Paid: true}},
		events: map[nostr.ID]fakeEvent{eid(1): {pk, now.Add(-9000 * time.Hour)}}}
	f.sweeper(time.Hour, time.Hour).pass()
	if len(f.removed) != 0 {
		t.Fatalf("removed %v", f.removed)
	}
}

// Events the index lists and the store does not have end a pass, they do
// not spin it.
func TestSweepEndsWhenTheStoreLacksWhatIsListed(t *testing.T) {
	now := time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC)
	pk := pkOf(1)
	f := &fakeBooks{now: now, missing: map[nostr.ID]bool{eid(1): true, eid(2): true},
		unpaid: map[nostr.PubKey]billing.Unpaid{pk: {Since: now.Add(-9000 * time.Hour), Paid: true}},
		events: map[nostr.ID]fakeEvent{eid(1): {pk, now.Add(-9000 * time.Hour)}, eid(2): {pk, now.Add(-9000 * time.Hour)}, eid(3): {pk, now.Add(-9000 * time.Hour)}}}
	sw := f.sweeper(time.Hour, time.Hour)
	sw.Chunk = 1
	done := make(chan map[nostr.PubKey]*swept, 1)
	go func() { done <- sw.pass() }()
	select {
	case out := <-done:
		if out[pk].events != 1 || !slices.Equal(f.removed, []nostr.ID{eid(3)}) {
			t.Fatalf("removed %v", f.removed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pass does not end")
	}
}

func TestStandingLine(t *testing.T) {
	now := time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	f := &fakeBooks{now: now, unpaid: map[nostr.PubKey]billing.Unpaid{}}
	sw := f.sweeper(30*day, 7*day)
	if got := sw.standing(now); got != "unpaid: nobody keeps events stored that nobody pays for" {
		t.Fatalf("nobody: %q", got)
	}
	f.unpaid[pkOf(1)] = billing.Unpaid{Since: now.Add(-10 * day), Paid: true, StoredBytes: 75_000_000}
	f.unpaid[pkOf(2)] = billing.Unpaid{Since: now.Add(-2 * day), StoredBytes: 52_600_000}
	got := sw.standing(now)
	want := "unpaid: 2 keys keep 127.6 MB stored that nobody pays for; the most: " +
		pkOf(1).Hex() + " 75.0 MB (payer, unpaid since 2027-01-10, removal from 2027-02-09) " +
		pkOf(2).Hex() + " 52.6 MB (sponsored, unpaid since 2027-01-18, removal from 2027-01-25)"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestUnpaidRuleAndWarning(t *testing.T) {
	if got := unpaidRule(0); got != "" {
		t.Fatalf("rule off: %q", got)
	}
	rule := unpaidRule(30 * 24 * time.Hour)
	if want := "What you stored here stays for 30 days. After that the relay removes the events that nobody asked it for in that time. A top-up before then keeps them all."; rule != want {
		t.Fatalf("rule %q", rule)
	}
	pk := nostr.GetPublicKey(nostr.Generate())
	if got := warnText("Mammut", "", pk, "out", billing.Account{}, 0, "", rule); !strings.Contains(got, "ran out") || !strings.Contains(got, rule) {
		t.Fatalf("the warning of an empty balance lacks the rule: %q", got)
	}
	if got := warnText("Mammut", "", pk, "low", billing.Account{Balance: 5}, 3, "", rule); strings.Contains(got, "removes") {
		t.Fatalf("a low balance is told about removal: %q", got)
	}
}

// Spared events stay when their key is due, and are not counted as missing;
// a purged key's events are not asked about.
func TestSweepSparesWhatSpareNames(t *testing.T) {
	now := time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC)
	pk, spammer := pkOf(1), pkOf(2)
	old := now.Add(-9000 * time.Hour)
	f := &fakeBooks{now: now,
		unpaid: map[nostr.PubKey]billing.Unpaid{pk: {Since: old, Paid: true}},
		events: map[nostr.ID]fakeEvent{eid(1, 1): {pk, old}, eid(1, 2): {pk, old}, eid(1, 3): {pk, old}, eid(2, 1): {spammer, old}, eid(2, 2): {spammer, old}}}
	sw := f.sweeper(time.Hour, time.Hour)
	sw.Chunk = 2
	sw.Purge = func() []nostr.PubKey { return []nostr.PubKey{spammer} }
	var asked []nostr.ID
	sw.Spare = func(ids []nostr.ID) map[nostr.ID]bool {
		asked = append(asked, ids...)
		return map[nostr.ID]bool{eid(1, 2): true, eid(2, 1): true}
	}
	out := sw.pass()
	if got, want := sortedIDs(f.removed), []nostr.ID{eid(1, 1), eid(1, 3), eid(2, 1), eid(2, 2)}; !slices.Equal(got, want) {
		t.Fatalf("removed %v, want %v: the unpaid key keeps what is spared, the purged key nothing", got, want)
	}
	if out[pk].events != 2 || out[pk].spared != 1 || out[spammer].events != 2 || out[spammer].spared != 0 {
		t.Fatalf("summary %+v %+v", out[pk], out[spammer])
	}
	for _, id := range asked {
		if f.events[id].payer == spammer || id[0] == 2 {
			t.Fatalf("Spare was asked about a purged key's event %v", id)
		}
	}
	// the spared one is still listed next time, and stays again
	f.removed = nil
	sw.pass()
	if len(f.removed) != 0 {
		t.Fatalf("second pass removed %v", f.removed)
	}
}

// What the store does not return is spared: a store that fails to answer
// must not let a deletion request through.
func TestSpareLeavesWhatTheStoreDoesNotReturn(t *testing.T) {
	plain := nostr.Event{ID: eid(1), Kind: 1, PubKey: pkOf(1)}
	var answer []nostr.Event
	spare := spareUnpaid(func(nostr.Filter, int) iter.Seq[nostr.Event] { return slices.Values(answer) }, func(nostr.PubKey) bool { return false })
	if got := spare([]nostr.ID{eid(1), eid(2)}); !got[eid(1)] || !got[eid(2)] {
		t.Fatalf("the store returned nothing and %v is spared, want both", got)
	}
	answer = []nostr.Event{plain}
	if got := spare([]nostr.ID{eid(1), eid(2)}); got[eid(1)] || !got[eid(2)] {
		t.Fatalf("spared %v, want only the event the store did not return", got)
	}
}

// A key waits while its own time is not up: 30 days for a payer, 7 for a
// key that only ever stored on a sponsor's pool.
func TestWaitingGoesByEachKeysOwnTime(t *testing.T) {
	now := time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	sw := &sweeper{Keep: 30 * day, KeepSponsored: 7 * day, Unpaid: func() map[nostr.PubKey]billing.Unpaid {
		return map[nostr.PubKey]billing.Unpaid{
			pkOf(1): {Since: now.Add(-10 * day), Paid: true},
			pkOf(2): {Since: now.Add(-31 * day), Paid: true},
			pkOf(3): {Since: now.Add(-3 * day)},
			pkOf(4): {Since: now.Add(-10 * day)},
		}
	}}
	got := sw.waiting(now)
	if !got[pkOf(1)] || got[pkOf(2)] || !got[pkOf(3)] || got[pkOf(4)] {
		t.Fatalf("waiting: %v, want the payer of 10 days and the sponsored key of 3", got)
	}
}
