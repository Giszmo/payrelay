package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/nip19"

	"github.com/Giszmo/payrelay/internal/notify"
	"github.com/Giszmo/payrelay/internal/relaylist"
)

// The admin's inbox relay may take messages only after AUTH, as many do:
// the alert authenticates with the relay's key and sends again. The admin's
// copy is also handed to keep, for this relay's own store.
func TestAdminDMToARelayThatWantsAuth(t *testing.T) {
	rl := khatru.NewRelay()
	var stored atomic.Int32
	rl.OnEvent = func(ctx context.Context, e nostr.Event) (bool, string) {
		if _, ok := khatru.GetAuthed(ctx); !ok {
			return true, "auth-required: sign in to write"
		}
		return false, ""
	}
	rl.StoreEvent = func(ctx context.Context, e nostr.Event) error {
		if e.Kind == nostr.KindGiftWrap {
			stored.Add(1)
		}
		return nil
	}
	srv := httptest.NewServer(rl)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	admin := nostr.Generate().Public()
	var kept []nostr.Event
	keep := func(e nostr.Event) { kept = append(kept, e) }

	if !dmAdmin(nostr.Generate(), admin, nil, []string{"ws://127.0.0.1:1", url}, keep, "test") {
		t.Fatal("not delivered")
	}
	if stored.Load() != 1 {
		t.Fatalf("the relay stored %d gift wraps, want 1", stored.Load())
	}
	if len(kept) != 1 || kept[0].Tags.FindWithValue("p", admin.Hex()) == nil {
		t.Fatalf("kept %d events for this relay's store, want the admin's copy", len(kept))
	}
	// no relay takes it: the caller hears so, to try again sooner
	if dmAdmin(nostr.Generate(), admin, nil, []string{"ws://127.0.0.1:1"}, nil, "test") {
		t.Fatal("reported delivered with no relay reachable")
	}
}

func TestSponsoredTextNamesSponsorsRoomAndTheStep(t *testing.T) {
	month := 30 * 24 * time.Hour
	subject, one := sponsoredText("Mammut", "wss://mammut.example/", "https://mammut.example", []string{"nostr:npub1a"}, 50_400, month)
	if subject != "Mammut: you are sponsored" {
		t.Errorf("subject %q", subject)
	}
	for _, want := range []string{
		"nostr:npub1a follows you and sponsors you on Mammut, a Nostr relay that its members pay for by use",
		"publish on Mammut without paying, for up to 50 sats of use, while that member's pool lasts.",
		"add wss://mammut.example as a relay you write to and read from",
		"How it works: https://mammut.example",
		"once about each sponsor, and at most once a month.",
	} {
		if !strings.Contains(one, want) {
			t.Errorf("text lacks %q:\n%s", want, one)
		}
	}
	for n, want := range map[int]string{
		2: "A and B follow you and sponsor you on Mammut",
		3: "A, B and C follow you and sponsor you on Mammut",
	} {
		_, text := sponsoredText("Mammut", "wss://mammut.example/", "", []string{"A", "B", "C"}[:n], 999, time.Hour)
		if !strings.HasPrefix(text, want) || !strings.Contains(text, "without paying, while those members' pools last.") || strings.Contains(text, "How it works") ||
			!strings.Contains(text, "at most once in 1h0m0s.") {
			t.Errorf("%d sponsors, less than a sat of room, no home, hourly:\n%s", n, text)
		}
	}
}

// The note goes to a sponsored key whose relay list could be read and does
// not name the relay, and to nobody else; a message no relay took was not
// sent.
func TestSponsorNoteGoesOnlyWhereItIsNeeded(t *testing.T) {
	logged := log.Writer()
	log.SetOutput(io.Discard)
	defer log.SetOutput(logged)
	sk := nostr.Generate()
	k, a, b := nostr.GetPublicKey(sk), nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	list := nostr.Event{Kind: 10002, Tags: nostr.Tags{{"r", "wss://in.example/", "read"}, {"r", "wss://out.example/", "write"}, {"r", "wss://both.example/"}}}
	stop := errors.New("x")
	for name, c := range map[string]struct {
		found  relaylist.Found
		room   int64
		took   int
		unsure int
		err    error
		want   notify.Outcome
		told   bool // Tell was called
	}{
		"a list without the relay":         {relaylist.Found{List: &list, Looked: true}, 50_000, 2, 0, nil, notify.Sent, true},
		"no list at all":                   {relaylist.Found{Looked: true}, 50_000, 1, 0, nil, notify.Sent, true},
		"the list names the relay":         {relaylist.Found{List: &list, Looked: true, Listed: true}, 50_000, 2, 0, nil, notify.NoNeed, false},
		"the lookup relays did not answer": {relaylist.Found{}, 50_000, 2, 0, nil, notify.NotSent, false},
		"an old list, lookup failed":       {relaylist.Found{List: &list, Listed: true}, 50_000, 2, 0, nil, notify.NotSent, false},
		"less than a sat of room":          {relaylist.Found{List: &list, Looked: true}, 999, 2, 0, nil, notify.NotSent, false},
		"every relay said no":              {relaylist.Found{List: &list, Looked: true}, 50_000, 0, 0, nil, notify.NotSent, true},
		"sent, and no relay answered":      {relaylist.Found{List: &list, Looked: true}, 50_000, 0, 1, nil, notify.Sent, true},
		"sending failed":                   {relaylist.Found{List: &list, Looked: true}, 50_000, 0, 0, stop, notify.NotSent, true},
	} {
		var inbox []string
		var text string
		told, commits := false, 0
		n := &sponsorNote{Relay: "Mammut", Address: "wss://mammut.example/", Every: 30 * 24 * time.Hour,
			Find: func(context.Context, nostr.PubKey) relaylist.Found { return c.found },
			Room: func(nostr.PubKey) int64 { return c.room },
			Tell: func(_ context.Context, pk nostr.PubKey, in []string, tx string, ready func() error) (int, int, error) {
				if pk != k {
					t.Errorf("%s: told %s", name, pk.Hex())
				}
				told, inbox, text = true, in, tx
				if c.err != nil {
					return 0, 0, c.err
				}
				if err := ready(); err != nil {
					return 0, 0, err
				}
				return c.took, c.unsure, nil
			}}
		if got := n.send(k, []nostr.PubKey{a, b}, func() error { commits++; return nil }); got != c.want || told != c.told {
			t.Errorf("%s: outcome %d (Tell called: %v), want %d (%v)", name, got, told, c.want, c.told)
		}
		// whatever left was written down first, once; nothing is written down for a key that gets nothing
		if wantCommits := map[bool]int{true: 1}[c.told && c.err == nil]; commits != wantCommits {
			t.Errorf("%s: commit called %d times, want %d", name, commits, wantCommits)
		}
		if c.want == notify.Sent {
			if !strings.HasPrefix(text, "nostr:"+nip19.EncodeNpub(a)+" and nostr:"+nip19.EncodeNpub(b)+" follow you") {
				t.Errorf("%s: text %q", name, text)
			}
			if c.found.List != nil && !slices.Equal(inbox, []string{"wss://in.example/", "wss://both.example/"}) {
				t.Errorf("%s: inbox %v, want the relays the key reads on", name, inbox)
			}
		}
	}
	// a record that cannot be written: nothing is sent
	n := &sponsorNote{Relay: "Mammut", Address: "wss://mammut.example/", Every: time.Hour,
		Find: func(context.Context, nostr.PubKey) relaylist.Found { return relaylist.Found{Looked: true} },
		Room: func(nostr.PubKey) int64 { return 50_000 },
		Tell: func(_ context.Context, _ nostr.PubKey, _ []string, _ string, ready func() error) (int, int, error) {
			if err := ready(); err != nil {
				return 0, 0, err
			}
			t.Error("sent although the record could not be written")
			return 1, 0, nil
		}}
	if n.send(k, []nostr.PubKey{a}, func() error { return stop }) != notify.NotSent {
		t.Error("Sent although the record could not be written")
	}
	if (&sponsorNote{}).send(k, nil, nil) != notify.NotSent {
		t.Error("a note about no sponsor")
	}
}
