package relaylist

import (
	"context"
	"encoding/json"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/slicestore"
	"fiatjaf.com/nostr/khatru"
	ws "github.com/coder/websocket"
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

// oddRelay is a relay that answers a question with the given events and
// then, unless eose is set, says nothing more: it never comes to the end.
func oddRelay(t *testing.T, eose bool, events ...nostr.Event) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			_, msg, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var req []json.RawMessage
			if json.Unmarshal(msg, &req) != nil || len(req) < 2 || string(req[0]) != `"REQ"` {
				continue
			}
			for _, e := range events {
				j, _ := json.Marshal(e)
				c.Write(r.Context(), ws.MessageText, []byte(`["EVENT",`+string(req[1])+`,`+string(j)+`]`))
			}
			if eose {
				c.Write(r.Context(), ws.MessageText, []byte(`["EOSE",`+string(req[1])+`]`))
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func list(t *testing.T, sk nostr.SecretKey, at nostr.Timestamp, content string, tags ...nostr.Tag) nostr.Event {
	e := nostr.Event{Kind: 10002, CreatedAt: at, Content: content, Tags: tags}
	if err := e.Sign(sk); err != nil {
		t.Fatal(err)
	}
	return e
}

func finder(lookup ...string) *Finder {
	return &Finder{Relay: mammut, Lookup: lookup, Wait: time.Second, Private: true}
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
	lookup1, lookup2, own, own2, readOnly := newRelay(t, nil), newRelay(t, nil), newRelay(t, nil), newRelay(t, nil), newRelay(t, nil)
	// the lookup relays hold an old list, the key's own write relay the
	// current one; a relay the old list only reads from holds a newer one
	// still, which nobody asks for: lists are published to write relays
	old := list(t, sk, 1000, "", nostr.Tag{"r", own.url}, nostr.Tag{"r", readOnly.url, "read"})
	cur := list(t, sk, 2000, "", nostr.Tag{"r", own.url}, nostr.Tag{"r", own2.url, "write"})
	stray := list(t, sk, 3000, "", nostr.Tag{"r", "wss://stray.example/"})
	lookup1.store.SaveEvent(old)
	lookup2.store.SaveEvent(old)
	own.store.SaveEvent(cur)
	readOnly.store.SaveEvent(stray)
	// somebody else's list never counts
	lookup1.store.SaveEvent(list(t, nostr.Generate(), 9000, "", nostr.Tag{"r", mammut}))

	f := finder(lookup1.url, lookup2.url, "ws://127.0.0.1:1")
	got := f.Find(context.Background(), pk)
	if got.List == nil || got.List.ID != cur.ID {
		t.Fatalf("found %+v, want the list on the key's own write relay", got.List)
	}
	// asked: three lookup relays, then own, then own2 which the newer list names
	if got.Asked != 5 || got.Answered != 4 || !got.Looked || !got.Sure || got.Listed {
		t.Fatalf("asked %d answered %d looked %v sure %v listed %v, want 5 4 true true false", got.Asked, got.Answered, got.Looked, got.Sure, got.Listed)
	}

	// the own store counts too, and says the relay is listed
	local := list(t, sk, 4000, "", nostr.Tag{"r", own.url}, nostr.Tag{"r", "wss://mammut.example"})
	f.Local = func(nostr.Filter) iter.Seq[nostr.Event] {
		return func(yield func(nostr.Event) bool) { yield(local) }
	}
	if got := f.Find(context.Background(), pk); got.List == nil || got.List.ID != local.ID || !got.Listed || !got.Sure {
		t.Fatalf("with the own store: %+v", got)
	}
}

// A list is followed from relay to relay: each newer one names where the
// next may be.
func TestFindFollowsNewerListsToTheirWriteRelays(t *testing.T) {
	sk := nostr.Generate()
	l1, l2, a, b := newRelay(t, nil), newRelay(t, nil), newRelay(t, nil), newRelay(t, nil)
	first := list(t, sk, 1000, "", nostr.Tag{"r", a.url})
	second := list(t, sk, 2000, "", nostr.Tag{"r", a.url}, nostr.Tag{"r", b.url})
	third := list(t, sk, 3000, "", nostr.Tag{"r", b.url})
	l1.store.SaveEvent(first)
	l2.store.SaveEvent(first)
	a.store.SaveEvent(second)
	b.store.SaveEvent(third)
	got := finder(l1.url, l2.url).Find(context.Background(), sk.Public())
	if got.List == nil || got.List.ID != third.ID || !got.Sure || got.Asked != 4 {
		t.Fatalf("list at %d sure %v asked %d, want the one of 3000, sure, 4 asked", got.List.CreatedAt, got.Sure, got.Asked)
	}
}

// The case that would lose entries: the lookup relays hold an old list, and
// the relay the key writes to, which may hold a newer one, does not answer
// to the end. Then nobody knows which list is the newest.
func TestFindIsNotSureWhileARelayTheListWritesToIsSilent(t *testing.T) {
	sk := nostr.Generate()
	pk := sk.Public()
	old := func(own ...string) nostr.Event {
		tags := nostr.Tags{}
		for _, u := range own {
			tags = append(tags, nostr.Tag{"r", u})
		}
		return list(t, sk, 1000, "", tags...)
	}
	find := func(f *Finder, l nostr.Event) Found {
		t.Helper()
		l1, l2 := newRelay(t, nil), newRelay(t, nil)
		l1.store.SaveEvent(l)
		l2.store.SaveEvent(l)
		f.Lookup = []string{l1.url, l2.url}
		return f.Find(context.Background(), pk)
	}
	healthy := newRelay(t, nil)

	// all its relays answer: sure. Without this the cases below show nothing.
	if got := find(finder(), old(healthy.url)); !got.Looked || !got.Sure {
		t.Fatalf("every relay answered: %+v", got)
	}
	// one sends nothing at all
	mute := oddRelay(t, false)
	if got := find(finder(), old(healthy.url, mute)); !got.Looked || got.Sure || got.List == nil {
		t.Fatalf("a mute write relay: looked %v sure %v", got.Looked, got.Sure)
	}
	// one sends a newer list and never the end: the newer list is the one
	// found, and still nobody knows whether there is a newer one yet
	newer := list(t, sk, 2000, "", nostr.Tag{"r", "wss://kept.example/"})
	half := oddRelay(t, false, newer)
	l := old(half)
	if got := find(finder(), l); got.Sure || got.List == nil || got.List.ID != newer.ID {
		t.Fatalf("a write relay that sent a newer list without the end: sure %v, list of %d", got.Sure, got.List.CreatedAt)
	}
	// one is gone
	if got := find(finder(), old(healthy.url, "ws://127.0.0.1:1")); got.Sure {
		t.Fatal("a write relay that is gone: sure")
	}
	// more write relays than are asked
	f := finder()
	f.MaxOwn = 1
	if got := find(f, old(healthy.url, newRelay(t, nil).url)); got.Sure || got.Asked != 3 {
		t.Fatalf("more write relays than are asked: sure %v asked %d", got.Sure, got.Asked)
	}
	// one that is not asked at all: not wss, or inside a private network
	strict := finder()
	strict.Private = false
	for _, u := range []string{"ws://relay.example/", "wss://10.1.2.3/", "wss://localhost/", "not a url at all"} {
		if got := find(strict, old(u)); got.Sure || got.Asked != 2 || !got.Looked {
			t.Fatalf("a write relay at %q: sure %v asked %d looked %v, want unsure, 2, true", u, got.Sure, got.Asked, got.Looked)
		}
	}
}

// A list that cannot be read may be the newest one: too big to keep, or one
// whose signature does not verify here. Then no older list is built on.
func TestFindIsNotSureAfterAListItCouldNotRead(t *testing.T) {
	sk := nostr.Generate()
	pk := sk.Public()
	big := nostr.Tags{}
	for range maxTags + 1 {
		big = append(big, nostr.Tag{"r", "wss://x.example/"})
	}
	forged := list(t, sk, 3000, "", nostr.Tag{"r", "wss://forged.example/"})
	forged.Content = "changed after signing"
	long := list(t, sk, 3000, strings.Repeat("x", maxBytes+1))
	for name, odd := range map[string]nostr.Event{"too many tags": list(t, sk, 3000, "", big...), "too long": long, "not verifiable": forged} {
		l1, l2 := newRelay(t, nil), newRelay(t, nil)
		own := oddRelay(t, true, odd)
		old := list(t, sk, 1000, "", nostr.Tag{"r", own})
		l1.store.SaveEvent(old)
		l2.store.SaveEvent(old)
		got := finder(l1.url, l2.url).Find(context.Background(), pk)
		if got.Sure || got.List == nil || got.List.ID != old.ID || got.Answered != 3 {
			t.Errorf("%s: sure %v answered %d", name, got.Sure, got.Answered)
		}
	}
	// what a relay sends of other keys or kinds does not matter
	l1, l2 := newRelay(t, nil), newRelay(t, nil)
	other := list(t, nostr.Generate(), 3000, "")
	other.Content = "forged"
	own := oddRelay(t, true, other)
	old := list(t, sk, 1000, "", nostr.Tag{"r", own})
	l1.store.SaveEvent(old)
	l2.store.SaveEvent(old)
	if got := finder(l1.url, l2.url).Find(context.Background(), pk); !got.Sure {
		t.Error("somebody else's forged list made the key's own unsure")
	}
}

func TestFindSaysNothingWhenTooFewLookupRelaysAnswer(t *testing.T) {
	sk := nostr.Generate()
	one := newRelay(t, nil)
	one.store.SaveEvent(list(t, sk, 1000, "", nostr.Tag{"r", "wss://a.example/", "read"}))
	f := finder(one.url, "ws://127.0.0.1:1", "ws://127.0.0.1:2")
	got := f.Find(context.Background(), sk.Public())
	if got.List == nil || got.Answered != 1 || got.Looked || got.Sure {
		t.Fatalf("one relay of three answered: list %v answered %d looked %v sure %v", got.List != nil, got.Answered, got.Looked, got.Sure)
	}
	// nothing found on relays that answered is sure, and is no list
	two := newRelay(t, nil)
	got = finder(one.url, two.url).Find(context.Background(), nostr.Generate().Public())
	if got.List != nil || !got.Looked || !got.Sure || got.Listed {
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
	if got.Asked != 2 || got.Answered != 1 || got.Looked || got.Sure {
		t.Fatalf("asked %d answered %d looked %v sure %v, want 2 1 false false", got.Asked, got.Answered, got.Looked, got.Sure)
	}
}

func TestOutsideRefusesAddressesOfThisMachineAndPrivateNetworks(t *testing.T) {
	f := &Finder{Relay: mammut}
	for relay, want := range map[string]bool{
		"wss://8.8.8.8/":           true,
		"wss://8.8.8.8:4443/x":     true,
		"wss://relay.example/":     true, // what the name resolves to is checked when connecting
		"ws://8.8.8.8/":            false,
		"wss://127.0.0.1/":         false,
		"wss://127.0.0.1:9740/":    false,
		"wss://10.1.2.3/":          false,
		"wss://192.168.1.1/":       false,
		"wss://172.16.0.9/":        false,
		"wss://169.254.169.254/":   false,
		"wss://100.64.0.1/":        false,
		"wss://0.0.0.0/":           false,
		"wss://255.255.255.255/":   false,
		"wss://[::1]/":             false,
		"wss://[fd00::1]/":         false,
		"wss://[fe80::1]/":         false,
		"wss://[::ffff:10.0.0.1]/": false,
		"wss://localhost/":         false,
		"https://8.8.8.8/":         true, // the same relay, written as its web address
		"":                         false,
	} {
		if got := f.outside(relay); got != want {
			t.Errorf("outside(%q) = %v, want %v", relay, got, want)
		}
	}
	// the check on the address a connection is really made to
	for addr, want := range map[string]bool{
		"8.8.8.8:443": true, "[2001:4860:4860::8888]:443": true,
		"127.0.0.1:443": false, "10.0.0.5:443": false, "100.100.1.1:443": false, "[::1]:443": false, "169.254.169.254:80": false, "nonsense": false,
	} {
		if got := guard("tcp", addr, nil) == nil; got != want {
			t.Errorf("guard(%q) lets it through: %v, want %v", addr, got, want)
		}
	}
}

// A name that resolves to this machine is refused when connecting, whatever
// it looked like, and a relay that answers with a redirect is not followed.
func TestConnectionsToListedRelaysAreGuarded(t *testing.T) {
	var hits atomic.Int64
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	t.Cleanup(inside.Close)
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, inside.URL+"/admin/do?x=1", http.StatusFound)
	}))
	t.Cleanup(redirecting.Close)
	sk := nostr.Generate()
	l1, l2 := newRelay(t, nil), newRelay(t, nil)
	old := list(t, sk, 1000, "", nostr.Tag{"r", "ws" + strings.TrimPrefix(redirecting.URL, "http")})
	l1.store.SaveEvent(old)
	l2.store.SaveEvent(old)
	got := finder(l1.url, l2.url).Find(context.Background(), sk.Public())
	if got.Asked != 3 || got.Answered != 2 || got.Sure {
		t.Fatalf("asked %d answered %d sure %v, want 3 2 false", got.Asked, got.Answered, got.Sure)
	}
	if hits.Load() != 0 {
		t.Fatalf("the redirect was followed: %d requests reached the other server", hits.Load())
	}
	// the guarded client connects to nothing on this machine, by any name
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(inside.URL, "http://"))
	for _, host := range []string{"127.0.0.1", "localhost", "[::1]"} {
		resp, err := guarded.Get("http://" + host + ":" + port + "/")
		if err == nil {
			resp.Body.Close()
			t.Errorf("the guarded client reached %s", host)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("%d requests reached a server on this machine", hits.Load())
	}
	if resp, err := unguarded.Get(inside.URL); err != nil || hits.Load() != 1 {
		t.Fatalf("the test server is not reachable at all, so the above shows nothing: %v", err)
	} else {
		resp.Body.Close()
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
