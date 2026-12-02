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
	"fiatjaf.com/nostr/eventstore"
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

// testLine is a line of functions. Its Run tells batches what it was given.
type testLine = line[*testJob]

type testJob struct {
	fn  func() error
	err error
}

func newTestLine(max, maxBytes int, batches chan<- int) *testLine {
	return &testLine{Max: max, MaxBytes: maxBytes, Run: func(batch []*testJob) {
		for _, j := range batch {
			j.err = j.fn()
		}
		if batches != nil {
			batches <- len(batch)
		}
	}}
}

func do(l *testLine, key nostr.PubKey, fn func() error) error {
	j := &testJob{fn: fn}
	l.Do(key, j, 100)
	return j.err
}

// queue adds a job for key to l and returns once it waits there.
func queue(t *testing.T, l *testLine, key nostr.PubKey, fn func() error) chan error {
	t.Helper()
	was, _ := l.Waiting()
	res := make(chan error, 1)
	go func() { res <- do(l, key, fn) }()
	until(t, "the job waits in line", func() bool { n, _ := l.Waiting(); return n == was+1 })
	return res
}

// hold keeps l's server busy with a job that ends when the returned function
// is called, so that what is queued meanwhile waits.
func hold(t *testing.T, l *testLine) func() {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	go do(l, nostr.PubKey{0xff}, func() error { close(started); <-release; return nil })
	<-started
	return func() { close(release) }
}

// heldLine is a held line that gives every write its own batch.
func heldLine(t *testing.T) (*testLine, func()) {
	t.Helper()
	l := newTestLine(1, 0, nil)
	return l, hold(t, l)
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
	if err := do(l, a, say("again")); err != nil || order[len(order)-1] != "again" {
		t.Fatalf("after the line emptied: %v %v", err, order)
	}
}

func TestLineReturnsWhatTheJobReturned(t *testing.T) {
	l := newTestLine(1, 0, nil)
	key := nostr.PubKey{1}
	if err := do(l, key, func() error { return errors.New("its own error") }); err == nil || err.Error() != "its own error" {
		t.Fatalf("a job's error: %v", err)
	}
	if err := do(l, key, func() error { return nil }); err != nil {
		t.Fatalf("a job without error: %v", err)
	}
}

// A batch is one write of each waiting key, round after round, until it is
// full: the keys that write little are in the next batch whole, and the one
// that writes a lot fills what is left.
func TestLineTakesBatchesInRotation(t *testing.T) {
	batches := make(chan int, 10)
	l := newTestLine(4, 1<<20, batches)
	release := hold(t, l)
	a, b, c := nostr.PubKey{1}, nostr.PubKey{2}, nostr.PubKey{3}
	var mu sync.Mutex
	var order []string
	say := func(s string) func() error {
		return func() error { mu.Lock(); order = append(order, s); mu.Unlock(); return nil }
	}
	var all []chan error
	for i := range 6 {
		all = append(all, queue(t, l, a, say(fmt.Sprint("a", i))))
	}
	all = append(all, queue(t, l, b, say("b0")), queue(t, l, c, say("c0")), queue(t, l, c, say("c1")))
	release()
	for _, res := range all {
		<-res
	}
	if want := []string{"a0", "b0", "c0", "a1", "c1", "a2", "a3", "a4", "a5"}; !slices.Equal(order, want) {
		t.Fatalf("order %v, want %v", order, want)
	}
	if got := []int{<-batches, <-batches, <-batches, <-batches}; !slices.Equal(got, []int{1, 4, 4, 1}) {
		t.Fatalf("batches of %v writes, want the held one, 4, 4 and 1", got)
	}

	// bytes bound a batch too, and a write over the bound is one by itself;
	// every job here is 100 bytes
	l = newTestLine(100, 250, batches)
	release = hold(t, l)
	all = all[:0]
	for range 5 {
		all = append(all, queue(t, l, a, say("")))
	}
	release()
	for _, res := range all {
		<-res
	}
	if got := []int{<-batches, <-batches, <-batches, <-batches}; !slices.Equal(got, []int{1, 2, 2, 1}) {
		t.Fatalf("batches of %v writes under a bound of 250 bytes, want the held one, 2, 2 and 1", got)
	}
	l = newTestLine(100, 50, batches)
	if err := do(l, a, say("")); err != nil || <-batches != 1 {
		t.Fatal("a write larger than the bound did not go alone")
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

// hookedStore puts a function in front of every save, in a batch or not,
// and counts the writes of each batch.
type hookedStore struct {
	eventstore.Batcher
	save func(e nostr.Event, save func() error) error

	mu      sync.Mutex
	batches []int
}

func (h *hookedStore) Batch(fn func(eventstore.Tx) error) error {
	tx := &hookedTx{h: h}
	err := h.Batcher.Batch(func(inner eventstore.Tx) error {
		tx.Tx = inner
		return fn(tx)
	})
	h.mu.Lock()
	h.batches = append(h.batches, tx.n)
	h.mu.Unlock()
	return err
}

func (h *hookedStore) sizes() []int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.batches)
}

type hookedTx struct {
	eventstore.Tx
	h *hookedStore
	n int
}

func (t *hookedTx) SaveEvent(e nostr.Event) error {
	t.n++
	return t.h.save(e, func() error { return t.Tx.SaveEvent(e) })
}

func (t *hookedTx) ReplaceEvent(e nostr.Event) ([]nostr.Event, bool, error) {
	t.n++
	return t.Tx.ReplaceEvent(e)
}

func (t *hookedTx) DeleteEvent(id nostr.ID) (nostr.Event, bool, error) {
	t.n++
	return t.Tx.DeleteEvent(id)
}

// hook puts save in front of the gate's store; use it as newEnvWith's setup.
func hook(save func(e nostr.Event, save func() error) error) (*hookedStore, func(*khatru.Relay, *Gate)) {
	h := &hookedStore{save: save}
	return h, func(_ *khatru.Relay, g *Gate) {
		h.Batcher = g.Store
		g.Store = h
	}
}

// slowStore makes every save of a note wait for a token from step, and tells
// entered which note the store is about to save.
type slowStore struct {
	*hookedStore
	step    chan struct{}
	mu      sync.Mutex
	entered []string
}

func (s *slowStore) setup(rl *khatru.Relay, g *Gate) {
	var set func(*khatru.Relay, *Gate)
	s.hookedStore, set = hook(func(e nostr.Event, save func() error) error {
		s.mu.Lock()
		s.entered = append(s.entered, e.Content)
		s.mu.Unlock()
		<-s.step
		return save()
	})
	set(rl, g)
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
	cfg.WriteBatch = 1    // and to go in one by one, to see the turns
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
		if pk, ok := e.payer(id); !ok || pk != nostr.GetPublicKey(e.member) {
			t.Fatalf("payer of a stored note: %v %v", pk, ok)
		}
	}
}

// payer is the key recorded as paying for the stored event id.
func (e *env) payer(id nostr.ID) (nostr.PubKey, bool) {
	return e.gate.Payers.(*payers.Index).Payer(id)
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
	_, setup := hook(func(ev nostr.Event, save func() error) error {
		if ev.Content == "busy" {
			close(started)
			<-release
			return nil
		}
		err := save()
		if ev.Kind == nostr.KindDeletion {
			// keep the line busy from the moment the request is stored
			go e.gate.writes.Do(nostr.PubKey{0xfe}, &write{op: opSave, e: nostr.Event{Content: "busy"}}, 0)
			until(t, "the line is kept busy", func() bool { jobs, _ := e.gate.writes.Waiting(); return jobs == 1 })
		}
		return err
	})
	e = newEnvWith(t, testConfig(), 0, setup)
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
	e := newEnvWith(t, cfg, 0, func(rl *khatru.Relay, g *Gate) {
		rl.PongWait, rl.PingPeriod = 1200*time.Millisecond, 300*time.Millisecond
		s.setup(rl, g)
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
