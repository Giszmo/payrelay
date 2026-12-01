package gate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"

	"github.com/Giszmo/payrelay/internal/payers"
)

// until fails the test unless cond holds within two seconds.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

// queue adds a job for key to l and returns once it waits there.
func queue(t *testing.T, l *line, key nostr.PubKey, fn func() error) chan error {
	t.Helper()
	was, _ := l.Waiting()
	res := make(chan error, 1)
	go func() { res <- l.Do(key, fn) }()
	until(t, "the job waits in line", func() bool { n, _ := l.Waiting(); return n == was+1 })
	return res
}

// heldLine is a line whose server is busy with a job that ends when the returned
// function is called, so that what is queued meanwhile waits.
func heldLine(t *testing.T) (*line, func()) {
	t.Helper()
	l := &line{}
	started, release := make(chan struct{}), make(chan struct{})
	go l.Do(nostr.PubKey{0xff}, func() error { close(started); <-release; return nil })
	<-started
	return l, func() { close(release) }
}

func TestLineGivesEveryKeyATurn(t *testing.T) {
	l, release := heldLine(t)
	a, b, c := nostr.PubKey{1}, nostr.PubKey{2}, nostr.PubKey{3}
	var mu sync.Mutex
	var order []string
	say := func(s string) func() error {
		return func() error { mu.Lock(); order = append(order, s); mu.Unlock(); return nil }
	}
	var all []chan error
	for i := range 4 {
		all = append(all, queue(t, l, a, say(fmt.Sprint("a", i))))
	}
	all = append(all, queue(t, l, b, say("b0")))
	all = append(all, queue(t, l, c, say("c0")))
	if jobs, keys := l.Waiting(); jobs != 6 || keys != 3 {
		t.Fatalf("waiting: %d jobs of %d keys", jobs, keys)
	}
	time.Sleep(20 * time.Millisecond)
	release()
	for _, res := range all {
		if err := <-res; err != nil {
			t.Fatal(err)
		}
	}
	// b and c came after all of a's, and still go second and third
	if want := []string{"a0", "b0", "c0", "a1", "a2", "a3"}; !slices.Equal(order, want) {
		t.Fatalf("order %v, want %v", order, want)
	}
	if jobs, keys := l.Waiting(); jobs != 0 || keys != 0 {
		t.Fatalf("after: %d jobs of %d keys", jobs, keys)
	}
	if peak := l.Peak(); peak < 20*time.Millisecond {
		t.Fatalf("peak wait %v, the jobs waited over 20 ms", peak)
	}
	if peak := l.Peak(); peak != 0 {
		t.Fatalf("peak wait %v after it was asked", peak)
	}
	// what a key waits behind its own jobs is not counted
	l, release = heldLine(t)
	l.Peak()
	first := queue(t, l, a, say("first"))
	time.Sleep(time.Millisecond)
	l.Peak() // forget what the held job counted, if it did
	behind := queue(t, l, a, func() error { time.Sleep(20 * time.Millisecond); return nil })
	last := queue(t, l, a, say("last"))
	release()
	<-first
	early := l.Peak()
	<-behind
	<-last
	if late := l.Peak(); late != 0 {
		t.Fatalf("peak wait %v (%v before): a job that waited 20 ms behind its own key's counted", late, early)
	}
	// a key that comes back joins at the end again, and the line serves on
	if err := l.Do(a, say("again")); err != nil || order[len(order)-1] != "again" {
		t.Fatalf("after the line emptied: %v %v", err, order)
	}
}

func TestLineReturnsWhatTheJobReturned(t *testing.T) {
	l := &line{}
	key := nostr.PubKey{1}
	if err := l.Do(key, func() error { return errors.New("its own error") }); err == nil || err.Error() != "its own error" {
		t.Fatalf("a job's error: %v", err)
	}
	if err := l.Do(key, func() error { return nil }); err != nil {
		t.Fatalf("a job without error: %v", err)
	}
}

func TestBacklogHoldsAKeyBack(t *testing.T) {
	b := &backlog{max: 2, maxBytes: 1000}
	key, other := nostr.PubKey{1}, nostr.PubKey{2}
	ctx := context.Background()
	d1, d2 := b.enter(ctx, key, 100), b.enter(ctx, key, 100)
	// another key is not held up by this one
	b.enter(ctx, other, 100)()
	entered := make(chan func(), 1)
	go func() { entered <- b.enter(ctx, key, 100) }()
	select {
	case <-entered:
		t.Fatal("a third message entered with two in the works")
	case <-time.After(30 * time.Millisecond):
	}
	// a waiter whose connection ends gives up
	gone, cancel := context.WithCancel(ctx)
	gaveUp := make(chan func(), 1)
	go func() { gaveUp <- b.enter(gone, key, 100) }()
	cancel()
	if done := <-gaveUp; done != nil {
		t.Fatal("entered though its context ended")
	}
	d1()
	d3 := <-entered
	d2()
	d3()
	if len(b.keys) != 0 {
		t.Fatalf("%d keys kept after all their messages were done", len(b.keys))
	}

	// bytes bound it too, but one message always passes
	big := b.enter(ctx, key, 5000)
	go func() { entered <- b.enter(ctx, key, 1) }()
	select {
	case <-entered:
		t.Fatal("entered past the byte bound")
	case <-time.After(30 * time.Millisecond):
	}
	big()
	(<-entered)()
	small := b.enter(ctx, key, 600)
	go func() { entered <- b.enter(ctx, key, 600) }()
	select {
	case <-entered:
		t.Fatal("1200 bytes entered a bound of 1000")
	case <-time.After(30 * time.Millisecond):
	}
	small()
	(<-entered)()
}

// slowStore makes every save of a note wait for a token from step, and tells
// entered which note the store is about to save.
type slowStore struct {
	step    chan struct{}
	mu      sync.Mutex
	entered []string
}

func (s *slowStore) setup(rl *khatru.Relay) {
	save := rl.StoreEvent
	rl.StoreEvent = func(ctx context.Context, e nostr.Event) error {
		s.mu.Lock()
		s.entered = append(s.entered, e.Content)
		s.mu.Unlock()
		<-s.step
		return save(ctx, e)
	}
}

func (s *slowStore) order() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.entered)
}

func note(sk nostr.SecretKey, content string) nostr.Event {
	return signed(sk, nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: content})
}

// oks reads n OKs and fails the test on a refusal.
func (cl *client) oks(n int) {
	cl.t.Helper()
	for n > 0 {
		m := cl.read()
		if m[0] != "OK" {
			continue
		}
		if m[2] != true {
			cl.t.Fatalf("refused: %v", m)
		}
		n--
	}
}

func TestMemberWritesWhileAnotherFloods(t *testing.T) {
	s := &slowStore{step: make(chan struct{})}
	cfg := testConfig()
	cfg.MemberBacklog = 0 // the whole flood is to wait in line
	e := newEnvWith(t, cfg, 0, s.setup)
	other := e.addMember()
	flood := e.dial()
	flood.auth(e.member)
	const n = 40
	for i := range n {
		flood.send("EVENT", note(e.member, fmt.Sprint("flood ", i)))
	}
	// one is in the store, which is stuck; the others wait their turn
	until(t, "the flood waits in line", func() bool { jobs, _ := e.gate.writes.Waiting(); return jobs == n-1 })
	cl := e.dial()
	cl.auth(other)
	cl.send("EVENT", note(other, "hello"))
	until(t, "the other member's note waits too", func() bool { _, keys := e.gate.writes.Waiting(); return keys == 2 })
	close(s.step)
	cl.oks(1)
	flood.oks(n)
	// the note goes in after the flood's event that was being stored and
	// the one whose turn was next, not after the other thirty-eight
	if at := slices.Index(s.order(), "hello"); at != 2 {
		t.Fatalf("the member's note was write number %d of %d", at+1, n+1)
	}
}

func TestFloodIsReadAtTheStoresPace(t *testing.T) {
	s := &slowStore{step: make(chan struct{})}
	cfg := testConfig()
	cfg.MemberBacklog = 4
	e := newEnvWith(t, cfg, 0, s.setup)
	pk := nostr.GetPublicKey(e.member)
	inWorks := func() int {
		e.gate.backlog.mu.Lock()
		defer e.gate.backlog.mu.Unlock()
		if h := e.gate.backlog.keys[pk]; h != nil {
			return h.n
		}
		return 0
	}
	// two connections of the member share the bound
	a, b := e.dial(), e.dial()
	a.auth(e.member)
	b.auth(e.member)
	const n = 30
	for i := range n {
		cl := a
		if i%2 == 1 {
			cl = b
		}
		cl.send("EVENT", note(e.member, fmt.Sprint("flood ", i)))
	}
	until(t, "four messages are in the works", func() bool { return inWorks() == 4 })
	time.Sleep(50 * time.Millisecond)
	if got := inWorks(); got != 4 {
		t.Fatalf("%d messages in the works, the bound is 4", got)
	}
	if jobs, _ := e.gate.writes.Waiting(); jobs > 3 {
		t.Fatalf("%d writes wait in line with 4 messages in the works", jobs)
	}
	// nothing was refused: all of it is stored once the store moves again
	close(s.step)
	a.oks(n / 2)
	b.oks(n / 2)
	if got, _ := e.db.CountEvents(nostr.Filter{Kinds: []nostr.Kind{1}}); got != n {
		t.Fatalf("%d of %d stored", got, n)
	}
	until(t, "the member's backlog is forgotten", func() bool { return inWorks() == 0 })
}

// What a connection sent is stored and billed to its member though the
// connection has ended by the time its turn comes: it used to be stored for
// free.
func TestWritesOfAnEndedConnectionAreBilled(t *testing.T) {
	s := &slowStore{step: make(chan struct{})}
	e := newEnvWith(t, testConfig(), 0, s.setup)
	m := &testMeter{}
	e.gate.Meter = m
	cl := e.dial()
	cl.auth(e.member)
	first, second := note(e.member, "first"), note(e.member, "second")
	cl.send("EVENT", first)
	until(t, "the first note is in the store", func() bool { return len(s.order()) == 1 })
	cl.send("EVENT", second)
	until(t, "the second note waits in line", func() bool { jobs, _ := e.gate.writes.Waiting(); return jobs == 1 })
	cl.c.Close()
	until(t, "the relay noticed the close", e.noConns)
	close(s.step)
	until(t, "both notes are stored", func() bool { return e.stored(first.ID) && e.stored(second.ID) })
	until(t, "both notes are billed", func() bool { return m.stored.Load() == int64(EventSize(first)+EventSize(second)) })
	for _, id := range []nostr.ID{first.ID, second.ID} {
		if pk, ok := e.gate.Payers.(*payers.Index).Payer(id); !ok || pk != nostr.GetPublicKey(e.member) {
			t.Fatalf("payer of a stored note: %v %v", pk, ok)
		}
	}
}

func (e *env) noConns() bool {
	n := 0
	e.gate.conns.Range(func(_, _ any) bool { n++; return true })
	return n == 0
}

// A deletion waits its turn like a write, and is done though its connection
// has ended by then.
func TestDeletionWaitsItsTurn(t *testing.T) {
	var e *env
	started, release := make(chan struct{}), make(chan struct{})
	e = newEnvWith(t, testConfig(), 0, func(rl *khatru.Relay) {
		save := rl.StoreEvent
		rl.StoreEvent = func(ctx context.Context, ev nostr.Event) error {
			err := save(ctx, ev)
			if ev.Kind == nostr.KindDeletion {
				// keep the line busy from the moment the request is stored
				go e.gate.writes.Do(nostr.PubKey{0xff}, func() error { close(started); <-release; return nil })
				until(t, "the line is kept busy", func() bool { jobs, _ := e.gate.writes.Waiting(); return jobs == 1 })
			}
			return err
		}
	})
	m := &testMeter{}
	e.gate.Meter = m
	cl := e.dial()
	cl.auth(e.member)
	target := note(e.member, "to go")
	mustPublish(t, cl, target)
	cl.send("EVENT", signed(e.member, nostr.Event{Kind: 5, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"e", target.ID.Hex()}}}))
	<-started
	until(t, "the deletion waits in line", func() bool { jobs, _ := e.gate.writes.Waiting(); return jobs == 1 })
	if !e.stored(target.ID) {
		t.Fatal("deleted before its turn")
	}
	cl.c.Close()
	until(t, "the relay noticed the close", e.noConns)
	close(release)
	until(t, "the note is deleted", func() bool { return !e.stored(target.ID) })
	until(t, "its payer is relieved", func() bool { return m.unstored.Load() == int64(EventSize(target)) })
}

// A reader held back for longer than the pong wait is not closed for the
// pongs it could not read meanwhile.
func TestHeldBackConnectionStaysOpen(t *testing.T) {
	s := &slowStore{step: make(chan struct{})}
	cfg := testConfig()
	cfg.MemberBacklog = 1
	e := newEnvWith(t, cfg, 0, func(rl *khatru.Relay) {
		rl.PongWait, rl.PingPeriod = 1200*time.Millisecond, 300*time.Millisecond
		s.setup(rl)
	})
	cl := e.dial()
	cl.auth(e.member)
	cl.send("EVENT", note(e.member, "one"))
	cl.send("EVENT", note(e.member, "two"))
	// the client answers pings while it waits for its OKs
	got := make(chan error, 1)
	go func() {
		for n := 0; n < 3; {
			m, err := cl.tryRead(5 * time.Second)
			if err != nil {
				got <- err
				return
			}
			if m[0] == "OK" {
				n++
			}
		}
		got <- nil
	}()
	time.Sleep(1500 * time.Millisecond)
	close(s.step)
	time.Sleep(50 * time.Millisecond)
	cl.send("EVENT", note(e.member, "three"))
	if err := <-got; err != nil {
		t.Fatalf("the connection did not live to hear its three OKs: %v", err)
	}
}
