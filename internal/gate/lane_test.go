package gate

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/fasthttp/websocket"
)

func bigNote(sk nostr.SecretKey, size int) nostr.Event {
	e := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: strings.Repeat("x", size)}
	e.Sign(sk)
	return e
}

// a T1 may send events past khatru's 512 kB once it has AUTHed. Clients
// send an EVENT before AUTH, so a big one first hears auth-required (the
// relay reads and drops it), then goes through after AUTH. A T2 or a
// stranger hears restricted, and the connection stays open.
func TestT1MaySendBigEvents(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	t2 := nostr.Generate()
	e.gate.members.(StaticMembers)[nostr.GetPublicKey(t2)] = T2

	cl := e.dial()
	big := bigNote(e.member, 2_000_000)
	if ok, msg := cl.publishEvent(big); ok || !strings.HasPrefix(msg, "auth-required:") {
		t.Fatalf("big event before AUTH: ok=%v %q", ok, msg)
	}
	cl.auth(e.member)
	if ok, msg := cl.publishEvent(big); !ok {
		t.Fatalf("T1 2 MB event refused: %s", msg)
	}
	if n, _ := cl.req("a", map[string]any{"ids": []string{big.ID.Hex()}}); n != 1 {
		t.Fatalf("2 MB event not stored (%d)", n)
	}

	for name, sk := range map[string]nostr.SecretKey{"t2": t2, "stranger": nostr.Generate()} {
		cl := e.dial()
		if name == "t2" {
			cl.auth(sk)
		} else {
			cl.refusedAuth(sk)
		}
		if ok, msg := cl.publishEvent(bigNote(sk, 600_000)); ok || !strings.HasPrefix(msg, "restricted:") {
			t.Fatalf("%s: 600 kB: ok=%v %q", name, ok, msg)
		}
		cl.open() // still connected
	}
}

// the T1 limit has its own ceiling
func TestT1MessageSizeCap(t *testing.T) {
	cfg := testConfig()
	cfg.T1MessageSize = 1_000_000
	e := newEnv(t, cfg, 0)
	cl := e.dial()
	cl.auth(e.member)
	if ok, msg := cl.publishEvent(bigNote(e.member, 900_000)); !ok {
		t.Fatalf("900 kB refused: %s", msg)
	}
	// past the T1 limit, which is also the most the relay reads: it may hang
	// up before all of it is written, so a failed write is no failure here
	b, _ := json.Marshal([]any{"EVENT", bigNote(e.member, 1_100_000)})
	cl.c.WriteMessage(websocket.TextMessage, b)
	cl.closed(2 * time.Second)
}

func laneEnv(t *testing.T) (*env, *Lane) {
	e := newEnv(t, testConfig(), 0)
	l := &Lane{Cfg: DefaultLaneConfig(), Path: filepath.Join(t.TempDir(), "lane.json")}
	e.gate.Lane = l
	return e, l
}

func reply(sk nostr.SecretKey, content string, tags ...nostr.Tag) nostr.Event {
	e := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: content, Tags: tags}
	e.Sign(sk)
	return e
}

func (e *env) pTag() nostr.Tag {
	return nostr.Tag{"p", nostr.GetPublicKey(e.member).Hex(), "wss://relay.example.com"}
}

func TestLaneTakesAReplyToAMember(t *testing.T) {
	e, l := laneEnv(t)
	m := &testMeter{}
	e.gate.Meter = m
	sk := nostr.Generate()
	cl := e.dial()
	cl.refusedAuth(sk)
	ev := reply(sk, "nice post!", nostr.Tag{"e", strings.Repeat("a", 64), "wss://relay.damus.io", "root"}, e.pTag())
	if ok, msg := cl.publishEvent(ev); !ok {
		t.Fatalf("reply to a member refused: %s", msg)
	}
	waitFor(t, "saved", func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return len(l.notes) == 1 && l.notes[0].Saved
	})
	if m.stored.Load() != 0 {
		t.Fatal("a stranger note was billed to someone")
	}

	// after Keep, a day, it is gone unless its author became a member
	if l.Cfg.Keep != 24*time.Hour {
		t.Fatalf("the default Keep is %v, want a day", l.Cfg.Keep)
	}
	stranger := func(nostr.PubKey) Tier { return T3 }
	l.Sweep(time.Now().Add(l.Cfg.Keep-time.Hour), stranger, e.db.DeleteEvent)
	if !e.stored(ev.ID) {
		t.Fatal("deleted before Keep")
	}
	l.Sweep(time.Now().Add(l.Cfg.Keep+time.Hour), stranger, e.db.DeleteEvent)
	if e.stored(ev.ID) {
		t.Fatal("not deleted after Keep")
	}
	if len(l.notes) != 0 {
		t.Fatalf("%d notes left after the sweep", len(l.notes))
	}
}

func TestLaneKeepsNotesOfNewMembers(t *testing.T) {
	e, l := laneEnv(t)
	sk := nostr.Generate()
	cl := e.dial()
	cl.refusedAuth(sk)
	ev := reply(sk, "hi", e.pTag())
	if ok, msg := cl.publishEvent(ev); !ok {
		t.Fatal(msg)
	}
	waitFor(t, "saved", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.notes[0].Saved })
	member := func(nostr.PubKey) Tier { return T1 }
	l.Sweep(time.Now().Add(l.Cfg.Keep+time.Hour), member, e.db.DeleteEvent)
	if !e.stored(ev.ID) {
		t.Fatal("deleted a note whose author became a member")
	}
}

func (e *env) stored(id nostr.ID) bool {
	for range e.db.QueryEvents(nostr.Filter{IDs: []nostr.ID{id}}, 1) {
		return true
	}
	return false
}

func TestLaneRefusals(t *testing.T) {
	e, _ := laneEnv(t)
	sk := nostr.Generate()
	other := nostr.GetPublicKey(nostr.Generate()).Hex()
	p := e.pTag()
	cases := []struct {
		name string
		ev   nostr.Event
		want string
	}{
		{"no member", reply(sk, "hi", nostr.Tag{"p", other}), "only reply to members"},
		{"no mention", reply(sk, "hi"), "only reply to members"},
		{"url", reply(sk, "see https://spam.example", p), "links"},
		{"bare domain", reply(sk, "buy at spam.shop now", p), "links"},
		{"www", reply(sk, "www.spam", p), "links"},
		{"link in a tag", reply(sk, "hi", p, nostr.Tag{"r", "https://spam.example"}), "links"},
		{"too long", reply(sk, strings.Repeat("é", 281), p), "280 characters"},
		{"three mentions", reply(sk, "hi", p, nostr.Tag{"p", other}, nostr.Tag{"p", nostr.GetPublicKey(nostr.Generate()).Hex()}), "at most 2"},
		{"kind 7", func() nostr.Event { ev := reply(sk, "+", p); ev.Kind = 7; ev.Sign(sk); return ev }(), "kind 1"},
	}
	cl := e.dial()
	cl.refusedAuth(sk)
	for _, c := range cases {
		ok, msg := cl.publishEvent(c.ev)
		if ok || !strings.HasPrefix(msg, "restricted:") || !strings.Contains(msg, c.want) {
			t.Errorf("%s: ok=%v %q, want a refusal about %q", c.name, ok, msg, c.want)
		}
	}
	if ok, msg := cl.publishEvent(reply(sk, strings.Repeat("é", 280), p)); !ok {
		t.Fatalf("280 characters refused: %s", msg)
	}
}

// Ditto, Snort and others reply to a kind 1 with a NIP-22 comment, kind
// 1111, whose root kind (K) is 1: the lane takes those like a kind 1, also
// with relay hints in the uppercase tags. A comment in another kind of
// thread, and any other kind, is refused and counted by its kind. A
// sponsored key (T2) is a member the reply may be addressed to.
func TestLaneTakesCommentsOnTextNotes(t *testing.T) {
	e, l := laneEnv(t)
	sk := nostr.Generate()
	sponsored := nostr.Generate()
	e.gate.members.(StaticMembers)[nostr.GetPublicKey(sponsored)] = T2
	root := strings.Repeat("a", 64)
	comment := func(rootKind string, to nostr.SecretKey) nostr.Event {
		pk := nostr.GetPublicKey(to).Hex()
		ev := nostr.Event{Kind: 1111, CreatedAt: nostr.Now(), Content: "agreed", Tags: nostr.Tags{
			{"E", root, "wss://relay.damus.io", pk}, {"K", rootKind}, {"P", pk, "wss://relay.damus.io"},
			{"e", root, "wss://relay.damus.io", pk}, {"k", rootKind}, {"p", pk, "wss://relay.damus.io"},
		}}
		ev.Sign(sk)
		return ev
	}
	cl := e.dial()
	for name, ev := range map[string]nostr.Event{"to a member": comment("1", e.member), "to a sponsored key": comment("1", sponsored)} {
		if ok, msg := cl.publishEvent(ev); !ok {
			t.Errorf("comment on a kind 1 %s refused: %s", name, msg)
		}
	}
	article := comment("30023", e.member)
	reaction := reply(sk, "+", e.pTag())
	reaction.Kind = 7
	reaction.Sign(sk)
	for name, ev := range map[string]nostr.Event{"comment on an article": article, "reaction": reaction} {
		if ok, msg := cl.publishEvent(ev); ok || !strings.Contains(msg, "kind 1111 on a kind 1") {
			t.Errorf("%s: ok=%v %q", name, ok, msg)
		}
	}
	if n := len(l.Notes()); n != 2 {
		t.Errorf("%d lane notes, want 2", n)
	}
	if k := l.Stats.KindsText(5); k != "1 kind 7, 1 kind 1111" {
		t.Errorf("refused by kind: %q", k)
	}
}

func TestLaneKindsText(t *testing.T) {
	var s LaneStats
	for k, n := range map[nostr.Kind]int{7: 40, 6: 20, 9735: 20, 1: 1, 3: 2, 1244: 3} {
		for range n {
			s.refusedKind(k)
		}
	}
	if got, want := s.KindsText(3), "40 kind 7, 20 kind 6, 20 kind 9735, 6 other"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// clients send an EVENT before AUTH and retry only after an accepted one, so
// the lane needs no AUTH: the signature proves the author. Outbox clients
// also deliver other people's replies this way. A member's note still hears
// auth-required, so the member's client AUTHs and the note is billed.
func TestLaneNeedsNoAuth(t *testing.T) {
	e, l := laneEnv(t)
	cl := e.dial()
	if ok, msg := cl.publishEvent(reply(nostr.Generate(), "hi", e.pTag())); !ok {
		t.Fatalf("unauthed stranger note: %s", msg)
	}
	if ok, msg := cl.publishEvent(reply(e.member, "hi", e.pTag())); ok || !strings.HasPrefix(msg, "auth-required:") {
		t.Fatalf("unauthed member note: ok=%v %q", ok, msg)
	}
	if len(l.notes) != 1 {
		t.Fatalf("%d lane notes, want 1", len(l.notes))
	}
}

func TestLaneCaps(t *testing.T) {
	e, l := laneEnv(t)
	l.Cfg.PerKey, l.Cfg.PerMember, l.Cfg.Total = 2, 3, 4
	post := func(sk nostr.SecretKey, i int) (bool, string) {
		cl := e.dial()
		cl.refusedAuth(sk)
		return cl.publishEvent(reply(sk, "hi "+string(rune('a'+i)), e.pTag()))
	}
	a, b := nostr.Generate(), nostr.Generate()
	for i := range 2 {
		if ok, msg := post(a, i); !ok {
			t.Fatal(msg)
		}
	}
	if ok, msg := post(a, 2); ok || !strings.Contains(msg, "this key") {
		t.Fatalf("third from one key: ok=%v %q", ok, msg)
	}
	if ok, msg := post(b, 0); !ok {
		t.Fatal(msg)
	}
	if ok, msg := post(b, 1); ok || !strings.Contains(msg, "this member") {
		t.Fatalf("fourth to one member: ok=%v %q", ok, msg)
	}

	// the counts come back from the file after a restart
	l2 := &Lane{Cfg: l.Cfg, Path: l.Path}
	if err := l2.Load(); err != nil {
		t.Fatal(err)
	}
	ev := reply(a, "again", e.pTag())
	if ok, msg := l2.Take(ev, "127.0.0.1", e.gate.members.Tier, time.Now()); ok || !strings.Contains(msg, "this key") {
		t.Fatalf("after reload: ok=%v %q", ok, msg)
	}
	// and expire after 24 hours
	if ok, msg := l2.Take(ev, "127.0.0.1", e.gate.members.Tier, time.Now().Add(25*time.Hour)); !ok {
		t.Fatalf("a day later: %s", msg)
	}
}

func TestLaneTotalCap(t *testing.T) {
	l := &Lane{Cfg: DefaultLaneConfig()}
	l.Cfg.Total = 3
	member := nostr.GetPublicKey(nostr.Generate())
	tier := func(pk nostr.PubKey) Tier {
		if pk == member {
			return T1
		}
		return T3
	}
	for i := range 4 {
		sk := nostr.Generate()
		ok, msg := l.Take(reply(sk, "hi", nostr.Tag{"p", member.Hex()}), fmt.Sprint(i), tier, time.Now())
		if ok != (i < 3) {
			t.Fatalf("note %d: ok=%v %q", i, ok, msg)
		}
	}
}

// the lane is the first to close: under strain, or with no stranger allotment
func TestLaneClosesUnderStrain(t *testing.T) {
	e, _ := laneEnv(t)
	sk := nostr.Generate()
	cl := e.dial()
	cl.refusedAuth(sk)
	e.strain()
	if ok, msg := cl.publishEvent(reply(sk, "hi", e.pTag())); ok || !strings.HasPrefix(msg, "restricted:") {
		t.Fatalf("strained: ok=%v %q", ok, msg)
	}
	if e.gate.Lane.Stats.Strained.Load() != 1 {
		t.Fatal("strained refusal not counted")
	}
}

func TestLaneOffWithoutLane(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	sk := nostr.Generate()
	cl := e.dial()
	cl.refusedAuth(sk)
	if ok, msg := cl.publishEvent(reply(sk, "hi", e.pTag())); ok || !strings.Contains(msg, "only members can write") {
		t.Fatalf("no lane: ok=%v %q", ok, msg)
	}
}

// review fix: a resend of a note counts once, so replaying someone's note
// cannot use up its author's or its member's caps
func TestLaneReplayCountsOnce(t *testing.T) {
	e, l := laneEnv(t)
	l.Cfg.PerKey = 2
	sk := nostr.Generate()
	ev := reply(sk, "hi", e.pTag())
	cl := e.dial()
	for i := range 5 {
		ok, msg := cl.publishEvent(ev)
		if i == 0 && !ok {
			t.Fatal(msg)
		}
		if i > 0 && (ok || !strings.HasPrefix(msg, "duplicate:")) {
			t.Fatalf("replay %d: ok=%v %q", i, ok, msg)
		}
	}
	if ok, msg := cl.publishEvent(reply(sk, "second", e.pTag())); !ok {
		t.Fatalf("author's second note refused after replays: %s", msg)
	}
}

// new keys are free, so one address gets a cap of its own
func TestLanePerIPCap(t *testing.T) {
	e, l := laneEnv(t)
	l.Cfg.PerIP = 2
	cl := e.dial()
	for i := range 3 {
		ok, msg := cl.publishEvent(reply(nostr.Generate(), "hi", e.pTag()))
		if ok != (i < 2) {
			t.Fatalf("note %d: ok=%v %q", i, ok, msg)
		}
	}
}

// NIP-27 mentions in the content count like p tags
func TestLaneContentMentions(t *testing.T) {
	e, _ := laneEnv(t)
	npub := "nostr:npub1" + strings.Repeat("q", 58)
	cl := e.dial()
	if ok, msg := cl.publishEvent(reply(nostr.Generate(), npub+" "+npub+" "+npub, e.pTag())); ok || !strings.Contains(msg, "at most 2") {
		t.Fatalf("three content mentions: ok=%v %q", ok, msg)
	}
}

// review fix: nostr-tools writes the id after the content, so the id of a
// big event lies in the part the relay drains; the client must still get its
// OK, or it never AUTHs and resends
func TestBigEventIDAfterContent(t *testing.T) {
	cfg := testConfig()
	cfg.AuthWait = 50 * time.Millisecond // shorter than the upload, which must not be cut
	e := newEnv(t, cfg, 0)
	ev := bigNote(e.member, 2_000_000)
	raw := fmt.Sprintf(`["EVENT",{"kind":1,"created_at":%d,"tags":[],"content":%q,"pubkey":"%s","id": "%s","sig":"%s"}]`,
		ev.CreatedAt, ev.Content, ev.PubKey.Hex(), ev.ID.Hex(), nostr.HexEncodeToString(ev.Sig[:]))
	cl := e.dial()
	w, err := cl.c.NextWriter(websocket.TextMessage)
	if err != nil {
		t.Fatal(err)
	}
	// past the 512 kB limit at once, then a slow uplink: the rest takes
	// longer than the AUTH wait
	w.Write([]byte(raw[:600_000]))
	for b := []byte(raw[600_000:]); len(b) > 0; b = b[min(len(b), 200_000):] {
		time.Sleep(20 * time.Millisecond)
		w.Write(b[:min(len(b), 200_000)])
	}
	w.Close()
	m := cl.read()
	for m[0] == "AUTH" {
		m = cl.read()
	}
	if m[0] != "OK" || m[1] != ev.ID.Hex() || !strings.HasPrefix(m[3].(string), "auth-required:") {
		t.Fatalf("got %v", m[:min(len(m), 2)])
	}
}

// A member republishes a stranger's note that the store lost meanwhile (it
// was deleted, or it expired): the claim finds nothing to bill, the upload
// stores the note again and is billed for it, once. The claim used to bill
// without looking, and the member paid for the note twice.
func TestClaimedNoteThatIsGoneIsBilledOnce(t *testing.T) {
	e, l := laneEnv(t)
	m := &perKey{}
	e.gate.Meter = m
	sk := nostr.Generate()
	cl := e.dial()
	cl.refusedAuth(sk)
	ev := reply(sk, "nice post!", e.pTag())
	if ok, msg := cl.publishEvent(ev); !ok {
		t.Fatal(msg)
	}
	waitFor(t, "saved", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.notes) == 1 && l.notes[0].Saved })
	if err := e.db.DeleteEvent(ev.ID); err != nil {
		t.Fatal(err)
	}

	mc := e.dial()
	mc.auth(e.member)
	if ok, msg := mc.publishEvent(ev); !ok {
		t.Fatalf("member republish refused: %s", msg)
	}
	if !e.stored(ev.ID) {
		t.Fatal("the note is not stored again")
	}
	if got := m.of(e.member); got != EventSize(ev) {
		t.Fatalf("billed %d bytes for a note of %d", got, EventSize(ev))
	}
	if pk, ok := e.payer(ev.ID); !ok || pk != nostr.GetPublicKey(e.member) {
		t.Fatal("payer not recorded")
	}
	// when its author deletes it, all of the bill is taken off again
	sc := e.dial()
	sc.auth(e.member) // a member's connection delivers the author's deletion request
	mustPublish(t, sc, signed(sk, nostr.Event{Kind: 5, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"e", ev.ID.Hex()}}}))
	if e.stored(ev.ID) {
		t.Fatal("the note was not deleted")
	}
	del := 0
	for d := range e.db.QueryEvents(nostr.Filter{Kinds: []nostr.Kind{5}}, 2) {
		del += EventSize(d)
	}
	if got := m.of(e.member); got != del {
		t.Fatalf("after the note was deleted its claimer pays for %d bytes, want the %d of the deletion request it delivered", got, del)
	}
}

// a member republishing a stranger's note claims it: billed to the member,
// never swept
func TestLaneNoteClaimedByMember(t *testing.T) {
	e, l := laneEnv(t)
	m := &testMeter{}
	e.gate.Meter = m
	sk := nostr.Generate()
	cl := e.dial()
	cl.refusedAuth(sk)
	ev := reply(sk, "nice post!", e.pTag())
	if ok, msg := cl.publishEvent(ev); !ok {
		t.Fatal(msg)
	}
	waitFor(t, "saved", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.notes) == 1 && l.notes[0].Saved })

	mc := e.dial()
	mc.auth(e.member)
	if ok, msg := mc.publishEvent(ev); !ok && !strings.HasPrefix(msg, "duplicate:") {
		t.Fatalf("member republish refused: %s", msg)
	}
	if got := m.stored.Load(); got != int64(EventSize(ev)) {
		t.Fatalf("billed %d, want %d", got, EventSize(ev))
	}
	if who := m.who.Load(); who == nil || *who != nostr.GetPublicKey(e.member) {
		t.Fatal("not billed to the member")
	}
	if pk, ok := e.payer(ev.ID); !ok || pk != nostr.GetPublicKey(e.member) {
		t.Fatal("payer not recorded")
	}
	l.Sweep(time.Now().Add(8*24*time.Hour), func(nostr.PubKey) Tier { return T3 }, e.db.DeleteEvent)
	if !e.stored(ev.ID) {
		t.Fatal("swept a note a member claimed")
	}
	if l.Stats.Claimed.Load() != 1 {
		t.Fatal("claim not counted")
	}

	// a second upload claims nothing
	if ok, _ := mc.publishEvent(ev); ok && m.stored.Load() != int64(EventSize(ev)) {
		t.Fatal("billed twice")
	}
}

// With a Keep shorter than a day the note goes early, but it still counts
// toward its author's notes of the day, and a member who uploads it again
// afterwards pays for a note that is the member's own to keep.
func TestLaneCapsCountADayWhateverKeep(t *testing.T) {
	e, l := laneEnv(t)
	l.Cfg.Keep, l.Cfg.PerKey = time.Hour, 1
	sk := nostr.Generate()
	cl := e.dial()
	cl.refusedAuth(sk)
	ev := reply(sk, "first", e.pTag())
	if ok, msg := cl.publishEvent(ev); !ok {
		t.Fatal(msg)
	}
	waitFor(t, "saved", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.notes[0].Saved })
	stranger := func(nostr.PubKey) Tier { return T3 }
	l.Sweep(time.Now().Add(2*time.Hour), stranger, e.db.DeleteEvent)
	if e.stored(ev.ID) {
		t.Fatal("not deleted after Keep")
	}
	if ok, msg := cl.publishEvent(reply(sk, "second", e.pTag())); ok || !strings.Contains(msg, "non-member notes for today") {
		t.Fatalf("a second note within the day, after the first was deleted: ok=%v %q", ok, msg)
	}
	if l.Claim(ev.ID) || l.Saved(ev.ID) {
		t.Fatal("a deleted note was still the lane's to give or to keep")
	}
	l.Sweep(time.Now().Add(25*time.Hour), stranger, e.db.DeleteEvent)
	if len(l.notes) != 0 {
		t.Fatalf("%d records left after a day", len(l.notes))
	}
	if l.Stats.Deleted.Load() != 1 {
		t.Fatalf("deleted %d times", l.Stats.Deleted.Load())
	}
}
