package notify

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

type tellEnv struct {
	t        *Teller
	now      time.Time
	sponsors map[nostr.PubKey][]nostr.PubKey
	sent     [][]nostr.PubKey // the sponsors named in each message
	to       []nostr.PubKey
	reach    bool
}

func newTellEnv(t *testing.T) *tellEnv {
	e := &tellEnv{now: time.Unix(1_800_000_000, 0), sponsors: map[nostr.PubKey][]nostr.PubKey{}, reach: true}
	e.t = e.teller(filepath.Join(t.TempDir(), "told.json"))
	return e
}

func (e *tellEnv) teller(path string) *Teller {
	return &Teller{Path: path, Now: func() time.Time { return e.now },
		Sponsors: func(pk nostr.PubKey) []nostr.PubKey { return e.sponsors[pk] },
		Send: func(pk nostr.PubKey, sp []nostr.PubKey) bool {
			if !e.reach {
				return false
			}
			e.to = append(e.to, pk)
			e.sent = append(e.sent, slices.Clone(sp))
			return true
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

// Tell writes a NIP-17 message to a key that never chose how to hear from
// the relay, to its fallback and inbox relays through Publish, and keeps a
// copy here. A key that chose "none" hears nothing.
func TestTellSendsAWrapUnlessTheKeySaidNone(t *testing.T) {
	sk := nostr.Generate()
	k := key()
	var relays []string
	var wraps, local []nostr.Event
	n := &Notifier{Path: filepath.Join(t.TempDir(), "prefs.json"), SK: sk, Fallback: []string{"wss://fallback.example"},
		Local: func(e nostr.Event) { local = append(local, e) },
		Publish: func(_ context.Context, r []string, e nostr.Event) int {
			relays, wraps = r, append(wraps, e)
			return 2
		}}
	took, err := n.Tell(t.Context(), k, []string{"wss://inbox.example"}, "s", "hello")
	if err != nil || took != 2 {
		t.Fatalf("Tell = %d, %v", took, err)
	}
	if !slices.Equal(relays, []string{"wss://fallback.example", "wss://inbox.example"}) {
		t.Fatalf("relays = %v", relays)
	}
	if len(wraps) != 1 || len(local) != 1 || wraps[0].Kind != 1059 || wraps[0].Tags.Find("p")[1] != k.Hex() || !wraps[0].VerifySignature() {
		t.Fatalf("wraps = %+v, kept here %d", wraps, len(local))
	}
	if err := n.Set(k, Pref{Method: "none"}); err != nil {
		t.Fatal(err)
	}
	if took, err := n.Tell(t.Context(), k, nil, "s", "hello"); took != 0 || err != nil || len(wraps) != 1 {
		t.Fatalf("to a key that said none: %d, %v, %d wraps", took, err, len(wraps))
	}
}
