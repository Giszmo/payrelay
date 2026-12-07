package gate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/lmdb"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/nip42"
	"github.com/fasthttp/websocket"

	"github.com/Giszmo/payrelay/internal/payers"
)

type env struct {
	t      *testing.T
	srv    *httptest.Server
	url    string
	gate   *Gate
	rl     *khatru.Relay
	load   *Load
	member nostr.SecretKey
	db     *lmdb.LMDBBackend
}

// newEnv starts a gated relay with one member and `seed` stored kind-1 notes.
func newEnv(t *testing.T, cfg Config, seed int) *env {
	t.Helper()
	return newEnvWith(t, cfg, seed, nil)
}

// newEnvWith is newEnv with setup run on the relay and the gate before the
// gate is installed, to put something between the gate and the store.
func newEnvWith(t *testing.T, cfg Config, seed int, setup func(*khatru.Relay, *Gate)) *env {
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
	g := New(cfg, StaticMembers{nostr.GetPublicKey(member): T1}, load)
	g.Store = db
	px, err := payers.Open(filepath.Join(t.TempDir(), "payers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(px.Close)
	g.Payers = px
	if setup != nil {
		setup(rl, g)
	}
	g.Install(rl)
	srv := httptest.NewServer(g.Handler(rl))
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, url: "ws" + strings.TrimPrefix(srv.URL, "http"), gate: g, rl: rl, load: load, member: member, db: db}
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

// refusedAuth sends AUTH as a non-member and expects OK false with a
// restricted: reason, the cue for a client to show the relay's NOTIFY.
func (cl *client) refusedAuth(sk nostr.SecretKey) {
	cl.t.Helper()
	e := nip42.CreateUnsignedAuthEvent(cl.challenge, nostr.GetPublicKey(sk), cl.url)
	e.Sign(sk)
	cl.send("AUTH", e)
	m := cl.read()
	if m[0] != "OK" || m[1] != e.ID.Hex() || m[2] != false || !strings.HasPrefix(m[3].(string), "restricted:") {
		cl.t.Fatalf("non-member auth: %v", m)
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
	return cl.publishEvent(e)
}

func (cl *client) publishEvent(e nostr.Event) (bool, string) {
	cl.t.Helper()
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
	cl.refusedAuth(sk)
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
	cl.refusedAuth(sk)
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

// strain halves the stranger allotment each tick, newest first, down to
// none; members are untouched; calm reopens it max(10, 10%) per tick
func TestStrainShedsStrangersGraduallyKeepsMembers(t *testing.T) {
	cfg := testConfig()
	cfg.StrangerConns = 8
	e := newEnv(t, cfg, 10)
	var strangers []*client
	for i := range 8 {
		cl := e.dial()
		cl.req(fmt.Sprint("live", i), map[string]any{"kinds": []int{1}})
		strangers = append(strangers, cl)
	}
	member := e.dial()
	member.auth(e.member)

	e.strain() // limit 8 -> 4: the 4 newest go
	for _, cl := range strangers[4:] {
		cl.closed(time.Second)
	}
	for _, cl := range strangers[:4] {
		cl.open()
	}
	for _, want := range []int{2, 1, 0} {
		e.gate.Step(1)
		if got := e.gate.StrangerLimit(); got != int64(want) {
			t.Fatalf("limit %d, want %d", got, want)
		}
		for _, cl := range strangers[want:4] {
			cl.closed(time.Second)
		}
	}
	member.open()
	if ok, msg := member.publish(e.member, "still here"); !ok {
		t.Fatalf("member write under strain: %s", msg)
	}

	// no room: a new stranger hears auth-required and is closed
	late := e.dial()
	if _, reason := late.req("x", map[string]any{"kinds": []int{1}}); !strings.HasPrefix(reason, "auth-required:") {
		t.Fatalf("stranger with no room: %q", reason)
	}
	late.closed(time.Second)

	// calm again: the allotment reopens from 0
	e.load.Force(0)
	e.gate.Step(0)
	if got := e.gate.StrangerLimit(); got != 10 {
		t.Fatalf("limit after calm tick %d, want 10", got)
	}
	again := e.dial()
	if n, _ := again.req("a", map[string]any{"kinds": []int{1}}); n != 11 {
		t.Fatalf("after strain got %d", n)
	}
}

func TestAllotmentRule(t *testing.T) {
	a := Allotment{CPUOn: 0.8, Max: 2000}
	for _, c := range []struct {
		limit, used int
		cpu         float64
		want        int
	}{
		{1000, 901, 0.5, 1100}, // over 90%: +10%
		{1000, 900, 0.5, 1000}, // exactly 90%: hold
		{1000, 100, 0.5, 1000},
		{50, 50, 0.5, 60}, // +10 beats +10% below 100
		{0, 0, 0.5, 10},   // zero reopens
		{1900, 1900, 0.1, 2000},
		{1000, 901, 0.8, 450}, // strain: half the strangers connected
		{1000, 7, 0.95, 3},
		{1, 1, 0.9, 0},
		{0, 0, 0.9, 0},
	} {
		if got := a.Next(c.limit, c.used, c.cpu); got != c.want {
			t.Errorf("Next(%d, %d, %.2f) = %d, want %d", c.limit, c.used, c.cpu, got, c.want)
		}
	}
}

func TestStrangerQuerySlotsScale(t *testing.T) {
	e := newEnv(t, testConfig(), 0) // 8 queries per 1000
	for _, c := range []struct{ limit, want int }{{1000, 8}, {2000, 16}, {10, 1}, {0, 0}, {1100, 9}} {
		e.gate.setLimit(c.limit)
		if got := e.gate.strangerQ.cap; got != c.want {
			t.Errorf("limit %d: %d query slots, want %d", c.limit, got, c.want)
		}
	}
}

// under strain T2 queries wait for a T2 slot, T1 queries do not
func TestT2QueuesBehindT1UnderStrain(t *testing.T) {
	cfg := testConfig()
	cfg.T2Queries = 1
	e := newEnv(t, cfg, 3)
	t2 := nostr.Generate()
	e.gate.members.(StaticMembers)[nostr.GetPublicKey(t2)] = T2
	e.load.Force(1)
	if !e.gate.t2Q.acquire(t.Context(), time.Second) {
		t.Fatal("no T2 slot")
	}
	c2 := e.dial()
	c2.auth(t2)
	c2.send("REQ", "q", map[string]any{"kinds": []int{1}})
	got := make(chan int, 1)
	go func() { // a timed-out read breaks a gorilla conn, so read in the background
		n := 0
		for {
			m, err := c2.tryRead(5 * time.Second)
			if err != nil || m[0] == "EOSE" {
				got <- n
				return
			}
			n++
		}
	}()
	c1 := e.dial()
	c1.auth(e.member)
	if n, _ := c1.req("q", map[string]any{"kinds": []int{1}}); n != 3 {
		t.Fatalf("T1 got %d", n)
	}
	select {
	case n := <-got:
		t.Fatalf("T2 served (%d events) with its slots full", n)
	case <-time.After(300 * time.Millisecond):
	}
	e.gate.t2Q.release()
	if n := <-got; n != 3 {
		t.Fatalf("T2 got %d after the slot freed", n)
	}
	// calm: T2 is not queued
	e.load.Force(0)
	e.gate.t2Q.acquire(t.Context(), time.Second)
	defer e.gate.t2Q.release()
	if n, _ := c2.req("r", map[string]any{"kinds": []int{1}}); n != 3 {
		t.Fatalf("calm T2 got %d", n)
	}
}

func TestFileMembersTiers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "allow.txt")
	a, b, c := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	os.WriteFile(p, []byte(a.Hex()+"\n"+b.Hex()+" t2\n"+c.Hex()+" t1\n\n"), 0o644)
	m := &FileMembers{Path: p}
	if n, err := m.Reload(); n != 3 || err != nil {
		t.Fatalf("reload: %d %v", n, err)
	}
	if m.Tier(a) != T1 || m.Tier(b) != T2 || m.Tier(c) != T1 || m.Tier(nostr.GetPublicKey(nostr.Generate())) != T3 {
		t.Fatal("wrong tiers")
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
	if _, reason := third.req("a", map[string]any{"kinds": []int{1}}); !strings.HasPrefix(reason, "auth-required:") {
		t.Fatalf("third stranger: %q", reason)
	}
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
	e.strain()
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
	if _, err := m.Reload(); err == nil || m.Tier(pk) != T1 {
		t.Fatal("missing file dropped the set")
	}
}

// strain is what a flood does: strained, and one allotment tick at full CPU
func (e *env) strain() {
	e.load.Force(1)
	e.gate.Step(1)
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
	e.strain()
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
	e.strain()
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
	e.strain()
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
	if _, err := m.Reload(); err == nil || m.Tier(pk) != T1 {
		t.Fatal("empty file dropped the set")
	}
}

// a refused stranger gets one 1 s wait to AUTH; sending more does not extend it
func TestRefusedStrangerGraceDoesNotExtend(t *testing.T) {
	cfg := testConfig()
	cfg.AuthWait = 3 * time.Second
	cfg.StrangerConns, cfg.StrangerMax = 0, 0
	e := newEnv(t, cfg, 1)
	cl := e.dial()
	gone := make(chan time.Duration, 1)
	t0 := time.Now()
	go func() { // a timed-out read breaks a gorilla conn, so read in the background
		for {
			if _, err := cl.tryRead(5 * time.Second); err != nil {
				gone <- time.Since(t0)
				return
			}
		}
	}()
	for i := 0; ; i++ {
		select {
		case d := <-gone:
			if d < 900*time.Millisecond || d > 1600*time.Millisecond {
				t.Fatalf("closed after %v, want about 1 s", d)
			}
			return
		case <-time.After(300 * time.Millisecond):
			if time.Since(t0) > 2500*time.Millisecond {
				t.Fatal("a stranger kept its connection by resending")
			}
			b, _ := json.Marshal([]any{"REQ", fmt.Sprint("r", i), map[string]any{"kinds": []int{1}}})
			cl.c.WriteMessage(websocket.TextMessage, b)
		}
	}
}

// no REQ in a burst reads when the allotment has no room
func TestStrangerBurstWithNoRoom(t *testing.T) {
	cfg := testConfig()
	cfg.StrangerConns, cfg.StrangerMax = 0, 0
	e := newEnv(t, cfg, 3)
	for round := range 20 {
		cl := e.dial()
		for i := range 6 {
			cl.send("REQ", fmt.Sprint("s", i), map[string]any{"kinds": []int{1}})
		}
		for done := 0; done < 6; {
			switch m := cl.read(); m[0] {
			case "EVENT", "EOSE":
				t.Fatalf("round %d: a stranger read with no room: %v", round, m)
			case "CLOSED":
				done++
			}
		}
		cl.c.Close()
	}
	waitFor(t, "stranger count back to 0", func() bool { return e.gate.StrangerConns() == 0 })
}

// a member whose AUTH races its first REQ is never counted as a stranger,
// so strain cannot shed it
func TestAuthRacingReqIsNotAStranger(t *testing.T) {
	e := newEnv(t, testConfig(), 2)
	var members []*client
	for range 100 {
		cl := e.dial()
		ev := nip42.CreateUnsignedAuthEvent(cl.challenge, nostr.GetPublicKey(e.member), cl.url)
		ev.Sign(e.member)
		cl.send("AUTH", ev)
		cl.send("REQ", "a", map[string]any{"kinds": []int{1}})
		members = append(members, cl)
	}
	for _, cl := range members {
		for ok, eose := false, false; !ok || !eose; {
			switch m := cl.read(); m[0] {
			case "OK":
				ok = true
			case "EOSE":
				eose = true
			}
		}
	}
	waitFor(t, "no strangers", func() bool { return e.gate.StrangerConns() == 0 })
	e.strain()
	for _, cl := range members {
		cl.open()
	}
}

// the interleaving above is too narrow to hit over a socket: onAuth runs
// completely between onRead's admitted check and its slot, so drive it directly
func TestSlotTakenAfterAuthIsGivenBack(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	c := &conn{timer: time.AfterFunc(time.Hour, func() {})}
	c.admitted.Store(true) // onAuth found no slot to release
	if ok, _ := e.gate.takeSlot(c); !ok {
		t.Fatal("refused")
	}
	if c.stranger.Load() || e.gate.StrangerConns() != 0 {
		t.Fatalf("admitted conn holds a stranger slot (stranger=%v count=%d)", c.stranger.Load(), e.gate.StrangerConns())
	}
}

type testMeter struct {
	stored, unstored, served, queries, conns atomic.Int64
	who                                      atomic.Pointer[nostr.PubKey]
}

func (m *testMeter) Stored(pk nostr.PubKey, n int)   { m.who.Store(&pk); m.stored.Add(int64(n)) }
func (m *testMeter) Unstored(pk nostr.PubKey, n int) { m.who.Store(&pk); m.unstored.Add(int64(n)) }
func (m *testMeter) Served(pk nostr.PubKey, n int)   { m.who.Store(&pk); m.served.Add(int64(n)) }
func (m *testMeter) Queried(pk nostr.PubKey, _ time.Duration) {
	m.who.Store(&pk)
	m.queries.Add(1)
}
func (m *testMeter) Connected(pk nostr.PubKey) { m.who.Store(&pk); m.conns.Add(1) }

func TestRefusedAuthGetsOneNotify(t *testing.T) {
	e := newEnv(t, testConfig(), 5)
	var asked atomic.Int32
	e.gate.Invite = func(pk nostr.PubKey) string {
		asked.Add(1)
		return "pay here\nlnbc1fake"
	}
	cl := e.dial()
	sk := nostr.Generate()
	cl.refusedAuth(sk)
	// the NOTIFY follows the OK false, which is what Amethyst correlates
	if m := cl.read(); m[0] != "NOTIFY" || m[1] != "pay here\nlnbc1fake" {
		t.Fatalf("after refused AUTH: %v", m)
	}
	// the refused key still reads as a stranger (a refused AUTH alone does
	// not hold the connection past AuthWait), and its write hears
	// restricted:, not auth-required: (which would make the client AUTH again)
	if n, _ := cl.req("a", map[string]any{"kinds": []int{1}}); n != 5 {
		t.Fatalf("refused key read %d", n)
	}
	if ok, msg := cl.publish(sk, "x"); ok || !strings.HasPrefix(msg, "restricted:") {
		t.Fatalf("refused key write: ok=%v %q", ok, msg)
	}
	// a second refused AUTH on the same connection asks no more (last: a
	// read timeout ends the client connection)
	cl.refusedAuth(sk)
	if m, err := cl.tryRead(200 * time.Millisecond); err == nil {
		t.Fatalf("second NOTIFY on one connection: %v", m)
	}
	if asked.Load() != 1 {
		t.Fatalf("Invite called %d times", asked.Load())
	}
}

func TestEmptyInviteSendsNoNotify(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	e.gate.Invite = func(nostr.PubKey) string { return "" }
	cl := e.dial()
	cl.refusedAuth(nostr.Generate())
	if m, err := cl.tryRead(300 * time.Millisecond); err == nil {
		t.Fatalf("NOTIFY with an empty invitation: %v", m)
	}
}

func TestMemberUseIsMetered(t *testing.T) {
	e := newEnv(t, testConfig(), 20)
	m := &testMeter{}
	e.gate.Meter = m
	// a stranger's reads are not metered
	st := e.dial()
	st.req("s", map[string]any{"kinds": []int{1}})
	if m.queries.Load() != 0 || m.served.Load() != 0 {
		t.Fatal("stranger read metered")
	}
	cl := e.dial()
	cl.auth(e.member)
	if n, _ := cl.req("a", map[string]any{"kinds": []int{1}}); n != 20 {
		t.Fatalf("got %d", n)
	}
	served := m.served.Load()
	// 20 notes of ~ 330 + len("note NN") bytes
	if m.queries.Load() != 1 || served < 20*330 || served > 20*400 {
		t.Fatalf("queries %d served %d", m.queries.Load(), served)
	}
	if ok, msg := cl.publish(e.member, "hello"); !ok {
		t.Fatal(msg)
	}
	waitFor(t, "stored bytes", func() bool { return m.stored.Load() > 0 })
	if got := *m.who.Load(); got != nostr.GetPublicKey(e.member) {
		t.Fatal("metered the wrong key")
	}
	// a live event sent to the member's open subscription counts as served
	before := m.served.Load()
	other := e.dial()
	other.auth(e.member)
	if ok, msg := other.publish(e.member, "live"); !ok {
		t.Fatal(msg)
	}
	if ev := cl.read(); ev[0] != "EVENT" {
		t.Fatalf("live: %v", ev)
	}
	waitFor(t, "live served bytes", func() bool { return m.served.Load() > before })
}

// review fix: under strain a refused key's write still hears restricted:,
// or the client AUTHs with the same key again, in a loop
func TestRefusedKeyWriteUnderStrain(t *testing.T) {
	e := newEnv(t, testConfig(), 3)
	cl := e.dial()
	sk := nostr.Generate()
	cl.refusedAuth(sk)
	cl.req("a", map[string]any{"kinds": []int{1}}) // takes a stranger slot
	e.load.Force(1)
	if ok, msg := cl.publish(sk, "x"); ok || !strings.HasPrefix(msg, "restricted:") {
		t.Fatalf("strained refused write: ok=%v %q", ok, msg)
	}
}

// a member's REQ sent the moment it reads OK must already be served as a
// member: khatru used to send the OK before running OnAuth, so a REQ that
// overtook a slow OnAuth was read as a stranger's
func TestReqRightAfterAuthOKIsMember(t *testing.T) {
	cfg := testConfig()
	cfg.StrangerConns, cfg.StrangerMax = 0, 0 // a REQ read as a stranger is refused
	e := newEnv(t, cfg, 1)
	onAuth := e.rl.OnAuth
	e.rl.OnAuth = func(ctx context.Context, pk nostr.PubKey) {
		time.Sleep(100 * time.Millisecond)
		onAuth(ctx, pk)
	}
	cl := e.dial()
	cl.auth(e.member)
	cl.open()
}

// members may ask for more than the store's cap per query, or limit -1 for
// everything; they pay for what they pull. Strangers keep their cap.
func TestMemberLimitBeyondPageSize(t *testing.T) {
	cfg := testConfig()
	cfg.PageSize = 50
	e := newEnv(t, cfg, 0)
	// three events per second, so pages end inside a second
	for i := range 400 {
		ev := nostr.Event{Kind: 1, CreatedAt: nostr.Timestamp(1700000000 + i/3), Content: fmt.Sprint("n", i)}
		ev.Sign(e.member)
		if err := e.db.SaveEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	m := &testMeter{}
	e.gate.Meter = m
	cl := e.dial()
	cl.auth(e.member)
	for _, c := range []struct {
		limit any
		want  int
	}{{-1, 400}, {int64(9223372036854775807), 400}, {120, 120}, {30, 30}, {nil, 400}} { // no limit: the store's own cap, 500 here, not paged
		f := map[string]any{"kinds": []int{1}}
		if c.limit != nil {
			f["limit"] = c.limit
		}
		ids := map[string]bool{}
		cl.send("REQ", "p", f)
		for {
			msg := cl.read()
			if msg[0] == "EOSE" {
				break
			}
			if msg[0] == "EVENT" {
				ids[msg[2].(map[string]any)["id"].(string)] = true
			}
		}
		cl.send("CLOSE", "p")
		if len(ids) != c.want {
			t.Errorf("limit %v: %d distinct events, want %d", c.limit, len(ids), c.want)
		}
	}
	if m.queries.Load() != 5 {
		t.Errorf("a paged query must be metered once, got %d", m.queries.Load())
	}
	st := e.dial()
	if n, _ := st.req("s", map[string]any{"kinds": []int{1}, "limit": -1}); n != cfg.StrangerLimit {
		t.Fatalf("stranger limit -1 got %d", n)
	}
}

func TestStorageLeavesTheMeter(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	m := &testMeter{}
	e.gate.Meter = m
	cl := e.dial()
	cl.auth(e.member)
	if m.conns.Load() != 1 {
		t.Fatalf("admitted connections %d", m.conns.Load())
	}
	// a replaced profile stops costing; the new one costs
	p1 := nostr.Event{Kind: 0, CreatedAt: nostr.Now() - 10, Content: `{"name":"a"}`}
	p1.Sign(e.member)
	if ok, msg := cl.publishEvent(p1); !ok {
		t.Fatal(msg)
	}
	p2 := nostr.Event{Kind: 0, CreatedAt: nostr.Now(), Content: `{"name":"bb"}`}
	p2.Sign(e.member)
	if ok, msg := cl.publishEvent(p2); !ok {
		t.Fatal(msg)
	}
	waitFor(t, "replaced profile unstored", func() bool { return m.unstored.Load() == int64(EventSize(p1)) })
	if m.stored.Load() != int64(EventSize(p1)+EventSize(p2)) {
		t.Fatalf("stored %d", m.stored.Load())
	}
	// an older version and a repeat are not stored, so not billed as stored
	if ok, msg := cl.publishEvent(p1); !ok {
		t.Fatalf("older replaceable: %s", msg)
	}
	if ok, msg := cl.publishEvent(p2); !ok {
		t.Fatalf("repeat: %s", msg)
	}
	if m.stored.Load() != int64(EventSize(p1)+EventSize(p2)) {
		t.Fatalf("older or repeated replaceable billed as stored: %d", m.stored.Load())
	}
	// a kind-5 deletion stops the note's cost
	note := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "bye"}
	note.Sign(e.member)
	cl.publishEvent(note)
	del := nostr.Event{Kind: 5, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"e", note.ID.Hex()}}}
	del.Sign(e.member)
	if ok, msg := cl.publishEvent(del); !ok {
		t.Fatal(msg)
	}
	waitFor(t, "deleted note unstored", func() bool { return m.unstored.Load() == int64(EventSize(p1)+EventSize(note)) })
}

// review fix: a page ending on created_at 0 restarted from the newest event
// with the seen set cleared, so limit -1 never ended
func TestPagingEndsAtTimestampZero(t *testing.T) {
	cfg := testConfig()
	cfg.PageSize = 50
	e := newEnv(t, cfg, 0)
	for i := range 60 {
		ts := nostr.Timestamp(0)
		if i >= 30 {
			ts = nostr.Timestamp(1700000000 + i)
		}
		ev := nostr.Event{Kind: 1, CreatedAt: ts, Content: fmt.Sprint("z", i)}
		ev.Sign(e.member)
		e.db.SaveEvent(ev)
	}
	cl := e.dial()
	cl.auth(e.member)
	cl.send("REQ", "z", map[string]any{"kinds": []int{1}, "limit": -1})
	ids := map[string]bool{}
	for n := 0; ; n++ {
		m, err := cl.tryRead(2 * time.Second)
		if err != nil || n > 200 {
			t.Fatalf("no EOSE after %d messages (%d distinct): %v", n, len(ids), err)
		}
		if m[0] == "EOSE" {
			break
		}
		ids[m[2].(map[string]any)["id"].(string)] = true
	}
	if len(ids) < 50 {
		t.Fatalf("got %d distinct", len(ids))
	}
}

// review fix: the key billed when an event was stored is the one relieved,
// whoever removes it; events stored before billing relieve nobody
func TestStorageRelievesThePayer(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	m := &testMeter{}
	e.gate.Meter = m
	// stored before billing: no payer
	old := nostr.Event{Kind: 1, CreatedAt: nostr.Now() - 100, Content: "history"}
	old.Sign(e.member)
	e.db.SaveEvent(old)
	cl := e.dial()
	cl.auth(e.member)
	del := nostr.Event{Kind: 5, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"e", old.ID.Hex()}}}
	del.Sign(e.member)
	if ok, msg := cl.publishEvent(del); !ok {
		t.Fatal(msg)
	}
	time.Sleep(100 * time.Millisecond)
	if m.unstored.Load() != 0 {
		t.Fatalf("deleting pre-billing history relieved %d bytes", m.unstored.Load())
	}
}

// members' reads of old paid-for events are counted toward making them free
// for their payer; strangers' reads and reads of new events are not
func TestMemberReadsOfOldEventsCount(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	e.gate.Meter = &testMeter{}
	px := e.gate.Payers.(*payers.Index)
	cl := e.dial()
	cl.auth(e.member)
	old := nostr.Event{Kind: 1, CreatedAt: nostr.Now() - 60*86400, Content: "an old post"}
	old.Sign(e.member)
	fresh := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "a new post"}
	fresh.Sign(e.member)
	for _, ev := range []nostr.Event{old, fresh} {
		if ok, msg := cl.publishEvent(ev); !ok {
			t.Fatal(msg)
		}
	}
	ids := map[string]any{"ids": []string{old.ID.Hex(), fresh.ID.Hex()}}

	st := e.dial()
	if n, _ := st.req("s", ids); n != 2 {
		t.Fatalf("stranger got %d", n)
	}
	px.Flush(time.Now())
	if ch, _, _ := px.Roll(time.Now(), 1); len(ch) != 0 {
		t.Fatalf("a stranger's read counted: %v", ch)
	}

	if n, _ := cl.req("m", ids); n != 2 {
		t.Fatalf("member got %d", n)
	}
	px.Flush(time.Now())
	ch, free, _ := px.Roll(time.Now(), 1)
	if len(ch) != 1 || !ch[0].Free || ch[0].Payer != nostr.GetPublicKey(e.member) || ch[0].Size != EventSize(old) || free != 1 {
		t.Fatalf("want the old event freed, got %v (%d free)", ch, free)
	}
}

type liveMembers struct{ m sync.Map }

func (l *liveMembers) Tier(pk nostr.PubKey) Tier {
	if v, ok := l.m.Load(pk); ok {
		return v.(Tier)
	}
	return T3
}

// The tier is decided at AUTH, so a member whose funding ran out while
// connected would go on unpaid: its connections are closed, and its next
// AUTH is a stranger's. A key that was funded again in between keeps them.
func TestUnfundedMemberIsDisconnected(t *testing.T) {
	e := newEnv(t, testConfig(), 3)
	members := &liveMembers{}
	e.gate.members = members
	out, topped, other := nostr.Generate(), nostr.Generate(), nostr.Generate()
	var cls []*client
	for _, sk := range []nostr.SecretKey{out, topped, other} {
		members.m.Store(nostr.GetPublicKey(sk), T2)
		cl := e.dial()
		cl.auth(sk)
		cls = append(cls, cl)
	}
	stranger := e.dial()
	stranger.req("s", map[string]any{"kinds": []int{1}})
	members.m.Store(nostr.GetPublicKey(out), T3)
	unpaid := map[nostr.PubKey]bool{nostr.GetPublicKey(out): true, nostr.GetPublicKey(topped): true, nostr.GetPublicKey(nostr.Generate()): true}
	if n := e.gate.Unfunded(unpaid); n != 1 {
		t.Fatalf("closed %d connections, want 1", n)
	}
	cls[0].closed(2 * time.Second)
	cls[1].open() // unpaid in that flush, but funded again since
	cls[2].open() // not in the list
	stranger.open()
	if n := e.gate.Unfunded(nil); n != 0 {
		t.Fatalf("closed %d with nobody unpaid", n)
	}
	again := e.dial()
	again.refusedAuth(out)
}

// Sponsored hears of a sponsored key's admitted connection, once per
// connection, and of nobody else's: not a paying member's, not a refused
// key's.
func TestSponsoredHearsOfT2SignInsOnly(t *testing.T) {
	e := newEnv(t, testConfig(), 1)
	var mu sync.Mutex
	var heard []nostr.PubKey
	e.gate.Sponsored = func(pk nostr.PubKey) {
		mu.Lock()
		heard = append(heard, pk)
		mu.Unlock()
	}
	t1, t2, t3 := nostr.Generate(), nostr.Generate(), nostr.Generate()
	e.gate.members.(StaticMembers)[nostr.GetPublicKey(t1)] = T1
	e.gate.members.(StaticMembers)[nostr.GetPublicKey(t2)] = T2
	e.dial().auth(t1)
	e.dial().refusedAuth(t3)
	c := e.dial()
	c.auth(t2)
	c.auth(t2) // again on the same connection
	if n, _ := c.req("a", map[string]any{"kinds": []int{1}}); n != 1 {
		t.Fatalf("sponsored key read %d", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(heard) != 1 || heard[0] != nostr.GetPublicKey(t2) {
		t.Fatalf("heard of %v, want the sponsored key once", heard)
	}
}
