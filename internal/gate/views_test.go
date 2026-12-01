package gate

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/fasthttp/websocket"
)

// dialView connects to a per-tier address, which sends no AUTH challenge.
func (e *env) dialView(path string) *client {
	e.t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(e.url+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	return &client{t: e.t, c: c, url: e.url + path}
}

// notes sends a REQ and returns the content of the events before EOSE.
func (cl *client) notes(id string, filter map[string]any) []string {
	cl.t.Helper()
	cl.send("REQ", id, filter)
	var out []string
	for {
		m := cl.read()
		switch m[0] {
		case "EVENT":
			out = append(out, m[2].(map[string]any)["content"].(string))
		case "EOSE":
			return out
		case "CLOSED":
			cl.t.Fatalf("REQ %v closed: %v", filter, m[2])
		}
	}
}

// viewEnv is a relay holding notes of all three tiers, interleaved in time:
// "t1 0", "t2 0", "t3 0", "t1 1", ... with n of each, the last ones newest.
func viewEnv(t *testing.T, n int) (e *env, t2, t3 nostr.SecretKey) {
	e = newEnv(t, testConfig(), 0)
	t2, t3 = nostr.Generate(), nostr.Generate()
	e.gate.members.(StaticMembers)[nostr.GetPublicKey(t2)] = T2
	for i := range n {
		for j, w := range []struct {
			name string
			sk   nostr.SecretKey
		}{{"t1", e.member}, {"t2", t2}, {"t3", t3}} {
			ev := nostr.Event{Kind: 1, CreatedAt: nostr.Timestamp(1700000000 + 3*i + j), Content: fmt.Sprint(w.name, " ", i)}
			ev.Sign(w.sk)
			if err := e.db.SaveEvent(ev); err != nil {
				t.Fatal(err)
			}
		}
	}
	return e, t2, t3
}

func TestViewShowsOneTier(t *testing.T) {
	e, t2, t3 := viewEnv(t, 5)
	// as in production: khatru answers the relay protocol at this URL's
	// path only, so a view must reach it as the relay's own path
	e.rl.ServiceURL = e.srv.URL
	all := map[string]any{"kinds": []int{1}}
	for path, tier := range map[string]string{"/tier1": "t1", "/tier2": "t2", "/tier2/": "t2"} {
		got := e.dialView(path).notes("a", all)
		if len(got) != 5 || slices.ContainsFunc(got, func(c string) bool { return !strings.HasPrefix(c, tier+" ") }) {
			t.Errorf("%s: %q, want the 5 notes of %s", path, got, tier)
		}
	}
	// the relay's own address is not a view
	if n, _ := e.dial().req("a", all); n != 15 {
		t.Errorf("the relay itself: %d notes, want 15", n)
	}

	// a limit is met with notes of the tier, the newest first, although the
	// store holds others in between
	if got := e.dialView("/tier2").notes("l", map[string]any{"kinds": []int{1}, "limit": 3}); !slices.Equal(got, []string{"t2 4", "t2 3", "t2 2"}) {
		t.Errorf("limit 3 at /tier2: %q", got)
	}
	// so is the limit of a filter that names no kind
	if got := e.dialView("/tier1").notes("l", map[string]any{"limit": 2}); !slices.Equal(got, []string{"t1 4", "t1 3"}) {
		t.Errorf("limit 2 at /tier1: %q", got)
	}

	// authors: those of the tier are served, the others are left out
	pk1, pk2, pk3 := nostr.GetPublicKey(e.member).Hex(), nostr.GetPublicKey(t2).Hex(), nostr.GetPublicKey(t3).Hex()
	if got := e.dialView("/tier2").notes("b", map[string]any{"authors": []string{pk1, pk2, pk3}, "limit": 2}); !slices.Equal(got, []string{"t2 4", "t2 3"}) {
		t.Errorf("authors of all tiers at /tier2: %q", got)
	}
	if got := e.dialView("/tier2").notes("c", map[string]any{"authors": []string{pk1, pk3}}); len(got) != 0 {
		t.Errorf("authors of other tiers at /tier2: %q", got)
	}

	// by id, too
	var ids []string
	for ev := range e.db.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{1}}, 500) {
		ids = append(ids, ev.ID.Hex())
	}
	if got := e.dialView("/tier2").notes("i", map[string]any{"ids": ids}); len(got) != 5 || slices.ContainsFunc(got, func(c string) bool { return !strings.HasPrefix(c, "t2 ") }) {
		t.Errorf("by id at /tier2: %q", got)
	}

	// the tier is the author's tier now: a key that lost its sponsor leaves
	// /tier2 at once, and one that found a sponsor shows there
	delete(e.gate.members.(StaticMembers), nostr.GetPublicKey(t2))
	if got := e.dialView("/tier2").notes("d", all); len(got) != 0 {
		t.Errorf("/tier2 after its only key became a stranger: %q", got)
	}
	e.gate.members.(StaticMembers)[nostr.GetPublicKey(t3)] = T2
	e.gate.tierKeys.Store(nil) // the list of a tier's keys is a few seconds old otherwise
	if got := e.dialView("/tier2").notes("d", all); len(got) != 5 || !strings.HasPrefix(got[0], "t3 ") {
		t.Errorf("/tier2 after a stranger found a sponsor: %q", got)
	}
	// there is no address for strangers: /tier3 is not the relay
	if c, _, err := websocket.DefaultDialer.Dial(e.url+"/tier3", nil); err == nil {
		c.Close()
		t.Errorf("/tier3 answered a websocket")
	}
}

// A filter by tag is not turned into one by author: the store would check
// every tagged event against the tier's keys. It is sifted instead, which
// needs the kinds named, so that no gift wrap is read on the way.
func TestViewSiftsTagFilters(t *testing.T) {
	e, t2, t3 := viewEnv(t, 0)
	topic := nostr.Tag{"t", "mammoth"}
	for i, sk := range []nostr.SecretKey{e.member, t2, t3, t2, e.member, t2} {
		ev := nostr.Event{Kind: 1, CreatedAt: nostr.Timestamp(1700000000 + i), Content: fmt.Sprint("tagged ", i), Tags: nostr.Tags{topic}}
		ev.Sign(sk)
		if err := e.db.SaveEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.db.SaveEvent(wrap(nostr.GetPublicKey(t2), 1700000100)); err != nil {
		t.Fatal(err)
	}
	cl := e.dialView("/tier2")
	if got := cl.notes("a", map[string]any{"kinds": []int{1}, "#t": []string{"mammoth"}, "limit": 2}); !slices.Equal(got, []string{"tagged 5", "tagged 3"}) {
		t.Errorf("by tag at /tier2: %q", got)
	}
	if n, msg := cl.req("b", map[string]any{"#t": []string{"mammoth"}}); n != 0 || msg != viewKindsMsg {
		t.Errorf("by tag without kinds at /tier2: %d events, %q", n, msg)
	}
	// without tags the store is asked for the tier's authors, whatever the
	// kind: a gift wrap is signed by a throwaway key and never among them
	cl.send("REQ", "c", map[string]any{"limit": 50})
	n := 0
	for {
		m := cl.read()
		if m[0] == "EOSE" {
			break
		}
		if m[0] != "EVENT" || m[2].(map[string]any)["kind"].(float64) != 1 {
			t.Fatalf("at /tier2 without kinds: %v", m)
		}
		n++
	}
	if n != 3 {
		t.Errorf("at /tier2 without kinds: %d events, want the 3 notes", n)
	}
}

func TestViewIsReadOnly(t *testing.T) {
	e, t2, _ := viewEnv(t, 1)
	cl := e.dialView("/tier1")
	// no AUTH challenge: the first thing a view says answers the client
	if ok, msg := cl.publish(e.member, "to a view"); ok || msg != viewWriteMsg {
		t.Errorf("a member's EVENT at a view: ok=%v %q", ok, msg)
	}
	if ok, msg := cl.publish(t2, "to a view"); ok || msg != viewWriteMsg {
		t.Errorf("a sponsored key's EVENT at a view: ok=%v %q", ok, msg)
	}
	if n, _ := e.dial().req("a", map[string]any{"kinds": []int{1}}); n != 3 {
		t.Errorf("%d notes stored after writes to a view, want the 3 seeded", n)
	}
	if _, notice := cl.count("c", map[string]any{"kinds": []int{1}}); notice != viewCountMsg {
		t.Errorf("COUNT at a view: %q", notice)
	}
}

func TestViewLiveEvents(t *testing.T) {
	e, t2, _ := viewEnv(t, 1)
	view := e.dialView("/tier2")
	view.send("REQ", "live", map[string]any{"kinds": []int{1}, "since": nostr.Now() - 5})
	if m := view.read(); m[0] != "EOSE" {
		t.Fatalf("got %v, want EOSE", m)
	}
	w1 := e.dial()
	w1.auth(e.member)
	w2 := e.dial()
	w2.auth(t2)
	if ok, msg := w1.publish(e.member, "live t1"); !ok {
		t.Fatal(msg)
	}
	if ok, msg := w2.publish(t2, "live t2"); !ok {
		t.Fatal(msg)
	}
	m := view.read()
	if m[0] != "EVENT" || m[2].(map[string]any)["content"] != "live t2" {
		t.Fatalf("live at /tier2: %v, want the T2 note", m)
	}
	if m, err := view.tryRead(200 * time.Millisecond); err == nil {
		t.Fatalf("/tier2 was also sent %v", m)
	}
}

func TestViewInfo(t *testing.T) {
	e, _, _ := viewEnv(t, 0)
	e.rl.Info.Name = "Mammut"
	get := func(path string, accept string) (int, map[string]any) {
		req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var doc map[string]any
		json.NewDecoder(resp.Body).Decode(&doc)
		return resp.StatusCode, doc
	}
	_, doc := get("/tier2", "application/nostr+json")
	if doc["name"] != "Mammut T2" || !strings.Contains(fmt.Sprint(doc["description"]), "read-only view of Mammut") {
		t.Errorf("NIP-11 at /tier2: %v", doc)
	}
	if _, doc := get("/", "application/nostr+json"); doc["name"] != "Mammut" {
		t.Errorf("NIP-11 of the relay itself: %v", doc)
	}
	// a browser asking for /tier2 is not the relay protocol
	if code, _ := get("/tier2", ""); code != http.StatusNotFound {
		t.Errorf("GET /tier2 without the nostr Accept header: %d, want 404 from the pages", code)
	}
}

func TestViewsCanBeTurnedOff(t *testing.T) {
	cfg := testConfig()
	cfg.Views = false
	e := newEnv(t, cfg, 3)
	// without views the path is the relay itself, as khatru serves it
	cl := e.dial()
	if n, _ := cl.req("a", map[string]any{"kinds": []int{1}}); n != 3 {
		t.Fatalf("%d notes", n)
	}
	c, _, err := websocket.DefaultDialer.Dial(e.url+"/tier2", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	v := &client{t: t, c: c, url: e.url + "/tier2"}
	if m := v.read(); m[0] != "AUTH" {
		t.Fatalf("with views off /tier2 said %v first, want the relay's AUTH challenge", m)
	}
	if n, _ := v.req("a", map[string]any{"kinds": []int{1}}); n != 3 {
		t.Fatalf("with views off /tier2 served %d notes, want all 3", n)
	}
}

// One busy author of another tier must not crowd a tier out of its own
// address: the newest 2,500 notes are a paying member's, more than a
// stranger's query may sift through, and /tier2 still serves the sponsored
// key's notes.
func TestViewIsNotCrowdedOutByAnotherTier(t *testing.T) {
	e, t2, _ := viewEnv(t, 3)
	for i := range 2500 {
		ev := nostr.Event{Kind: 1, CreatedAt: nostr.Timestamp(1700001000 + i), Content: fmt.Sprint("flood ", i)}
		ev.Sign(e.member)
		if err := e.db.SaveEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.dialView("/tier2").notes("a", map[string]any{"kinds": []int{1}, "limit": 2}); !slices.Equal(got, []string{"t2 2", "t2 1"}) {
		t.Errorf("/tier2 behind a flood, by kind: %q", got)
	}
	if got := e.dialView("/tier2").notes("b", map[string]any{"limit": 5}); !slices.Equal(got, []string{"t2 2", "t2 1", "t2 0"}) {
		t.Errorf("/tier2 behind a flood, any kind: %q", got)
	}
	// a tier nobody is in serves nothing
	delete(e.gate.members.(StaticMembers), nostr.GetPublicKey(t2))
	e.gate.tierKeys.Store(nil)
	if got := e.dialView("/tier2").notes("c", map[string]any{"kinds": []int{1}}); len(got) != 0 {
		t.Errorf("/tier2 with nobody in the tier: %q", got)
	}
}
