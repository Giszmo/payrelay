package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/slicestore"
	"fiatjaf.com/nostr/khatru"

	"github.com/Giszmo/payrelay/internal/relaylist"
)

const thisRelay = "wss://mammut.example/"

type pubRelay struct {
	store *slicestore.SliceStore
	url   string
}

func newPubRelay(t *testing.T) *pubRelay {
	st := &slicestore.SliceStore{}
	st.Init()
	rl := khatru.NewRelay()
	rl.UseEventstore(st, 500)
	srv := httptest.NewServer(rl)
	t.Cleanup(srv.Close)
	return &pubRelay{store: st, url: "ws" + strings.TrimPrefix(srv.URL, "http")}
}

// newest is the newest relay list of pk the relay holds.
func (p *pubRelay) newest(pk nostr.PubKey) *nostr.Event {
	var out *nostr.Event
	for e := range p.store.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{10002}, Authors: []nostr.PubKey{pk}}, 10) {
		if out == nil || e.CreatedAt > out.CreatedAt {
			out = &e
		}
	}
	return out
}

func relayListOf(sk nostr.SecretKey, at nostr.Timestamp, tags ...nostr.Tag) nostr.Event {
	e := nostr.Event{Kind: 10002, CreatedAt: at, Tags: tags}
	e.Sign(sk)
	return e
}

// listSite is a site that looks relay lists up on the given relays.
func listSite(t *testing.T, lookup ...*pubRelay) (*httptest.Server, *Server) {
	srv, _, _, s := newSite(t)
	var urls []string
	for _, r := range lookup {
		urls = append(urls, r.url)
	}
	s.Lists = &Lists{Keep: time.Nanosecond, Finder: &relaylist.Finder{Relay: thisRelay, Lookup: urls, Wait: time.Second, Private: true}}
	// newSite registered before Lists was set
	mux := http.NewServeMux()
	s.Register(mux)
	srv2 := httptest.NewServer(mux)
	t.Cleanup(srv2.Close)
	srv.Close()
	return srv2, s
}

func getList(t *testing.T, srv *httptest.Server, pk nostr.PubKey) (int, map[string]any) {
	req, _ := http.NewRequest("GET", srv.URL+"/api/relay-list/"+pk.Hex(), nil)
	return do(t, req)
}

func postList(t *testing.T, srv *httptest.Server, e nostr.Event) (int, map[string]any) {
	body, _ := json.Marshal(map[string]any{"event": e})
	req, _ := http.NewRequest("POST", srv.URL+"/api/relay-list", bytes.NewReader(body))
	return do(t, req)
}

func TestRelayListLookupSaysWhatThePageNeeds(t *testing.T) {
	a, b, own := newPubRelay(t), newPubRelay(t), newPubRelay(t)
	srv, s := listSite(t, a, b)
	plain, member, nobody, bare := nostr.Generate(), nostr.Generate(), nostr.Generate(), nostr.Generate()
	l := relayListOf(plain, 1000, nostr.Tag{"r", own.url}, nostr.Tag{"r", "wss://y.example/", "read"})
	a.store.SaveEvent(l)
	b.store.SaveEvent(relayListOf(member, 1000, nostr.Tag{"r", own.url}, nostr.Tag{"r", "wss://mammut.example"}))
	a.store.SaveEvent(relayListOf(bare, 1000))

	code, got := getList(t, srv, plain.Public())
	if code != 200 || got["found"] != true || got["looked"] != true || got["sure"] != true || got["listed"] != false || got["relay"] != thisRelay || got["created_at"] != float64(1000) {
		t.Fatalf("a list without the relay: %d %v", code, got)
	}
	if ev, _ := got["event"].(map[string]any); ev == nil || ev["id"] != l.ID.Hex() {
		t.Fatalf("the list itself is missing: %v", got["event"])
	}
	if r, _ := got["relays"].([]any); len(r) != 2 || r[0] != own.url {
		t.Fatalf("relays = %v", got["relays"])
	}
	// a list that names the relay needs no change, so none is handed out
	if code, got := getList(t, srv, member.Public()); code != 200 || got["listed"] != true || got["event"] != nil {
		t.Fatalf("a list with the relay: %d %v", code, got)
	}
	if code, got := getList(t, srv, nobody.Public()); code != 200 || got["found"] != false || got["looked"] != true || got["event"] != nil {
		t.Fatalf("no list: %d %v", code, got)
	}
	// a list that names no relay at all can be added to as well
	if code, got := getList(t, srv, bare.Public()); code != 200 || got["found"] != true || got["sure"] != true || got["event"] == nil || got["relays"] != nil {
		t.Fatalf("an empty list: %d %v", code, got)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/api/relay-list/nonsense", nil)
	if code, _ := do(t, req); code != 400 {
		t.Fatalf("a bad key: %d", code)
	}
	f := &s.Funnel
	if f.Looked.Load() != 4 || f.Listed.Load() != 1 || f.NoList.Load() != 1 || f.Unsure.Load() != 0 {
		t.Fatalf("counted looked %d named %d none %d unsure %d", f.Looked.Load(), f.Listed.Load(), f.NoList.Load(), f.Unsure.Load())
	}
}

// With one relay answering nobody can tell which list is the newest, so
// the page gets no list to add to.
func TestRelayListLookupThatIsNotSureHandsOutNoList(t *testing.T) {
	a := newPubRelay(t)
	srv, s := listSite(t, a, &pubRelay{url: "ws://127.0.0.1:1"})
	sk := nostr.Generate()
	a.store.SaveEvent(relayListOf(sk, 1000, nostr.Tag{"r", "wss://x.example/", "read"}))
	code, got := getList(t, srv, sk.Public())
	if code != 200 || got["found"] != true || got["looked"] != false || got["sure"] != false || got["event"] != nil {
		t.Fatalf("%d %v", code, got)
	}
	if s.Funnel.Unsure.Load() != 1 {
		t.Fatalf("unsure = %d", s.Funnel.Unsure.Load())
	}
	signed := relaylist.Add(*a.newest(sk.Public()), thisRelay, nostr.Now())
	signed.Sign(sk)
	if code, got := postList(t, srv, signed); code != 409 || !strings.Contains(got["error"].(string), "Too few relays answered just now to tell") {
		t.Fatalf("publishing when not sure: %d %v", code, got)
	}
	if n := a.newest(sk.Public()); n.CreatedAt != 1000 {
		t.Fatal("the list was replaced")
	}
}

func TestAddingTheRelayPublishesTheOldListPlusOneEntry(t *testing.T) {
	a, b, own := newPubRelay(t), newPubRelay(t), newPubRelay(t)
	srv, s := listSite(t, a, b)
	sk := nostr.Generate()
	pk := sk.Public()
	old := relayListOf(sk, 1000, nostr.Tag{"r", own.url}, nostr.Tag{"r", "wss://y.example/", "read"}, nostr.Tag{"client", "app"})
	for _, r := range []*pubRelay{a, b, own} {
		r.store.SaveEvent(old)
	}
	signed := relaylist.Add(old, thisRelay, nostr.Now())
	signed.Sign(sk)
	code, got := postList(t, srv, signed)
	if code != 200 || got["listed"] != true {
		t.Fatalf("%d %v", code, got)
	}
	if took, _ := got["took"].([]any); len(took) != 3 {
		t.Fatalf("took = %v, want the two lookup relays and the list's own", got["took"])
	}
	for _, r := range []*pubRelay{a, b, own} {
		n := r.newest(pk)
		if n == nil || n.ID != signed.ID {
			t.Fatalf("%s does not hold the new list", r.url)
		}
		if len(n.Tags) != 4 || !slices.Equal(n.Tags[0], old.Tags[0]) || !slices.Equal(n.Tags[1], old.Tags[1]) || !slices.Equal(n.Tags[2], old.Tags[2]) || !slices.Equal(n.Tags[3], nostr.Tag{"r", thisRelay}) {
			t.Fatalf("published tags = %v", n.Tags)
		}
	}
	if code, got := getList(t, srv, pk); code != 200 || got["listed"] != true {
		t.Fatalf("after adding: %d %v", code, got)
	}
	// signing the same again changes nothing and is no error
	if code, got := postList(t, srv, signed); code != 200 || got["listed"] != true || got["took"] != nil {
		t.Fatalf("again: %d %v", code, got)
	}
	if s.Funnel.Added.Load() != 1 || s.Funnel.AddRefused.Load() != 0 {
		t.Fatalf("added %d refused %d", s.Funnel.Added.Load(), s.Funnel.AddRefused.Load())
	}
}

func TestAddingTheRelayNeverPublishesAListThatDropsSomething(t *testing.T) {
	a, b := newPubRelay(t), newPubRelay(t)
	srv, s := listSite(t, a, b)
	sk := nostr.Generate()
	pk := sk.Public()
	old := relayListOf(sk, 1000, nostr.Tag{"r", a.url}, nostr.Tag{"r", "wss://y.example/", "read"})
	a.store.SaveEvent(old)
	b.store.SaveEvent(old)
	untouched := func(what string) {
		t.Helper()
		for _, r := range []*pubRelay{a, b} {
			if n := r.newest(pk); n == nil || n.ID != old.ID {
				t.Fatalf("%s: the list on %s was replaced", what, r.url)
			}
		}
	}
	// one relay dropped
	dropped := relaylist.Add(old, thisRelay, nostr.Now())
	dropped.Tags = dropped.Tags[1:]
	dropped.Sign(sk)
	if code, got := postList(t, srv, dropped); code != 409 || !strings.Contains(got["error"].(string), "Nothing was published") {
		t.Fatalf("a list with a relay dropped: %d %v", code, got)
	}
	untouched("a relay dropped")
	// a list with only this relay, as a page that found none might make
	fresh := relayListOf(sk, nostr.Now(), nostr.Tag{"r", thisRelay})
	if code, _ := postList(t, srv, fresh); code != 409 {
		t.Fatalf("a list with this relay alone: %d", code)
	}
	untouched("a new list")
	// not a signed relay list at all
	forged := relaylist.Add(old, thisRelay, nostr.Now())
	forged.Sign(sk)
	forged.Tags = forged.Tags[1:]
	note := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "hello"}
	note.Sign(sk)
	for name, e := range map[string]nostr.Event{"changed after signing": forged, "a note": note} {
		if code, _ := postList(t, srv, e); code != 400 {
			t.Fatalf("%s: %d", name, code)
		}
	}
	untouched("unsigned")
	// the list changed after the page read it: what was signed builds on
	// the old one and would drop the relay added since
	changed := relayListOf(sk, 2000, nostr.Tag{"r", a.url}, nostr.Tag{"r", "wss://y.example/", "read"}, nostr.Tag{"r", b.url})
	a.store.SaveEvent(changed)
	stale := relaylist.Add(old, thisRelay, nostr.Now())
	stale.Sign(sk)
	if code, got := postList(t, srv, stale); code != 409 || !strings.Contains(got["error"].(string), "may have changed since") {
		t.Fatalf("a list built on an outdated one: %d %v", code, got)
	}
	if n := a.newest(pk); n.ID != changed.ID {
		t.Fatal("the changed list was replaced")
	}
	// a key without any list gets none made here
	lone := nostr.Generate()
	first := relayListOf(lone, nostr.Now(), nostr.Tag{"r", thisRelay})
	if code, got := postList(t, srv, first); code != 409 || !strings.Contains(got["error"].(string), "does not make a new one") {
		t.Fatalf("a first list: %d %v", code, got)
	}
	if a.newest(lone.Public()) != nil || b.newest(lone.Public()) != nil {
		t.Fatal("a first list was published")
	}
	if s.Funnel.Added.Load() != 0 || s.Funnel.AddRefused.Load() != 6 {
		t.Fatalf("added %d refused %d, want 0 and 6", s.Funnel.Added.Load(), s.Funnel.AddRefused.Load())
	}
}

func TestRelayListLookupsAreLimitedPerAddress(t *testing.T) {
	a, b := newPubRelay(t), newPubRelay(t)
	srv, s := listSite(t, a, b)
	s.Lists.PerIP = 3
	s.ClientIP = func(r *http.Request) string { return r.Header.Get("X-Test-Addr") }
	get := func(addr string) int {
		req, _ := http.NewRequest("GET", srv.URL+"/api/relay-list/"+nostr.Generate().Public().Hex(), nil)
		req.Header.Set("X-Test-Addr", addr)
		code, _ := do(t, req)
		return code
	}
	for i := range 3 {
		if code := get("1.1.1.1"); code != 200 {
			t.Fatalf("lookup %d: %d", i+1, code)
		}
	}
	if code := get("1.1.1.1"); code != 429 {
		t.Fatalf("the fourth lookup from one address: %d", code)
	}
	if code := get("2.2.2.2"); code != 200 {
		t.Fatalf("another address: %d", code)
	}
	if s.Funnel.Busy.Load() != 1 {
		t.Fatalf("busy = %d", s.Funnel.Busy.Load())
	}
}

// An answer is kept for a moment, so a page that asks twice asks the public
// relays once.
func TestRelayListAnswerIsKept(t *testing.T) {
	a, b := newPubRelay(t), newPubRelay(t)
	srv, s := listSite(t, a, b)
	s.Lists.Keep, s.Lists.PerMinute = time.Minute, 1
	pk := nostr.Generate().Public()
	for i := range 3 {
		if code, _ := getList(t, srv, pk); code != 200 {
			t.Fatalf("lookup %d of the same key: %d", i+1, code)
		}
	}
	if code, _ := getList(t, srv, nostr.Generate().Public()); code != 429 {
		t.Fatalf("another key past the limit: %d", code)
	}
}

func TestFunnelCountsViewsAndWhatVisitorsDid(t *testing.T) {
	srv, s := listSite(t)
	s.Site.Strangers = true
	s.ClientIP = func(r *http.Request) string { return r.Header.Get("X-Test-Addr") }
	hit := func(method, path, addr string) int {
		req, _ := http.NewRequest(method, srv.URL+path, nil)
		req.Header.Set("X-Test-Addr", addr)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, c := range []struct {
		method, path, addr string
		want               int
	}{
		{"GET", "/", "a", 200}, {"GET", "/", "b", 200}, {"GET", "/member", "a", 200}, {"GET", "/member?npub=npub1x", "c", 200},
		{"GET", "/terms", "a", 200},
		{"POST", "/api/did/copied-relay", "a", 204}, {"POST", "/api/did/copied-relay", "b", 204},
		{"POST", "/api/did/copied-note", "a", 204}, {"POST", "/api/did/note-shown", "a", 204},
		{"POST", "/api/did/signer-connected", "b", 204},
		{"POST", "/api/did/anything-else", "a", 404},
	} {
		if got := hit(c.method, c.path, c.addr); got != c.want {
			t.Fatalf("%s %s: %d, want %d", c.method, c.path, got, c.want)
		}
	}
	f := &s.Funnel
	if f.Home.Load() != 2 || f.Pay.Load() != 2 || f.PayInvited.Load() != 1 || f.Terms.Load() != 1 || f.Addresses() != 3 {
		t.Fatalf("views home %d pay %d invited %d terms %d addresses %d", f.Home.Load(), f.Pay.Load(), f.PayInvited.Load(), f.Terms.Load(), f.Addresses())
	}
	if f.CopiedRelay.Load() != 2 || f.CopiedNote.Load() != 1 || f.NoteShown.Load() != 1 || f.SignerConnected.Load() != 1 {
		t.Fatalf("copied relay %d note %d shown %d signer %d", f.CopiedRelay.Load(), f.CopiedNote.Load(), f.NoteShown.Load(), f.SignerConnected.Load())
	}
	want := "views home=2 pay=2 (with an npub in the link 1) terms=1 tiers=0 addresses=3; relay list looked up=0: named=0 not-named=0 none=0 unsure=0, busy=0; address copied=2, added here=0 (refused 0); sponsor note shown=1 copied=1; remote signer connected=1"
	if got := f.Line(); got != want {
		t.Fatalf("line:\n%s\nwant:\n%s", got, want)
	}
}

func TestPayPageOffersTheListCheckOnlyWhenItCanLookUp(t *testing.T) {
	page := func(srv *httptest.Server) string {
		resp, err := http.Get(srv.URL + "/member")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var b bytes.Buffer
		b.ReadFrom(resp.Body)
		return b.String()
	}
	with, _ := listSite(t)
	without, _, _ := newServer(t)
	for _, want := range []string{`id="add"`, `id="copyRelay"`, `id="listBtn"`, `id="hereBtn"`, `id="tell"`} {
		if !strings.Contains(page(with), want) {
			t.Errorf("the member page lacks %s", want)
		}
	}
	p := page(without)
	if !strings.Contains(p, `id="copyRelay"`) || strings.Contains(p, `id="listBtn"`) || strings.Contains(p, `id="hereBtn"`) {
		t.Error("without a lookup the page must show the address and no list check")
	}
}

// The page's lookup is kept for a moment; publishing never goes by a kept
// answer. A list that changed in that moment must not be replaced by one
// built on what the page read before.
func TestAddingLooksTheListUpAgainWhateverIsKept(t *testing.T) {
	a, b := newPubRelay(t), newPubRelay(t)
	srv, s := listSite(t, a, b)
	s.Lists.Keep = time.Hour
	sk := nostr.Generate()
	pk := sk.Public()
	old := relayListOf(sk, 1000, nostr.Tag{"r", a.url})
	a.store.SaveEvent(old)
	b.store.SaveEvent(old)
	if code, got := getList(t, srv, pk); code != 200 || got["created_at"] != float64(1000) {
		t.Fatalf("%d %v", code, got)
	}
	// the owner's client adds a relay meanwhile
	changed := relayListOf(sk, 2000, nostr.Tag{"r", a.url}, nostr.Tag{"r", "wss://z.example/", "read"})
	a.store.SaveEvent(changed)
	b.store.SaveEvent(changed)
	if code, got := getList(t, srv, pk); code != 200 || got["created_at"] != float64(1000) {
		t.Fatalf("the kept answer was not used, so this test shows nothing: %d %v", code, got)
	}
	stale := relaylist.Add(old, thisRelay, nostr.Now())
	stale.Sign(sk)
	if code, got := postList(t, srv, stale); code != 409 {
		t.Fatalf("a list built on the kept, outdated one: %d %v", code, got)
	}
	for _, r := range []*pubRelay{a, b} {
		if n := r.newest(pk); n.ID != changed.ID {
			t.Fatalf("the changed list on %s was replaced", r.url)
		}
	}
	// and what the page reads next is the changed list, with which adding works
	code, got := getList(t, srv, pk)
	if code != 200 || got["created_at"] != float64(2000) {
		t.Fatalf("after the refusal the page still gets the outdated list: %d %v", code, got)
	}
	good := relaylist.Add(changed, thisRelay, nostr.Now())
	good.Sign(sk)
	if code, got := postList(t, srv, good); code != 200 {
		t.Fatalf("adding to the current list: %d %v", code, got)
	}
	if n := a.newest(pk); len(n.Tags) != 3 || n.Tags[1][1] != "wss://z.example/" {
		t.Fatalf("published tags = %v", n.Tags)
	}
}

// The reviewer's case: the lookup relays hold an old list, and the relay
// the key writes to, which holds a newer one, does not answer. Adding to
// the old list would drop what the newer one has, so nothing is offered
// and nothing is published.
func TestAddingIsRefusedWhileARelayTheListWritesToIsSilent(t *testing.T) {
	a, b := newPubRelay(t), newPubRelay(t)
	srv, s := listSite(t, a, b)
	sk := nostr.Generate()
	pk := sk.Public()
	old := relayListOf(sk, 1000, nostr.Tag{"r", a.url}, nostr.Tag{"r", "ws://127.0.0.1:1"})
	a.store.SaveEvent(old)
	b.store.SaveEvent(old)
	code, got := getList(t, srv, pk)
	if code != 200 || got["found"] != true || got["looked"] != true || got["sure"] != false || got["event"] != nil {
		t.Fatalf("lookup: %d %v", code, got)
	}
	signed := relaylist.Add(old, thisRelay, nostr.Now())
	signed.Sign(sk)
	if code, got := postList(t, srv, signed); code != 409 || !strings.Contains(got["error"].(string), "Not every relay your list writes to answered") {
		t.Fatalf("publishing: %d %v", code, got)
	}
	for _, r := range []*pubRelay{a, b} {
		if n := r.newest(pk); n.ID != old.ID {
			t.Fatalf("the list on %s was replaced", r.url)
		}
	}
	if s.Funnel.Added.Load() != 0 || s.Funnel.AddRefused.Load() != 1 {
		t.Fatalf("added %d refused %d", s.Funnel.Added.Load(), s.Funnel.AddRefused.Load())
	}
}

// A lookup the visitor walked away from is not kept: it would tell the
// next one, for half a minute, that the list could not be looked up.
func TestRelayListLookupThatWasCalledOffIsNotKept(t *testing.T) {
	a, b := newPubRelay(t), newPubRelay(t)
	_, s := listSite(t, a, b)
	s.Lists.Keep = time.Minute
	sk := nostr.Generate()
	list := relayListOf(sk, 1000, nostr.Tag{"r", "wss://one.example/"})
	a.store.SaveEvent(list)
	b.store.SaveEvent(list)
	gone, stop := context.WithCancel(context.Background())
	stop()
	if f, err := s.Lists.find(gone, sk.Public(), "1.2.3.4", false); err != nil || f.Looked {
		t.Fatalf("called off: looked %v, %v", f.Looked, err)
	}
	f, err := s.Lists.find(context.Background(), sk.Public(), "1.2.3.4", false)
	if err != nil || !f.Looked || f.List == nil {
		t.Fatalf("the next lookup: looked %v, list %v, %v: it was answered from what the one called off left", f.Looked, f.List != nil, err)
	}
}
