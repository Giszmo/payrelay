package gate

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
)

// publicEnv is a relay whose member offers its kind-1 notes for public
// reading. A query costs 1 units, a connection 1, and every 1000 bytes sent
// 1, so the 10,000 units a day pay for a lot.
func publicEnv(t *testing.T, cfg Config, seed int, edit func(*PublicConfig)) (*env, *Public, *testMeter) {
	t.Helper()
	pc := DefaultPublicConfig()
	pc.IPShare = 1
	if edit != nil {
		edit(&pc)
	}
	pub := &Public{Cfg: pc, Path: filepath.Join(t.TempDir(), "public.json"),
		Price: func(served, queries int64, _ time.Duration, conns int64) float64 {
			return float64(served)/1000 + float64(queries) + float64(conns)
		}}
	m := &testMeter{}
	cfg.TrustedProxies = []string{"127.0.0.1"}
	e := newEnvWith(t, cfg, seed, func(_ *khatru.Relay, g *Gate) { g.Public, g.Meter = pub, m })
	if err := pub.Set(e.pk(), []nostr.Kind{1}, 10_000); err != nil {
		t.Fatal(err)
	}
	return e, pub, m
}

func (e *env) pk() nostr.PubKey { return nostr.GetPublicKey(e.member) }

// dialFrom connects as if from ip, through the trusted proxy.
func (e *env) dialFrom(ip string) *client {
	e.t.Helper()
	c, _, err := e.dialHeader(http.Header{"X-Forwarded-For": {ip}})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	cl := &client{t: e.t, c: c, url: e.url}
	msg := cl.read()
	if msg[0] != "AUTH" {
		e.t.Fatalf("first message %v", msg)
	}
	cl.challenge = msg[1].(string)
	return cl
}

func (e *env) paid() map[string]any {
	return map[string]any{"authors": []string{e.pk().Hex()}, "kinds": []int{1}}
}

// no room for strangers at all: what a publisher pays for is read all the
// same, with a member's limit, and the publisher is charged for it
func TestPublicReadIsServedWithoutAStrangerSlotAndCharged(t *testing.T) {
	cfg := testConfig()
	cfg.StrangerConns, cfg.StrangerMax = 0, 0
	e, pub, m := publicEnv(t, cfg, 150, nil)
	cl := e.dial()
	if n, reason := cl.req("a", e.paid()); n != 150 || reason != "" {
		t.Fatalf("paid read: %d events, %q; want all 150, past a stranger's 100", n, reason)
	}
	if got := m.who.Load(); got == nil || *got != e.pk() {
		t.Fatalf("charged %v, want the publisher", got)
	}
	if m.conns.Load() != 1 || m.queries.Load() != 1 || m.served.Load() < 150*330 {
		t.Fatalf("metered conns=%d queries=%d served=%d", m.conns.Load(), m.queries.Load(), m.served.Load())
	}
	f := pub.Get(e.pk())
	if want := float64(m.served.Load())/1000 + 2; f.Spent < want-0.001 || f.Spent > want+0.001 || f.Total != f.Spent {
		t.Fatalf("budget: spent %v total %v, want %v (bytes, one query, one connection)", f.Spent, f.Total, want)
	}
	if e.gate.StrangerConns() != 0 || e.gate.PublicConns() != 1 {
		t.Fatalf("strangers %d, public %d", e.gate.StrangerConns(), e.gate.PublicConns())
	}
	// what nobody pays for needs a stranger slot, and there is none
	for name, filter := range map[string]map[string]any{
		"no author":       {"kinds": []int{1}},
		"another kind":    {"authors": []string{e.pk().Hex()}, "kinds": []int{1, 7}},
		"no kind":         {"authors": []string{e.pk().Hex()}},
		"another author":  {"authors": []string{e.pk().Hex(), strings.Repeat("ab", 32)}, "kinds": []int{1}},
		"a search":        {"authors": []string{e.pk().Hex()}, "kinds": []int{1}, "search": "note"},
		"only a stranger": {"authors": []string{strings.Repeat("ab", 32)}, "kinds": []int{1}},
	} {
		if n, reason := cl.req("x", filter); n != 0 || !strings.HasPrefix(reason, "auth-required:") && !strings.HasPrefix(reason, "restricted:") {
			t.Errorf("%s: %d events, %q", name, n, reason)
		}
	}
	// the connection is not closed for not authenticating, and reads on
	time.Sleep(cfg.AuthWait + 1200*time.Millisecond)
	if n, _ := cl.req("b", e.paid()); n != 150 {
		t.Fatalf("second paid read: %d", n)
	}
	// a member that signs in gives the place back
	cl.auth(e.member)
	if e.gate.PublicConns() != 0 {
		t.Fatalf("public connections after AUTH: %d", e.gate.PublicConns())
	}
}

// the budget ends in the middle of a query: the rest is a visitor's query,
// and so is what the same reader asks next
func TestPublicBudgetRunsOutIntoVisitorService(t *testing.T) {
	e, pub, m := publicEnv(t, testConfig(), 150, nil)
	// about 0.34 units an event: 2 for the connection and the query, 20 events
	if err := pub.Set(e.pk(), []nostr.Kind{1}, 9); err != nil {
		t.Fatal(err)
	}
	cl := e.dial()
	if n, _ := cl.req("a", e.paid()); n != 100 {
		t.Fatalf("query over the budget: %d events, want a visitor's 100", n)
	}
	served := m.served.Load()
	if n := served / 339; n < 15 || n > 25 {
		t.Fatalf("paid for about %d events (%d bytes), want about 20", n, served)
	}
	// nothing but the store's time is charged after the fact, and that costs nothing here
	if f := pub.Get(e.pk()); f.Spent > 9 || f.Spent < 8 {
		t.Fatalf("spent %v of 9", f.Spent)
	}
	if pub.Stats.NoBudget.Load() == 0 {
		t.Fatal("the budget running out was not counted")
	}
	// from here on it is a visitor: its limit, a stranger slot, nothing charged
	if n, _ := cl.req("b", e.paid()); n != 100 {
		t.Fatalf("after the budget: %d", n)
	}
	if e.gate.StrangerConns() != 1 || e.gate.PublicConns() != 0 || m.served.Load() != served {
		t.Fatalf("strangers %d, public %d, served %d -> %d", e.gate.StrangerConns(), e.gate.PublicConns(), served, m.served.Load())
	}
	// tomorrow there is a budget again
	pub.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	if f := pub.Get(e.pk()); f.Spent != 0 || f.Total < 8 {
		t.Fatalf("next day: spent %v total %v", f.Spent, f.Total)
	}
	fresh := e.dialFrom("203.0.113.9")
	fresh.req("c", e.paid())
	if m.served.Load() == served {
		t.Fatal("nothing charged on the next day")
	}
}

// one address may use its share of the budget and no more; the next one
// still reads at the publisher's cost
func TestPublicShareOfOneAddress(t *testing.T) {
	cfg := testConfig()
	cfg.StrangerConns, cfg.StrangerMax = 0, 0
	e, pub, m := publicEnv(t, cfg, 30, func(pc *PublicConfig) { pc.IPShare = 0.002 }) // 20 units of 10,000
	greedy := e.dialFrom("203.0.113.1")
	if n, _ := greedy.req("a", e.paid()); n != 30 {
		t.Fatalf("first read: %d", n)
	}
	n, reason := 0, ""
	for i := 0; i < 5 && reason == ""; i++ {
		n, reason = greedy.req(fmt.Sprint("b", i), e.paid())
		// the read that crosses the line is served to its end, not answered with nothing
		if reason == "" && n != 30 {
			t.Fatalf("read %d: %d events and no refusal", i, n)
		}
	}
	if !strings.HasPrefix(reason, "auth-required:") {
		t.Fatalf("an address past its share still reads without a slot: %d events", n)
	}
	if f := pub.Get(e.pk()); f.Spent > 20 || f.Spent < 19 {
		t.Fatalf("one address spent %v with a share of 20", f.Spent)
	}
	if pub.Stats.NoShare.Load() == 0 {
		t.Fatal("the share running out was not counted")
	}
	served := m.served.Load()
	other := e.dialFrom("203.0.113.2")
	if n, _ := other.req("a", e.paid()); n != 30 || m.served.Load() == served {
		t.Fatalf("another address: %d events, charged %d", n, m.served.Load()-served)
	}
	// an IPv6 address counts as its /48, which is what one person gets for free
	if a, b := ipKey("2001:db8:1:2:aaaa::1"), ipKey("2001:db8:1:ffff:bbbb::2"); a != b || a == ipKey("2001:db8:2:2::1") || ipKey("203.0.113.1") != "203.0.113.1" {
		t.Fatalf("address keys: %q %q", a, b)
	}
}

// strain sheds strangers and keeps the readers publishers pay for; new
// events reach them at the author's cost, and a publisher that cannot pay
// any more has visitors
func TestPublicReadersOutlastStrainAndGetLiveEvents(t *testing.T) {
	cfg := testConfig()
	cfg.StrangerConns = 4
	funded := true
	e, pub, m := publicEnv(t, cfg, 5, nil)
	pub.Funded = func(nostr.PubKey) bool { return funded }
	reader := e.dial()
	if n, _ := reader.req("live", e.paid()); n != 5 {
		t.Fatalf("paid read: %d", n)
	}
	visitor := e.dial()
	visitor.req("live", map[string]any{"kinds": []int{1}})
	for range 4 { // 4 -> 0 strangers
		e.strain()
	}
	visitor.closed(time.Second)
	if e.gate.StrangerLimit() != 0 || e.gate.PublicConns() != 1 {
		t.Fatalf("limit %d, public %d", e.gate.StrangerLimit(), e.gate.PublicConns())
	}
	// its client signing in with a key that is no member's does not get it
	// dropped as part of a flood, as it would a connection that reads nothing
	reader.refusedAuth(nostr.Generate())
	member := e.dial()
	member.auth(e.member)
	served := m.served.Load()
	if ok, msg := member.publish(e.member, "new"); !ok {
		t.Fatal(msg)
	}
	if msg := reader.read(); msg[0] != "EVENT" || msg[2].(map[string]any)["content"] != "new" {
		t.Fatalf("live event: %v", msg)
	}
	if m.served.Load() == served || pub.Stats.Live.Load() != 1 {
		t.Fatalf("live event not charged: %d -> %d", served, m.served.Load())
	}
	// the balance is gone: the next event is a visitor's, and no slot is free
	funded = false
	served = m.served.Load()
	if ok, msg := member.publish(e.member, "unpaid"); !ok {
		t.Fatal(msg)
	}
	if msg, err := reader.tryRead(300 * time.Millisecond); err == nil {
		t.Fatalf("an event nobody pays for reached a reader without a slot: %v", msg)
	}
	if m.served.Load() != served {
		t.Fatal("charged without a balance")
	}
	if _, reason := e.dial().req("x", e.paid()); !strings.HasPrefix(reason, "auth-required:") {
		t.Fatalf("a read no balance pays for, with no room: %q", reason)
	}
}

// a place among the public connections is kept by paid reads only, and one
// address gets a few
func TestPublicPlacesAreBoundedAndLostWhenIdle(t *testing.T) {
	cfg := testConfig()
	cfg.StrangerConns = 1
	e, pub, _ := publicEnv(t, cfg, 3, func(pc *PublicConfig) { pc.ConnsPerIP, pc.Conns, pc.Idle = 2, 3, time.Hour })
	a1, a2, a3 := e.dialFrom("203.0.113.1"), e.dialFrom("203.0.113.1"), e.dialFrom("203.0.113.1")
	for _, cl := range []*client{a1, a2, a3} {
		if n, reason := cl.req("a", e.paid()); n != 3 {
			t.Fatalf("read: %d %q", n, reason)
		}
	}
	// the third of one address reads on the one stranger slot
	if e.gate.PublicConns() != 2 || e.gate.StrangerConns() != 1 || pub.Stats.Full.Load() != 1 {
		t.Fatalf("public %d, strangers %d, full %d", e.gate.PublicConns(), e.gate.StrangerConns(), pub.Stats.Full.Load())
	}
	b := e.dialFrom("203.0.113.2")
	b.req("a", e.paid())
	if e.gate.PublicConns() != 3 {
		t.Fatalf("another address: public %d", e.gate.PublicConns())
	}
	// all places taken and no stranger slot: the next reader is refused like any stranger
	if _, reason := e.dialFrom("203.0.113.3").req("a", e.paid()); !strings.HasPrefix(reason, "auth-required:") {
		t.Fatalf("no place and no slot: %q", reason)
	}
	a1.c.Close()
	waitFor(t, "the place of a closed connection", func() bool { return e.gate.PublicConns() == 2 })
	// idle: a2 and b lose their places; the stranger slot is a3's, so they are closed
	e.gate.Public.Cfg.Idle = time.Nanosecond
	time.Sleep(1100 * time.Millisecond) // paidAt counts seconds
	e.gate.Step(0)
	if e.gate.PublicConns() != 0 || pub.Stats.Idle.Load() != 2 {
		t.Fatalf("after the sweep: public %d, idle %d", e.gate.PublicConns(), pub.Stats.Idle.Load())
	}
	a2.closed(time.Second)
	b.closed(time.Second)
	a3.open()
}

// with room for strangers an idle reader just becomes one
func TestIdlePublicReaderBecomesAVisitor(t *testing.T) {
	e, _, _ := publicEnv(t, testConfig(), 3, func(pc *PublicConfig) { pc.Idle = time.Nanosecond })
	cl := e.dial()
	cl.req("a", e.paid())
	if e.gate.PublicConns() != 1 || e.gate.StrangerConns() != 0 {
		t.Fatalf("public %d strangers %d", e.gate.PublicConns(), e.gate.StrangerConns())
	}
	time.Sleep(1100 * time.Millisecond)
	e.gate.Step(0)
	if e.gate.PublicConns() != 0 || e.gate.StrangerConns() != 1 {
		t.Fatalf("after the sweep: public %d strangers %d", e.gate.PublicConns(), e.gate.StrangerConns())
	}
	cl.open()
}

func TestPublicSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "public.json")
	p := &Public{Cfg: DefaultPublicConfig(), Path: path, Price: func(int64, int64, time.Duration, int64) float64 { return 1 }}
	if err := p.Load(); err != nil {
		t.Fatal(err)
	}
	a, b := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	if err := p.Set(a, []nostr.Kind{30023, 1, 1}, 5000); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"gift wraps":    p.Set(b, []nostr.Kind{1, 1059}, 5000),
		"a negative":    p.Set(b, []nostr.Kind{1}, -1),
		"over the most": p.Set(b, []nostr.Kind{1}, p.Cfg.MaxDay+1),
	} {
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	many := make([]nostr.Kind, p.Cfg.MaxKinds+1)
	for i := range many {
		many[i] = nostr.Kind(i)
	}
	if p.Set(b, many, 5000) == nil {
		t.Error("more kinds than MaxKinds accepted")
	}
	if got := p.Get(a); len(got.Kinds) != 2 || got.Kinds[0] != 1 || got.Kinds[1] != 30023 || got.Budget != 5000 {
		t.Fatalf("setting: %+v", got)
	}
	filter := func(authors []nostr.PubKey, kinds ...nostr.Kind) nostr.Filter {
		return nostr.Filter{Authors: authors, Kinds: kinds}
	}
	if pks := p.payers(filter([]nostr.PubKey{a, a}, 1, 30023)); len(pks) != 1 || pks[0] != a {
		t.Fatalf("payers of a filter naming a twice: %v", pks)
	}
	for name, f := range map[string]nostr.Filter{
		"a kind not listed":  filter([]nostr.PubKey{a}, 1, 7),
		"an author without":  filter([]nostr.PubKey{a, b}, 1),
		"no kinds":           filter([]nostr.PubKey{a}),
		"no authors":         filter(nil, 1),
		"too many authors":   filter(slicesRepeat(a, maxPublicAuthors+1), 1),
		"a search":           {Authors: []nostr.PubKey{a}, Kinds: []nostr.Kind{1}, Search: "x"},
		"nobody set it up b": filter([]nostr.PubKey{b}, 1),
	} {
		if pks := p.payers(f); pks != nil {
			t.Errorf("%s: paid by %v", name, pks)
		}
	}
	// spending is remembered across a restart and a change of the setting,
	// so neither is a new budget; turning it off stops it
	if !p.open([]nostr.PubKey{a}, "203.0.113.1") || !p.spend(a, "203.0.113.1", 200) {
		t.Fatal("no room in a fresh budget")
	}
	if p.spend(a, "203.0.113.1", 100) { // the share is 5% of 5000
		t.Fatal("an address took more than its share")
	}
	if err := p.Save(); err != nil {
		t.Fatal(err)
	}
	again := &Public{Cfg: p.Cfg, Path: path, Price: p.Price}
	if err := again.Load(); err != nil {
		t.Fatal(err)
	}
	if got := again.Get(a); got.Spent != 200 || got.Total != 200 || len(got.Kinds) != 2 {
		t.Fatalf("after a restart: %+v", got)
	}
	if err := again.Set(a, []nostr.Kind{1}, 250); err != nil {
		t.Fatal(err)
	}
	if got := again.Get(a); got.Spent != 200 {
		t.Fatalf("after a new setting: %+v", got)
	}
	if again.spend(a, "203.0.113.2", 60) {
		t.Fatal("spent past the new budget")
	}
	if err := again.Set(a, nil, 250); err != nil {
		t.Fatal(err)
	}
	if again.payers(filter([]nostr.PubKey{a}, 1)) != nil || again.open([]nostr.PubKey{a}, "203.0.113.2") {
		t.Fatal("still paying after it was turned off")
	}
	// without a price nothing is served on a budget
	again.Set(a, []nostr.Kind{1}, 5000)
	again.Price = func(int64, int64, time.Duration, int64) float64 { return 0 }
	if again.open([]nostr.PubKey{a}, "203.0.113.2") {
		t.Fatal("open without a price")
	}
}

func slicesRepeat(pk nostr.PubKey, n int) []nostr.PubKey {
	out := make([]nostr.PubKey, n)
	for i := range out {
		out[i] = nostr.GetPublicKey(nostr.Generate())
	}
	out[0] = pk
	return out
}

// a burst of filters let in while a little of a share was left: when their
// turn comes, those that find nothing left are not charged, and without a
// stranger slot they get nothing
func TestPublicBurstIsNotChargedPastTheShare(t *testing.T) {
	cfg := testConfig()
	cfg.StrangerConns, cfg.StrangerMax = 0, 0
	e, pub, m := publicEnv(t, cfg, 1, func(pc *PublicConfig) { pc.IPShare, pc.Queries = 0.001, 1 }) // 10 units of 10,000
	cl := e.dial()
	const burst = 200
	id := strings.Repeat("0", 64) // matches nothing: only the filter's fixed cost of 1 units
	for i := range burst {
		cl.send("REQ", fmt.Sprint("b", i), map[string]any{"ids": []string{id}, "authors": []string{e.pk().Hex()}, "kinds": []int{1}})
	}
	done := 0
	for done < burst {
		switch m := cl.read(); m[0] {
		case "EOSE", "CLOSED":
			done++
		}
	}
	f := pub.Get(e.pk())
	if f.Spent > 10 {
		t.Fatalf("a burst from one address spent %v with a share of 10", f.Spent)
	}
	// the connection (1) and at most 9 filters were paid, and that is what the ledger is told
	if q := m.queries.Load(); q > 9 || q < 1 {
		t.Fatalf("%d queries metered with a share of 10", q)
	}
	if e.gate.StrangerConns() != 0 {
		t.Fatalf("strangers %d with no allotment", e.gate.StrangerConns())
	}
}
