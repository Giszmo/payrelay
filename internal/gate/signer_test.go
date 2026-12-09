package gate

import (
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
)

// signerNote is a remote signer message from sk to each of to.
func signerNote(sk nostr.SecretKey, size int, to ...nostr.PubKey) nostr.Event {
	e := nostr.Event{Kind: nostr.KindNostrConnect, CreatedAt: nostr.Now(), Content: strings.Repeat("x", size)}
	for _, pk := range to {
		e.Tags = append(e.Tags, nostr.Tag{"p", pk.Hex()})
	}
	e.Sign(sk)
	return e
}

// listen subscribes to the remote signer messages addressed to pk.
func (cl *client) listen(pk nostr.PubKey) {
	cl.t.Helper()
	if n, reason := cl.req("signer", map[string]any{"kinds": []int{24133}, "#p": []string{pk.Hex()}, "limit": 0}); n != 0 || reason != "" {
		cl.t.Fatalf("listening for signer messages: %d events, %q", n, reason)
	}
}

// got reads until the event with this id arrives on the subscription.
func (cl *client) got(id nostr.ID) {
	cl.t.Helper()
	for {
		m := cl.read()
		if m[0] != "EVENT" {
			continue
		}
		if ev, _ := m[2].(map[string]any); ev["id"] == id.Hex() {
			return
		}
	}
}

// nothing asserts that no event arrives for a moment. The wait ends in a
// read timeout, after which the connection reads nothing more: call it last.
func (cl *client) nothing() {
	cl.t.Helper()
	for {
		m, err := cl.tryRead(300 * time.Millisecond)
		if err != nil {
			return
		}
		if m[0] == "EVENT" {
			cl.t.Fatalf("an event arrived that should not have: %v", m)
		}
	}
}

func signerEnv(t *testing.T, on bool) *env {
	e := newEnv(t, testConfig(), 0)
	e.gate.Lane = &Lane{Cfg: DefaultLaneConfig()}
	if on {
		e.gate.Signers = &Signers{Cfg: DefaultSignerConfig()}
	}
	return e
}

// A web page asks a member's signer app to sign, and the app answers. Both
// write with keys of the moment. The app answered the relay's AUTH with its
// owner's key, the page is nobody's: the page's request gets through
// because a member's signer listens for it, the answer as a member's write.
// None of it is stored, and the member pays for what its signer was sent.
func TestSignerMessagesToAMembersSigner(t *testing.T) {
	meter := &testMeter{}
	e := newEnvWith(t, testConfig(), 0, func(_ *khatru.Relay, g *Gate) {
		g.Meter = meter
		g.Lane = &Lane{Cfg: DefaultLaneConfig()}
		g.Signers = &Signers{Cfg: DefaultSignerConfig()}
	})
	pageKey, appKey := nostr.Generate(), nostr.Generate()
	page, app := e.dial(), e.dial()
	page.listen(nostr.GetPublicKey(pageKey))
	app.listen(nostr.GetPublicKey(appKey)) // a signer subscribes right away, and signs in when the challenge is answered
	app.auth(e.member)

	served := meter.served.Load()
	ask := signerNote(pageKey, 300, nostr.GetPublicKey(appKey))
	if ok, msg := page.publishEvent(ask); !ok {
		t.Fatalf("the page's request to a member's signer: %s", msg)
	}
	app.got(ask.ID)
	if got := meter.served.Load() - served; got != int64(EventSize(ask)) || *meter.who.Load() != nostr.GetPublicKey(e.member) {
		t.Fatalf("the member was billed %d bytes for its signer's message of %d", got, EventSize(ask))
	}
	answer := signerNote(appKey, 300, nostr.GetPublicKey(pageKey))
	if ok, msg := app.publishEvent(answer); !ok {
		t.Fatalf("the signer's answer: %s", msg)
	}
	page.got(answer.ID)

	// what names several receivers, or none, is no remote signer message.
	// The answer is the one any write of a connection that did not sign in
	// gets, not the lane's: this is no note.
	other := nostr.GetPublicKey(nostr.Generate())
	for name, ev := range map[string]nostr.Event{"two receivers": signerNote(pageKey, 300, nostr.GetPublicKey(appKey), other), "no receiver": signerNote(pageKey, 300)} {
		if ok, msg := page.publishEvent(ev); ok || !strings.HasPrefix(msg, "auth-required: members must authenticate") {
			t.Fatalf("%s: ok=%v %q", name, ok, msg)
		}
	}
	app.nothing()

	reader := e.dial()
	reader.auth(e.member)
	if n, _ := reader.req("stored", map[string]any{"kinds": []int{24133}}); n != 0 {
		t.Fatalf("%d remote signer messages were stored", n)
	}
	if s := &e.gate.Signers.Stats; s.Carried.Load() != 1 || s.NoSigner.Load() != 2 {
		t.Fatalf("carried=%d no-signer=%d, want 1 and 2", s.Carried.Load(), s.NoSigner.Load())
	}

	// the signer stops listening, or is gone: nothing is carried to its key any more
	app.send("CLOSE", "signer")
	waitFor(t, "the subscription to end", func() bool {
		_, ok := e.gate.signerOf(ask)
		return !ok
	})
	if ok, msg := page.publishEvent(signerNote(pageKey, 301, nostr.GetPublicKey(appKey))); ok || !strings.HasPrefix(msg, "auth-required:") {
		t.Fatalf("to a signer that stopped listening: ok=%v %q", ok, msg)
	}
}

// Only a member's signer opens the way: not a stranger's, whose key the
// relay refused, not a member that reads signer messages in general, and
// not another kind of message a member listens for.
func TestSignerMessagesToNobodysSigner(t *testing.T) {
	e := signerEnv(t, true)
	pageKey, appKey := nostr.Generate(), nostr.Generate()
	page := e.dial()
	page.listen(nostr.GetPublicKey(pageKey))
	ask := func(n int) nostr.Event { return signerNote(pageKey, 300+n, nostr.GetPublicKey(appKey)) }
	refused := func(what string, ev nostr.Event) {
		t.Helper()
		if ok, msg := page.publishEvent(ev); ok || !strings.HasPrefix(msg, "auth-required:") {
			t.Fatalf("%s: ok=%v %q", what, ok, msg)
		}
	}

	// a stranger's signer
	stranger := e.dial()
	stranger.listen(nostr.GetPublicKey(appKey))
	refused("to a signer that did not sign in", ask(0))
	stranger.refusedAuth(nostr.Generate())
	refused("to a signer whose key is no member's", ask(1))
	if ok, msg := stranger.publishEvent(signerNote(appKey, 300, nostr.GetPublicKey(pageKey))); ok || !strings.HasPrefix(msg, "restricted:") {
		t.Fatalf("a stranger's signer answering: ok=%v %q", ok, msg)
	}
	stranger.nothing()
	stranger.c.Close()

	// a member that reads signer messages, but not as this key's signer
	for name, filter := range map[string]map[string]any{
		"all of the kind":         {"kinds": []int{24133}, "limit": 0},
		"all that name the key":   {"#p": []string{nostr.GetPublicKey(appKey).Hex()}, "limit": 0},
		"the kind to another key": {"kinds": []int{24133}, "#p": []string{nostr.GetPublicKey(nostr.Generate()).Hex()}, "limit": 0},
	} {
		member := e.dial()
		member.auth(e.member)
		if n, reason := member.req("s", filter); n != 0 || reason != "" {
			t.Fatalf("%s: %d %q", name, n, reason)
		}
		refused("while a member listens for "+name, ask(len(name)))
		member.c.Close()
	}

	// another ephemeral kind that a member does listen for, key and all, in
	// one subscription with the signer messages. It is no signer message, so
	// it is the lane's to refuse.
	member := e.dial()
	member.auth(e.member)
	if n, reason := member.req("s", map[string]any{"kinds": []int{24133, 20001}, "#p": []string{nostr.GetPublicKey(appKey).Hex()}, "limit": 0}); n != 0 || reason != "" {
		t.Fatalf("listening for kinds 24133 and 20001: %d %q", n, reason)
	}
	typing := ask(0)
	typing.Kind = 20001
	typing.Sign(pageKey)
	if ok, msg := page.publishEvent(typing); ok || !strings.HasPrefix(msg, "restricted: non-members may only post short replies") {
		t.Fatalf("another ephemeral kind: ok=%v %q", ok, msg)
	}
	member.nothing()
	if got := e.gate.Signers.Stats.Carried.Load(); got != 0 {
		t.Fatalf("%d messages were carried", got)
	}
}

// Without Signers the relay is as it was: nothing from a connection that is
// not signed in reaches a member's signer, and the signer's own messages
// pass as a member's.
func TestSignerMessagesWithoutTheRule(t *testing.T) {
	e := signerEnv(t, false)
	pageKey, appKey := nostr.Generate(), nostr.Generate()
	page, app := e.dial(), e.dial()
	page.listen(nostr.GetPublicKey(pageKey))
	app.auth(e.member)
	app.listen(nostr.GetPublicKey(appKey))
	answer := signerNote(appKey, 300, nostr.GetPublicKey(pageKey))
	if ok, msg := app.publishEvent(answer); !ok {
		t.Fatalf("the signer's own message: %s", msg)
	}
	page.got(answer.ID)
	if ok, msg := page.publishEvent(signerNote(pageKey, 300, nostr.GetPublicKey(appKey))); ok || !strings.HasPrefix(msg, "restricted:") {
		t.Fatalf("a request to a member's signer: ok=%v %q", ok, msg)
	}
	app.nothing()
}

// Under strain the strangers' ways in close first, this one too. What a
// connection signed in as a member sends is never counted against a cap.
func TestSignerMessagesUnderStrainAndSignedIn(t *testing.T) {
	e := signerEnv(t, true)
	e.gate.Signers.Cfg.PerMember, e.gate.Signers.Cfg.IPShare = 1000, 0 // one message of 300 bytes of content, not two
	pageKey, appKey := nostr.Generate(), nostr.Generate()
	page, app := e.dial(), e.dial()
	page.listen(nostr.GetPublicKey(pageKey))
	app.auth(e.member)
	app.listen(nostr.GetPublicKey(appKey))
	for i := range 5 {
		if ok, msg := app.publishEvent(signerNote(appKey, 300+i, nostr.GetPublicKey(pageKey))); !ok {
			t.Fatalf("the signed-in signer's message %d: %s", i, msg)
		}
	}
	if s := &e.gate.Signers.Stats; s.Carried.Load() != 0 || s.MemberCap.Load() != 0 {
		t.Fatalf("carried=%d member-cap=%d: a signed-in member's messages were counted", s.Carried.Load(), s.MemberCap.Load())
	}
	if ok, msg := page.publishEvent(signerNote(pageKey, 300, nostr.GetPublicKey(appKey))); !ok {
		t.Fatalf("the first request: %s", msg)
	}
	if ok, msg := page.publishEvent(signerNote(pageKey, 301, nostr.GetPublicKey(appKey))); ok || !strings.HasPrefix(msg, "rate-limited:") {
		t.Fatalf("a request past the member's hour: ok=%v %q", ok, msg)
	}
	e.gate.Signers.Cfg.PerMember = 1 << 30
	// each of the two ways the relay closes to strangers closes this one
	e.gate.setLimit(0)
	if ok, msg := e.dial().publishEvent(signerNote(pageKey, 302, nostr.GetPublicKey(appKey))); ok || !strings.HasPrefix(msg, "auth-required:") {
		t.Fatalf("a stranger's request with no room for strangers: ok=%v %q", ok, msg)
	}
	e.gate.setLimit(1000)
	if ok, msg := e.dial().publishEvent(signerNote(pageKey, 303, nostr.GetPublicKey(appKey))); !ok {
		t.Fatalf("a stranger's request with room again: %s", msg)
	}
	e.load.Force(1) // strained, the allotment as it was
	if ok, msg := e.dial().publishEvent(signerNote(pageKey, 304, nostr.GetPublicKey(appKey))); ok || !strings.HasPrefix(msg, "auth-required:") {
		t.Fatalf("a stranger's request under strain: ok=%v %q", ok, msg)
	}
	e.strain() // which also sheds the page's connection
	// the page is gone with the strangers, so nobody listens: that, and not a refusal, is the answer
	if ok, msg := app.publishEvent(signerNote(appKey, 310, nostr.GetPublicKey(pageKey))); !ok && !strings.HasPrefix(msg, "mute:") {
		t.Fatalf("the signed-in signer under strain: %s", msg)
	}
}

// bans is a member set that also bans keys.
type bans struct {
	StaticMembers
	banned nostr.PubKey
}

func (b bans) Banned(pk nostr.PubKey) bool { return pk == b.banned }

// Each member pays for its own signer and has its own hour; a banned key
// reaches no signer; and whoever is turned away is counted against the
// address all the same.
func TestSignerMessagesEachMembersOwn(t *testing.T) {
	meter := &testMeter{}
	e := newEnvWith(t, testConfig(), 0, func(_ *khatru.Relay, g *Gate) {
		g.Meter = meter
		g.Signers = &Signers{Cfg: DefaultSignerConfig()}
	})
	second, banned := nostr.Generate(), nostr.Generate()
	members := e.gate.members.(StaticMembers)
	members[nostr.GetPublicKey(second)] = T2
	e.gate.members = bans{members, nostr.GetPublicKey(banned)}
	pageKey, appA, appB := nostr.Generate(), nostr.Generate(), nostr.Generate()
	note := signerNote(pageKey, 300, nostr.GetPublicKey(appA))
	e.gate.Signers.Cfg.PerMember, e.gate.Signers.Cfg.IPShare = EventSize(note)+10, 0 // one message an hour each
	page, a, b := e.dial(), e.dial(), e.dial()
	a.auth(e.member)
	a.listen(nostr.GetPublicKey(appA))
	b.auth(second)
	b.listen(nostr.GetPublicKey(appB))

	if ok, msg := page.publishEvent(signerNote(banned, 300, nostr.GetPublicKey(appA))); ok || !strings.HasPrefix(msg, "blocked:") {
		t.Fatalf("a banned key to a member's signer: ok=%v %q", ok, msg)
	}
	if ok, msg := page.publishEvent(note); !ok {
		t.Fatalf("to the first member's signer: %s", msg)
	}
	a.got(note.ID)
	if who := meter.who.Load(); who == nil || *who != nostr.GetPublicKey(e.member) {
		t.Fatal("the first member was not the one billed")
	}
	if ok, msg := page.publishEvent(signerNote(pageKey, 301, nostr.GetPublicKey(appA))); ok || !strings.HasPrefix(msg, "rate-limited: this signer") {
		t.Fatalf("a second message in the first member's hour: ok=%v %q", ok, msg)
	}
	toB := signerNote(pageKey, 300, nostr.GetPublicKey(appB))
	if ok, msg := page.publishEvent(toB); !ok {
		t.Fatalf("to the second member's signer, whose hour is its own: %s", msg)
	}
	b.got(toB.ID)
	if who := meter.who.Load(); who == nil || *who != nostr.GetPublicKey(second) {
		t.Fatal("the second member was not the one billed")
	}

	// what is turned away counts for the address too: the walk through the
	// subscriptions is not to be had for free
	e.gate.Signers.Cfg.PerIP = 5 // three were tried: the banned key's never got this far
	nobody := nostr.GetPublicKey(nostr.Generate())
	for i := range 2 {
		if ok, msg := page.publishEvent(signerNote(pageKey, 310+i, nobody)); ok || !strings.HasPrefix(msg, "auth-required:") {
			t.Fatalf("to nobody's signer, %d: ok=%v %q", i, ok, msg)
		}
	}
	if ok, msg := page.publishEvent(signerNote(pageKey, 320, nobody)); ok || !strings.HasPrefix(msg, "rate-limited: too many remote signer messages from this address") {
		t.Fatalf("a sixth try from one address: ok=%v %q", ok, msg)
	}
	if st := &e.gate.Signers.Stats; st.Carried.Load() != 2 || st.MemberCap.Load() != 1 || st.NoSigner.Load() != 2 || st.IPCap.Load() != 1 {
		t.Fatalf("carried=%d member-cap=%d no-signer=%d ip-cap=%d, want 2 1 2 1", st.Carried.Load(), st.MemberCap.Load(), st.NoSigner.Load(), st.IPCap.Load())
	}
}

func TestSignersCaps(t *testing.T) {
	sk := nostr.Generate()
	member, other := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	now := time.Unix(1_800_000_000, 0)
	now = now.Add(-time.Duration(now.Unix()%3600) * time.Second) // the start of an hour
	in := signerNote(sk, 100, nostr.GetPublicKey(nostr.Generate()))
	size := EventSize(in)

	// the size cap, at its edge
	s := &Signers{Cfg: SignerConfig{MaxBytes: size, PerMember: 1 << 30}}
	if ok, msg := s.take(in, "1.1.1.1", member, now); !ok {
		t.Fatalf("a message of the largest size: %q", msg)
	}
	if ok, msg := s.take(signerNote(sk, 101, member), "1.1.1.1", member, now); ok || !strings.HasPrefix(msg, "restricted:") {
		t.Fatalf("one byte more: ok=%v %q", ok, msg)
	}

	// one address, per minute; an IPv6 address is its /64
	s = &Signers{Cfg: SignerConfig{PerIP: 3}}
	for i := range 3 {
		if !s.allow("1.1.1.1", now) {
			t.Fatalf("try %d from one address", i)
		}
	}
	if s.allow("1.1.1.1", now.Add(59*time.Second)) {
		t.Fatal("a fourth try in the same minute")
	}
	if !s.allow("2.2.2.2", now.Add(59*time.Second)) || !s.allow("1.1.1.1", now.Add(60*time.Second)) {
		t.Fatal("another address, or the next minute, was held back")
	}
	now6 := now.Add(time.Hour)
	for i, ip := range []string{"2001:db8:1:2::1", "2001:db8:1:2:ffff::9", "2001:db8:1:2::3"} {
		if !s.allow(ip, now6) {
			t.Fatalf("try %d from one /64", i)
		}
	}
	if s.allow("2001:db8:1:2:aaaa:bbbb:cccc:dddd", now6) {
		t.Fatal("a fourth address of one /64 got another try")
	}
	if !s.allow("2001:db8:1:3::1", now6) || !s.allow("::ffff:3.3.3.3", now6) {
		t.Fatal("another /64, or an IPv4 address written as IPv6, was held back")
	}
	if got := s.Stats.IPCap.Load(); got != 2 {
		t.Fatalf("ip-cap count %d, want 2", got)
	}

	// one member, per hour, in bytes, from whatever address
	s = &Signers{Cfg: SignerConfig{MaxBytes: 64000, PerMember: 3 * size}}
	for i := range 3 {
		if ok, msg := s.take(in, "1.1.1."+string(rune('1'+i)), member, now); !ok {
			t.Fatalf("message %d for one member: %q", i, msg)
		}
	}
	if ok, msg := s.take(in, "9.9.9.9", member, now.Add(59*time.Minute)); ok || !strings.HasPrefix(msg, "rate-limited: this signer") {
		t.Fatalf("past the member's hour: ok=%v %q", ok, msg)
	}
	if ok, msg := s.take(in, "9.9.9.9", other, now.Add(59*time.Minute)); !ok {
		t.Fatalf("another member in that hour: %q", msg)
	}
	if ok, msg := s.take(in, "9.9.9.9", member, now.Add(time.Hour)); !ok {
		t.Fatalf("the next hour: %q", msg)
	}
	if st := &s.Stats; st.MemberCap.Load() != 1 || st.Carried.Load() != 5 {
		t.Fatalf("member-cap=%d carried=%d, want 1 and 5", st.MemberCap.Load(), st.Carried.Load())
	}

	// one address gets a share of a member's hour: it cannot use it up alone
	s = &Signers{Cfg: SignerConfig{MaxBytes: 64000, PerMember: 4 * size, IPShare: 0.5}}
	for i := range 2 {
		if ok, msg := s.take(in, "2001:db8::1", member, now); !ok {
			t.Fatalf("message %d inside the address's share: %q", i, msg)
		}
	}
	if ok, msg := s.take(in, "2001:db8::2", member, now); ok || !strings.HasPrefix(msg, "rate-limited: this address") {
		t.Fatalf("past the share, from the same /64: ok=%v %q", ok, msg)
	}
	if ok, msg := s.take(in, "2001:db8::1", other, now); !ok {
		t.Fatalf("the same address to another member: %q", msg)
	}
	for i := range 2 {
		if ok, msg := s.take(in, "5.5.5.5", member, now); !ok {
			t.Fatalf("message %d from another address, in what the first left: %q", i, msg)
		}
	}
	if ok, msg := s.take(in, "6.6.6.6", member, now); ok || !strings.HasPrefix(msg, "rate-limited: this signer") {
		t.Fatalf("past the member's hour, from a third address: ok=%v %q", ok, msg)
	}
	if ok, msg := s.take(in, "2001:db8::1", member, now.Add(time.Hour)); !ok {
		t.Fatalf("the share starts over with the hour: %q", msg)
	}
	if st := &s.Stats; st.ShareCap.Load() != 1 || st.MemberCap.Load() != 1 {
		t.Fatalf("share-cap=%d member-cap=%d, want 1 and 1", st.ShareCap.Load(), st.MemberCap.Load())
	}

	// Deliver: the address is counted before anybody looks for a signer
	s = &Signers{Cfg: SignerConfig{MaxBytes: 64000, PerIP: 2, PerMember: 1 << 30}}
	looked := 0
	find := func(found bool) func(nostr.Event) (nostr.PubKey, bool) {
		return func(nostr.Event) (nostr.PubKey, bool) { looked++; return member, found }
	}
	if ok, msg := s.Deliver(in, "1.1.1.1", now, find(false)); ok || msg != "" {
		t.Fatalf("for nobody's signer: ok=%v %q, want neither", ok, msg)
	}
	if ok, msg := s.Deliver(in, "1.1.1.1", now, find(true)); !ok {
		t.Fatalf("for a member's signer: %q", msg)
	}
	if ok, msg := s.Deliver(in, "1.1.1.1", now, find(true)); ok || !strings.HasPrefix(msg, "rate-limited: too many") || looked != 2 {
		t.Fatalf("a third try: ok=%v %q, looked for a signer %d times", ok, msg, looked)
	}
}

func TestSignerMessageReceiver(t *testing.T) {
	sk := nostr.Generate()
	a, b := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	if pk, ok := receiver(signerNote(sk, 1, a)); !ok || pk != a {
		t.Fatal("one receiver was not found")
	}
	bad := signerNote(sk, 1)
	bad.Tags = nostr.Tags{{"p", "nonsense"}}
	also := signerNote(sk, 1, a)
	also.Tags = append(also.Tags, nostr.Tag{"e", strings.Repeat("0", 64)}, nostr.Tag{"p"})
	if pk, ok := receiver(also); !ok || pk != a {
		t.Fatal("other tags hid the receiver")
	}
	mixed := signerNote(sk, 1, a)
	mixed.Tags = append(mixed.Tags, nostr.Tag{"p", "nonsense"})
	for name, ev := range map[string]nostr.Event{"none": signerNote(sk, 1), "two": signerNote(sk, 1, a, b), "twice the one": signerNote(sk, 1, a, a), "no key": bad, "a key and no key": mixed} {
		if _, ok := receiver(ev); ok {
			t.Errorf("%s: taken for a message with one receiver", name)
		}
	}
}
