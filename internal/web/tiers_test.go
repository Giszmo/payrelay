package web

import (
	"context"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
)

// memStore answers the filters the tiers page asks: kinds, ids, authors,
// until and limit, newest first.
type memStore struct {
	events  []nostr.Event
	queries int
}

func (m *memStore) add(sk nostr.SecretKey, kind nostr.Kind, at time.Time, content string) nostr.Event {
	e := nostr.Event{Kind: kind, CreatedAt: nostr.Timestamp(at.Unix()), Content: content}
	e.Sign(sk)
	m.events = append(m.events, e)
	return e
}

func (m *memStore) query(_ context.Context, f nostr.Filter) iter.Seq[nostr.Event] {
	m.queries++
	all := slices.Clone(m.events)
	slices.SortStableFunc(all, func(a, b nostr.Event) int { return int(b.CreatedAt - a.CreatedAt) })
	return func(yield func(nostr.Event) bool) {
		n := 0
		for _, e := range all {
			if f.IDs != nil && !slices.Contains(f.IDs, e.ID) {
				continue
			}
			if f.IDs == nil {
				if len(f.Kinds) > 0 && !slices.Contains(f.Kinds, e.Kind) {
					continue
				}
				if len(f.Authors) > 0 && !slices.Contains(f.Authors, e.PubKey) {
					continue
				}
				if (f.Until != 0 && e.CreatedAt > f.Until) || e.CreatedAt < f.Since {
					continue
				}
			}
			if n++; !yield(e) || (f.Limit > 0 && n >= f.Limit) {
				return
			}
		}
	}
}

// tiersSite is a site with a tiers page over store, where t1 pays, t2 is
// sponsored and everyone else is a stranger.
func tiersSite(t *testing.T, store *memStore, t1, t2 nostr.SecretKey) (*httptest.Server, *Server) {
	srv, _, _, s := newSite(t)
	s.Site.RelayURL, s.Site.Views, s.Site.LaneChars, s.Site.LaneKeep = "wss://relay.example", true, 280, 24*time.Hour
	s.Site.Strangers = true
	tier := func(pk nostr.PubKey) gate.Tier {
		switch pk {
		case t1.Public():
			return gate.T1
		case t2.Public():
			return gate.T2
		}
		return gate.T3
	}
	keys := func(t gate.Tier) ([]nostr.PubKey, bool) {
		return map[gate.Tier][]nostr.PubKey{gate.T1: {t1.Public()}, gate.T2: {t2.Public()}}[t], true
	}
	count := func(f nostr.Filter) int {
		n := 0
		for range store.query(context.Background(), f) {
			n++
		}
		return n
	}
	s.Tiers = &Tiers{Query: store.query, Tier: tier, Keys: keys, Count: count, Started: time.Now().Add(-3 * time.Hour)}
	mux := http.NewServeMux()
	s.Register(mux)
	srv2 := httptest.NewServer(mux)
	t.Cleanup(srv2.Close)
	_ = srv
	return srv2, s
}

func getPage(t *testing.T, url string) (int, string) {
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// column cuts one tier's section out of the page.
func column(t *testing.T, page, id string) string {
	m := regexp.MustCompile(`(?s)<section class="tier" id="` + id + `".*?</section>`).FindString(page)
	if m == "" {
		t.Fatalf("no column %s in the page", id)
	}
	return m
}

func TestTiersPage(t *testing.T) {
	now := time.Now()
	t1, t2, t3 := nostr.Generate(), nostr.Generate(), nostr.Generate()
	store := &memStore{}
	store.add(t1, 1, now.Add(-2*time.Hour), "from the payer")
	store.add(t1, 1, now.Add(-30*time.Hour), "the payer, the day before")
	store.add(t1, 0, now.Add(-90*time.Hour), `{"name":"Paying Pat"}`)
	store.add(t1, 7, now.Add(-time.Hour), "a reaction, not a note")
	store.add(t2, 1, now.Add(-3*time.Hour), "from a sponsored key <script>alert(1)</script>")
	store.add(t2, 1, now.Add(time.Hour), "dated an hour ahead to sit on top")
	store.add(t3, 1, now.Add(-4*time.Hour), "uploaded by a member")
	old := store.add(t3, 1, now.Add(-40*24*time.Hour), "a reply signed weeks ago")
	long := store.add(t2, 1, now.Add(-5*time.Hour), strings.Repeat("long ", 400))

	srv, s := tiersSite(t, store, t1, t2)
	lane := &gate.Lane{Cfg: gate.DefaultLaneConfig()}
	member := func(pk nostr.PubKey) gate.Tier { return s.Tiers.Tier(pk) }
	reply := nostr.Event{Kind: 1, CreatedAt: nostr.Timestamp(now.Add(-40 * 24 * time.Hour).Unix()), Content: "a reply signed weeks ago", Tags: nostr.Tags{{"p", t1.Public().Hex()}}}
	reply.ID, reply.PubKey = old.ID, old.PubKey // the lane goes by id and author: this is the stored note
	if ok, msg := lane.Take(reply, "192.0.2.1", member, now.Add(-10*time.Minute)); !ok {
		t.Fatal(msg)
	}
	lane.Saved(old.ID)
	spam := nostr.Event{Kind: 1, Content: "buy at https://spam.example", Tags: nostr.Tags{{"p", t1.Public().Hex()}}}
	spam.Sign(nostr.Generate())
	lane.Take(spam, "192.0.2.2", member, now)
	lane.Take(nostr.Event{Kind: 7, ID: nostr.ID{1}}, "192.0.2.2", member, now)
	s.Tiers.Lane = lane

	code, page := getPage(t, srv.URL+"/tiers")
	if code != http.StatusOK {
		t.Fatalf("GET /tiers: %d", code)
	}
	c1, c2, c3 := column(t, page, "t1"), column(t, page, "t2"), column(t, page, "t3")
	for _, c := range []struct {
		name, col string
		has, not  []string
	}{
		{"t1", c1, []string{"from the payer", "the payer, the day before", "Paying Pat", "1 note by 1 author in the last 24 hours", "wss://relay.example/tier1"},
			[]string{"a reaction", "sponsored", "uploaded by a member"}},
		{"t2", c2, []string{"from a sponsored key &lt;script&gt;", "2 notes by 1 author", "wss://relay.example/tier2", "long long"},
			[]string{"<script>alert", "dated an hour ahead", "from the payer", strings.Repeat("long ", 200)}},
		{"t3", c3, []string{"uploaded by a member", "a reply signed weeks ago", "reply to a member, arrived 10 minutes ago", "2 notes by 1 author"},
			[]string{"from the payer", "spam.example", "Read only these"}},
	} {
		for _, h := range c.has {
			if !strings.Contains(c.col, h) {
				t.Errorf("column %s lacks %q", c.name, h)
			}
		}
		for _, n := range c.not {
			if strings.Contains(c.col, n) {
				t.Errorf("column %s shows %q", c.name, n)
			}
		}
	}
	// the reply arrived last, so it is on top of its column whatever its date
	if strings.Index(c3, "a reply signed weeks ago") > strings.Index(c3, "uploaded by a member") {
		t.Errorf("the lane's reply is not on top of the third column")
	}
	// a long note is cut
	if !strings.Contains(c2, "long…") || len(long.Content) < 1000 {
		t.Errorf("the long note is not cut")
	}
	for _, h := range []string{"1 contained a link", "1 were not a text note or a comment on one (1 kind 7)", "Since the relay last started 3 hours ago, it took 1 event and refused 2: ", "deleted after 24 hours unless their author becomes a member or sponsored.", `<meta name="robots" content="noindex">`} {
		if !strings.Contains(page, h) {
			t.Errorf("the page lacks %q", h)
		}
	}

	// the store is read once a minute, however often the page is asked for
	before := store.queries
	for range 3 {
		getPage(t, srv.URL+"/tiers")
	}
	if store.queries != before {
		t.Errorf("%d more store queries for 3 more page views", store.queries-before)
	}

	// where non-members may not read, the page is not served
	s.Site.Strangers = false
	if code, body := getPage(t, srv.URL+"/tiers"); code != http.StatusNotFound || strings.Contains(body, "from the payer") {
		t.Errorf("GET /tiers with strangers off: %d", code)
	}
	s.Site.Strangers = true

	// a browser at a per-tier relay address is sent to the page
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(srv.URL + "/tier2")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/tiers#t2" {
		t.Errorf("GET /tier2: %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// One author's burst neither fills its column nor hides the others: three
// of its notes are shown, with how many more there are, and the counts
// cover all of them. A burst by a member does hide what members uploaded
// for non-members, and the page says so.
func TestTiersPageWithABusyAuthor(t *testing.T) {
	now := time.Now()
	t1, t2, t3 := nostr.Generate(), nostr.Generate(), nostr.Generate()
	store := &memStore{}
	for i := range tierScan + 100 {
		store.add(t2, 1, now.Add(-time.Duration(i)*time.Second), fmt.Sprint("burst number ", i, "."))
	}
	store.add(t1, 1, now.Add(-20*time.Hour), "the one note of the payer")
	store.add(t3, 1, now.Add(-21*time.Hour), "uploaded for a stranger, behind the burst")
	srv, _ := tiersSite(t, store, t1, t2)
	_, page := getPage(t, srv.URL+"/tiers")
	c2 := column(t, page, "t2")
	if n := strings.Count(c2, `<article class="note">`); n != tierPerAuthor {
		t.Errorf("%d notes of the busy author shown, want %d", n, tierPerAuthor)
	}
	if !strings.Contains(c2, "burst number 0.") || strings.Contains(c2, fmt.Sprint("burst number ", tierPerAuthor, ".")) {
		t.Errorf("not its newest notes")
	}
	want := fmt.Sprintf("%s notes by 1 author in the last 24 hours", num(tierScan+100, 0))
	if !strings.Contains(c2, want) || !strings.Contains(c2, fmt.Sprintf("and %s more by this author", num(tierScan+100-tierPerAuthor, 0))) {
		t.Errorf("counts: want %q, got %s", want, regexp.MustCompile(`<p class="sum">.*?</p>`).FindString(c2))
	}
	if c1 := column(t, page, "t1"); !strings.Contains(c1, "the one note of the payer") || !strings.Contains(c1, "1 note by 1 author") {
		t.Errorf("the other member column lost its note behind the burst: %s", c1)
	}
	if c3 := column(t, page, "t3"); !strings.Contains(c3, "No notes.") || !strings.Contains(page, fmt.Sprintf("among the newest %s notes only", num(tierScan, 0))) {
		t.Errorf("the page does not say that the third column was searched in part only")
	}
}

func TestInvoiceWithoutCapacity(t *testing.T) {
	srv, _, b := newServer(t)
	var told []string
	b.Full = func(sats int64, why string) { told = append(told, why) }
	post := func(path, body string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
		return do(t, req)
	}
	pk := nostr.Generate().Public().Hex()
	if code, _ := post("/api/fake/capacity?why=no+inbound+liquidity", ""); code != http.StatusOK {
		t.Fatalf("fake capacity switch: %d", code)
	}
	code, m := post("/api/invoice", `{"pubkey":"`+pk+`","sats":1000}`)
	if code != http.StatusServiceUnavailable || m["code"] != "capacity" || m["error"] != FullText {
		t.Fatalf("invoice without capacity: %d %v", code, m)
	}
	if len(told) != 1 || told[0] != "no inbound liquidity" {
		t.Fatalf("the operator heard %q", told)
	}
	post("/api/fake/capacity", "")
	if code, m := post("/api/invoice", `{"pubkey":"`+pk+`","sats":1000}`); code != http.StatusOK || m["bolt11"] == nil {
		t.Fatalf("invoice with capacity back: %d %v", code, m)
	}
	// the member page carries the notice it shows then
	_, page := getPage(t, srv.URL+"/member")
	if !strings.Contains(page, `id="full"`) || !strings.Contains(page, "Slow down there") || !strings.Contains(page, "j.code === 'capacity'") {
		t.Errorf("the member page lacks the capacity notice")
	}
}
