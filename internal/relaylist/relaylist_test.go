package relaylist

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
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

// rawRelay is a relay that answers every question with whatever script
// sends, given the subscription id as it came (quoted). Then it hangs up if
// script says so, and else says nothing more.
func rawRelay(t *testing.T, script func(send func(string), sub string) (hangUp bool)) string {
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
			send := func(m string) {
				if bin, ok := strings.CutPrefix(m, binary); ok {
					c.Write(r.Context(), ws.MessageBinary, []byte(bin))
					return
				}
				c.Write(r.Context(), ws.MessageText, []byte(m))
			}
			if script(send, string(req[1])) {
				c.Close(ws.StatusNormalClosure, "")
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

// binary before a message has rawRelay send it as a binary one.
const binary = "\x00binary:"

func eventMsg(sub string, e nostr.Event) string {
	j, _ := json.Marshal(e)
	return `["EVENT",` + sub + `,` + string(j) + `]`
}

// oddRelay is a relay that answers a question with the given events and
// then, unless eose is set, says nothing more: it never comes to the end.
func oddRelay(t *testing.T, eose bool, events ...nostr.Event) string {
	return rawRelay(t, func(send func(string), sub string) bool {
		for _, e := range events {
			send(eventMsg(sub, e))
		}
		if eose {
			send(`["EOSE",` + sub + `]`)
		}
		return false
	})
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
		"wss://[64:ff9b::7f00:1]/": false, // NAT64 to 127.0.0.1
		"wss://[2002:7f00:1::1]/":  false, // 6to4
		"wss://[fec0::1]/":         false,
		"wss://[::127.0.0.1]/":     false,
		"wss://0.1.2.3/":           false,
		"wss://198.18.0.1/":        false,
		"wss://[2606:4700::1111]/": true,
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

// What a relay sends is read as it is or not at all. Each of these once
// passed for "that relay has nothing newer": a message the parser choked
// on, numbers no relay should write, an answer cut short by hanging up.
func TestFindIsNotFooledByWhatARelaySends(t *testing.T) {
	sk := nostr.Generate()
	pk := sk.Public()
	newer := list(t, sk, 2000, "", nostr.Tag{"r", "wss://precious.example/", "read"})
	raw, _ := json.Marshal(newer)
	with := func(old, new string) string {
		if !strings.Contains(string(raw), old) {
			t.Fatalf("the event has no %s to change", old)
		}
		return strings.Replace(string(raw), old, new, 1)
	}
	end := func(sub string) string { return `["EOSE",` + sub + `]` }
	find := func(own string) Found {
		t.Helper()
		l1, l2 := newRelay(t, nil), newRelay(t, nil)
		old := list(t, sk, 1000, "", nostr.Tag{"r", own})
		l1.store.SaveEvent(old)
		l2.store.SaveEvent(old)
		return finder(l1.url, l2.url).Find(context.Background(), pk)
	}
	// the newer list as it should come: found, and sure
	if got := find(oddRelay(t, true, newer)); !got.Sure || got.List.ID != newer.ID {
		t.Fatalf("a newer list sent properly: sure %v, list of %d", got.Sure, got.List.CreatedAt)
	}
	// sent, the end said, and hung up at once: every time the newer list
	for i := range 300 {
		got := find(rawRelay(t, func(send func(string), sub string) bool {
			send(eventMsg(sub, newer))
			send(end(sub))
			return true
		}))
		if got.List.ID != newer.ID {
			t.Fatalf("lookup %d: the list sent before the relay hung up was lost (sure %v)", i, got.Sure)
		}
	}
	for name, script := range map[string]func(send func(string), sub string){
		"a message that is no JSON": func(send func(string), sub string) { send(`"EVENT""`); send(end(sub)) },
		"an OK that is cut short":   func(send func(string), sub string) { send(`["OK",`); send(end(sub)) },
		"an EVENT without an event": func(send func(string), sub string) { send(`["EVENT",` + sub + `]`); send(end(sub)) },
		"created_at written as 2000.0": func(send func(string), sub string) {
			send(`["EVENT",` + sub + `,` + with(`"created_at":2000`, `"created_at":2000.0`) + `]`)
			send(end(sub))
		},
		"created_at written as 2e3": func(send func(string), sub string) {
			send(`["EVENT",` + sub + `,` + with(`"created_at":2000`, `"created_at":2e3`) + `]`)
			send(end(sub))
		},
		"kind written as a string": func(send func(string), sub string) {
			send(`["EVENT",` + sub + `,` + with(`"kind":10002`, `"kind":"10002"`) + `]`)
			send(end(sub))
		},
		"created_at written in quotes": func(send func(string), sub string) {
			send(`["EVENT",` + sub + `,` + with(`"created_at":2000`, `"created_at":"2000"`) + `]`)
			send(end(sub))
		},
		"created_at written as +2000": func(send func(string), sub string) {
			send(`["EVENT",` + sub + `,` + with(`"created_at":2000`, `"created_at":+2000`) + `]`)
			send(end(sub))
		},
		"a tag that is no list": func(send func(string), sub string) {
			send(`["EVENT",` + sub + `,` + with(`"tags":[`, `"tags":["r",`) + `]`)
			send(end(sub))
		},
		"the list in a binary message": func(send func(string), sub string) { send(binary + eventMsg(sub, newer)); send(end(sub)) },
		"more events than anybody needs": func(send func(string), sub string) {
			for range 30 {
				send(eventMsg(sub, newer))
			}
			send(end(sub))
		},
		"a message larger than is read": func(send func(string), sub string) {
			send(`["NOTICE","` + strings.Repeat("x", maxMessage) + `"]`)
			send(end(sub))
		},
		"the question refused":            func(send func(string), sub string) { send(`["CLOSED",` + sub + `,"auth-required: sign in"]`) },
		"the end of another subscription": func(send func(string), sub string) { send(`["EOSE","other"]`) },
	} {
		got := find(rawRelay(t, func(send func(string), sub string) bool { script(send, sub); return false }))
		if got.Sure {
			t.Errorf("%s: sure, with the list of %d", name, got.List.CreatedAt)
		}
		if !got.Looked || got.List == nil {
			t.Errorf("%s: looked %v, list %v: the lookup relays did answer", name, got.Looked, got.List != nil)
		}
	}
	// what a relay may say besides does no harm
	chatty := rawRelay(t, func(send func(string), sub string) bool {
		send(`["NOTICE","welcome"]`)
		send(`["AUTH","challenge"]`)
		send(`["EVENT","other",{"what":"ever"}]`)
		send(eventMsg(sub, newer))
		send(end(sub))
		return false
	})
	if got := find(chatty); !got.Sure || got.List.ID != newer.ID {
		t.Errorf("a chatty relay: sure %v", got.Sure)
	}
}

// Any marker that is not "read" may be a client's way to say it writes
// there, so such a relay is asked like one without a marker.
func TestFindAsksRelaysWithAnyMarkerButRead(t *testing.T) {
	sk := nostr.Generate()
	for _, marker := range []string{"write", "WRITE", "both", "rw", ""} {
		l1, l2 := newRelay(t, nil), newRelay(t, nil)
		newer := list(t, sk, 2000, "")
		own := oddRelay(t, true, newer)
		old := list(t, sk, 1000, "", nostr.Tag{"r", own, marker})
		l1.store.SaveEvent(old)
		l2.store.SaveEvent(old)
		got := finder(l1.url, l2.url).Find(context.Background(), sk.Public())
		if got.Asked != 3 || got.List.ID != newer.ID {
			t.Errorf("marker %q: asked %d, list of %d", marker, got.Asked, got.List.CreatedAt)
		}
	}
}

// A relay that only an older list writes to still may hold the newest one.
func TestFindIsNotSureWhileARelayOfAnOlderListIsSilent(t *testing.T) {
	sk := nostr.Generate()
	l1, l2, a := newRelay(t, nil), newRelay(t, nil), newRelay(t, nil)
	silent := oddRelay(t, false)
	first := list(t, sk, 1000, "", nostr.Tag{"r", a.url}, nostr.Tag{"r", silent})
	second := list(t, sk, 2000, "", nostr.Tag{"r", a.url})
	l1.store.SaveEvent(first)
	l2.store.SaveEvent(first)
	a.store.SaveEvent(second)
	got := finder(l1.url, l2.url).Find(context.Background(), sk.Public())
	if got.List.ID != second.ID || got.Sure {
		t.Fatalf("list of %d, sure %v: want the second list, unsure", got.List.CreatedAt, got.Sure)
	}
	// a lookup relay that the list writes to and that did not answer
	gone := "ws://127.0.0.1:1"
	only := list(t, nostr.Generate(), 1000, "", nostr.Tag{"r", gone})
	l1.store.SaveEvent(only)
	l2.store.SaveEvent(only)
	if got := finder(l1.url, l2.url, gone).Find(context.Background(), only.PubKey); !got.Looked || got.Sure {
		t.Fatalf("a list that writes to a lookup relay that is gone: looked %v sure %v", got.Looked, got.Sure)
	}
}

// A lookup that is called off says nothing: what it found by then is not
// the whole answer.
func TestFindThatIsCalledOffIsNotSure(t *testing.T) {
	sk := nostr.Generate()
	l1, l2 := newRelay(t, nil), newRelay(t, nil)
	slow := rawRelay(t, func(send func(string), sub string) bool {
		time.Sleep(300 * time.Millisecond)
		send(`["EOSE",` + sub + `]`)
		return false
	})
	old := list(t, sk, 1000, "", nostr.Tag{"r", slow})
	l1.store.SaveEvent(old)
	l2.store.SaveEvent(old)
	if got := finder(l1.url, l2.url).Find(context.Background(), sk.Public()); !got.Sure {
		t.Fatalf("left alone the lookup is sure, or this test shows nothing: %+v", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if got := finder(l1.url, l2.url).Find(ctx, sk.Public()); got.Sure || got.Looked {
		t.Fatalf("called off: looked %v sure %v", got.Looked, got.Sure)
	}
	gone, stop := context.WithCancel(context.Background())
	stop()
	if got := finder(l1.url, l2.url).Find(gone, sk.Public()); got.Sure || got.Looked {
		t.Fatalf("called off before it began: looked %v sure %v", got.Looked, got.Sure)
	}
}

// A lookup leaves nothing running and nothing open.
func TestLookupsLeaveNothingBehind(t *testing.T) {
	sk := nostr.Generate()
	l1, l2, own := newRelay(t, nil), newRelay(t, nil), newRelay(t, nil)
	old := list(t, sk, 1000, "", nostr.Tag{"r", own.url}, nostr.Tag{"r", oddRelay(t, false)}, nostr.Tag{"r", "ws://127.0.0.1:1"})
	l1.store.SaveEvent(old)
	l2.store.SaveEvent(old)
	f := finder(l1.url, l2.url)
	f.Wait = 200 * time.Millisecond
	f.Find(context.Background(), sk.Public()) // whatever starts once, has started
	time.Sleep(300 * time.Millisecond)
	before := runtime.NumGoroutine()
	for range 20 {
		f.Find(context.Background(), sk.Public())
		signed := Add(old, mammut, 2000)
		signed.Sign(sk)
		f.Publish(context.Background(), old, signed)
	}
	for range 50 {
		if runtime.NumGoroutine() <= before+2 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%d goroutines before 20 lookups, %d five seconds after", before, runtime.NumGoroutine())
}

// A relay list may carry anything besides relays: tags no NIP names, tags of
// one element or none, repeated tags, text in any script, a content. Its
// owner put them there or some client did, and all of it has to be in the
// list that replaces it, also after the trip through JSON to the page and
// back. Leaving any of it out, or changing it, is refused.
func TestAddKeepsWhatNobodyKnows(t *testing.T) {
	sk := nostr.Generate()
	odd := []nostr.Tag{
		{"r", "wss://a.example/"},
		{"®", "registered"},
		{"r", "wss://b.example/", "read", "a fourth value", ""},
		{"client", "some app", "31990:abc:def", "wss://hint.example"},
		{"only one"},
		{},
		{"r", "wss://a.example/"}, // twice
		{"alt", "Relay list with \"quotes\", a \\ backslash,\nline breaks,   and 🦣"},
		{"", ""},
		{"R", "wss://upper.example/"},
		{"e", strings.Repeat("ab", 32), "", "root"},
	}
	old := list(t, sk, 1000, "{\"not\":\"empty\"} ® 🦣\n", odd...)
	if !old.CheckID() || !old.VerifySignature() {
		t.Fatal("the test's own list does not verify")
	}
	// to the page and back, as text
	var sent nostr.Event
	b, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &sent); err != nil {
		t.Fatal(err)
	}
	added := Add(sent, mammut, 2000)
	if err := added.Sign(sk); err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(added)
	var back nostr.Event
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if err := Check(old, back, mammut, 2000); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if back.Content != old.Content || len(back.Tags) != len(odd)+1 {
		t.Fatalf("content %q, %d tags", back.Content, len(back.Tags))
	}
	for i, want := range odd {
		if !slices.Equal(back.Tags[i], want) || len(back.Tags[i]) != len(want) {
			t.Errorf("tag %d = %q, want %q", i+1, back.Tags[i], want)
		}
	}
	// each of them left out, cut short or changed by one letter is refused
	for i := range odd {
		for name, change := range map[string]func(e *nostr.Event){
			"left out":  func(e *nostr.Event) { e.Tags = slices.Delete(e.Tags, i, i+1) },
			"cut short": func(e *nostr.Event) { e.Tags[i] = e.Tags[i][:max(len(e.Tags[i])-1, 0)] },
			"changed":   func(e *nostr.Event) { e.Tags[i] = append(slices.Clone(e.Tags[i][:max(len(e.Tags[i])-1, 0)]), "x") },
			"one more":  func(e *nostr.Event) { e.Tags[i] = append(slices.Clone(e.Tags[i]), "") },
		} {
			e := Add(old, mammut, 2000)
			before := fmt.Sprint(e.Tags[i], len(e.Tags[i]))
			change(&e)
			if len(e.Tags) == len(odd)+1 && fmt.Sprint(e.Tags[i], len(e.Tags[i])) == before {
				continue // nothing to cut from an empty tag
			}
			e.Sign(sk)
			if Check(old, e, mammut, 2000) == nil {
				t.Errorf("tag %d %q %s: accepted", i+1, odd[i], name)
			}
		}
	}
	e := Add(old, mammut, 2000)
	e.Content += " "
	e.Sign(sk)
	if Check(old, e, mammut, 2000) == nil {
		t.Error("a changed content: accepted")
	}
}

func TestReadsAreTheRelaysNotMarkedWrite(t *testing.T) {
	e := nostr.Event{Tags: nostr.Tags{{"r", "wss://a.example/"}, {"r", "wss://b.example/", "read"}, {"r", "wss://c.example/", "write"},
		{"r", "wss://d.example/", "inbox"}, {"r"}, {"p", "wss://e.example/"}}}
	if got := Reads(e); !slices.Equal(got, []string{"wss://a.example/", "wss://b.example/", "wss://d.example/"}) {
		t.Fatalf("Reads = %v", got)
	}
}

// Send reaches the relays it is given, each once, no more than asked for,
// never this relay itself, and says which took the event.
func TestSendReachesWhatAListNames(t *testing.T) {
	sk := nostr.Generate()
	a, b, c := newRelay(t, nil), newRelay(t, nil), newRelay(t, nil)
	refuses := newRelay(t, func(rl *khatru.Relay) {
		rl.OnEvent = func(context.Context, nostr.Event) (bool, string) { return true, "blocked: no" }
	})
	e := nostr.Event{Kind: 1059, CreatedAt: nostr.Now(), Content: "x"}
	e.Sign(sk)
	f := finder()
	f.Relay = c.url
	took, unsure := f.Send(context.Background(), []string{a.url, a.url + "/", refuses.url, "ws://127.0.0.1:1", c.url, "not a url", b.url}, e, 4)
	want := []string{a.url, b.url}
	slices.Sort(want)
	// a relay that said no and one that is not there cannot hold the event
	if !slices.Equal(took, want) || unsure != 0 {
		t.Fatalf("took %v and %d unsure, want %v and none", took, unsure, want)
	}
	has := func(r *outsideRelay) bool {
		for range r.store.QueryEvents(nostr.Filter{IDs: []nostr.ID{e.ID}}, 1) {
			return true
		}
		return false
	}
	if !has(a) || !has(b) || has(c) || has(refuses) {
		t.Fatalf("stored: %v %v, own relay %v, refusing relay %v", has(a), has(b), has(c), has(refuses))
	}
	// no more than asked for: of three good relays two are sent to
	e2 := nostr.Event{Kind: 1059, CreatedAt: nostr.Now(), Content: "y"}
	e2.Sign(sk)
	if took, _ := finder().Send(context.Background(), []string{a.url, b.url, c.url}, e2, 2); len(took) != 2 {
		t.Fatalf("with most 2 took %v", took)
	}
	// and outside of tests only at public wss addresses
	strict := &Finder{Relay: mammut, Wait: time.Second}
	if took, unsure := strict.Send(context.Background(), []string{a.url, "wss://127.0.0.1:1", "wss://localhost/", "wss://10.0.0.1/"}, e2, 8); len(took) != 0 || unsure != 0 {
		t.Fatalf("a finder that is not private took %v, %d unsure", took, unsure)
	}
}

// A relay that was sent the event and then says nothing, hangs up, or
// answers something nobody can read may hold it: it counts as unsure, not
// as one that did not take it.
func TestSendCountsRelaysThatDidNotAnswerAsUnsure(t *testing.T) {
	e := nostr.Event{Kind: 1059, CreatedAt: nostr.Now()}
	e.Sign(nostr.Generate())
	raw := func(answer func(c *ws.Conn, r *http.Request)) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ws.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
			answer(c, r)
		}))
		t.Cleanup(srv.Close)
		return "ws" + strings.TrimPrefix(srv.URL, "http")
	}
	silent := raw(func(c *ws.Conn, r *http.Request) { <-r.Context().Done() })
	hangsUp := raw(func(c *ws.Conn, r *http.Request) {})
	garbled := raw(func(c *ws.Conn, r *http.Request) {
		c.Write(r.Context(), ws.MessageText, []byte(`["OK","`+e.ID.Hex()+`","yes"]`))
		<-r.Context().Done()
	})
	saysNo := raw(func(c *ws.Conn, r *http.Request) {
		c.Write(r.Context(), ws.MessageText, []byte(`["OK","`+e.ID.Hex()+`",false,"blocked: no"]`))
	})
	saysYes := raw(func(c *ws.Conn, r *http.Request) {
		c.Write(r.Context(), ws.MessageText, []byte(`["NOTICE","hello"]`))
		c.Write(r.Context(), ws.MessageText, []byte(`["OK","`+strings.Repeat("0", 64)+`",true,""]`)) // about another event
		c.Write(r.Context(), ws.MessageText, []byte(`["OK","`+e.ID.Hex()+`",true,""]`))
	})
	f := finder()
	f.Wait = 300 * time.Millisecond
	for name, c := range map[string]struct {
		url    string
		took   int
		unsure int
	}{
		"says nothing": {silent, 0, 1}, "hangs up": {hangsUp, 0, 1}, "answers nonsense": {garbled, 0, 1},
		"says no": {saysNo, 0, 0}, "says yes": {saysYes, 1, 0}, "is not there": {"ws://127.0.0.1:1", 0, 0},
	} {
		if took, unsure := f.Send(context.Background(), []string{c.url}, e, 8); len(took) != c.took || unsure != c.unsure {
			t.Errorf("a relay that %s: took %d, unsure %d; want %d, %d", name, len(took), unsure, c.took, c.unsure)
		}
	}
}

// Send connects through the guard: a name in somebody's list that passes
// for an outside address and resolves to this machine reaches nothing here.
func TestSendConnectsToNothingOnThisMachine(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var conns atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	name := "localhost.:" + port // not the word outside() knows, and still this machine
	strict := &Finder{Relay: mammut, Wait: time.Second}
	if !strict.outside("wss://" + name + "/") {
		t.Fatal("the test's name does not pass for an outside address, so it shows nothing")
	}
	e := nostr.Event{Kind: 1059, CreatedAt: nostr.Now()}
	e.Sign(nostr.Generate())
	if took, unsure := strict.Send(context.Background(), []string{"wss://" + name + "/"}, e, 8); len(took) != 0 || unsure != 0 {
		t.Fatalf("took %v, %d unsure", took, unsure)
	}
	time.Sleep(50 * time.Millisecond)
	if n := conns.Load(); n != 0 {
		t.Fatalf("%d connections reached a listener on this machine", n)
	}
	// the same name without the guard does get there
	if resp, err := unguarded.Get("https://" + name + "/"); err == nil {
		resp.Body.Close()
	}
	time.Sleep(50 * time.Millisecond)
	if conns.Load() == 0 {
		t.Fatal("the name does not lead to the listener at all, so the above shows nothing")
	}
}

// A key whose relay list lacks the relay, or that has none, may still name
// it the older way, in its follow list, or for its DMs: then its client uses
// the relay. Only the newest follow list counts, and only the key's own.
func TestFindSeesTheRelayInOtherKinds(t *testing.T) {
	sk := nostr.Generate()
	pk := sk.Public()
	lookup1, lookup2 := newRelay(t, nil), newRelay(t, nil)
	sign := func(e nostr.Event, by nostr.SecretKey) nostr.Event {
		if err := e.Sign(by); err != nil {
			t.Fatal(err)
		}
		return e
	}
	f := finder(lookup1.url, lookup2.url)
	if got := f.Find(context.Background(), pk); !got.Looked || got.Uses() {
		t.Fatalf("nothing at all: %+v", got)
	}
	// somebody else's follow list naming the relay, and an old one of the key
	lookup1.store.SaveEvent(sign(nostr.Event{Kind: 3, CreatedAt: 500, Content: `{"wss://mammut.example":{"read":true,"write":true}}`}, nostr.Generate()))
	lookup1.store.SaveEvent(sign(nostr.Event{Kind: 3, CreatedAt: 1000, Content: `{"wss://mammut.example/":{"read":true,"write":true}}`}, sk))
	lookup2.store.SaveEvent(sign(nostr.Event{Kind: 3, CreatedAt: 2000, Content: `{"wss://nos.lol":{"read":true,"write":true}}`}, sk))
	if got := f.Find(context.Background(), pk); got.Uses() {
		t.Fatalf("an old follow list counted: %+v", got)
	}
	lookup2.store.SaveEvent(sign(nostr.Event{Kind: 3, CreatedAt: 3000, Content: `{"wss://nos.lol":{},"wss://MAMMUT.example":{"read":false,"write":true}}`}, sk))
	if got := f.Find(context.Background(), pk); got.Listed || got.Elsewhere != 3 || !got.Uses() {
		t.Fatalf("the newest follow list names it: %+v", got)
	}

	// a DM relay list, with a relay list that lacks the relay
	sk2 := nostr.Generate()
	lookup1.store.SaveEvent(list(t, sk2, 1000, "", nostr.Tag{"r", "wss://nos.lol"}))
	lookup2.store.SaveEvent(sign(nostr.Event{Kind: 10050, CreatedAt: 1000, Tags: nostr.Tags{{"relay", "wss://mammut.example"}}}, sk2))
	if got := f.Find(context.Background(), sk2.Public()); got.Listed || got.Elsewhere != 10050 || !got.Uses() {
		t.Fatalf("the DM relays name it: %+v", got)
	}
	for _, c := range []string{"", "[]", `{"wss://mammut.example.evil":{}}`, "not json"} {
		if Names(nostr.Event{Kind: 3, Content: c}, mammut) {
			t.Errorf("content %q names it", c)
		}
	}
}
