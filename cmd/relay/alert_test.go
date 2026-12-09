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

	"github.com/Giszmo/payrelay/internal/billing"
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
	week := 7 * 24 * time.Hour
	subject, one := sponsoredText("Mammut", "wss://mammut.example/", "https://mammut.example", noteNew, []string{"nostr:npub1a"}, 1, 50_400, week, true, 0)
	if subject != "Mammut: you are sponsored" {
		t.Errorf("subject %q", subject)
	}
	want := "nostr:npub1a sponsors your use of the Mammut Nostr relay. You can publish on Mammut without paying, for up to 50 sats of use.\n\n" +
		"To use it, open the relay settings of your client and add wss://mammut.example as a relay you write to and read from.\n" +
		"Rates, conditions and how it works: https://mammut.example\n\n" +
		"Mammut writes to you about your sponsors at most once a week. Answer \"stop\" and it stops."
	if one != want {
		t.Errorf("the note about one new sponsor:\n%s\nwant:\n%s", one, want)
	}
	abc := []string{"A", "B", "C", "D", "E"}
	for _, c := range []struct {
		what, named, total int
		start              string
	}{
		{noteNew, 2, 2, "A and B sponsor your use of the Mammut Nostr relay."},
		{noteNew, 3, 3, "A, B and C sponsor your use of the Mammut Nostr relay."},
		{noteNew, 3, 4, "A, B, C and one more member sponsor your use of the Mammut Nostr relay."},
		{noteNew, 5, 120, "A, B, C and 117 more members sponsor your use of the Mammut Nostr relay."}, // never more than three names
		{noteNew, 1, 0, "A sponsors your use of the Mammut Nostr relay."},                             // a total below the names counts as the names
		{noteToppedUp, 1, 1, "A topped up and keeps sponsoring your use of the Mammut Nostr relay."},
		{noteToppedUp, 2, 2, "A and B topped up and keep sponsoring your use of the Mammut Nostr relay."},
		{noteReminder, 1, 1, "A still sponsors your use of the Mammut Nostr relay."},
		{noteReminder, 3, 9, "A, B, C and 6 more members still sponsor your use of the Mammut Nostr relay."},
	} {
		_, text := sponsoredText("Mammut", "wss://mammut.example/", "", c.what, abc[:c.named], c.total, 999, 30*24*time.Hour, false, 0)
		if !strings.HasPrefix(text, c.start+" You can publish on Mammut without paying.\n\n") || strings.Contains(text, "how it works") ||
			!strings.HasSuffix(text, "Mammut writes to you about your sponsors at most once a month.") {
			t.Errorf("kind %d, %d of %d sponsors named, less than a sat of room, no home, monthly, no stop:\n%s", c.what, c.named, c.total, text)
		}
	}
	for every, often := range map[time.Duration]string{3 * 24 * time.Hour: "once in 3 days.", 90 * time.Minute: "once in 1h30m0s.", 6 * time.Second: "once in 6s.", 14 * 24 * time.Hour: "once in 14 days.", 36 * time.Hour: "once in 36 hours.", 31 * 24 * time.Hour: "once in 31 days."} {
		if _, text := sponsoredText("Mammut", "wss://mammut.example/", "", noteNew, abc[:1], 1, 5000, every, false, 0); !strings.HasSuffix(text, "at most "+often) {
			t.Errorf("every %s:\n%s", every, text)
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
		if got := n.send(notify.Note{Key: k, New: []nostr.PubKey{a, b}}, func() error { commits++; return nil }); got != c.want || told != c.told {
			t.Errorf("%s: outcome %d (Tell called: %v), want %d (%v)", name, got, told, c.want, c.told)
		}
		// whatever left was written down first, once; nothing is written down for a key that gets nothing
		if wantCommits := map[bool]int{true: 1}[c.told && c.err == nil]; commits != wantCommits {
			t.Errorf("%s: commit called %d times, want %d", name, commits, wantCommits)
		}
		if c.want == notify.Sent {
			if !strings.HasPrefix(text, "nostr:"+nip19.EncodeNpub(a)+" and nostr:"+nip19.EncodeNpub(b)+" sponsor your use of the Mammut Nostr relay.") {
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
	if n.send(notify.Note{Key: k, New: []nostr.PubKey{a}}, func() error { return stop }) != notify.NotSent {
		t.Error("Sent although the record could not be written")
	}
	if (&sponsorNote{}).send(notify.Note{Key: k}, nil) != notify.NotSent || (&sponsorNote{}).send(notify.Note{Key: k, Reminder: true}, nil) != notify.NotSent {
		t.Error("a note about no sponsor")
	}
	// which note it is: new sponsors are named before those that topped up, a
	// top-up alone and a reminder say so, and beyond three names the rest are counted
	c, d, e := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	link := func(pk nostr.PubKey) string { return "nostr:" + nip19.EncodeNpub(pk) }
	for name, c := range map[string]struct {
		note notify.Note
		want string
	}{
		"new and topped up": {notify.Note{Key: k, New: []nostr.PubKey{b}, Again: []nostr.PubKey{a}}, link(b) + " and " + link(a) + " sponsor your use"},
		"topped up":         {notify.Note{Key: k, Again: []nostr.PubKey{a}, All: []nostr.PubKey{a, b}}, link(a) + " topped up and keeps sponsoring your use"},
		"reminder":          {notify.Note{Key: k, Reminder: true, All: []nostr.PubKey{a, b}}, link(a) + " and " + link(b) + " still sponsor your use"},
		"five":              {notify.Note{Key: k, New: []nostr.PubKey{a, b, c}, Again: []nostr.PubKey{d, e}}, link(a) + ", " + link(b) + ", " + link(c) + " and 2 more members sponsor your use"},
	} {
		var text string
		n := &sponsorNote{Relay: "Mammut", Address: "wss://mammut.example/", Every: 7 * 24 * time.Hour, Stop: true,
			Find: func(context.Context, nostr.PubKey) relaylist.Found { return relaylist.Found{Looked: true} },
			Room: func(nostr.PubKey) int64 { return 50_000 },
			Tell: func(_ context.Context, _ nostr.PubKey, _ []string, tx string, ready func() error) (int, int, error) {
				text = tx
				return 1, 0, ready()
			}}
		if n.send(c.note, func() error { return nil }) != notify.Sent || !strings.HasPrefix(text, c.want+" of the Mammut Nostr relay. ") ||
			!strings.HasSuffix(text, "at most once a week. Answer \"stop\" and it stops.") || strings.Count(text, "nostr:npub1") > 3 {
			t.Errorf("%s:\n%s", name, text)
		}
	}
}

func TestSaysStop(t *testing.T) {
	for text, want := range map[string]bool{
		"stop": true, "Stop.": true, " STOP! ": true, `"stop"`: true, "please stop writing to me": true, "Unsubscribe": true,
		"": false, "thanks, added it": false, "unstoppable": false, "stopped by, nice relay": false, "how do I add the relay?": false,
		strings.Repeat("a ", 1500) + "stop": false, // only the start of a long text is read
	} {
		if saysStop(text) != want {
			t.Errorf("saysStop(%.40q) = %v", text, !want)
		}
	}
}

// The brake holds while enough keys the relay wrote to reported it, says so
// once each time that begins, and asks for the count once a minute at most.
func TestReportBrake(t *testing.T) {
	logged := log.Writer()
	log.SetOutput(io.Discard)
	defer log.SetOutput(logged)
	now := time.Unix(1_800_000_000, 0)
	all, told, asks := 0, 0, 0
	alerts := make(chan string, 10)
	hold := reportBrake(3, 30*24*time.Hour, func(within time.Duration) (int, int) {
		if within != 30*24*time.Hour {
			t.Errorf("asked for %s", within)
		}
		asks++
		return all, told
	}, func() time.Time { return now }, func(text string) { alerts <- text })
	step := func(d time.Duration, a, tl int, want bool, what string) {
		t.Helper()
		now, all, told = now.Add(d), a, tl
		if hold() != want {
			t.Errorf("%s: hold = %v", what, !want)
		}
	}
	step(0, 0, 0, false, "nobody reported")
	step(time.Second, 9, 3, false, "the count is asked once a minute")
	if asks != 1 {
		t.Fatalf("asked %d times within a second", asks)
	}
	step(time.Minute, 9, 2, false, "strangers' reports do not count")
	step(time.Minute, 9, 3, true, "three keys the relay wrote to")
	step(time.Minute, 9, 4, true, "still held")
	select {
	case text := <-alerts:
		if !strings.Contains(text, "3 of the keys the relay wrote to reported or muted its key in the last 30 days: the notes to sponsored keys are paused.") {
			t.Errorf("alert %q", text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no alert when the hold began")
	}
	step(time.Minute, 9, 2, false, "they aged out")
	step(time.Minute, 9, 5, true, "and again")
	select {
	case text := <-alerts:
		t.Fatalf("a second alert within the day: %q", text)
	case <-time.After(50 * time.Millisecond):
	}
	step(time.Minute, 9, 0, false, "released")
	step(25*time.Hour, 9, 5, true, "and held again a day later")
	select {
	case <-alerts:
	case <-time.After(2 * time.Second):
		t.Fatal("no alert when the hold began again a day later")
	}
	// an alert that panics takes nothing down
	boom := reportBrake(1, time.Hour, func(time.Duration) (int, int) { return 1, 1 }, func() time.Time { return now }, func(string) { panic("boom") })
	if !boom() {
		t.Error("no hold")
	}
	time.Sleep(50 * time.Millisecond)
	step(-time.Hour, 0, 0, false, "a clock set back asks again")
}

// A balance warning says the balance in dollars, as prices are; in sats only
// while the BTC price is unknown.
func TestWarnTextSaysDollars(t *testing.T) {
	pk := nostr.GetPublicKey(nostr.Generate())
	a := billing.Account{Balance: 250_000} // 250 sats: 15 cents at $60,000
	got := warnText("Mammut", "https://mammut.example/member", pk, "low", a, 60_000)
	for _, want := range []string{"Your prepaid balance on Mammut is worth $0.15 at today's Bitcoin price, which lasts about", "\nTop up: https://mammut.example/member?npub=npub1"} {
		if !strings.Contains(got, want) {
			t.Errorf("the warning lacks %q: %s", want, got)
		}
	}
	if strings.Contains(got, "sats") {
		t.Errorf("the warning says sats: %s", got)
	}
	if got := warnText("Mammut", "", pk, "low", a, 0); !strings.Contains(got, "is 250 sats, which lasts about") {
		t.Errorf("without a BTC price: %s", got)
	}
	if got := warnText("Mammut", "", pk, "out", a, 60_000); !strings.Contains(got, "ran out") {
		t.Errorf("out: %s", got)
	}
}

func TestReceiptTextSaysDollarsAndSats(t *testing.T) {
	if got := receiptText("Mammut", 1667, 60_000); got != "Mammut received your payment of $1.00 (1667 sats). Thank you." {
		t.Error(got)
	}
	if got := receiptText("Mammut", 1000, 0); got != "Mammut received your payment of 1000 sats. Thank you." {
		t.Error(got)
	}
}

// The note to a sponsored key says in dollars what it may still draw, as
// prices are in dollars; in sats only while the BTC price is unknown.
func TestSponsoredTextSaysDollars(t *testing.T) {
	_, text := sponsoredText("Mammut", "wss://mammut.example/", "", noteNew, []string{"nostr:npub1a"}, 1, 50_400, 7*24*time.Hour, true, 60_000)
	if !strings.Contains(text, "You can publish on Mammut without paying, for up to 3 cents of use.") || strings.Contains(text, "sats") {
		t.Error(text)
	}
	if _, text := sponsoredText("Mammut", "wss://mammut.example/", "", noteNew, []string{"nostr:npub1a"}, 1, 50_400, 7*24*time.Hour, true, 0); !strings.Contains(text, "for up to 50 sats of use.") {
		t.Error(text)
	}
	// less than a sat is not worth a number in either unit
	if _, text := sponsoredText("Mammut", "wss://mammut.example/", "", noteNew, []string{"nostr:npub1a"}, 1, 900, 7*24*time.Hour, true, 60_000); !strings.Contains(text, "You can publish on Mammut without paying.") {
		t.Error(text)
	}
}
