package relaylist

import (
	"context"
	"iter"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/slicestore"
	"fiatjaf.com/nostr/khatru"
)

const mammut = "wss://mammut.example/"

// outsideRelay is a public relay with its own store.
type outsideRelay struct {
	store *slicestore.SliceStore
	url   string
}

func newRelay(t *testing.T, setup func(*khatru.Relay)) *outsideRelay {
	st := &slicestore.SliceStore{}
	st.Init()
	rl := khatru.NewRelay()
	rl.UseEventstore(st, 500)
	if setup != nil {
		setup(rl)
	}
	srv := httptest.NewServer(rl)
	t.Cleanup(srv.Close)
	return &outsideRelay{store: st, url: "ws" + strings.TrimPrefix(srv.URL, "http")}
}

func list(t *testing.T, sk nostr.SecretKey, at nostr.Timestamp, content string, tags ...nostr.Tag) nostr.Event {
	e := nostr.Event{Kind: 10002, CreatedAt: at, Content: content, Tags: tags}
	if err := e.Sign(sk); err != nil {
		t.Fatal(err)
	}
	return e
}

func finder(lookup ...string) *Finder {
	return &Finder{Relay: mammut, Lookup: lookup, Pool: nostr.NewPool(), Wait: 2 * time.Second,
		Outside: func(context.Context, string) bool { return true }}
}

func TestListsKnowsARelayHoweverItIsWritten(t *testing.T) {
	for _, c := range []struct {
		tag  nostr.Tag
		want bool
	}{
		{nostr.Tag{"r", "wss://mammut.example"}, true},
		{nostr.Tag{"r", "wss://mammut.example/"}, true},
		{nostr.Tag{"r", "wss://MAMMUT.example/", "read"}, true},
		{nostr.Tag{"r", "wss://mammut.example/", "write"}, true},
		{nostr.Tag{"r", "wss://mammut.example/tier1"}, false},
		{nostr.Tag{"r", "wss://other.example/"}, false},
		{nostr.Tag{"p", "wss://mammut.example/"}, false},
		{nostr.Tag{"r"}, false},
	} {
		if got := Lists(nostr.Event{Tags: nostr.Tags{c.tag}}, mammut); got != c.want {
			t.Errorf("Lists(%v) = %v, want %v", c.tag, got, c.want)
		}
	}
}

// What Add makes passes Check, and it holds every tag of the old list, also
// those that are no relay and those with a marker, in their order.
func TestAddKeepsEverythingAndCheckAcceptsIt(t *testing.T) {
	sk := nostr.Generate()
	old := list(t, sk, 1000, "note to self",
		nostr.Tag{"r", "wss://a.example/"}, nostr.Tag{"r", "wss://b.example", "read"},
		nostr.Tag{"client", "some app"}, nostr.Tag{"r", "wss://c.example/", "write"}, nostr.Tag{"r"})
	added := Add(old, mammut, 2000)
	if added.CreatedAt != 2000 || added.Content != "note to self" || added.Kind != 10002 {
		t.Fatalf("added = %+v", added)
	}
	if len(added.Tags) != len(old.Tags)+1 || !slices.EqualFunc(added.Tags[:len(old.Tags)], old.Tags, func(a, b nostr.Tag) bool { return slices.Equal(a, b) }) {
		t.Fatalf("tags changed: %v -> %v", old.Tags, added.Tags)
	}
	if last := added.Tags[len(old.Tags)]; !slices.Equal(last, nostr.Tag{"r", mammut}) {
		t.Fatalf("added tag = %v", last)
	}
	added.Sign(sk)
	if err := Check(old, added, mammut, 2000); err != nil {
		t.Fatalf("Check of what Add made: %v", err)
	}
	// a clock behind the old list still makes a list that replaces it
	if late := Add(old, mammut, 500); late.CreatedAt != 1001 {
		t.Fatalf("created_at = %d, want one past the old list's", late.CreatedAt)
	}
	// Add must not hand out the old list's own tags to be changed
	added.Tags[0][1] = "wss://changed.example/"
	if old.Tags[0][1] != "wss://a.example/" {
		t.Fatal("Add shares tags with the old list")
	}
}

func TestCheckRefusesWhateverTakesSomethingAway(t *testing.T) {
	sk, other := nostr.Generate(), nostr.Generate()
	old := list(t, sk, 1000, "c",
		nostr.Tag{"r", "wss://a.example/"}, nostr.Tag{"r", "wss://b.example/", "read"}, nostr.Tag{"client", "app"})
	sign := func(sk nostr.SecretKey, change func(e *nostr.Event)) nostr.Event {
		e := Add(old, mammut, 2000)
		change(&e)
		e.ID, e.Sig = nostr.ID{}, [64]byte{}
		e.Sign(sk)
		return e
	}
	for name, c := range map[string]struct {
		e    nostr.Event
		want string
	}{
		"untouched":           {sign(sk, func(e *nostr.Event) {}), ""},
		"a relay removed":     {sign(sk, func(e *nostr.Event) { e.Tags = e.Tags[1:] }), "only one may be added"},
		"a relay replaced":    {sign(sk, func(e *nostr.Event) { e.Tags[0] = nostr.Tag{"r", "wss://z.example/"} }), "entry 1 differs"},
		"a marker dropped":    {sign(sk, func(e *nostr.Event) { e.Tags[1] = nostr.Tag{"r", "wss://b.example/"} }), "entry 2 differs"},
		"a marker added":      {sign(sk, func(e *nostr.Event) { e.Tags[0] = nostr.Tag{"r", "wss://a.example/", "read"} }), "entry 1 differs"},
		"another tag gone":    {sign(sk, func(e *nostr.Event) { e.Tags = append(e.Tags[:2:2], e.Tags[3]) }), "only one may be added"},
		"order changed":       {sign(sk, func(e *nostr.Event) { e.Tags[0], e.Tags[1] = e.Tags[1], e.Tags[0] }), "entry 1 differs"},
		"two added":           {sign(sk, func(e *nostr.Event) { e.Tags = append(e.Tags, nostr.Tag{"r", "wss://z.example/"}) }), "only one may be added"},
		"another relay added": {sign(sk, func(e *nostr.Event) { e.Tags[3] = nostr.Tag{"r", "wss://z.example/"} }), "does not name this relay"},
		"added with marker":   {sign(sk, func(e *nostr.Event) { e.Tags[3] = nostr.Tag{"r", mammut, "read"} }), "does not name this relay"},
		"content changed":     {sign(sk, func(e *nostr.Event) { e.Content = "" }), "content differs"},
		"not newer":           {sign(sk, func(e *nostr.Event) { e.CreatedAt = 1000 }), "not newer"},
		"from the future":     {sign(sk, func(e *nostr.Event) { e.CreatedAt = 2000 + 601 }), "future"},
		"another kind":        {sign(sk, func(e *nostr.Event) { e.Kind = 3 }), "not a relay list"},
		"another key":         {sign(other, func(e *nostr.Event) {}), "another key"},
		"bad signature": {func() nostr.Event {
			e := sign(sk, func(e *nostr.Event) {})
			e.Sig[5] ^= 1
			return e
		}(), "bad signature"},
		"id of another event": {func() nostr.Event {
			e := sign(sk, func(e *nostr.Event) {})
			e.ID[5] ^= 1
			return e
		}(), "bad signature"},
	} {
		err := Check(old, c.e, mammut, 2000)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: err = %v, want one saying %q", name, err, c.want)
		}
	}
	// a list that names the relay already is left alone, whatever is signed
	has := list(t, sk, 1000, "", nostr.Tag{"r", "wss://mammut.example", "read"})
	again := Add(has, mammut, 2000)
	again.Sign(sk)
	if err := Check(has, again, mammut, 2000); err == nil || !strings.Contains(err.Error(), "already") {
		t.Errorf("a second entry for the relay: err = %v", err)
	}
}

func TestFindTakesTheNewestListAndAsksItsWriteRelays(t *testing.T) {
	sk := nostr.Generate()
	pk := sk.Public()
	lookup1, lookup2, own, readOnly := newRelay(t, nil), newRelay(t, nil), newRelay(t, nil), newRelay(t, nil)
	// the lookup relays hold an old list, the key's own write relay the
	// current one; a relay the old list only reads from holds a newer one
	// still, which nobody asks for: lists are published to write relays
	old := list(t, sk, 1000, "", nostr.Tag{"r", own.url}, nostr.Tag{"r", readOnly.url, "read"})
	cur := list(t, sk, 2000, "", nostr.Tag{"r", own.url}, nostr.Tag{"r", "wss://new.example/"})
	stray := list(t, sk, 3000, "", nostr.Tag{"r", "wss://stray.example/"})
	lookup1.store.SaveEvent(old)
	lookup2.store.SaveEvent(old)
	own.store.SaveEvent(cur)
	readOnly.store.SaveEvent(stray)
	// somebody else's list, and a forged one, never count
	lookup1.store.SaveEvent(list(t, nostr.Generate(), 9000, "", nostr.Tag{"r", mammut}))

	f := finder(lookup1.url, lookup2.url, "ws://127.0.0.1:1")
	got := f.Find(context.Background(), pk)
	if got.List == nil || got.List.ID != cur.ID {
		t.Fatalf("found %+v, want the list on the key's own write relay", got.List)
	}
	if got.Asked != 4 || got.Answered != 3 || !got.Sure || got.Listed {
		t.Fatalf("asked %d answered %d sure %v listed %v, want 4 3 true false", got.Asked, got.Answered, got.Sure, got.Listed)
	}

	// the own store counts too, and says the relay is listed
	local := list(t, sk, 4000, "", nostr.Tag{"r", own.url}, nostr.Tag{"r", "wss://mammut.example"})
	f.Local = func(nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) { yield(local) }
	}
	if got := f.Find(context.Background(), pk); got.List == nil || got.List.ID != local.ID || !got.Listed {
		t.Fatalf("with the own store: %+v", got)
	}
}

func TestFindIsNotSureWhenTooFewRelaysAnswer(t *testing.T) {
	sk := nostr.Generate()
	one := newRelay(t, nil)
	// the list names no relay of its own to ask, so one answer is all there is
	one.store.SaveEvent(list(t, sk, 1000, "", nostr.Tag{"r", "wss://a.example/", "read"}))
	f := finder(one.url, "ws://127.0.0.1:1", "ws://127.0.0.1:2")
	got := f.Find(context.Background(), sk.Public())
	if got.List == nil || got.Answered != 1 || got.Sure {
		t.Fatalf("one relay of three answered: list %v answered %d sure %v, want a list that is not sure", got.List != nil, got.Answered, got.Sure)
	}
	// nothing found on relays that answered is sure, and is no list
	two := newRelay(t, nil)
	got = finder(one.url, two.url).Find(context.Background(), nostr.Generate().Public())
	if got.List != nil || !got.Sure || got.Listed {
		t.Fatalf("an unknown key: %+v", got)
	}
}

// A relay that refuses the question has not answered: it may hold a list.
func TestFindDoesNotCountARefusalAsAnAnswer(t *testing.T) {
	refusing := newRelay(t, func(rl *khatru.Relay) {
		rl.OnRequest = func(context.Context, nostr.Filter) (bool, string) { return true, "restricted: members only" }
	})
	open := newRelay(t, nil)
	got := finder(refusing.url, open.url).Find(context.Background(), nostr.Generate().Public())
	if got.Asked != 2 || got.Answered != 1 || got.Sure {
		t.Fatalf("asked %d answered %d sure %v, want 2 1 false", got.Asked, got.Answered, got.Sure)
	}
}

func TestOutsideRefusesAddressesOfThisMachineAndPrivateNetworks(t *testing.T) {
	f := &Finder{Relay: mammut}
	for relay, want := range map[string]bool{
		"wss://8.8.8.8/":             true,
		"wss://8.8.8.8:4443/x":       true,
		"ws://8.8.8.8/":              false,
		"wss://127.0.0.1/":           false,
		"wss://127.0.0.1:9740/":      false,
		"wss://10.1.2.3/":            false,
		"wss://192.168.1.1/":         false,
		"wss://172.16.0.9/":          false,
		"wss://169.254.169.254/":     false,
		"wss://0.0.0.0/":             false,
		"wss://[::1]/":               false,
		"wss://[fd00::1]/":           false,
		"wss://[fe80::1]/":           false,
		"wss://localhost/":           false,
		"wss://no-such-host.invalid": false,
		"https://8.8.8.8/":           true, // the same relay, written as its web address
		"":                           false,
	} {
		if got := f.outside(context.Background(), relay); got != want {
			t.Errorf("outside(%q) = %v, want %v", relay, got, want)
		}
	}
}

func TestPublishReachesLookupAndWriteRelaysOnly(t *testing.T) {
	sk := nostr.Generate()
	lookup, own, readOnly := newRelay(t, nil), newRelay(t, nil), newRelay(t, nil)
	cur := list(t, sk, 1000, "", nostr.Tag{"r", own.url}, nostr.Tag{"r", readOnly.url, "read"}, nostr.Tag{"r", "ws://127.0.0.1:1", "write"})
	signed := Add(cur, mammut, 2000)
	signed.Sign(sk)
	f := finder(lookup.url)
	took, failed := f.Publish(context.Background(), cur, signed)
	if len(took) != 2 || len(failed) != 1 || failed[0] != "ws://127.0.0.1:1" {
		t.Fatalf("took %v failed %v", took, failed)
	}
	has := func(r *outsideRelay) bool {
		for range r.store.QueryEvents(nostr.Filter{IDs: []nostr.ID{signed.ID}}, 1) {
			return true
		}
		return false
	}
	if !has(lookup) || !has(own) || has(readOnly) {
		t.Fatalf("stored: lookup %v own %v read-only %v, want true true false", has(lookup), has(own), has(readOnly))
	}
}

func TestCountCountsKeysWhoseNewestListNamesTheRelay(t *testing.T) {
	a, b := newRelay(t, nil), newRelay(t, nil)
	k1, k2, k3 := nostr.Generate(), nostr.Generate(), nostr.Generate()
	a.store.SaveEvent(list(t, k1, 1000, "", nostr.Tag{"r", "wss://mammut.example/"}))
	b.store.SaveEvent(list(t, k1, 1000, "", nostr.Tag{"r", "wss://mammut.example/"})) // the same key on two relays
	a.store.SaveEvent(list(t, k2, 1000, "", nostr.Tag{"r", "wss://mammut.example"}))  // written without the slash
	// k3 took the relay off its list again; one relay still holds the old list
	a.store.SaveEvent(list(t, k3, 1000, "", nostr.Tag{"r", "wss://mammut.example/"}))
	b.store.SaveEvent(list(t, k3, 2000, "", nostr.Tag{"r", "wss://other.example/"}))
	a.store.SaveEvent(list(t, nostr.Generate(), 1000, "", nostr.Tag{"r", "wss://other.example/"}))
	n, ok := finder(a.url, b.url).Count(context.Background())
	// b does not send k3's newer list, since it does not name the relay: k3 still counts
	if !ok || n != 3 {
		t.Fatalf("Count = %d %v, want 3 true", n, ok)
	}
	if _, ok := finder("ws://127.0.0.1:1").Count(context.Background()); ok {
		t.Fatal("Count with no relay answering is ok")
	}
}
