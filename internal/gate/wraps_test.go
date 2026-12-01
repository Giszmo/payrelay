package gate

import (
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

// wrap makes a gift wrap for to, signed by a throwaway key as NIP-59 does.
func wrap(to nostr.PubKey, at nostr.Timestamp) nostr.Event {
	e := nostr.Event{Kind: nostr.KindGiftWrap, CreatedAt: at, Content: "sealed", Tags: nostr.Tags{{"p", to.Hex()}}}
	e.Sign(nostr.Generate())
	return e
}

// count sends a COUNT and returns its number and the refusal, if any:
// khatru answers a refused COUNT with a NOTICE and a count of 0.
func (cl *client) count(id string, filter map[string]any) (int, string) {
	cl.t.Helper()
	cl.send("COUNT", id, filter)
	notice := ""
	for {
		m := cl.read()
		switch m[0] {
		case "NOTICE":
			notice = m[1].(string)
		case "COUNT":
			return int(m[2].(map[string]any)["count"].(float64)), notice
		}
	}
}

// NIP-17: gift wraps go to their recipient after AUTH and to nobody else,
// by any filter, stored or live. Everything else is served as before.
func TestGiftWrapsOnlyForTheirRecipient(t *testing.T) {
	e := newEnv(t, testConfig(), 4)
	member := nostr.GetPublicKey(e.member)
	other := nostr.Generate() // a second member
	e.gate.members.(StaticMembers)[nostr.GetPublicKey(other)] = T2
	lapsedSK := nostr.Generate() // not a member (any more), with a wrap kept here
	lapsed := nostr.GetPublicKey(lapsedSK)
	forMember, forLapsed := wrap(member, 1700000100), wrap(lapsed, 1700000101)
	for _, w := range []nostr.Event{forMember, forLapsed} {
		if err := e.db.SaveEvent(w); err != nil {
			t.Fatal(err)
		}
	}
	wraps := map[string]any{"kinds": []int{1059}}
	wrapsFor := func(pk nostr.PubKey) map[string]any {
		return map[string]any{"kinds": []int{1059}, "#p": []string{pk.Hex()}}
	}
	mixed := map[string]any{"kinds": []int{1, 1059}}
	byID := map[string]any{"ids": []string{forMember.ID.Hex(), forLapsed.ID.Hex()}}
	tagged := map[string]any{"#p": []string{member.Hex(), lapsed.Hex()}}

	t.Run("without AUTH", func(t *testing.T) {
		cl := e.dial()
		// a filter for wraps, alone or with other kinds addressed to someone,
		// is a client fetching its inbox: it is told to authenticate
		for _, f := range []map[string]any{wraps, wrapsFor(member), {"kinds": []int{4, 1059}, "#p": []string{member.Hex()}}} {
			if n, msg := cl.req("w", f); n != 0 || !strings.HasPrefix(msg, "auth-required:") {
				t.Errorf("%v: %d events, %q", f, n, msg)
			}
		}
		if n, msg := cl.req("m", mixed); n != 4 || msg != "" {
			t.Errorf("mixed kinds: %d events, %q; want the 4 notes", n, msg)
		}
		for _, f := range []map[string]any{byID, tagged, {}} {
			cl := e.dial() // each on its own connection: a stranger has few subscriptions
			if n, msg := cl.req("x", f); msg != "" || (n != 0 && n != 4) {
				t.Errorf("%v: %d events, %q", f, n, msg)
			}
		}
	})

	t.Run("a non-member proves its key and reads its own", func(t *testing.T) {
		cl := e.dial()
		cl.refusedAuth(lapsedSK)
		if n, msg := cl.req("own", wrapsFor(lapsed)); n != 1 || msg != "" {
			t.Errorf("own wraps: %d events, %q", n, msg)
		}
		for _, f := range []map[string]any{wraps, wrapsFor(member)} {
			if n, msg := cl.req("w", f); n != 0 || !strings.HasPrefix(msg, "restricted:") {
				t.Errorf("%v: %d events, %q", f, n, msg)
			}
		}
		// a client with several accounts asks for all of them: it gets those it proved
		both := map[string]any{"kinds": []int{1059}, "#p": []string{lapsed.Hex(), member.Hex()}}
		if n, msg := cl.req("both", both); n != 1 || msg != "" {
			t.Errorf("own and another key's wraps: %d events, %q; want its own one", n, msg)
		}
		if n, _ := cl.req("id", byID); n != 1 {
			t.Errorf("by id: %d events, want its own one", n)
		}
		if n, _ := cl.req("mixed", mixed); n != 4 {
			t.Errorf("mixed kinds tagging nobody: %d events, want the 4 notes", n)
		}
		inbox := map[string]any{"kinds": []int{4, 1059}, "#p": []string{lapsed.Hex()}}
		if n, _ := cl.req("inbox", inbox); n != 1 {
			t.Errorf("its inbox: %d events, want its wrap", n)
		}
	})

	t.Run("a member reads its own", func(t *testing.T) {
		cl := e.dial()
		cl.auth(e.member)
		if n, msg := cl.req("own", wrapsFor(member)); n != 1 || msg != "" {
			t.Errorf("own wraps: %d events, %q", n, msg)
		}
		if n, msg := cl.req("other", wrapsFor(lapsed)); n != 0 || !strings.HasPrefix(msg, "restricted:") {
			t.Errorf("another key's wraps: %d events, %q", n, msg)
		}
		if n, _ := cl.req("tagged", tagged); n != 1 {
			t.Errorf("by #p without kinds: %d events, want its own one", n)
		}
		if n, _ := cl.req("all", map[string]any{"limit": 500}); n != 5 {
			t.Errorf("everything: %d events, want 4 notes and its own wrap", n)
		}
		if n, msg := cl.count("c1", wrapsFor(member)); n != 1 || msg != "" {
			t.Errorf("count own: %d, %q", n, msg)
		}
		for _, f := range []map[string]any{wraps, wrapsFor(lapsed), mixed, {"#p": []string{lapsed.Hex()}}, {}, {"since": 1700000100}} {
			if n, msg := cl.count("c2", f); n != 0 || !strings.HasPrefix(msg, "restricted:") {
				t.Errorf("count %v: %d, %q", f, n, msg)
			}
		}
		for _, f := range []map[string]any{{"kinds": []int{1}}, {"authors": []string{member.Hex()}}} {
			if n, msg := cl.count("c3", f); n != 4 || msg != "" {
				t.Errorf("count %v: %d, %q; want the 4 notes", f, n, msg)
			}
		}
	})

	t.Run("live", func(t *testing.T) {
		recipient := e.dial()
		recipient.auth(e.member)
		recipient.req("own", wrapsFor(member))
		watcher := e.dial() // another member, listening to everything
		watcher.auth(other)
		watcher.req("all", map[string]any{"since": int(nostr.Now()) - 5})
		stranger := e.dial()
		stranger.req("all", map[string]any{"since": int(nostr.Now()) - 5})

		sender := e.dial()
		sender.auth(other)
		fresh := wrap(member, nostr.Now())
		if ok, msg := sender.publishEvent(fresh); !ok {
			t.Fatalf("publishing a wrap: %s", msg)
		}
		if m := recipient.read(); m[0] != "EVENT" || m[2].(map[string]any)["id"] != fresh.ID.Hex() {
			t.Errorf("the recipient got %v", m)
		}
		// the others hear the note that follows, and no wrap before it
		if ok, msg := sender.publish(other, "after the wrap"); !ok {
			t.Fatalf("publishing a note: %s", msg)
		}
		for name, cl := range map[string]*client{"member": watcher, "stranger": stranger} {
			if m := cl.read(); m[0] != "EVENT" || m[2].(map[string]any)["kind"] != 1.0 {
				t.Errorf("another %s got %v", name, m)
			}
		}
	})
}

// A key refused at AUTH stays refused on that connection. Once it is a
// member (it paid, or a payer follows it now) the connection is closed, and
// the client's reconnect is let in.
func TestRefusedKeyIsLetBackInOncePaid(t *testing.T) {
	e := newEnv(t, testConfig(), 1)
	members := &liveMembers{}
	e.gate.members = members
	paid, broke := nostr.Generate(), nostr.Generate()
	payer := e.dial()
	payer.refusedAuth(paid)
	if ok, msg := payer.publish(paid, "x"); ok || !strings.HasPrefix(msg, "restricted:") {
		t.Fatalf("non-member write: ok=%v %q", ok, msg)
	}
	other := e.dial()
	other.refusedAuth(broke)
	other.req("r", map[string]any{"kinds": []int{1}})
	reader := e.dial() // never sent AUTH
	reader.req("r", map[string]any{"kinds": []int{1}})
	if n := e.gate.Readmit(); n != 0 {
		t.Fatalf("closed %d connections before anyone paid", n)
	}

	members.m.Store(nostr.GetPublicKey(paid), T1)
	if ok, _ := payer.publish(paid, "x"); ok {
		t.Fatal("the refused connection writes without a new AUTH")
	}
	if n := e.gate.Readmit(); n != 1 {
		t.Fatalf("closed %d connections, want the payer's", n)
	}
	payer.closed(2 * time.Second)
	other.open()
	reader.open()
	again := e.dial()
	again.auth(paid)
	if ok, msg := again.publish(paid, "paid"); !ok {
		t.Fatalf("member write after reconnecting: %s", msg)
	}
	if n := e.gate.Readmit(); n != 0 {
		t.Fatalf("closed %d admitted connections", n)
	}
}

// What is dropped must not show as a shortfall either: a store that returns
// limit events of which some are hidden would tell how many wraps a key has
// and when they came. The query goes on until the limit is met.
func TestHiddenWrapsDoNotShowInTheLimit(t *testing.T) {
	cfg := testConfig()
	cfg.PageSize = 3 // several pages, for members too
	cfg.StrangerLimit = 4
	e := newEnv(t, cfg, 0)
	e.gate.Meter = &testMeter{} // the metered path, as with billing
	victim := nostr.GetPublicKey(nostr.Generate())
	otherSK := nostr.Generate()
	e.gate.members.(StaticMembers)[nostr.GetPublicKey(otherSK)] = T2
	mention := nostr.Event{Kind: 1, CreatedAt: 1700000000, Content: "hi", Tags: nostr.Tags{{"p", victim.Hex()}}}
	mention.Sign(e.member)
	older := nostr.Event{Kind: 1, CreatedAt: 1699999999, Content: "older"}
	older.Sign(e.member)
	evs := []nostr.Event{mention, older}
	for i := range 7 {
		evs = append(evs, wrap(victim, nostr.Timestamp(1700000001+i)))
	}
	for _, ev := range evs {
		if err := e.db.SaveEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	tagged := func(limit int) map[string]any {
		return map[string]any{"#p": []string{victim.Hex()}, "limit": limit}
	}
	check := func(who string, cl *client) {
		t.Helper()
		for limit := 1; limit <= 4; limit++ {
			if n, _ := cl.req("t", tagged(limit)); n != 1 {
				t.Errorf("%s, events tagging the victim, limit %d: %d events, want the one note", who, limit, n)
			}
		}
		for limit, want := range map[int]int{1: 1, 2: 2, 4: 2} {
			if n, _ := cl.req("a", map[string]any{"limit": limit}); n != want {
				t.Errorf("%s, newest %d of everything: %d events, want %d notes", who, limit, n, want)
			}
		}
		for until := 1700000000; until <= 1700000007; until++ {
			if n, _ := cl.req("u", map[string]any{"#p": []string{victim.Hex()}, "limit": 1, "until": until}); n != 1 {
				t.Errorf("%s, until %d: %d events, want the note every time", who, until, n)
			}
		}
		mixed := map[string]any{"kinds": []int{1, 1059}, "#p": []string{victim.Hex()}, "limit": 1}
		if n, _ := cl.req("m", mixed); n != 1 {
			t.Errorf("%s, notes and wraps tagging the victim, limit 1: %d events, want the note", who, n)
		}
	}
	stranger := e.dial()
	stranger.refusedAuth(nostr.Generate())
	check("a stranger", stranger)
	member := e.dial()
	member.auth(otherSK)
	check("another member", member)
	if n, _ := member.req("all", map[string]any{"limit": -1}); n != 2 {
		t.Errorf("another member, everything: %d events, want the 2 notes", n)
	}

	// a stranger does not pay for the store's time, so its refill is bounded:
	// behind enough hidden events it comes up short rather than read on
	for i := range strangerRefill*cfg.StrangerLimit + 10 {
		if err := e.db.SaveEvent(wrap(victim, nostr.Timestamp(1700001000+i))); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := stranger.req("far", map[string]any{"limit": 1}); n != 0 {
		t.Errorf("a stranger behind %d hidden events got %d", strangerRefill*cfg.StrangerLimit+17, n)
	}
	if n, _ := member.req("far", map[string]any{"limit": 1}); n != 1 {
		t.Errorf("a member behind the same got %d events, want the newest note", n)
	}
}

// A client that connects only for its messages is told to authenticate. It
// waits for its signer as a stranger, not against the timer that closes
// connections which neither authenticate nor read.
func TestWrapsFirstConnectionMayTakeItsTimeToAuth(t *testing.T) {
	e := newEnv(t, testConfig(), 1)
	member := nostr.GetPublicKey(e.member)
	if err := e.db.SaveEvent(wrap(member, 1700000100)); err != nil {
		t.Fatal(err)
	}
	own := map[string]any{"kinds": []int{1059}, "#p": []string{member.Hex()}}
	cl := e.dial()
	if _, msg := cl.req("w", own); !strings.HasPrefix(msg, "auth-required:") {
		t.Fatalf("before AUTH: %q", msg)
	}
	time.Sleep(2 * e.gate.cfg.AuthWait) // a bunker, or a person approving
	cl.auth(e.member)
	if n, msg := cl.req("w", own); n != 1 || msg != "" {
		t.Fatalf("after AUTH: %d events, %q", n, msg)
	}
}

// khatru answers a REQ filter by filter. When a later one is refused, the
// subscription is CLOSED and must not go on receiving for the earlier ones.
func TestRefusedReqLeavesNoListener(t *testing.T) {
	e := newEnv(t, testConfig(), 1)
	member := nostr.GetPublicKey(e.member)
	cl := e.dial()
	cl.send("REQ", "m", map[string]any{"kinds": []int{1}}, map[string]any{"kinds": []int{1059}, "#p": []string{member.Hex()}})
	for {
		if m := cl.read(); m[0] == "CLOSED" {
			if !strings.HasPrefix(m[2].(string), "auth-required:") {
				t.Fatalf("closed with %v", m)
			}
			break
		}
	}
	writer := e.dial()
	writer.auth(e.member)
	if ok, msg := writer.publish(e.member, "after the refusal"); !ok {
		t.Fatal(msg)
	}
	time.Sleep(100 * time.Millisecond)
	cl.open() // fails on an EVENT for the closed subscription
}

// A connection refused for one key and admitted with another is a member's:
// it stays, whatever becomes of the first key.
func TestReadmitLeavesAdmittedConnections(t *testing.T) {
	e := newEnv(t, testConfig(), 1)
	members := &liveMembers{}
	e.gate.members = members
	first, second := nostr.Generate(), nostr.Generate()
	members.m.Store(nostr.GetPublicKey(second), T1)
	cl := e.dial()
	cl.refusedAuth(first)
	cl.auth(second)
	members.m.Store(nostr.GetPublicKey(first), T1)
	if n := e.gate.Readmit(); n != 0 {
		t.Fatalf("closed %d admitted connections", n)
	}
	cl.open()
}
