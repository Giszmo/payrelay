package gate

import (
	"context"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/payers"
)

func (e *env) asked(id nostr.ID) bool {
	e.t.Helper()
	px := e.gate.Payers.(*payers.Index)
	if err := px.Flush(time.Now()); err != nil {
		e.t.Fatal(err)
	}
	_, ok := px.LastAsked(id)
	return ok
}

// An event counts as asked for when a client's filter names it by id, by
// its author or by a tag and the client is sent it, member or visitor. A
// filter that names none of those takes whatever the store has, and what
// the relay looks up for itself was not asked for by anybody.
func TestAnEventIsAskedForByIdAuthorOrTag(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	e.gate.Meter = &perKey{}
	author := nostr.Generate()
	cl := e.dial()
	cl.auth(e.member)
	byID, byAuthor := note(e.member, "by id"), note(author, "by author")
	byTag := signed(e.member, nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "by tag", Tags: nostr.Tags{{"t", "mammut"}}})
	swept, never := note(e.member, "only swept"), note(e.member, "never read")
	for _, ev := range []nostr.Event{byID, byAuthor, byTag, swept, never} {
		mustPublish(t, cl, ev)
	}
	all := []nostr.Event{byID, byAuthor, byTag, swept, never}
	none := func(when string) {
		t.Helper()
		for _, ev := range all {
			if e.asked(ev.ID) {
				t.Fatalf("%s: %q counts as asked for", when, ev.Content)
			}
		}
	}
	none("stored, and nobody read anything")

	visitor := e.dial()
	// sweeps: kinds and times only, or nothing at all
	if n, why := visitor.req("s1", map[string]any{"kinds": []int{1}}); n != len(all) {
		t.Fatalf("sweep by kind: %d events (%s)", n, why)
	}
	if n, why := visitor.req("s2", map[string]any{"limit": 50}); n != len(all) {
		t.Fatalf("sweep of everything: %d events (%s)", n, why)
	}
	if n, why := cl.req("s3", map[string]any{"since": 1, "kinds": []int{1}}); n != len(all) {
		t.Fatalf("a member's sweep: %d events (%s)", n, why)
	}
	none("after three sweeps")

	// the relay's own lookup, with no connection behind it
	for range e.rl.QueryStored(context.Background(), nostr.Filter{IDs: []nostr.ID{never.ID}}) {
	}
	none("after the relay's own lookup")

	if n, _ := visitor.req("a", map[string]any{"ids": []string{byID.ID.Hex()}}); n != 1 {
		t.Fatalf("by id: %d events", n)
	}
	if n, _ := visitor.req("b", map[string]any{"authors": []string{nostr.GetPublicKey(author).Hex()}, "kinds": []int{1}}); n != 1 {
		t.Fatalf("by author: %d events", n)
	}
	if n, _ := cl.req("c", map[string]any{"#t": []string{"mammut"}}); n != 1 {
		t.Fatalf("by tag: %d events", n)
	}
	for _, ev := range []nostr.Event{byID, byAuthor, byTag} {
		if !e.asked(ev.ID) {
			t.Errorf("%q was asked for and sent, and does not count", ev.Content)
		}
	}
	for _, ev := range []nostr.Event{swept, never} {
		if e.asked(ev.ID) {
			t.Errorf("%q counts as asked for", ev.Content)
		}
	}
	// a filter that names an author who has nothing here asks for nothing
	if n, _ := visitor.req("d", map[string]any{"authors": []string{nostr.GetPublicKey(nostr.Generate()).Hex()}}); n != 0 {
		t.Fatalf("a stranger's author: %d events", n)
	}
	if e.asked(never.ID) || e.asked(swept.ID) {
		t.Fatal("asking for somebody else's events counted for these")
	}
}

// Remove takes events out as the relay's own doing: gone from the store,
// their payer relieved of exactly what they weighed, and what is not there
// counts for nothing.
func TestRemoveTakesEventsOutAndRelievesTheirPayer(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	m := &perKey{}
	e.gate.Meter = m
	other := e.addMember()
	a, b := e.dial(), e.dial()
	a.auth(e.member)
	b.auth(other)
	var mine []nostr.Event
	for i := range 70 { // more than go at once, and more than one batch
		ev := signed(e.member, nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "mine " + string(rune('a'+i%26)) + string(rune('a'+i/26))})
		mustPublish(t, a, ev)
		mine = append(mine, ev)
	}
	theirs := note(other, "theirs")
	mustPublish(t, b, theirs)
	keep := mine[len(mine)-1]
	var ids []nostr.ID
	want := 0
	for _, ev := range mine[:len(mine)-1] {
		ids = append(ids, ev.ID)
		want += EventSize(ev)
	}
	var unknown nostr.ID
	unknown[0] = 0xab
	removed, bytes := e.gate.Remove(append(ids, unknown))
	if removed != len(ids) || bytes != int64(want) {
		t.Fatalf("removed %d events of %d bytes, want %d of %d", removed, bytes, len(ids), want)
	}
	for _, id := range ids {
		if e.stored(id) {
			t.Fatalf("%v is still stored", id)
		}
		if _, ok := e.payer(id); ok {
			t.Fatalf("%v still has a payer", id)
		}
	}
	if !e.stored(keep.ID) || !e.stored(theirs.ID) {
		t.Fatal("an event that was not named went too")
	}
	if got := m.of(e.member); got != EventSize(keep) {
		t.Fatalf("the payer still pays for %d bytes, want %d", got, EventSize(keep))
	}
	if got := m.of(other); got != EventSize(theirs) {
		t.Fatalf("somebody else's bill changed: %d", got)
	}
	// again: nothing is there, nobody is relieved twice
	if removed, bytes := e.gate.Remove(ids); removed != 0 || bytes != 0 || m.of(e.member) != EventSize(keep) {
		t.Fatalf("removing them again: %d events, %d bytes, bill %d", removed, bytes, m.of(e.member))
	}
	// and the member may store one of them again, and pays for it again
	mustPublish(t, a, mine[0])
	if got := m.of(e.member); got != EventSize(keep)+EventSize(mine[0]) {
		t.Fatalf("stored again: bill %d", got)
	}
}
