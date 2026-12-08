package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

type tellEnv struct {
	t        *Teller
	now      time.Time
	sponsors map[nostr.PubKey][]nostr.PubKey
	sent     [][]nostr.PubKey // the sponsors each message is about
	notes    []Note
	putIn    map[nostr.PubKey]int64 // what each sponsor put into its pool
	to       []nostr.PubKey
	reach    bool
	out      Outcome // what Send answers when it reaches the key
	looks    int     // calls of Send
	// after commit: what Send then does instead of sending
	lost      bool   // every relay said no: NotSent
	boom      bool   // it panics
	commitErr error  // what commit said, last time
	midway    func() // called between commit and the answer
	first     func() // called before commit: the look that takes its time
}

func newTellEnv(t *testing.T) *tellEnv {
	e := &tellEnv{now: time.Unix(1_800_000_000, 0), sponsors: map[nostr.PubKey][]nostr.PubKey{}, putIn: map[nostr.PubKey]int64{}, reach: true, out: Sent}
	e.t = e.teller(filepath.Join(t.TempDir(), "told.json"))
	return e
}

func (e *tellEnv) teller(path string) *Teller {
	return &Teller{Path: path, Now: func() time.Time { return e.now },
		Sponsors: func(pk nostr.PubKey) []nostr.PubKey { return e.sponsors[pk] },
		PutIn:    func(sp nostr.PubKey) int64 { return e.putIn[sp] },
		Send: func(n Note, commit func() error) Outcome {
			pk, sp := n.Key, append(slices.Clone(n.New), n.Again...)
			if n.Reminder {
				sp = n.All
			}
			e.looks++
			if !e.reach {
				return NotSent
			}
			if e.out != Sent {
				return e.out
			}
			if e.first != nil {
				e.first()
			}
			if e.commitErr = commit(); e.commitErr != nil {
				return NotSent
			}
			if e.midway != nil {
				e.midway()
			}
			if e.boom {
				panic("boom")
			}
			if e.lost {
				return NotSent
			}
			e.to = append(e.to, pk)
			e.sent = append(e.sent, slices.Clone(sp))
			e.notes = append(e.notes, n)
			return Sent
		}}
}

// signIn is a sign-in with its background work done.
func (e *tellEnv) signIn(pk nostr.PubKey) {
	if work := e.t.signedIn(pk); work != nil {
		work()
	}
}

func key() nostr.PubKey { return nostr.GetPublicKey(nostr.Generate()) }

const day = 24 * time.Hour

// A key is told of a sponsor once, however often it signs in and however
// much time passes.
func TestTellerTellsOfASponsorOnce(t *testing.T) {
	e := newTellEnv(t)
	k, a := key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	for range 5 {
		e.signIn(k)
	}
	e.now = e.now.Add(400 * day)
	e.signIn(k)
	if len(e.sent) != 1 || !slices.Equal(e.sent[0], []nostr.PubKey{a}) || e.to[0] != k {
		t.Fatalf("sent %v to %v, want one message about the sponsor", e.sent, e.to)
	}
	if e.t.Told() != 1 {
		t.Fatalf("Told = %d", e.t.Told())
	}
}

// A second sponsor is worth a second message, but not within a month of the
// first, and then it names only the sponsors not told of yet.
func TestTellerWritesAtMostOnceAMonth(t *testing.T) {
	e := newTellEnv(t)
	k, a, b, c := key(), key(), key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	e.signIn(k)
	e.sponsors[k] = []nostr.PubKey{a, b}
	e.now = e.now.Add(29 * day)
	e.signIn(k)
	if len(e.sent) != 1 {
		t.Fatalf("a second message after 29 days: %v", e.sent)
	}
	e.sponsors[k] = []nostr.PubKey{a, b, c}
	e.now = e.now.Add(2 * day)
	e.signIn(k)
	if len(e.sent) != 2 || !slices.Equal(e.sent[1], []nostr.PubKey{b, c}) {
		t.Fatalf("after 31 days sent %v, want a second message about the two new sponsors", e.sent)
	}
	// and from there a month again
	d := key()
	e.sponsors[k] = append(e.sponsors[k], d)
	e.now = e.now.Add(29 * day)
	e.signIn(k)
	if len(e.sent) != 2 {
		t.Fatalf("a third message 29 days after the second: %v", e.sent)
	}
}

// What was told survives a restart.
func TestTellerRemembersAcrossRestarts(t *testing.T) {
	e := newTellEnv(t)
	k, a, b := key(), key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	e.signIn(k)
	e.t = e.teller(e.t.Path)
	if err := e.t.Load(); err != nil {
		t.Fatal(err)
	}
	e.signIn(k)
	e.sponsors[k] = []nostr.PubKey{a, b}
	e.signIn(k)
	if len(e.sent) != 1 {
		t.Fatalf("told again after a restart: %v", e.sent)
	}
	e.now = e.now.Add(31 * day)
	e.signIn(k)
	if len(e.sent) != 2 || !slices.Equal(e.sent[1], []nostr.PubKey{b}) {
		t.Fatalf("after a restart and a month sent %v, want one more about the new sponsor only", e.sent)
	}
}

// A message that did not go out is not counted as told: the key is tried
// again, a day later at the earliest.
func TestTellerTriesAgainWhatDidNotGoOut(t *testing.T) {
	e := newTellEnv(t)
	k, a := key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	e.reach = false
	e.signIn(k)
	e.reach = true
	e.signIn(k)
	e.now = e.now.Add(23 * time.Hour)
	e.signIn(k)
	if len(e.sent) != 0 {
		t.Fatalf("tried again within a day: %v", e.sent)
	}
	e.now = e.now.Add(2 * time.Hour)
	e.signIn(k)
	if len(e.sent) != 1 {
		t.Fatalf("sent %v, want the message a day later", e.sent)
	}
}

// Nobody sponsors the key (any more), or only itself: no message.
func TestTellerNeedsASponsor(t *testing.T) {
	e := newTellEnv(t)
	k := key()
	e.signIn(k)
	e.sponsors[k] = []nostr.PubKey{k}
	e.signIn(k)
	if len(e.sent) != 0 {
		t.Fatalf("sent %v", e.sent)
	}
}

// No more keys an hour are looked at than PerHour; the others get their turn
// when they sign in later.
func TestTellerLooksAtAFewKeysAnHour(t *testing.T) {
	e := newTellEnv(t)
	e.t.PerHour = 3
	a := key()
	var keys []nostr.PubKey
	for range 5 {
		k := key()
		keys = append(keys, k)
		e.sponsors[k] = []nostr.PubKey{a}
		e.signIn(k)
	}
	if len(e.sent) != 3 {
		t.Fatalf("%d messages in the hour, want 3", len(e.sent))
	}
	e.now = e.now.Add(61 * time.Minute)
	for _, k := range keys {
		e.signIn(k)
	}
	if len(e.sent) != 5 {
		t.Fatalf("%d messages after the hour, want all 5", len(e.sent))
	}
}

// While one sign-in of a key is being worked on, another one of the same
// key starts nothing: two clients of one key get one message.
func TestTellerOneAtATimePerKey(t *testing.T) {
	e := newTellEnv(t)
	k, a := key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	first := e.t.signedIn(k)
	if first == nil || e.t.signedIn(k) != nil {
		t.Fatal("a second sign-in started work while the first was open")
	}
	first()
	e.signIn(k)
	if len(e.sent) != 1 {
		t.Fatalf("sent %v", e.sent)
	}
}

// Tell writes a NIP-17 message to the key's fallback and inbox relays
// through Publish and keeps a copy here. A key that chose "none" hears
// nothing.
func TestTellSendsAWrapUnlessTheKeySaidNone(t *testing.T) {
	sk := nostr.Generate()
	k := key()
	var relays []string
	var wraps, local []nostr.Event
	n := &Notifier{Path: filepath.Join(t.TempDir(), "prefs.json"), SK: sk, Fallback: []string{"wss://fallback.example"},
		Local: func(e nostr.Event) { local = append(local, e) },
		Publish: func(_ context.Context, r []string, e nostr.Event) (int, int) {
			relays, wraps = r, append(wraps, e)
			return 2, 1
		}}
	ready := 0
	took, unsure, err := n.Tell(t.Context(), k, []string{"wss://inbox.example"}, "hello", func() error {
		if len(wraps) != 0 {
			t.Error("ready was called after the message left")
		}
		ready++
		return nil
	})
	if err != nil || took != 2 || unsure != 1 || ready != 1 {
		t.Fatalf("Tell = %d, %d, %v; ready called %d times", took, unsure, err, ready)
	}
	if !slices.Equal(relays, []string{"wss://fallback.example", "wss://inbox.example"}) {
		t.Fatalf("relays = %v", relays)
	}
	if len(wraps) != 1 || len(local) != 1 || wraps[0].Kind != 1059 || wraps[0].Tags.Find("p")[1] != k.Hex() || !wraps[0].VerifySignature() {
		t.Fatalf("wraps = %+v, kept here %d", wraps, len(local))
	}
	if len(n.Fallback) != 1 {
		t.Fatalf("Tell changed the fallback relays: %v", n.Fallback)
	}
	if err := n.Set(k, Pref{Method: "none"}); err != nil {
		t.Fatal(err)
	}
	if took, unsure, err := n.Tell(t.Context(), k, nil, "hello", func() error { ready++; return nil }); took != 0 || unsure != 0 || err != nil || len(wraps) != 1 || ready != 1 {
		t.Fatalf("to a key that said none: %d, %d, %v, %d wraps, ready called %d times", took, unsure, err, len(wraps), ready)
	}
	if !n.Refuses(k) || n.Refuses(key()) {
		t.Fatalf("Refuses: the key that said none %v, a key that said nothing %v", n.Refuses(k), n.Refuses(key()))
	}
}

// When ready says no, nothing leaves.
func TestTellSendsNothingWhenReadyFails(t *testing.T) {
	published := 0
	var local []nostr.Event
	n := &Notifier{SK: nostr.Generate(), Fallback: []string{"wss://fallback.example"},
		Local:   func(e nostr.Event) { local = append(local, e) },
		Publish: func(context.Context, []string, nostr.Event) (int, int) { published++; return 1, 0 }}
	stop := errors.New("not written down")
	if took, unsure, err := n.Tell(t.Context(), key(), nil, "hello", func() error { return stop }); took != 0 || unsure != 0 || !errors.Is(err, stop) {
		t.Fatalf("Tell = %d, %d, %v", took, unsure, err)
	}
	if published != 0 || len(local) != 0 {
		t.Fatalf("published %d times, kept %d copies", published, len(local))
	}
}

// A message no outside relay took leaves no copy here: it is tried again
// another day, and a key reading its messages here would get one each time.
func TestTellKeepsNoCopyOfWhatNobodyTook(t *testing.T) {
	var local []nostr.Event
	n := &Notifier{SK: nostr.Generate(), Fallback: []string{"wss://fallback.example"},
		Local:   func(e nostr.Event) { local = append(local, e) },
		Publish: func(context.Context, []string, nostr.Event) (int, int) { return 0, 2 }}
	for range 7 {
		if took, unsure, err := n.Tell(t.Context(), key(), nil, "hello", nil); took != 0 || unsure != 2 || err != nil {
			t.Fatalf("Tell = %d, %d, %v", took, unsure, err)
		}
	}
	if len(local) != 0 {
		t.Fatalf("%d copies kept of messages nobody took", len(local))
	}
}

// Whatever a key chose for its notifications, Tell stays a NIP-17 message
// sent through Publish: anybody can set a choice, with relays of its own,
// and those must not be reached any other way. Their relays are added.
func TestTellGoesThroughPublishWhateverTheKeyChose(t *testing.T) {
	for _, method := range []string{"nip04", "nip17"} {
		k := key()
		var relays []string
		var kinds []nostr.Kind
		n := &Notifier{Path: filepath.Join(t.TempDir(), "prefs.json"), SK: nostr.Generate(), Fallback: []string{"wss://fallback.example"},
			Publish: func(_ context.Context, r []string, e nostr.Event) (int, int) {
				relays, kinds = r, append(kinds, e.Kind)
				return 1, 0
			}}
		if err := n.Set(k, Pref{Method: method, Relays: []string{"wss://chosen.example"}}); err != nil {
			t.Fatal(err)
		}
		took, _, err := n.Tell(t.Context(), k, []string{"wss://inbox.example"}, "hello", nil)
		if err != nil || took != 1 || len(kinds) != 1 || kinds[0] != 1059 {
			t.Fatalf("%s: Tell = %d, %v, kinds %v", method, took, err, kinds)
		}
		if !slices.Equal(relays, []string{"wss://fallback.example", "wss://inbox.example", "wss://chosen.example"}) {
			t.Fatalf("%s: relays = %v", method, relays)
		}
	}
}

// One message is about every sponsor the key was not told of, however many
// there are: whoever writes the text names a few and counts the rest. None
// of them is news afterwards.
func TestTellerTellsOfAllNewSponsorsAtOnce(t *testing.T) {
	e := newTellEnv(t)
	k := key()
	sp := []nostr.PubKey{key(), key(), key(), key(), key(), key(), key()}
	e.sponsors[k] = append(slices.Clone(sp), sp[0], k) // a sponsor named twice and the key itself count for nothing
	e.signIn(k)
	e.now = e.now.Add(31 * day)
	e.signIn(k)
	if len(e.sent) != 1 || !slices.Equal(e.sent[0], sp) || !slices.Equal(e.notes[0].New, sp) || !slices.Equal(e.notes[0].All, sp) || e.notes[0].Reminder {
		t.Fatalf("sent %v, want one message about all seven", e.sent)
	}
}

// A sponsor that tops up its pool is news again, once per top-up, and the
// message says which sponsors are new and which topped up.
func TestTellerTellsAgainWhenASponsorTopsUp(t *testing.T) {
	e := newTellEnv(t)
	k, a, b, c := key(), key(), key(), key()
	e.putIn[a], e.putIn[b] = 500_000, 500_000
	e.sponsors[k] = []nostr.PubKey{a, b}
	e.signIn(k)
	e.now = e.now.Add(31 * day)
	e.signIn(k)
	if len(e.sent) != 1 {
		t.Fatalf("sent %v, want nothing without news", e.sent)
	}
	e.putIn[a] = 1_000_000
	e.signIn(k)
	e.signIn(k)
	if len(e.sent) != 2 || !slices.Equal(e.notes[1].Again, []nostr.PubKey{a}) || len(e.notes[1].New) != 0 {
		t.Fatalf("after a top-up sent %+v, want one message about the sponsor that topped up", e.notes)
	}
	// the same pool is not news twice, a larger one is, next to a new sponsor
	e.now = e.now.Add(31 * day)
	e.signIn(k)
	if len(e.sent) != 2 {
		t.Fatalf("told of the same top-up twice: %v", e.sent)
	}
	e.putIn[a], e.putIn[c] = 1_500_000, 100_000
	e.sponsors[k] = []nostr.PubKey{a, b, c}
	e.signIn(k)
	if len(e.sent) != 3 || !slices.Equal(e.notes[2].New, []nostr.PubKey{c}) || !slices.Equal(e.notes[2].Again, []nostr.PubKey{a}) {
		t.Fatalf("sent %+v, want a third message: one new sponsor, one top-up", e.notes)
	}
	// a pool that shrank or stayed is no news, and nor is anything without PutIn
	e.putIn[a] = 1
	e.now = e.now.Add(31 * day)
	e.signIn(k)
	e.t.PutIn = nil
	e.signIn(k)
	if len(e.sent) != 3 {
		t.Fatalf("sent %v without a top-up", e.sent)
	}
}

// A top-up that lands while a note is on its way is not lost: the key was
// told of the pool as it was when the note was decided.
func TestTellerKeepsThePoolItToldOf(t *testing.T) {
	e := newTellEnv(t)
	k, a := key(), key()
	e.putIn[a] = 500_000
	e.sponsors[k] = []nostr.PubKey{a}
	e.midway = func() { e.putIn[a] = 900_000 }
	e.signIn(k)
	e.midway = nil
	e.now = e.now.Add(31 * day)
	e.signIn(k)
	if len(e.sent) != 2 || !slices.Equal(e.notes[1].Again, []nostr.PubKey{a}) {
		t.Fatalf("sent %+v, want the top-up told a month later", e.notes)
	}
}

// A key with no news is reminded: after Remind, then after twice that, and
// so on, Reminders times at most. News starts the count again.
func TestTellerRemindsAFewTimesEverMoreRarely(t *testing.T) {
	e := newTellEnv(t)
	e.t.Every, e.t.Remind, e.t.Reminders = 7*day, 7*day, 3
	k, a, b := key(), key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	e.signIn(k) // day 0: the news
	at := func(d int, want int, what string) {
		t.Helper()
		e.now = time.Unix(1_800_000_000, 0).Add(time.Duration(d) * day)
		e.signIn(k)
		if len(e.sent) != want {
			t.Fatalf("day %d: %d messages, want %d (%s)", d, len(e.sent), want, what)
		}
	}
	at(6, 1, "too early for a reminder")
	at(7, 2, "first reminder a week after the news")
	if n := e.notes[1]; !n.Reminder || !slices.Equal(n.All, []nostr.PubKey{a}) || len(n.New)+len(n.Again) != 0 {
		t.Fatalf("the reminder: %+v", n)
	}
	at(20, 2, "the second waits two weeks")
	at(21, 3, "second reminder")
	at(48, 3, "the third waits four weeks")
	at(49, 4, "third reminder")
	at(400, 4, "no fourth")
	if e.t.Told() != 4 || e.t.Reminded() != 3 {
		t.Fatalf("Told %d Reminded %d, want 4 and 3", e.t.Told(), e.t.Reminded())
	}
	// news starts it over, also across a restart
	e.sponsors[k] = []nostr.PubKey{a, b}
	at(401, 5, "a new sponsor")
	if e.notes[4].Reminder {
		t.Fatal("the news went out as a reminder")
	}
	e.t = e.teller(e.t.Path)
	e.t.Every, e.t.Remind, e.t.Reminders = 7*day, 7*day, 3
	if err := e.t.Load(); err != nil {
		t.Fatal(err)
	}
	at(407, 5, "too early")
	at(408, 6, "first reminder after the news")
	if n := e.notes[5]; !n.Reminder || len(n.All) != 2 {
		t.Fatalf("the reminder after the restart: %+v", n)
	}
	// a key nobody sponsors any more is not reminded, and nor is anybody with reminders off
	e.sponsors[k] = nil
	at(500, 6, "no sponsor left")
	e.sponsors[k] = []nostr.PubKey{a, b}
	e.t.Remind = 0
	at(600, 6, "reminders off")
}

// A reminder that reached nobody does not count as one.
func TestTellerDoesNotCountAReminderThatReachedNobody(t *testing.T) {
	e := newTellEnv(t)
	e.t.Every, e.t.Remind, e.t.Reminders = 7*day, 7*day, 1
	k, a := key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	e.signIn(k)
	e.now = e.now.Add(8 * day)
	e.lost = true
	e.signIn(k)
	e.lost = false
	e.now = e.now.Add(2 * day)
	e.signIn(k)
	e.now = e.now.Add(400 * day)
	e.signIn(k)
	if len(e.sent) != 2 || !e.notes[1].Reminder {
		t.Fatalf("sent %+v, want the news and the one reminder", e.notes)
	}
}

// A key that said stop gets nothing any more, whatever the news, also after
// a restart; and a stop that comes while a note is on its way holds even if
// that note is taken back.
func TestTellerStopsForGood(t *testing.T) {
	e := newTellEnv(t)
	e.t.Every, e.t.Remind, e.t.Reminders = 7*day, 7*day, 3
	k, never, a, b := key(), key(), key(), key()
	e.sponsors[k], e.sponsors[never] = []nostr.PubKey{a}, []nostr.PubKey{a}
	e.signIn(k)
	if !e.t.Wrote(k) || e.t.Wrote(never) {
		t.Fatal("Wrote does not say who was written to")
	}
	for i, want := range []bool{true, false} {
		if fresh, err := e.t.Stop(k); err != nil || fresh != want {
			t.Fatalf("Stop %d: %v, %v", i, fresh, err)
		}
	}
	if fresh, err := e.t.Stop(never); err != nil || !fresh || e.t.Stopped() != 2 || e.t.Wrote(never) {
		t.Fatalf("Stop for a key never written to: %v, %v; Stopped %d", fresh, err, e.t.Stopped())
	}
	e.t = e.teller(e.t.Path)
	e.t.Every, e.t.Remind, e.t.Reminders = 7*day, 7*day, 3
	if err := e.t.Load(); err != nil {
		t.Fatal(err)
	}
	e.sponsors[k], e.sponsors[never] = []nostr.PubKey{a, b}, []nostr.PubKey{a, b}
	e.putIn[a] = 5
	e.now = e.now.Add(100 * day)
	e.signIn(k)
	e.signIn(never)
	if len(e.sent) != 1 || e.t.Stopped() != 2 {
		t.Fatalf("sent %v after the stop; Stopped %d", e.sent, e.t.Stopped())
	}
	// the stop arrives while the first note to another key is leaving, and that note reaches nobody
	late := key()
	e.sponsors[late] = []nostr.PubKey{a}
	e.midway = func() {
		if _, err := e.t.Stop(late); err != nil {
			t.Error(err)
		}
	}
	e.lost = true
	e.signIn(late)
	e.midway, e.lost = nil, false
	e.now = e.now.Add(100 * day)
	e.signIn(late)
	if len(e.sent) != 1 || e.t.Stopped() != 3 {
		t.Fatalf("sent %v to a key that said stop while its note was on the way", e.sent)
	}
	// a stop that cannot be written down is an error and does not hold in memory alone
	other := key()
	e.sponsors[other] = []nostr.PubKey{a}
	good := e.t.Path
	e.t.Path = filepath.Join(filepath.Dir(good), "gone", "told.json")
	if fresh, err := e.t.Stop(other); err == nil || fresh {
		t.Fatalf("Stop with the file unwritable: %v, %v", fresh, err)
	}
	e.t.Path = good
	if e.t.Stopped() != 3 {
		t.Fatalf("Stopped %d after a stop that was not saved", e.t.Stopped())
	}
}

// While Hold says so nobody is written to; afterwards it goes on.
func TestTellerHolds(t *testing.T) {
	e := newTellEnv(t)
	k, a := key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	hold := true
	e.t.Hold = func() bool { return hold }
	e.signIn(k)
	if e.looks != 0 {
		t.Fatal("looked at a key while on hold")
	}
	hold = false
	e.signIn(k)
	if len(e.sent) != 1 {
		t.Fatalf("sent %v after the hold", e.sent)
	}
}

// A stop or a hold that comes while a note is being made (the look at the
// key's relay list takes its time) still counts: the note does not leave.
func TestTellerStopAndHoldReachANoteOnItsWay(t *testing.T) {
	e := newTellEnv(t)
	k, h, a := key(), key(), key()
	e.sponsors[k], e.sponsors[h] = []nostr.PubKey{a}, []nostr.PubKey{a}
	e.first = func() {
		if fresh, err := e.t.Stop(k); err != nil || !fresh {
			t.Errorf("Stop: %v, %v", fresh, err)
		}
	}
	e.signIn(k)
	if len(e.sent) != 0 || !errors.Is(e.commitErr, errStopped) || e.t.Wrote(k) || e.t.Stopped() != 1 {
		t.Fatalf("sent %v to a key that said stop while its note was made (commit: %v)", e.sent, e.commitErr)
	}
	hold := false
	e.t.Hold = func() bool { return hold }
	e.first = func() { hold = true }
	e.signIn(h)
	if len(e.sent) != 0 || !errors.Is(e.commitErr, errStopped) || e.t.Wrote(h) {
		t.Fatalf("sent %v although the hold began while the note was made (commit: %v)", e.sent, e.commitErr)
	}
	// once the hold is over the key gets its note, a day later at the earliest
	hold, e.first = false, nil
	e.now = e.now.Add(25 * time.Hour)
	e.signIn(h)
	e.signIn(k)
	if len(e.sent) != 1 || e.to[0] != h {
		t.Fatalf("sent %v to %v, want the one note to the key that was held", e.sent, e.to)
	}
}

// The file stays readable for the version before this one: "of" lists every
// sponsor a key was told of, whoever wrote the record.
func TestTellerKeepsTheFileReadableForTheVersionBefore(t *testing.T) {
	e := newTellEnv(t)
	k, a, b := key(), key(), key()
	e.putIn[a], e.putIn[b] = 5, 7
	e.sponsors[k] = []nostr.PubKey{a}
	e.signIn(k)
	e.sponsors[k] = []nostr.PubKey{a, b}
	e.now = e.now.Add(31 * day)
	e.signIn(k)
	var onFile map[string]struct {
		At int64    `json:"at"`
		Of []string `json:"of"`
	}
	raw, _ := os.ReadFile(e.t.Path)
	if err := json.Unmarshal(raw, &onFile); err != nil {
		t.Fatal(err)
	}
	want := []string{a.Hex(), b.Hex()}
	slices.Sort(want)
	if rec := onFile[k.Hex()]; rec.At != e.now.Unix() || !slices.Equal(rec.Of, want) {
		t.Fatalf("on file: %s", raw)
	}
}

// A file from before pool sizes were kept: each sponsor named there counts
// as told with the pool it has at the start. The key keeps what the text of
// that time promised: nothing for a month, and one note about each sponsor,
// so no top-up and no reminder until a new sponsor brings a note in today's
// words. From then on it is a key like any other.
func TestTellerTakesOverAnOlderFile(t *testing.T) {
	e := newTellEnv(t)
	e.t.Every, e.t.Remind, e.t.Reminders = 7*day, 7*day, 3
	k, a, b, c := key(), key(), key(), key()
	at := e.now.Unix()
	old := `{"` + k.Hex() + `":{"at":` + strconv.FormatInt(at, 10) + `,"of":["` + a.Hex() + `","` + b.Hex() + `"]}}`
	if err := os.WriteFile(e.t.Path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	e.putIn[a], e.putIn[b] = 500_000, 700_000
	if err := e.t.Load(); err != nil {
		t.Fatal(err)
	}
	var onFile map[string]told
	raw, _ := os.ReadFile(e.t.Path)
	if err := json.Unmarshal(raw, &onFile); err != nil {
		t.Fatal(err)
	}
	both := []string{a.Hex(), b.Hex()}
	slices.Sort(both)
	rec := onFile[k.Hex()]
	if rec.At != at || !slices.Equal(rec.Of, both) || rec.In[a.Hex()] != 500_000 || rec.In[b.Hex()] != 700_000 || rec.Quiet != at+30*86400 || !rec.Old {
		t.Fatalf("taken over as %s", raw)
	}
	e.sponsors[k] = []nostr.PubKey{a, b}
	e.putIn[a] = 900_000
	for _, d := range []int{29, 2, 30, 60, 300} {
		e.now = e.now.Add(time.Duration(d) * day)
		e.signIn(k)
	}
	if len(e.sent) != 0 {
		t.Fatalf("sent %+v to a key that was promised one note about each sponsor", e.notes)
	}
	// a second start changes nothing, and takes nothing over twice
	e.t = e.teller(e.t.Path)
	e.t.Every, e.t.Remind, e.t.Reminders = 7*day, 7*day, 3
	e.putIn[b] = 800_000
	if err := e.t.Load(); err != nil {
		t.Fatal(err)
	}
	e.signIn(k)
	if len(e.sent) != 0 {
		t.Fatalf("sent %+v after a second start", e.notes)
	}
	// a new sponsor: one note, which also tells of the top-ups, and the key is like any other from there
	e.sponsors[k] = []nostr.PubKey{a, b, c}
	e.signIn(k)
	if len(e.sent) != 1 || !slices.Equal(e.notes[0].New, []nostr.PubKey{c}) || !slices.Equal(e.notes[0].Again, []nostr.PubKey{a, b}) {
		t.Fatalf("with a new sponsor sent %+v, want the new one and the two top-ups", e.notes)
	}
	e.now = e.now.Add(8 * day)
	e.signIn(k)
	if len(e.sent) != 2 || !e.notes[1].Reminder {
		t.Fatalf("a week later sent %+v, want a reminder", e.notes)
	}
}

// A record taken over while the ledger had no pool for its sponsor (a
// start on the wrong ledger, say): the pool counts as unknown, and whatever
// it turns out to be is no news. Only what it grows by afterwards is.
func TestTellerTakesNoNewsFromAPoolItNeverKnew(t *testing.T) {
	e := newTellEnv(t)
	k, a, c := key(), key(), key()
	old := `{"` + k.Hex() + `":{"at":` + strconv.FormatInt(e.now.Unix(), 10) + `,"of":["` + a.Hex() + `","not a key"]}}`
	if err := os.WriteFile(e.t.Path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.t.Load(); err != nil { // the ledger knows no pool of a
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(e.t.Path); !strings.Contains(string(raw), `"`+a.Hex()+`":-1`) || !strings.Contains(string(raw), `"not a key":-1`) {
		t.Fatalf("taken over as %s", raw)
	}
	e.t = e.teller(e.t.Path) // the next start has the right ledger
	e.putIn[a], e.putIn[c] = 500_000, 1
	if err := e.t.Load(); err != nil {
		t.Fatal(err)
	}
	e.sponsors[k] = []nostr.PubKey{a, c}
	e.now = e.now.Add(31 * day)
	e.signIn(k) // the new sponsor c ends the old promise; a's pool, first seen now, is no top-up
	if len(e.sent) != 1 || !slices.Equal(e.notes[0].New, []nostr.PubKey{c}) || len(e.notes[0].Again) != 0 {
		t.Fatalf("sent %+v, want a note about the new sponsor only", e.notes)
	}
	e.putIn[a] = 600_000
	e.now = e.now.Add(31 * day)
	e.signIn(k)
	if len(e.sent) != 2 || !slices.Equal(e.notes[1].Again, []nostr.PubKey{a}) {
		t.Fatalf("sent %+v, want the real top-up told", e.notes)
	}
}

// A key that needs no message is not looked at again for a month; one that
// Skip names is never looked at.
func TestTellerDoesNotLookAgainAtKeysThatNeedNothing(t *testing.T) {
	e := newTellEnv(t)
	k, paid, a := key(), key(), key()
	e.sponsors[k], e.sponsors[paid] = []nostr.PubKey{a}, []nostr.PubKey{a}
	e.t.Skip = func(pk nostr.PubKey) bool { return pk == paid }
	e.out = NoNeed
	e.signIn(k)
	e.signIn(paid)
	e.now = e.now.Add(29 * day)
	e.signIn(k)
	e.signIn(paid)
	if e.looks != 1 || len(e.sent) != 0 {
		t.Fatalf("%d looks, %d messages; want one look and no message", e.looks, len(e.sent))
	}
	e.now = e.now.Add(2 * day)
	e.out = Sent
	e.signIn(k)
	if e.looks != 2 || len(e.sent) != 1 {
		t.Fatalf("after a month: %d looks, %d messages; want a second look that tells it", e.looks, len(e.sent))
	}
}

// A file that cannot be read as what was told, or a place that cannot be
// written to, stops the start: going on would tell every key once more.
func TestTellerWantsItsFile(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "told.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (&Teller{Path: bad}).Load(); err == nil {
		t.Fatal("a corrupt file was taken")
	}
	if err := (&Teller{Path: filepath.Join(dir, "missing", "told.json")}).Load(); err == nil {
		t.Fatal("a path that cannot be written was taken")
	}
	good := filepath.Join(dir, "new.json")
	if err := (&Teller{Path: good}).Load(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(good); err != nil || string(b) != "{}" {
		t.Fatalf("a first start left %q, %v", b, err)
	}
}

// A Send that panics takes neither the relay down nor the key out of the
// game: it is tried again a day later.
func TestTellerOutlivesAPanicInSend(t *testing.T) {
	e := newTellEnv(t)
	k, a := key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	send := e.t.Send
	e.t.Send = func(Note, func() error) Outcome { panic("boom") }
	done := make(chan struct{})
	logged := log.Writer()
	log.SetOutput(io.Discard)
	defer log.SetOutput(logged)
	e.t.SignedIn(k) // in the background, as the relay calls it
	go func() {
		for {
			e.t.mu.Lock()
			busy := e.t.busy[k]
			e.t.mu.Unlock()
			if !busy {
				close(done)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the key stayed busy after the panic")
	}
	e.t.Send = send
	e.signIn(k)
	e.now = e.now.Add(25 * time.Hour)
	e.signIn(k)
	if len(e.sent) != 1 {
		t.Fatalf("sent %v, want one message a day after the panic", e.sent)
	}
}

// The key is written down as told before the message leaves. So a relay
// that stops while the message is on its way, having reached one relay or
// none, does not send it again after the restart.
func TestTellerDoesNotTellAgainAfterStoppingMidway(t *testing.T) {
	e := newTellEnv(t)
	k, a := key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	var onFile []byte
	e.midway = func() { onFile, _ = os.ReadFile(e.t.Path) }
	e.boom = true // the process ends here, as far as this Teller goes
	func() {
		defer func() { recover() }()
		e.signIn(k)
	}()
	if !strings.Contains(string(onFile), k.Hex()) || !strings.Contains(string(onFile), a.Hex()) {
		t.Fatalf("on file while the message was on its way: %s", onFile)
	}
	e.boom, e.midway = false, nil
	e.t = e.teller(e.t.Path) // the restart
	if err := e.t.Load(); err != nil {
		t.Fatal(err)
	}
	e.signIn(k)
	e.now = e.now.Add(400 * day)
	e.signIn(k)
	if len(e.sent) != 0 {
		t.Fatalf("told again after the restart: %v", e.sent)
	}
}

// A message that reached nobody for sure (every relay said no) is taken off
// the record again, in memory and on file, and tried a day later.
func TestTellerTakesBackWhatReachedNobody(t *testing.T) {
	e := newTellEnv(t)
	k, a := key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	e.lost = true
	e.signIn(k)
	if b, _ := os.ReadFile(e.t.Path); string(b) != "{}" {
		t.Fatalf("on file after a message that reached nobody: %s", b)
	}
	e.lost = false
	e.signIn(k)
	if len(e.sent) != 0 {
		t.Fatalf("tried again at once: %v", e.sent)
	}
	e.now = e.now.Add(25 * time.Hour)
	e.signIn(k)
	e.signIn(k)
	if len(e.sent) != 1 || e.t.Told() != 1 {
		t.Fatalf("sent %v, Told %d; want one message a day later", e.sent, e.t.Told())
	}
	// and what the key was told before stays: a second sponsor's message
	// that reaches nobody takes only itself back
	b := key()
	e.sponsors[k] = []nostr.PubKey{a, b}
	e.now = e.now.Add(31 * day)
	e.lost = true
	e.signIn(k)
	e.lost = false
	e.t = e.teller(e.t.Path)
	if err := e.t.Load(); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(2 * day)
	e.signIn(k)
	if len(e.sent) != 2 || !slices.Equal(e.sent[1], []nostr.PubKey{b}) {
		t.Fatalf("sent %v, want a second message about the second sponsor only", e.sent)
	}
}

// When the record cannot be written, nothing is sent: unsaved, the message
// would go out again after a restart.
func TestTellerSendsNothingItCannotWriteDown(t *testing.T) {
	logged := log.Writer()
	log.SetOutput(io.Discard)
	defer log.SetOutput(logged)
	e := newTellEnv(t)
	k, a := key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	good := e.t.Path
	e.t.Path = filepath.Join(filepath.Dir(good), "gone", "told.json")
	e.signIn(k)
	if len(e.sent) != 0 || e.commitErr == nil || e.t.Told() != 0 {
		t.Fatalf("sent %v with the record unwritable (commit said %v)", e.sent, e.commitErr)
	}
	// and the key is not taken for told in memory either
	e.t.Path = good
	e.now = e.now.Add(25 * time.Hour)
	e.signIn(k)
	if len(e.sent) != 1 {
		t.Fatalf("sent %v, want the message once the record can be written", e.sent)
	}
}

// After a panic on the way nobody knows whether the message left: the key
// stays told.
func TestTellerKeepsToldAfterAPanicOnTheWay(t *testing.T) {
	e := newTellEnv(t)
	k, a := key(), key()
	e.sponsors[k] = []nostr.PubKey{a}
	e.boom = true
	func() {
		defer func() { recover() }()
		e.signIn(k)
	}()
	e.boom = false
	e.now = e.now.Add(400 * day)
	e.signIn(k)
	if len(e.sent) != 0 {
		t.Fatalf("told again after a panic on the way: %v", e.sent)
	}
}
