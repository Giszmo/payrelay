package watch

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip04"
	"fiatjaf.com/nostr/nip44"
	ws "github.com/coder/websocket"
)

// fake is a relay as far as the watcher needs one.
type fake struct {
	t   *testing.T
	url string

	mu     sync.Mutex
	events []nostr.Event
	// auth: "" serves everybody; "closed" closes a question with
	// auth-required until the key signed in; "quiet" ends it with nothing.
	auth string
	// hello: the challenge comes with the connection, not with the refusal.
	hello bool
	// before is sent ahead of every answer, sub is the id as it came.
	before func(send func(string), sub string)
	silent bool

	authed atomic.Value // hex key of the last AUTH that was taken
	reqs   atomic.Int64
}

const binary = "\x00binary:"

func newFake(t *testing.T, events ...nostr.Event) *fake {
	f := &fake{t: t, events: events}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	f.url = "ws" + strings.TrimPrefix(srv.URL, "http")
	return f
}

func (f *fake) add(events ...nostr.Event) {
	f.mu.Lock()
	f.events = append(f.events, events...)
	f.mu.Unlock()
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	c, err := ws.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)
	ctx := r.Context()
	send := func(m string) {
		if bin, ok := strings.CutPrefix(m, binary); ok {
			c.Write(ctx, ws.MessageBinary, []byte(bin))
			return
		}
		c.Write(ctx, ws.MessageText, []byte(m))
	}
	const challenge = "guess-me"
	signedIn := false
	if f.hello {
		send(`["AUTH","` + challenge + `"]`)
	}
	for {
		_, msg, err := c.Read(ctx)
		if err != nil {
			return
		}
		var parts []json.RawMessage
		if json.Unmarshal(msg, &parts) != nil || len(parts) < 2 {
			continue
		}
		switch string(parts[0]) {
		case `"AUTH"`:
			var e nostr.Event
			if json.Unmarshal(parts[1], &e) != nil {
				continue
			}
			ok := e.Kind == 22242 && e.CheckID() && e.VerifySignature() &&
				e.Tags.Find("challenge") != nil && e.Tags.Find("challenge")[1] == challenge &&
				e.Tags.Find("relay") != nil && e.Tags.Find("relay")[1] == f.url
			if ok {
				signedIn = true
				f.authed.Store(e.PubKey.Hex())
			}
			send(fmt.Sprintf(`["OK","%s",%v,""]`, e.ID.Hex(), ok))
		case `"REQ"`:
			f.reqs.Add(1)
			if f.silent {
				continue
			}
			sub := string(parts[1])
			var filters []nostr.Filter
			for _, p := range parts[2:] {
				var fl nostr.Filter
				if json.Unmarshal(p, &fl) == nil {
					filters = append(filters, fl)
				}
			}
			if f.before != nil {
				f.before(send, sub)
			}
			if f.auth == "closed" && !signedIn {
				send(`["CLOSED",` + sub + `,"auth-required: sign in to read that"]`)
				if !f.hello {
					send(`["AUTH","` + challenge + `"]`)
				}
				continue
			}
			f.mu.Lock()
			events := append([]nostr.Event(nil), f.events...)
			f.mu.Unlock()
			for _, e := range events {
				if f.auth == "quiet" && !signedIn {
					break
				}
				for _, fl := range filters {
					if fl.Matches(e) {
						j, _ := json.Marshal(e)
						send(`["EVENT",` + sub + `,` + string(j) + `]`)
						break
					}
				}
			}
			send(`["EOSE",` + sub + `]`)
			if f.auth == "quiet" && !signedIn && !f.hello {
				send(`["AUTH","` + challenge + `"]`)
			}
		}
	}
}

// keys of a test: the relay's, and people who write to it.
var (
	relaySK = nostr.Generate()
	relayPK = relaySK.Public()
)

func signed(t *testing.T, sk nostr.SecretKey, kind nostr.Kind, at int64, content string, tags ...nostr.Tag) nostr.Event {
	t.Helper()
	e := nostr.Event{Kind: kind, CreatedAt: nostr.Timestamp(at), Content: content, Tags: nostr.Tags(tags)}
	if e.Tags == nil {
		e.Tags = nostr.Tags{}
	}
	if err := e.Sign(sk); err != nil {
		t.Fatal(err)
	}
	return e
}

func toRelay() nostr.Tag { return nostr.Tag{"p", relayPK.Hex()} }

// wrapped is a gift wrap to the relay's key: a seal signed by sealSK around
// a message that says it is from author.
func wrapped(t *testing.T, sealSK nostr.SecretKey, author nostr.PubKey, kind int, at int64, text string) nostr.Event {
	t.Helper()
	rumor, _ := json.Marshal(map[string]any{"pubkey": author.Hex(), "kind": kind, "created_at": at, "content": text,
		"tags": [][]string{{"p", relayPK.Hex()}}})
	key, err := nip44.GenerateConversationKey(relayPK, sealSK)
	if err != nil {
		t.Fatal(err)
	}
	c, err := nip44.Encrypt(string(rumor), key)
	if err != nil {
		t.Fatal(err)
	}
	seal := signed(t, sealSK, nostr.KindSeal, at, c)
	once := nostr.Generate()
	if key, err = nip44.GenerateConversationKey(relayPK, once); err != nil {
		t.Fatal(err)
	}
	sj, _ := json.Marshal(seal)
	if c, err = nip44.Encrypt(string(sj), key); err != nil {
		t.Fatal(err)
	}
	return signed(t, once, kindWrap, at, c, toRelay())
}

func dm4(t *testing.T, sk nostr.SecretKey, at int64, text string) nostr.Event {
	t.Helper()
	secret, err := nip04.ComputeSharedSecret(relayPK, sk)
	if err != nil {
		t.Fatal(err)
	}
	c, err := nip04.Encrypt(text, secret)
	if err != nil {
		t.Fatal(err)
	}
	return signed(t, sk, kindDM, at, c, toRelay())
}

// rec is what a watcher's hooks were called with.
type rec struct {
	mu      sync.Mutex
	private []string // "hex text"
	reports []string // hex
	alerts  []string
}

func (r *rec) get() (private, reports, alerts []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.private...), append([]string(nil), r.reports...), append([]string(nil), r.alerts...)
}

var t0 = time.Unix(1_800_000_000, 0)

// watcher makes one on the given relays, with its state in dir, at t0.
func watcher(t *testing.T, dir string, r *rec, relays ...*fake) *Watcher {
	t.Helper()
	w := &Watcher{Path: filepath.Join(dir, "watch.json"), Every: time.Minute, Wait: 2 * time.Second,
		Now: func() time.Time { return t0 }}
	w.Keyed(relaySK)
	for _, f := range relays {
		w.Relays = append(w.Relays, f.url)
	}
	w.Alert = func(text string) { r.mu.Lock(); r.alerts = append(r.alerts, text); r.mu.Unlock() }
	w.OnPrivate = func(from nostr.PubKey, text string) {
		r.mu.Lock()
		r.private = append(r.private, from.Hex()+" "+text)
		r.mu.Unlock()
	}
	w.OnReport = func(from nostr.PubKey) { r.mu.Lock(); r.reports = append(r.reports, from.Hex()); r.mu.Unlock() }
	if err := w.Load(); err != nil {
		t.Fatal(err)
	}
	return w
}

func at(d time.Duration) int64 { return t0.Add(d).Unix() }

func TestEverythingNewIsHandledOnceAlsoAfterARestart(t *testing.T) {
	a, b, c := nostr.Generate(), nostr.Generate(), nostr.Generate()
	wrap := wrapped(t, a, a.Public(), 14, at(-time.Hour), "thanks, how do I add it?")
	old := dm4(t, b, at(-2*time.Hour), "stop")
	note := signed(t, b, kindNote, at(-3*time.Hour), "nice relay", toRelay())
	report := signed(t, c, kindReport, at(-4*time.Hour), "unsolicited", nostr.Tag{"p", relayPK.Hex(), "spam"})
	like := signed(t, c, kindReaction, at(-5*time.Hour), "+", toRelay())
	muted := signed(t, a, kindMutes, at(-6*time.Hour), "", nostr.Tag{"p", nostr.Generate().Public().Hex()}, toRelay())
	one, two := newFake(t, wrap, old, note, report, like, muted), newFake(t, wrap, note, report, muted)
	dir := t.TempDir()
	var r rec
	w := watcher(t, dir, &r, one, two)
	w.Told = func(pk nostr.PubKey) bool { return pk == a.Public() || pk == c.Public() }
	w.Pass(context.Background())

	private, reports, alerts := r.get()
	wantPrivate := []string{b.Public().Hex() + " stop", a.Public().Hex() + " thanks, how do I add it?"}
	if fmt.Sprint(private) != fmt.Sprint(wantPrivate) {
		t.Errorf("private messages handed on: %q, want %q", private, wantPrivate)
	}
	if fmt.Sprint(reports) != fmt.Sprint([]string{c.Public().Hex(), a.Public().Hex()}) {
		t.Errorf("reports handed on: %v, want the reporter and the muter once each", reports)
	}
	if len(alerts) != 1 {
		t.Fatalf("%d messages to the admin, want 1: %q", len(alerts), alerts)
	}
	// nobody looks names up here: every key is its short npub
	sa, sb, sc := short(a.Public().Hex()), short(b.Public().Hex()), short(c.Public().Hex())
	for _, want := range []string{"5 new for the relay's key", `REPORT for spam by a key the relay wrote to, ` + sc + `: "unsolicited"`,
		"MUTED by a key the relay wrote to, " + sa + ": its public mute list", `private message from a key the relay wrote to, ` + sa + `: "thanks, how do I add it?"`,
		`old-style private message from ` + sb + `: "stop"`, `public note by ` + sb + `: "nice relay" nostr:nevent1`} {
		if !strings.Contains(alerts[0], want) {
			t.Errorf("the message to the admin lacks %q:\n%s", want, alerts[0])
		}
	}
	if len([]rune(sa)) != 14 || !strings.HasPrefix(sa, "npub1") || !strings.Contains(sa, "…") {
		t.Errorf("a short npub reads %q", sa)
	}
	if full := npub(a.Public().Hex()); strings.Contains(alerts[0], full) {
		t.Errorf("the message to the admin spells a whole npub out:\n%s", alerts[0])
	}
	if i, j := strings.Index(alerts[0], "REPORT"), strings.Index(alerts[0], "public note"); i < 0 || j < i {
		t.Errorf("the report is not ahead of the note:\n%s", alerts[0])
	}
	want := "private messages=2 (1 from keys we wrote to) public notes=1 reactions=1 reports=1 by 1 keys (1 we wrote to) mute lists=1 (1)"
	if got := w.Line(); got != want {
		t.Errorf("counts:\n got %s\nwant %s", got, want)
	}
	if all, told := w.Reported(24 * time.Hour); all != 2 || told != 2 {
		t.Errorf("reported within a day: %d, %d of them told, want 2 and 2", all, told)
	}
	if all, _ := w.Reported(5 * time.Hour); all != 1 {
		t.Errorf("reported within five hours: %d, want 1 (the mute list is older)", all)
	}

	// a second pass, and one after a restart, find nothing new
	w.Pass(context.Background())
	w2 := watcher(t, dir, &r, one, two)
	w2.Now = func() time.Time { return t0.Add(2 * time.Hour) }
	w2.Pass(context.Background())
	private, reports, alerts = r.get()
	if len(private) != 2 || len(reports) != 2 || len(alerts) != 1 {
		t.Errorf("after a second pass and a restart: %d private, %d reports, %d alerts; want 2, 2, 1", len(private), len(reports), len(alerts))
	}
	if got := w2.Line(); !strings.HasPrefix(got, "private messages=2 (") || !strings.Contains(got, "reports=1 by 1 keys") {
		t.Errorf("counts after a restart: %s", got)
	}
}

func TestNobodySpeaksInAnothersName(t *testing.T) {
	victim, liar := nostr.Generate(), nostr.Generate()
	// the liar's seal around a message that names the victim as its author
	forged := wrapped(t, liar, victim.Public(), 14, at(-time.Hour), "stop")
	if from, text, ok := unwrap(relaySK, forged); ok {
		t.Fatalf("a message in the victim's name was read as from %s: %q", from.Hex(), text)
	}
	// a seal that says it is the victim's, signed by the liar
	rumor, _ := json.Marshal(map[string]any{"pubkey": victim.Public().Hex(), "kind": 14, "content": "stop", "tags": [][]string{}})
	key, _ := nip44.GenerateConversationKey(relayPK, liar)
	c, _ := nip44.Encrypt(string(rumor), key)
	seal := signed(t, liar, nostr.KindSeal, at(-time.Hour), c)
	seal.PubKey = victim.Public()
	once := nostr.Generate()
	key, _ = nip44.GenerateConversationKey(relayPK, once)
	sj, _ := json.Marshal(seal)
	c, _ = nip44.Encrypt(string(sj), key)
	stolen := signed(t, once, kindWrap, at(-time.Hour), c, toRelay())
	if _, _, ok := unwrap(relaySK, stolen); ok {
		t.Fatalf("a seal the victim never signed was read")
	}
	// a seal with the victim's words that the victim's key did not sign:
	// nothing but the signature tells it from a real one
	key, _ = nip44.GenerateConversationKey(relayPK, victim)
	c, _ = nip44.Encrypt(string(rumor), key)
	unsignedSeal := signed(t, victim, nostr.KindSeal, at(-time.Hour), c)
	unsignedSeal.Sig = signed(t, liar, nostr.KindSeal, at(-time.Hour), c).Sig
	key, _ = nip44.GenerateConversationKey(relayPK, once)
	sj, _ = json.Marshal(unsignedSeal)
	c, _ = nip44.Encrypt(string(sj), key)
	if _, _, ok := unwrap(relaySK, signed(t, once, kindWrap, at(-time.Hour), c, toRelay())); ok {
		t.Fatalf("a seal with a signature that is not the victim's was read")
	}
	// an old-style message whose pubkey was swapped for the victim's
	swapped := dm4(t, liar, at(-time.Hour), "stop")
	swapped.PubKey = victim.Public()
	// and an honest one from the liar itself, which counts, as the liar's
	honest := wrapped(t, liar, liar.Public(), 14, at(-time.Hour), "stop")

	var r rec
	w := watcher(t, t.TempDir(), &r, newFake(t, forged, stolen, swapped, honest))
	w.Pass(context.Background())
	private, _, _ := r.get()
	if len(private) != 1 || private[0] != liar.Public().Hex()+" stop" {
		t.Errorf("handed on: %q, want only the liar's own message", private)
	}
}

func TestOnlyMessagesCount(t *testing.T) {
	a := nostr.Generate()
	if _, _, ok := unwrap(relaySK, wrapped(t, a, a.Public(), 1, at(0), "a public note in a wrap")); ok {
		t.Error("a kind 1 in a wrap was read as a private message")
	}
	if _, text, ok := unwrap(relaySK, wrapped(t, a, a.Public(), 15, at(0), "https://example.com/f")); !ok || text != "file: https://example.com/f" {
		t.Errorf("a file message: %q, %v", text, ok)
	}
	// rubbish where the ciphertext should be never ends the process
	for _, c := range []string{"", "x", strings.Repeat("A", 200), "AAAA?iv=AAAA", "AAAAAAAAAAAAAAAAAAAAAA==?iv=AAAAAAAAAAAAAAAAAAAAAA==", "AAA=?iv=AAAAAAAAAAAAAAAAAAAAAA=="} {
		e := signed(t, a, kindWrap, at(0), c, toRelay())
		if _, _, ok := unwrap(relaySK, e); ok {
			t.Errorf("wrap %q was read", c)
		}
		e = signed(t, a, kindDM, at(0), c, toRelay())
		open4(relaySK, e) // whatever it says, it must come back
	}
}

func TestARelayThatAsksWhoReadsGetsAnAUTH(t *testing.T) {
	a := nostr.Generate()
	for _, tc := range []struct {
		auth  string
		hello bool
	}{{"closed", true}, {"closed", false}, {"quiet", true}} {
		wrap := wrapped(t, a, a.Public(), 14, at(-time.Hour), "hello")
		f := newFake(t, wrap)
		f.auth, f.hello = tc.auth, tc.hello
		var r rec
		w := watcher(t, t.TempDir(), &r, f)
		w.Pass(context.Background())
		private, _, _ := r.get()
		if len(private) != 1 {
			t.Errorf("auth=%s hello=%v: %d messages read, want 1", tc.auth, tc.hello, len(private))
		}
		if got, _ := f.authed.Load().(string); got != relayPK.Hex() {
			t.Errorf("auth=%s hello=%v: signed in as %q, want the relay's key", tc.auth, tc.hello, got)
		}
		// without a key to sign with, such a relay gives nothing, and the pass ends
		var r2 rec
		w2 := watcher(t, t.TempDir(), &r2, f)
		w2.Sign = nil
		start := time.Now()
		w2.Pass(context.Background())
		if private, _, _ := r2.get(); tc.auth == "closed" && len(private) != 0 {
			t.Errorf("auth=%s: read %d messages without signing in", tc.auth, len(private))
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("auth=%s hello=%v: a pass without AUTH took %s", tc.auth, tc.hello, d)
		}
	}
}

func TestARelayCanOnlyHideNeverInvent(t *testing.T) {
	a, toldKey := nostr.Generate(), nostr.Generate()
	good := signed(t, a, kindNote, at(-time.Hour), "real", toRelay())
	// a report "by" a key the relay wrote to, with a signature that is not its
	forgedReport := signed(t, a, kindReport, at(-time.Hour), "spam!", nostr.Tag{"p", relayPK.Hex(), "spam"})
	forgedReport.PubKey = toldKey.Public()
	badID := signed(t, a, kindNote, at(-time.Hour), "changed afterwards", toRelay())
	badID.Content = "something else"
	notForUs := signed(t, a, kindNote, at(-time.Hour), "about somebody else", nostr.Tag{"p", a.Public().Hex()})
	otherKind := signed(t, a, 30023, at(-time.Hour), "an article", toRelay())
	future := signed(t, a, kindNote, at(48*time.Hour), "from the day after tomorrow", toRelay())
	own := signed(t, relaySK, kindNote, at(-time.Hour), "the relay talking to itself", toRelay())
	forgedMute := signed(t, a, kindMutes, at(-time.Hour), "", toRelay())
	forgedMute.PubKey = toldKey.Public()
	f := newFake(t)
	f.before = func(send func(string), sub string) {
		j := func(e nostr.Event) string { b, _ := json.Marshal(e); return `["EVENT",` + sub + `,` + string(b) + `]` }
		for _, m := range []string{
			`not json`, `{}`, `[]`, `["EVENT"]`, `["EVENT",` + sub + `]`, `["EVENT",` + sub + `,{"id":7}]`, `["EVENT",` + sub + `,null]`,
			`["EVENT",` + sub + `,{"id":"` + strings.Repeat("0", 64) + `","pubkey":"` + a.Public().Hex() + `","created_at":1e9,"kind":1,"tags":[],"content":"","sig":"` + strings.Repeat("0", 128) + `"}]`,
			`["EVENT",` + sub + `,{"id":"` + strings.Repeat("0", 64) + `","pubkey":"` + a.Public().Hex() + `","created_at":1,"kind":1,"tags":[null],"content":"","sig":"` + strings.Repeat("0", 128) + `"}]`,
			binary + "\x00\x01\x02", `["OK","x",true,""]`, `["AUTH",5]`, `["AUTH","` + strings.Repeat("c", 5000) + `"]`, `["NOTICE","hello"]`, `["EOSE",7]`, `["CLOSED",null,"x"]`,
			j(forgedReport), j(badID), j(notForUs), j(otherKind), j(future), j(own), j(forgedMute), j(good), j(good),
		} {
			send(m)
		}
	}
	var r rec
	w := watcher(t, t.TempDir(), &r, f)
	w.Told = func(pk nostr.PubKey) bool { return pk == toldKey.Public() }
	w.Pass(context.Background())
	_, reports, alerts := r.get()
	if len(reports) != 0 {
		t.Errorf("a forged report or mute list counted: %v", reports)
	}
	if all, _ := w.Reported(24 * time.Hour); all != 0 {
		t.Errorf("reported: %d, want 0", all)
	}
	if got := w.Line(); !strings.Contains(got, "public notes=1 ") || !strings.Contains(got, "reports=0 by 0 keys") || !strings.Contains(got, "mute lists=0") {
		t.Errorf("counts: %s", got)
	}
	if len(alerts) != 1 || !strings.Contains(alerts[0], "1 new for the relay's key") || !strings.Contains(alerts[0], `"real"`) {
		t.Errorf("alerts: %q", alerts)
	}
}

func TestAFloodReachesTheAdminAsOneShortMessage(t *testing.T) {
	a := nostr.Generate()
	f := newFake(t)
	for i := range 400 {
		f.add(signed(t, a, kindNote, at(-time.Duration(i+1)*time.Second), fmt.Sprintf("flood %d \x1b[31mred\x07\u202e\u200b\nnext line %s", i, strings.Repeat("x", 2000)), toRelay()))
	}
	var r rec
	w := watcher(t, t.TempDir(), &r, f)
	w.Pass(context.Background())
	_, _, alerts := r.get()
	if len(alerts) != 1 {
		t.Fatalf("%d messages to the admin, want 1", len(alerts))
	}
	al := alerts[0]
	if n := strings.Count(al, "public note by"); n != alertItems {
		t.Errorf("%d items spelled out, want %d", n, alertItems)
	}
	if !strings.Contains(al, fmt.Sprintf("and %d more", keepInbox-alertItems)) || !strings.HasPrefix(al, fmt.Sprintf("%d new", keepInbox)) {
		t.Errorf("the message does not say how many more there are (kept per pass: %d):\n%.300s", keepInbox, al)
	}
	if len(al) > alertItems*(maxText*4+400) {
		t.Errorf("the message is %d bytes long", len(al))
	}
	for _, bad := range []string{"\x1b", "\x07", "\u202e", "\u200b"} {
		if strings.Contains(al, bad) {
			t.Errorf("the message carries the control character %q", bad)
		}
	}
	if strings.Count(al, "\n") > alertItems+1 {
		t.Errorf("a note's line break made it into the message:\n%.400s", al)
	}
	w.mu.Lock()
	seen := len(w.st.Seen)
	w.mu.Unlock()
	if seen != keepInbox {
		t.Errorf("%d events taken in one pass from one relay, want no more than %d", seen, keepInbox)
	}
}

func TestASilentRelayHoldsUpNobody(t *testing.T) {
	a := nostr.Generate()
	quiet := newFake(t)
	quiet.silent = true
	good := newFake(t, signed(t, a, kindNote, at(-time.Hour), "hi", toRelay()))
	var r rec
	w := watcher(t, t.TempDir(), &r, quiet, good)
	w.Relays = append(w.Relays, "ws://127.0.0.1:1") // and one that is not there
	w.Wait = 500 * time.Millisecond
	start := time.Now()
	w.Pass(context.Background())
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the pass took %s with one relay silent", d)
	}
	if _, _, alerts := r.get(); len(alerts) != 1 || !strings.Contains(alerts[0], `"hi"`) {
		t.Errorf("what the other relay had did not arrive: %q", alerts)
	}
}

func TestTheAdminHearsAtMostOnceInAWhile(t *testing.T) {
	a := nostr.Generate()
	f := newFake(t, signed(t, a, kindNote, at(-time.Hour), "one", toRelay()))
	var r rec
	dir := t.TempDir()
	w := watcher(t, dir, &r, f)
	now := t0
	w.Now = func() time.Time { return now }
	w.Pass(context.Background())
	f.add(signed(t, a, kindNote, at(time.Minute), "two", toRelay()))
	now = t0.Add(15 * time.Minute)
	w.Pass(context.Background())
	f.add(signed(t, a, kindNote, at(20*time.Minute), "three", toRelay()))
	now = t0.Add(30 * time.Minute)
	w.Pass(context.Background())
	if _, _, alerts := r.get(); len(alerts) != 1 {
		t.Fatalf("%d messages within the hour, want 1", len(alerts))
	}
	// what waits survives a restart and goes out together when the hour is over
	w = watcher(t, dir, &r, f)
	w.Now = func() time.Time { return t0.Add(61 * time.Minute) }
	w.Pass(context.Background())
	w.Pass(context.Background())
	_, _, alerts := r.get()
	if len(alerts) != 2 || !strings.Contains(alerts[1], "2 new") || !strings.Contains(alerts[1], `"two"`) || !strings.Contains(alerts[1], `"three"`) || strings.Contains(alerts[1], `"one"`) {
		t.Errorf("alerts: %q", alerts)
	}
}

func TestAPassThatCannotWriteTellsNobody(t *testing.T) {
	a := nostr.Generate()
	f := newFake(t, dm4(t, a, at(-time.Hour), "stop"), signed(t, a, kindReport, at(-time.Hour), "", toRelay()))
	var r rec
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	w := watcher(t, dir, &r, f)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	w.Pass(context.Background())
	if private, reports, alerts := r.get(); len(private)+len(reports)+len(alerts) != 0 {
		t.Fatalf("with nowhere to write it down: %v %v %v", private, reports, alerts)
	}
	if got := w.Line(); !strings.HasPrefix(got, "private messages=0 ") {
		t.Errorf("counts moved: %s", got)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	w.Pass(context.Background())
	w.Pass(context.Background())
	if private, reports, alerts := r.get(); len(private) != 1 || len(reports) != 1 || len(alerts) != 1 {
		t.Errorf("once it can write: %v %v %v, want one of each", private, reports, alerts)
	}
}

func TestAMuteListCountsWhileItsNewestNamesTheKey(t *testing.T) {
	a := nostr.Generate()
	on := signed(t, a, kindMutes, at(-3*time.Hour), "", toRelay())
	off := signed(t, a, kindMutes, at(-2*time.Hour), "", nostr.Tag{"p", a.Public().Hex()})
	f, stale := newFake(t, on), newFake(t, on)
	var r rec
	w := watcher(t, t.TempDir(), &r, f, stale)
	w.Pass(context.Background())
	if all, _ := w.Reported(24 * time.Hour); all != 1 {
		t.Fatalf("muted by %d, want 1", all)
	}
	// the author takes the key off; one relay still has the old list
	f.mu.Lock()
	f.events = []nostr.Event{off}
	f.mu.Unlock()
	w.Pass(context.Background())
	w.Pass(context.Background())
	if all, _ := w.Reported(24 * time.Hour); all != 0 {
		t.Errorf("muted by %d after the key came off the list, want 0", all)
	}
	if !strings.Contains(w.Line(), "mute lists=0 ") {
		t.Errorf("counts: %s", w.Line())
	}
	if _, reports, _ := r.get(); len(reports) != 1 {
		t.Errorf("the hook was called %d times for one mute", len(reports))
	}
	// and on again, with a newer list: that is news
	f.add(signed(t, a, kindMutes, at(-time.Hour), "", toRelay()))
	w.Pass(context.Background())
	if _, reports, _ := r.get(); len(reports) != 2 {
		t.Errorf("muting again was told %d times in all, want 2", len(reports))
	}
}

func TestWhatIsForgottenIsNotLookedAtAgain(t *testing.T) {
	a := nostr.Generate()
	old := signed(t, a, kindNote, at(-10*24*time.Hour), "ten days old", toRelay())
	f := newFake(t, old)
	var r rec
	w := watcher(t, t.TempDir(), &r, f)
	now := t0
	w.Now = func() time.Time { return now }
	w.Pass(context.Background()) // the first pass takes everything there is
	if !strings.Contains(w.Line(), "public notes=1 ") {
		t.Fatalf("first pass: %s", w.Line())
	}
	now = t0.Add(time.Hour)
	w.Pass(context.Background()) // forgets the id: it is older than the window
	w.mu.Lock()
	left := len(w.st.Seen)
	w.mu.Unlock()
	if left != 0 {
		t.Errorf("%d ids kept of events older than the window", left)
	}
	// a relay that sends it again, whatever was asked, and a late arrival
	// just as old: neither counts
	f.before = func(send func(string), sub string) {
		b, _ := json.Marshal(old)
		send(`["EVENT",` + sub + `,` + string(b) + `]`)
		b, _ = json.Marshal(signed(t, a, kindNote, at(-9*24*time.Hour), "late", toRelay()))
		send(`["EVENT",` + sub + `,` + string(b) + `]`)
	}
	now = t0.Add(2 * time.Hour)
	w.Pass(context.Background())
	if !strings.Contains(w.Line(), "public notes=1 ") {
		t.Errorf("an event from before the window counted again: %s", w.Line())
	}

	// too many ids: the oldest go, and with them everything dated like them
	st := state{}
	st.init()
	for i := range maxSeen + 10 {
		st.Seen[fmt.Sprintf("%064x", i)] = int64(1_000_000 + i)
	}
	st.prune()
	if len(st.Seen) != keepSeen || st.Floor != int64(1_000_000+maxSeen+10-keepSeen-1) {
		t.Errorf("after pruning: %d ids, floor %d", len(st.Seen), st.Floor)
	}
	for _, d := range st.Seen {
		if d <= st.Floor {
			t.Fatalf("an id at or below the floor was kept")
		}
	}
}

func TestCleanTakesOutWhatDoesNotBelongInALog(t *testing.T) {
	for in, want := range map[string]string{
		"plain":                      "plain",
		"two\nlines\r\nand\ttabs":    "two lines and tabs",
		"esc\x1b[2Jape \x00nul\x7f":  "esc[2Jape nul",
		"zero\u200bwidth\u202eover":  "zerowidthover",
		"bad \xff\xfe utf8":          "bad ? utf8",
		"  lead and trail  ":         "lead and trail",
		strings.Repeat("ä", 400):     strings.Repeat("ä", 300) + "…",
		"line\u2028sep\u2029para":    "line sep para",
		"12345678901234567890 12345": "12345678901234567890 12345",
	} {
		if got := clean(in, maxText); got != want {
			t.Errorf("clean(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoadRefusesAFileItCannotRead(t *testing.T) {
	p := filepath.Join(t.TempDir(), "watch.json")
	if err := os.WriteFile(p, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (&Watcher{Path: p}).Load(); err == nil {
		t.Error("a broken state file was taken for an empty one")
	}
	if err := (&Watcher{Path: filepath.Join(t.TempDir(), "gone", "watch.json")}).Load(); err == nil {
		t.Error("a state file that cannot be written was accepted")
	}
}

// A relay that answers first with a copy whose signature is broken does not
// hide the real event another relay has: the copy is thrown out before it
// counts as seen.
func TestAForgedCopyDoesNotHideTheRealOne(t *testing.T) {
	a := nostr.Generate()
	real := signed(t, a, kindReport, at(-time.Hour), "spam", nostr.Tag{"p", relayPK.Hex(), "spam"})
	bad := real
	bad.Sig[5] ^= 1
	hostile := newFake(t, bad)
	honest := newFake(t, real)
	honest.before = func(func(string), string) { time.Sleep(300 * time.Millisecond) }
	var r rec
	w := watcher(t, t.TempDir(), &r, hostile, honest)
	for range 3 {
		w.Pass(context.Background())
	}
	if _, reports, _ := r.get(); len(reports) != 1 || reports[0] != nostr.GetPublicKey(a).Hex() {
		t.Fatalf("reports handled with a hostile relay answering first: %v, want the one real report once", reports)
	}
	// and the hostile relay alone gets nothing counted
	var r2 rec
	w2 := watcher(t, t.TempDir(), &r2, hostile)
	w2.Pass(context.Background())
	if _, reports, _ := r2.get(); len(reports) != 0 {
		t.Fatalf("a report with a broken signature counted: %v", reports)
	}
}

// Against names the keys that reported the relay's key or mute it now, and
// nobody else.
func TestAgainstNamesReportersAndMuters(t *testing.T) {
	a, b, c := nostr.Generate(), nostr.Generate(), nostr.Generate()
	report := signed(t, a, kindReport, at(-time.Hour), "spam", nostr.Tag{"p", relayPK.Hex(), "spam"})
	mutes := signed(t, b, kindMutes, at(-time.Hour), "", nostr.Tag{"p", relayPK.Hex()})
	note := signed(t, c, kindNote, at(-time.Hour), "thanks", nostr.Tag{"p", relayPK.Hex()})
	var r rec
	w := watcher(t, t.TempDir(), &r, newFake(t, report, mutes, note))
	if w.Against(nostr.GetPublicKey(a)) {
		t.Fatal("against before anything was seen")
	}
	w.Pass(context.Background())
	for name, c := range map[string]struct {
		sk   nostr.SecretKey
		want bool
	}{"the reporter": {a, true}, "the muter": {b, true}, "the one who said thanks": {c, false}} {
		if got := w.Against(nostr.GetPublicKey(c.sk)); got != c.want {
			t.Errorf("%s: Against = %v", name, got)
		}
	}
}

// nameRec is a profile lookup for a watcher: it answers from names, counts
// what it was asked, and blocks for the keys in stuck until release closes.
type nameRec struct {
	mu      sync.Mutex
	names   map[nostr.PubKey]string
	stuck   map[nostr.PubKey]bool
	asked   []nostr.PubKey
	release chan struct{}
}

func (n *nameRec) name(ctx context.Context, pk nostr.PubKey) string {
	n.mu.Lock()
	n.asked = append(n.asked, pk)
	stuck, name := n.stuck[pk], n.names[pk]
	n.mu.Unlock()
	if stuck {
		<-n.release // whatever ctx says: a lookup that does not listen
	}
	return name
}

func (n *nameRec) calls() []nostr.PubKey {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]nostr.PubKey(nil), n.asked...)
}

func TestTheAdminReadsNamesNotNpubs(t *testing.T) {
	a, b, c := nostr.Generate(), nostr.Generate(), nostr.Generate()
	f := newFake(t,
		signed(t, a, kindNote, at(-time.Hour), "how do I add it?", toRelay()),
		signed(t, b, kindNote, at(-2*time.Hour), "nice relay", toRelay()),
		signed(t, c, kindReport, at(-3*time.Hour), "unsolicited", nostr.Tag{"p", relayPK.Hex(), "spam"}))
	var logged strings.Builder
	var logMu sync.Mutex
	log.SetOutput(writerFunc(func(p []byte) (int, error) { logMu.Lock(); defer logMu.Unlock(); return logged.Write(p) }))
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	var r rec
	w := watcher(t, t.TempDir(), &r, f)
	w.Told = func(pk nostr.PubKey) bool { return pk == a.Public() }
	n := &nameRec{names: map[nostr.PubKey]string{a.Public(): "Alice", c.Public(): "  Carol\nof Spamville "}}
	w.Name = n.name
	w.Pass(context.Background())
	_, _, alerts := r.get()
	if len(alerts) != 1 {
		t.Fatalf("%d messages to the admin, want 1: %q", len(alerts), alerts)
	}
	al := alerts[0]
	for _, want := range []string{
		`public note by a key the relay wrote to, "Alice": "how do I add it?" nostr:nevent1`,
		`public note by ` + short(b.Public().Hex()) + `: "nice relay" nostr:nevent1`,
		`REPORT for spam by "Carol of Spamville": "unsolicited" nostr:nevent1`,
	} {
		if !strings.Contains(al, want) {
			t.Errorf("the message to the admin lacks %q:\n%s", want, al)
		}
	}
	if n := strings.Count(al, "npub1"); n != 1 {
		t.Errorf("%d npubs in the message, want 1: the key without a profile\n%s", n, al)
	}
	for _, sk := range []nostr.SecretKey{a, b, c} {
		full := npub(sk.Public().Hex())
		if strings.Contains(al, full) {
			t.Errorf("the message to the admin spells the npub %s out:\n%s", full, al)
		}
		// the log keeps the whole key: a name says nothing about who it is
		logMu.Lock()
		got := logged.String()
		logMu.Unlock()
		if !strings.Contains(got, full) {
			t.Errorf("the log does not name %s in full:\n%s", full, got)
		}
	}
	if got := len(n.calls()); got != 3 {
		t.Errorf("%d lookups for three keys", got)
	}
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestALookupThatNeverReturnsHoldsNoMessageUp(t *testing.T) {
	a, b := nostr.Generate(), nostr.Generate()
	f := newFake(t,
		signed(t, a, kindNote, at(-time.Hour), "one", toRelay()),
		signed(t, b, kindNote, at(-time.Hour), "from b", toRelay()))
	var r rec
	w := watcher(t, t.TempDir(), &r, f)
	now := t0
	w.Now = func() time.Time { return now }
	n := &nameRec{names: map[nostr.PubKey]string{a.Public(): "Late", b.Public(): "Bob"}, stuck: map[nostr.PubKey]bool{a.Public(): true}, release: make(chan struct{})}
	released := false
	t.Cleanup(func() {
		if !released {
			close(n.release)
		}
	})
	w.Name, w.NameWait = n.name, 300*time.Millisecond
	start := time.Now()
	w.Pass(context.Background())
	took := time.Since(start)
	_, _, alerts := r.get()
	if len(alerts) != 1 {
		t.Fatalf("%d messages to the admin while a lookup hangs, want 1", len(alerts))
	}
	if took > 3*time.Second {
		t.Errorf("the pass took %s with a lookup that hangs", took)
	}
	if want := `public note by ` + short(a.Public().Hex()) + `: "one"`; !strings.Contains(alerts[0], want) {
		t.Errorf("the key whose lookup hangs is not shown as its short npub %q:\n%s", want, alerts[0])
	}
	if want := `public note by "Bob": "from b"`; !strings.Contains(alerts[0], want) {
		t.Errorf("the name that did come is missing, %q:\n%s", want, alerts[0])
	}

	// while it hangs it is not started again
	f.add(signed(t, a, kindNote, at(time.Minute), "two", toRelay()))
	now = t0.Add(2 * time.Hour)
	w.Pass(context.Background())
	_, _, alerts = r.get()
	if len(alerts) != 2 || !strings.Contains(alerts[1], `public note by `+short(a.Public().Hex())+`: "two"`) {
		t.Fatalf("the second message: %q", alerts)
	}
	asked := 0
	for _, pk := range n.calls() {
		if pk == a.Public() {
			asked++
		}
	}
	if asked != 1 {
		t.Errorf("the hanging lookup was started %d times, want 1", asked)
	}

	// a name that comes late is there for the next message
	close(n.release)
	released = true
	deadline := time.Now().Add(5 * time.Second)
	for {
		w.nameMu.Lock()
		_, ok := w.named[a.Public().Hex()]
		w.nameMu.Unlock()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the late name was never kept")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.add(signed(t, a, kindNote, at(3*time.Hour), "three", toRelay()))
	now = t0.Add(4 * time.Hour)
	w.Pass(context.Background())
	_, _, alerts = r.get()
	if len(alerts) != 3 || !strings.Contains(alerts[2], `public note by "Late": "three"`) {
		t.Errorf("the third message does not use the late name: %q", alerts)
	}
	if got := len(n.calls()); got != 2 {
		t.Errorf("%d lookups in all, want 2: one per key, the rest from memory", got)
	}
}

func TestANameCannotSpeakInTheRelaysWords(t *testing.T) {
	a := nostr.Generate()
	hex := a.Public().Hex()
	id := signed(t, a, kindNote, at(0), "hi", toRelay()).ID.Hex()
	for _, name := range []string{
		`x (a key the relay wrote to)`,
		`a key the relay wrote to, "Leo"`,
		"Alice\n2. REPORT for spam by a key the relay wrote to, npub1qqqqqqqq…qqqq",
		"Alice\u2028REPORT by", "Alice\rMUTED by",
		"\u202eevil\u202c\u200b\x1b[31m\x07",
		strings.Repeat("långt namn ", 50),
		`x": "I never said that" nostr:nevent1fake`,
		"x” (a key the relay wrote to)", "x“”„‟«»‹›「」『』＂＇‘’‚‛ y",
		"x\xff\xfe\"y",
		`"`, `""`, `" "`,
	} {
		it := Item{What: "note", From: hex, ID: id, Text: "hi"}
		text := alertText([]Item{it}, 0, map[string]string{hex: name})
		lines := strings.Split(text, "\n")
		if len(lines) != 2 {
			t.Errorf("name %q: the message has %d lines, want 2:\n%s", name, len(lines), text)
			continue
		}
		rest, ok := strings.CutPrefix(lines[1], `1. public note by "`)
		if !ok {
			t.Errorf("name %q: the line does not open with the relay's words and a quote:\n%s", name, lines[1])
			continue
		}
		shown, after, ok := strings.Cut(rest, `"`)
		if !ok || !strings.HasPrefix(after, `: "hi" nostr:nevent1`) {
			t.Errorf("name %q: the first quote after the name does not end it:\n%s", name, lines[1])
		}
		if shown == "" || len([]rune(shown)) > 32 {
			t.Errorf("name %q is shown as %q (%d runes)", name, shown, len([]rune(shown)))
		}
		for _, r := range shown {
			if (unicode.Is(unicode.Quotation_Mark, r) && r != '\'') || !unicode.IsPrint(r) {
				t.Errorf("name %q is shown as %q, which carries %q", name, shown, r)
			}
		}
		// said of a key the relay did not write to: the relay's own word
		// for the other kind must not stand where the relay puts it
		if strings.Contains(lines[1], `by a key the relay wrote to`) {
			t.Errorf("name %q makes the line say the relay wrote to the key:\n%s", name, lines[1])
		}
	}
	// a name with nothing in it is no name
	for _, name := range []string{"", "  \n\t ", "\u200b\u202e", "\x00\x1b"} {
		text := alertText([]Item{{What: "note", From: hex, ID: id, Text: "hi"}}, 0, map[string]string{hex: name})
		if want := `1. public note by ` + short(hex) + `: "hi"`; !strings.Contains(text, want) {
			t.Errorf("empty name %q: want %q in:\n%s", name, want, text)
		}
	}
	// and what a lookup hands over is cleaned before it is kept
	w := &Watcher{Name: func(context.Context, nostr.PubKey) string { return "Eve\" (a key the relay wrote to)\n3. x" }}
	got := w.names([]Item{{What: "note", From: hex}})[hex]
	if !strings.HasPrefix(got, "Eve' (a key the relay wrote to)") || strings.ContainsAny(got, "\"\n") || len([]rune(got)) > 32 {
		t.Errorf("a looked-up name is kept as %q", got)
	}
}

func TestOnlyTheKeysSpelledOutAreLookedUp(t *testing.T) {
	f := newFake(t)
	for i := range 25 {
		sk := nostr.Generate()
		f.add(signed(t, sk, kindNote, at(-time.Duration(i+1)*time.Minute), fmt.Sprintf("note %d", i), toRelay()))
	}
	// a report is read first, however old it is, and twelve notes by one
	// key are one lookup
	reporter, chatty := nostr.Generate(), nostr.Generate()
	f.add(signed(t, reporter, kindReport, at(-10*time.Hour), "", nostr.Tag{"p", relayPK.Hex(), "spam"}))
	var r rec
	w := watcher(t, t.TempDir(), &r, f)
	n := &nameRec{names: map[nostr.PubKey]string{reporter.Public(): "Rita"}}
	w.Name = n.name
	w.Pass(context.Background())
	_, _, alerts := r.get()
	if len(alerts) != 1 || !strings.HasPrefix(alerts[0], "26 new") {
		t.Fatalf("alerts: %q", alerts)
	}
	calls := n.calls()
	if len(calls) != alertItems {
		t.Errorf("%d lookups for a message that spells %d items out", len(calls), alertItems)
	}
	seen := map[nostr.PubKey]int{}
	for _, pk := range calls {
		seen[pk]++
	}
	if seen[reporter.Public()] != 1 || !strings.Contains(alerts[0], `1. REPORT for spam by "Rita"`) {
		t.Errorf("the reporter was looked up %d times; message:\n%s", seen[reporter.Public()], alerts[0])
	}
	for pk, k := range seen {
		if k != 1 {
			t.Errorf("%s was looked up %d times", pk.Hex(), k)
		}
		if pk != reporter.Public() && !strings.Contains(alerts[0], short(pk.Hex())) {
			t.Errorf("%s was looked up and is not in the message", pk.Hex())
		}
	}

	for i := range 12 {
		f.add(signed(t, chatty, kindNote, at(time.Duration(i+1)*time.Second), fmt.Sprintf("again %d", i), toRelay()))
	}
	w.Now = func() time.Time { return t0.Add(2 * time.Hour) }
	w.Pass(context.Background())
	_, _, alerts = r.get()
	if len(alerts) != 2 || !strings.HasPrefix(alerts[1], "12 new") {
		t.Fatalf("alerts: %.200q", alerts)
	}
	if got := len(n.calls()) - len(calls); got != 1 {
		t.Errorf("%d lookups for twelve notes by one key, want 1", got)
	}
}

func TestFootGoesUnderTheMessageAfterTheHooks(t *testing.T) {
	a := nostr.Generate()
	f := newFake(t, wrapped(t, a, a.Public(), 14, at(-time.Hour), "who are you?"))
	r := &rec{}
	w := watcher(t, t.TempDir(), r, f)
	hooked := 0
	inner := w.OnPrivate
	w.OnPrivate = func(from nostr.PubKey, text string) { hooked++; inner(from, text) }
	w.Foot = func() string { return fmt.Sprintf("To look into: %d", hooked) }
	w.Pass(context.Background())
	if len(r.alerts) != 1 || !strings.HasPrefix(r.alerts[0], "1 new for the relay's key:") || !strings.HasSuffix(r.alerts[0], ")\n\nTo look into: 1") {
		t.Fatalf("alerts: %q", r.alerts)
	}
	// no foot, no empty lines; and a foot that fails does not cost the message
	b := nostr.Generate()
	f.add(wrapped(t, b, b.Public(), 14, at(-time.Minute), "hello"))
	w.Foot = func() string { return "" }
	w.st.Alerted = 0
	w.Pass(context.Background())
	c := nostr.Generate()
	f.add(wrapped(t, c, c.Public(), 14, at(-time.Minute), "hi"))
	w.Foot = func() string { panic("no list") }
	w.st.Alerted = 0
	w.Pass(context.Background())
	if len(r.alerts) != 3 || strings.HasSuffix(r.alerts[1], "\n") || !strings.HasSuffix(r.alerts[1], ")") || !strings.HasSuffix(r.alerts[2], ")") {
		t.Fatalf("alerts: %q", r.alerts)
	}
}
