package gate

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/lmdb"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/nip42"
	"github.com/fasthttp/websocket"
)

type env struct {
	t      *testing.T
	srv    *httptest.Server
	url    string
	gate   *Gate
	load   *Load
	member nostr.SecretKey
}

// newEnv starts a gated relay with one member and `seed` stored kind-1 notes.
func newEnv(t *testing.T, cfg Config, seed int) *env {
	t.Helper()
	member := nostr.Generate()
	rl := khatru.NewRelay()
	db := &lmdb.LMDBBackend{Path: filepath.Join(t.TempDir(), "db")}
	os.MkdirAll(db.Path, 0o755)
	if err := db.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	rl.UseEventstore(db, 500)
	for i := range seed {
		e := nostr.Event{Kind: 1, CreatedAt: nostr.Timestamp(1700000000 + i), Content: fmt.Sprint("note ", i)}
		e.Sign(member)
		if err := db.SaveEvent(e); err != nil {
			t.Fatal(err)
		}
	}
	load := &Load{On: time.Hour, Off: time.Hour, Cooldown: time.Hour} // never strains by itself
	g := New(cfg, StaticMembers{nostr.GetPublicKey(member): {}}, load)
	g.Install(rl)
	srv := httptest.NewServer(g.Handler(rl))
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, url: "ws" + strings.TrimPrefix(srv.URL, "http"), gate: g, load: load, member: member}
}

type client struct {
	t         *testing.T
	c         *websocket.Conn
	url       string
	challenge string
}

func (e *env) dial() *client {
	e.t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(e.url, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	cl := &client{t: e.t, c: c, url: e.url}
	msg := cl.read()
	if msg[0] != "AUTH" {
		e.t.Fatalf("first message %v, want AUTH challenge", msg)
	}
	cl.challenge = msg[1].(string)
	return cl
}

func (cl *client) send(v ...any) {
	cl.t.Helper()
	b, _ := json.Marshal(v)
	if err := cl.c.WriteMessage(websocket.TextMessage, b); err != nil {
		cl.t.Fatal(err)
	}
}

// read returns the next message, failing the test on error or timeout.
func (cl *client) read() []any {
	cl.t.Helper()
	msg, err := cl.tryRead(2 * time.Second)
	if err != nil {
		cl.t.Fatal(err)
	}
	return msg
}

func (cl *client) tryRead(d time.Duration) ([]any, error) {
	cl.c.SetReadDeadline(time.Now().Add(d))
	_, b, err := cl.c.ReadMessage()
	if err != nil {
		return nil, err
	}
	var v []any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// closed asserts the relay drops the connection within d.
func (cl *client) closed(d time.Duration) {
	cl.t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		msg, err := cl.tryRead(time.Until(deadline))
		if err != nil {
			if ne, ok := err.(interface{ Timeout() bool }); ok && ne.Timeout() {
				break
			}
			return
		}
		_ = msg // messages before the close are fine
	}
	cl.t.Fatal("connection still open")
}

func (cl *client) open() {
	cl.t.Helper()
	cl.send("REQ", "ping", map[string]any{"ids": []string{strings.Repeat("0", 64)}})
	if m := cl.read(); m[0] != "EOSE" {
		cl.t.Fatalf("ping got %v", m)
	}
}

func (cl *client) auth(sk nostr.SecretKey) {
	cl.t.Helper()
	e := nip42.CreateUnsignedAuthEvent(cl.challenge, nostr.GetPublicKey(sk), cl.url)
	e.Sign(sk)
	cl.send("AUTH", e)
	m := cl.read()
	if m[0] != "OK" || m[2] != true {
		cl.t.Fatalf("auth: %v", m)
	}
}

// req sends a REQ and returns the number of events before EOSE, or the CLOSED reason.
func (cl *client) req(id string, filter map[string]any) (int, string) {
	cl.t.Helper()
	cl.send("REQ", id, filter)
	n := 0
	for {
		m := cl.read()
		switch m[0] {
		case "EVENT":
			n++
		case "EOSE":
			return n, ""
		case "CLOSED":
			return n, m[2].(string)
		}
	}
}

func (cl *client) publish(sk nostr.SecretKey, content string) (bool, string) {
	cl.t.Helper()
	e := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: content}
	e.Sign(sk)
	cl.send("EVENT", e)
	m := cl.read()
	// khatru repeats the challenge with an auth-required refusal, and an open
	// subscription may deliver the event before the OK
	for m[0] == "AUTH" || m[0] == "EVENT" {
		m = cl.read()
	}
	if m[0] != "OK" {
		cl.t.Fatalf("publish got %v", m)
	}
	return m[2].(bool), m[3].(string)
}

func testConfig() Config {
	c := DefaultConfig()
	c.AuthWait = 300 * time.Millisecond
	return c
}

func TestMemberReadsAndWrites(t *testing.T) {
	e := newEnv(t, testConfig(), 150)
	cl := e.dial()
	cl.auth(e.member)
	if ok, msg := cl.publish(e.member, "hello"); !ok {
		t.Fatalf("member write refused: %s", msg)
	}
	if n, reason := cl.req("a", map[string]any{"kinds": []int{1}, "limit": 400}); n != 151 || reason != "" {
		t.Fatalf("member got %d events (%q), want 151", n, reason)
	}
	time.Sleep(400 * time.Millisecond) // past AuthWait
	cl.open()
}

func TestStrangerReadsWhenCalm(t *testing.T) {
	e := newEnv(t, testConfig(), 150)
	cl := e.dial()
	if n, reason := cl.req("a", map[string]any{"kinds": []int{1}, "limit": 400}); n != 100 || reason != "" {
		t.Fatalf("stranger got %d events (%q), want 100 (StrangerLimit)", n, reason)
	}
	ok, msg := cl.publish(nostr.Generate(), "spam")
	if ok || !strings.HasPrefix(msg, "auth-required:") {
		t.Fatalf("unauthed write: ok=%v %q", ok, msg)
	}
	sk := nostr.Generate()
	cl.auth(sk)
	ok, msg = cl.publish(sk, "spam")
	if ok || !strings.HasPrefix(msg, "restricted:") {
		t.Fatalf("stranger write: ok=%v %q", ok, msg)
	}
	time.Sleep(400 * time.Millisecond) // a reading stranger outlives AuthWait
	cl.open()
	if got := e.gate.StrangerConns(); got != 1 {
		t.Fatalf("stranger conns = %d", got)
	}
}

func TestNonMemberAuthIsAStranger(t *testing.T) {
	e := newEnv(t, testConfig(), 10)
	cl := e.dial()
	sk := nostr.Generate()
	cl.auth(sk)
	if n, _ := cl.req("a", map[string]any{"kinds": []int{1}}); n != 10 {
		t.Fatalf("got %d", n)
	}
	if ok, _ := cl.publish(sk, "x"); ok {
		t.Fatal("non-member write accepted")
	}
}

func TestStrangerBecomesMember(t *testing.T) {
	e := newEnv(t, testConfig(), 150)
	cl := e.dial()
	cl.req("a", map[string]any{"kinds": []int{1}})
	cl.auth(e.member)
	if got := e.gate.StrangerConns(); got != 0 {
		t.Fatalf("stranger conns after member auth = %d", got)
	}
	if n, _ := cl.req("b", map[string]any{"kinds": []int{1}, "limit": 400}); n != 150 {
		t.Fatalf("got %d, want the member limit", n)
	}
}

func TestSilentConnectionTimesOut(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	cl := e.dial()
	start := time.Now()
	cl.closed(2 * time.Second)
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("closed after %v, before AuthWait", d)
	}
}

func TestStrainShedsStrangersKeepsMembers(t *testing.T) {
	e := newEnv(t, testConfig(), 10)
	stranger := e.dial()
	stranger.req("live", map[string]any{"kinds": []int{1}})
	member := e.dial()
	member.auth(e.member)

	e.load.Force(1)
	stranger.closed(time.Second)
	member.open()
	if ok, msg := member.publish(e.member, "still here"); !ok {
		t.Fatalf("member write under strain: %s", msg)
	}

	// a new stranger is dropped on its first REQ
	late := e.dial()
	late.send("REQ", "x", map[string]any{"kinds": []int{1}})
	late.closed(time.Second)

	// calm again: strangers are back
	e.load.Force(0)
	again := e.dial()
	if n, _ := again.req("a", map[string]any{"kinds": []int{1}}); n != 11 {
		t.Fatalf("after strain got %d", n)
	}
}

func TestStrangerConnCap(t *testing.T) {
	cfg := testConfig()
	cfg.StrangerConns = 2
	e := newEnv(t, cfg, 1)
	for range 2 {
		e.dial().req("a", map[string]any{"kinds": []int{1}})
	}
	third := e.dial()
	third.send("REQ", "a", map[string]any{"kinds": []int{1}})
	third.closed(time.Second)
	// members are not counted
	m := e.dial()
	m.auth(e.member)
	m.open()
}

func TestStrangerSubCapAndSearch(t *testing.T) {
	cfg := testConfig()
	cfg.StrangerSubs = 2
	e := newEnv(t, cfg, 1)
	cl := e.dial()
	cl.req("a", map[string]any{"kinds": []int{1}})
	cl.req("b", map[string]any{"kinds": []int{1}})
	if _, reason := cl.req("c", map[string]any{"kinds": []int{1}}); !strings.HasPrefix(reason, "rate-limited:") {
		t.Fatalf("third sub: %q", reason)
	}
	cl.send("CLOSE", "a")
	time.Sleep(50 * time.Millisecond)
	if _, reason := cl.req("c", map[string]any{"kinds": []int{1}}); reason != "" {
		t.Fatalf("after CLOSE: %q", reason)
	}
	if _, reason := cl.req("s", map[string]any{"search": "x"}); !strings.HasPrefix(reason, "restricted:") {
		t.Fatalf("search: %q", reason)
	}
	cl.send("COUNT", "n", map[string]any{"kinds": []int{1}})
	for m := cl.read(); m[0] != "NOTICE"; m = cl.read() {
		if m[0] == "COUNT" {
			t.Fatalf("stranger got a COUNT: %v", m)
		}
	}
	m := e.dial()
	m.auth(e.member)
	m.send("COUNT", "n", map[string]any{"kinds": []int{1}})
	if r := m.read(); r[0] != "COUNT" {
		t.Fatalf("member COUNT got %v", r)
	}
}

func TestDropsUnderStrainBanTheIP(t *testing.T) {
	cfg := testConfig()
	cfg.StrikesMax = 3
	e := newEnv(t, cfg, 0)
	e.load.Force(1)
	for range 3 {
		cl := e.dial()
		cl.send("REQ", "x", map[string]any{})
		cl.closed(time.Second)
	}
	if _, resp, err := websocket.DefaultDialer.Dial(e.url, nil); err == nil || resp == nil || resp.StatusCode == http.StatusSwitchingProtocols {
		t.Fatalf("banned IP connected: err=%v", err)
	}
	e.gate.ResetStrikes()
	e.dial()
}

func TestCalmWritesDoNotStrike(t *testing.T) {
	cfg := testConfig()
	cfg.StrikesMax = 2
	e := newEnv(t, cfg, 0)
	for range 4 {
		e.dial().publish(nostr.Generate(), "reply to a member")
	}
	e.dial()
}

func TestLoadHysteresis(t *testing.T) {
	l := &Load{On: 5 * time.Millisecond, Off: time.Millisecond, CPUOn: 0.8, CPUOff: 0.6,
		Cooldown: 10 * time.Second, MaxCooldown: 40 * time.Second}
	var strains atomic.Int32
	l.OnStrain = func() { strains.Add(1) }
	t0 := time.Unix(0, 0)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	calm, busy := 500*time.Microsecond, 6*time.Millisecond

	l.Observe(2*time.Millisecond, 0.7, at(0))
	if l.Strained() {
		t.Fatal("strained below both On levels")
	}
	l.Observe(busy, 0.1, at(1))
	if !l.Strained() {
		t.Fatal("not strained above latency On")
	}
	l.Observe(calm, 0.1, at(2))
	l.Observe(2*time.Millisecond, 0.1, at(8)) // latency between Off and On: calm streak resets
	l.Observe(calm, 0.1, at(9))
	l.Observe(calm, 0.7, at(15)) // CPU between Off and On: resets too
	l.Observe(calm, 0.1, at(16))
	l.Observe(calm, 0.1, at(25))
	if !l.Strained() {
		t.Fatal("relaxed before a full cooldown below Off")
	}
	l.Observe(calm, 0.1, at(26))
	if l.Strained() {
		t.Fatal("still strained after cooldown")
	}

	// CPU alone strains; coming back within a minute doubles the cooldown
	l.Observe(calm, 0.9, at(30))
	if !l.Strained() {
		t.Fatal("not strained above CPU On")
	}
	l.Observe(calm, 0.1, at(31))
	l.Observe(calm, 0.1, at(41))
	if !l.Strained() {
		t.Fatal("cooldown did not back off")
	}
	l.Observe(calm, 0.1, at(51))
	if l.Strained() {
		t.Fatal("still strained after the doubled cooldown")
	}
	// a strain long after relaxing starts from the base cooldown again
	l.Observe(busy, 0.1, at(200))
	l.Observe(calm, 0.1, at(201))
	l.Observe(calm, 0.1, at(211))
	if l.Strained() {
		t.Fatal("backoff did not reset")
	}

	time.Sleep(10 * time.Millisecond) // OnStrain runs in a goroutine
	if n := strains.Load(); n != 3 {
		t.Fatalf("OnStrain ran %d times, want 3", n)
	}
	if p, c := l.Peaks(); p != busy || c != 0.9 {
		t.Fatalf("peaks %v %v", p, c)
	}
	l.Force(-1)
	l.Observe(time.Second, 1, at(300))
	if l.Strained() {
		t.Fatal("forced relaxed but strained")
	}
}

func TestFileMembersKeepsSetOnError(t *testing.T) {
	p := filepath.Join(t.TempDir(), "allow.txt")
	pk := nostr.GetPublicKey(nostr.Generate())
	os.WriteFile(p, []byte(pk.Hex()+"\nnot-a-key\n"), 0o644)
	m := &FileMembers{Path: p}
	if n, err := m.Reload(); n != 1 || err != nil {
		t.Fatalf("reload: %d %v", n, err)
	}
	os.Remove(p)
	if _, err := m.Reload(); err == nil || !m.IsMember(pk) {
		t.Fatal("missing file dropped the set")
	}
}

func (e *env) dialHeader(h http.Header) (*websocket.Conn, *http.Response, error) {
	return websocket.DefaultDialer.Dial(e.url, h)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// a client's opening burst of REQs must count its connection once, and must
// not get more live subscriptions than the cap
func TestStrangerReqBurst(t *testing.T) {
	cfg := testConfig()
	cfg.StrangerSubs = 2
	e := newEnv(t, cfg, 5)
	for round := range 20 {
		cl := e.dial()
		for i := range 6 {
			cl.send("REQ", fmt.Sprint("s", i), map[string]any{"kinds": []int{1}})
		}
		accepted := 0
		for done := 0; done < 6; {
			switch m := cl.read(); m[0] {
			case "EOSE":
				accepted++
				done++
			case "CLOSED":
				done++
			}
		}
		if accepted > 2 {
			t.Fatalf("round %d: %d subscriptions accepted, cap 2", round, accepted)
		}
		cl.c.Close()
	}
	waitFor(t, "stranger count back to 0", func() bool { return e.gate.StrangerConns() == 0 })
}

func TestForwardedForIgnoredUnlessTrusted(t *testing.T) {
	cfg := testConfig()
	cfg.StrikesMax = 2
	e := newEnv(t, cfg, 0)
	e.load.Force(1)
	for i := range 2 { // each strike claims a different spoofed IP
		c, _, err := e.dialHeader(http.Header{"X-Forwarded-For": {fmt.Sprintf("8.8.8.%d", i)}})
		if err != nil {
			t.Fatal(err)
		}
		cl := &client{t: t, c: c}
		cl.closed(2 * time.Second) // AuthWait timeout under strain strikes
	}
	if _, _, err := e.dialHeader(http.Header{"X-Forwarded-For": {"8.8.4.4"}}); err == nil {
		t.Fatal("spoofed X-Forwarded-For dodged the ban on the real peer")
	}

	cfg.TrustedProxies = []string{"127.0.0.1"}
	e = newEnv(t, cfg, 0)
	e.load.Force(1)
	for range 2 {
		c, _, err := e.dialHeader(http.Header{"X-Forwarded-For": {"9.9.9.9, 1.2.3.4"}})
		if err != nil {
			t.Fatal(err)
		}
		(&client{t: t, c: c}).closed(2 * time.Second)
	}
	if _, _, err := e.dialHeader(http.Header{"X-Forwarded-For": {"9.9.9.9, 1.2.3.4"}}); err == nil {
		t.Fatal("right-most forwarded IP not banned")
	}
	if _, _, err := e.dialHeader(http.Header{"X-Forwarded-For": {"1.2.3.4, 5.6.7.8"}}); err != nil {
		t.Fatalf("a different client behind the proxy is banned: %v", err)
	}
}

// a member whose client authenticates only after hearing auth-required must
// still get in while the relay is strained
func TestLazyAuthMemberUnderStrain(t *testing.T) {
	e := newEnv(t, testConfig(), 3)
	e.load.Force(1)
	cl := e.dial()
	if _, reason := cl.req("a", map[string]any{"kinds": []int{1}}); !strings.HasPrefix(reason, "auth-required:") {
		t.Fatalf("unauthed REQ under strain: %q", reason)
	}
	cl.auth(e.member)
	if n, reason := cl.req("b", map[string]any{"kinds": []int{1}}); n != 3 || reason != "" {
		t.Fatalf("after AUTH: %d %q", n, reason)
	}
	if ok, msg := cl.publish(e.member, "x"); !ok {
		t.Fatal(msg)
	}
	// a second, non-member AUTH on the admitted connection does not drop it
	sk := nostr.Generate()
	ev := nip42.CreateUnsignedAuthEvent(cl.challenge, nostr.GetPublicKey(sk), cl.url)
	ev.Sign(sk)
	cl.send("AUTH", ev)
	cl.read()
	time.Sleep(50 * time.Millisecond)
	cl.open()
}

func TestEmptyMemberFileKeepsSet(t *testing.T) {
	p := filepath.Join(t.TempDir(), "allow.txt")
	pk := nostr.GetPublicKey(nostr.Generate())
	os.WriteFile(p, []byte(pk.Hex()+"\n"), 0o644)
	m := &FileMembers{Path: p}
	m.Reload()
	os.WriteFile(p, nil, 0o644)
	if _, err := m.Reload(); err == nil || !m.IsMember(pk) {
		t.Fatal("empty file dropped the set")
	}
}
