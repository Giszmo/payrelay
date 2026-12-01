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
		for _, f := range []map[string]any{wraps, wrapsFor(member)} {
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
		for _, f := range []map[string]any{wraps, wrapsFor(member), {"kinds": []int{1059}, "#p": []string{lapsed.Hex(), member.Hex()}}} {
			if n, msg := cl.req("w", f); n != 0 || !strings.HasPrefix(msg, "restricted:") {
				t.Errorf("%v: %d events, %q", f, n, msg)
			}
		}
		if n, _ := cl.req("id", byID); n != 1 {
			t.Errorf("by id: %d events, want its own one", n)
		}
		if n, _ := cl.req("mixed", mixed); n != 5 {
			t.Errorf("mixed kinds: %d events, want 4 notes and its own wrap", n)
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
		for _, f := range []map[string]any{wraps, wrapsFor(lapsed), mixed, {"#p": []string{lapsed.Hex()}}} {
			if n, msg := cl.count("c2", f); n != 0 || !strings.HasPrefix(msg, "restricted:") {
				t.Errorf("count %v: %d, %q", f, n, msg)
			}
		}
		if n, msg := cl.count("c3", map[string]any{"kinds": []int{1}}); n != 4 || msg != "" {
			t.Errorf("count notes: %d, %q", n, msg)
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
