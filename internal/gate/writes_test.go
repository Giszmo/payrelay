package gate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
)

// perKey is a meter that keeps each key's storage bill.
type perKey struct {
	testMeter
	mu    sync.Mutex
	bytes map[nostr.PubKey]int
}

func (m *perKey) add(pk nostr.PubKey, n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bytes == nil {
		m.bytes = map[nostr.PubKey]int{}
	}
	m.bytes[pk] += n
}

func (m *perKey) Stored(pk nostr.PubKey, n int)   { m.add(pk, n) }
func (m *perKey) Unstored(pk nostr.PubKey, n int) { m.add(pk, -n) }

func (m *perKey) of(sk nostr.SecretKey) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bytes[nostr.GetPublicKey(sk)]
}

// busy keeps the gate's line busy with a write that ends when the returned
// function is called: what is sent meanwhile waits, and goes in one batch.
// Use the returned setup for newEnvWith; save, if not nil, is put in front
// of the other saves.
func busy(t *testing.T, save func(e nostr.Event, save func() error) error) (h *hookedStore, setup func(*khatru.Relay, *Gate), hold func(*env) func()) {
	started, release := make(chan struct{}), make(chan struct{})
	h, setup = hook(func(e nostr.Event, inner func() error) error {
		switch {
		case e.Content == "busy" && e.Kind == 0 && e.Sig == [64]byte{}:
			close(started)
			<-release
			return nil
		case save != nil:
			return save(e, inner)
		}
		return inner()
	})
	return h, setup, func(e *env) func() {
		go e.gate.writes.Do(nostr.PubKey{0xfe}, &write{op: opSave, e: nostr.Event{Content: "busy"}}, 0)
		<-started
		return func() { close(release) }
	}
}

func (e *env) waiting(t *testing.T, n int) {
	t.Helper()
	until(t, fmt.Sprint(n, " writes wait in line"), func() bool { jobs, _ := e.gate.writes.Waiting(); return jobs == n })
}

// answers reads the OKs for n events and returns them by event id.
func (cl *client) answers(n int) map[string][]any {
	cl.t.Helper()
	got := map[string][]any{}
	for len(got) < n {
		if m := cl.read(); m[0] == "OK" {
			got[m[1].(string)] = m
		}
	}
	return got
}

// What waits while the store is busy goes to it in one transaction, every
// member's writes among it, and each is billed to its own member.
func TestWaitingWritesGoInOneBatch(t *testing.T) {
	h, setup, hold := busy(t, nil)
	e := newEnvWith(t, testConfig(), 0, setup)
	m := &perKey{}
	e.gate.Meter = m
	other := e.addMember()
	a, b := e.dial(), e.dial()
	a.auth(e.member)
	b.auth(other)
	release := hold(e)
	const n = 20
	want := 0
	var ids []nostr.ID
	for i := range n {
		ev := note(e.member, fmt.Sprint("upload ", i))
		a.send("EVENT", ev)
		want += EventSize(ev)
		ids = append(ids, ev.ID)
	}
	hello := note(other, "hello")
	b.send("EVENT", hello)
	e.waiting(t, n+1)
	release()
	a.oks(n)
	b.oks(1)
	if got := h.sizes(); !slices.Equal(got, []int{1, n + 1}) {
		t.Fatalf("batches of %v writes, want the one that kept the store busy and one of %d", got, n+1)
	}
	for _, id := range append(ids, hello.ID) {
		if !e.stored(id) {
			t.Fatal("a write that was answered OK is not stored")
		}
	}
	if got := m.of(e.member); got != want {
		t.Fatalf("the uploader is billed %d bytes, want %d", got, want)
	}
	if got := m.of(other); got != EventSize(hello) {
		t.Fatalf("the other member is billed %d bytes, want %d", got, EventSize(hello))
	}
	if pk, ok := e.payer(hello.ID); !ok || pk != nostr.GetPublicKey(other) {
		t.Fatalf("payer of the other member's note: %v %v", pk, ok)
	}
	if pk, ok := e.payer(ids[n-1]); !ok || pk != nostr.GetPublicKey(e.member) {
		t.Fatalf("payer of the upload's last note: %v %v", pk, ok)
	}
}

// One event the store cannot take fails by itself: the rest of its batch is
// stored and billed, once.
func TestOneBadWriteDoesNotFailItsBatch(t *testing.T) {
	_, setup, hold := busy(t, func(e nostr.Event, save func() error) error {
		if e.Content == "bad" {
			return errors.New("the disk says no")
		}
		return save()
	})
	e := newEnvWith(t, testConfig(), 0, setup)
	m := &perKey{}
	e.gate.Meter = m
	cl := e.dial()
	cl.auth(e.member)
	release := hold(e)
	good1, bad, good2 := note(e.member, "good 1"), note(e.member, "bad"), note(e.member, "good 2")
	for _, ev := range []nostr.Event{good1, bad, good2} {
		cl.send("EVENT", ev)
	}
	e.waiting(t, 3)
	release()
	got := cl.answers(3)
	for _, ev := range []nostr.Event{good1, good2} {
		if ok := got[ev.ID.Hex()]; ok[2] != true || !e.stored(ev.ID) {
			t.Fatalf("%q next to a failing write: %v, stored %v", ev.Content, ok, e.stored(ev.ID))
		}
	}
	if ok := got[bad.ID.Hex()]; ok[2] != false || !strings.Contains(ok[3].(string), "the disk says no") || e.stored(bad.ID) {
		t.Fatalf("the failing write: %v, stored %v", ok, e.stored(bad.ID))
	}
	if got, want := m.of(e.member), EventSize(good1)+EventSize(good2); got != want {
		t.Fatalf("billed %d bytes, want %d for the two that are stored", got, want)
	}
	if _, ok := e.payer(bad.ID); ok {
		t.Fatal("the failing write has a payer")
	}
}

// A replaceable event that is replaced right after it was stored relieves
// its payer, whoever sent the newer version: in the same batch and in the
// next. Its payer used to be recorded later and by itself, and when the
// replacement came first, the event stayed on that member's bill for good.
func TestReplacedRightAwayRelievesItsPayer(t *testing.T) {
	for _, batch := range []int{256, 1} {
		t.Run(fmt.Sprint("batch of ", batch), func(t *testing.T) {
			h, setup, hold := busy(t, nil)
			cfg := testConfig()
			cfg.WriteBatch = batch
			e := newEnvWith(t, cfg, 0, setup)
			m := &perKey{}
			e.gate.Meter = m
			other, author := e.addMember(), nostr.Generate()
			a, b := e.dial(), e.dial()
			a.auth(e.member)
			b.auth(other)
			release := hold(e)
			now := nostr.Now()
			v1 := signed(author, nostr.Event{Kind: 0, CreatedAt: now - 1, Content: `{"name":"first"}`})
			v2 := signed(author, nostr.Event{Kind: 0, CreatedAt: now, Content: `{"name":"second, and longer"}`})
			a.send("EVENT", v1)
			e.waiting(t, 1)
			b.send("EVENT", v2)
			e.waiting(t, 2)
			release()
			a.oks(1)
			b.oks(1)
			if batch > 1 && !slices.Equal(h.sizes(), []int{1, 2}) {
				t.Fatalf("batches of %v writes, want both versions in one", h.sizes())
			}
			if e.stored(v1.ID) || !e.stored(v2.ID) {
				t.Fatalf("stored: old version %v, new version %v", e.stored(v1.ID), e.stored(v2.ID))
			}
			if got := m.of(e.member); got != 0 {
				t.Fatalf("the member whose upload was replaced still pays for %d bytes", got)
			}
			if got := m.of(other); got != EventSize(v2) {
				t.Fatalf("the member who sent the new version is billed %d bytes, want %d", got, EventSize(v2))
			}
			if _, ok := e.payer(v1.ID); ok {
				t.Fatal("the replaced version still has a payer")
			}
			if pk, ok := e.payer(v2.ID); !ok || pk != nostr.GetPublicKey(other) {
				t.Fatalf("payer of the new version: %v %v", pk, ok)
			}
		})
	}
}

// An event that expires is deleted by the relay itself, through the relay's
// DeleteEvent and with no connection. Its payer is relieved: it used to keep
// paying for it, since khatru asks for the expired event after deleting it
// and so never told anybody.
func TestExpiredEventRelievesItsPayer(t *testing.T) {
	e := newEnv(t, testConfig(), 0)
	m := &perKey{}
	e.gate.Meter = m
	cl := e.dial()
	cl.auth(e.member)
	ev := signed(e.member, nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "for an hour",
		Tags: nostr.Tags{{"expiration", fmt.Sprint(time.Now().Add(time.Hour).Unix())}}})
	keep := note(e.member, "for good")
	mustPublish(t, cl, ev)
	mustPublish(t, cl, keep)
	if got, want := m.of(e.member), EventSize(ev)+EventSize(keep); got != want {
		t.Fatalf("billed %d bytes, want %d", got, want)
	}
	if err := e.rl.DeleteEvent(context.Background(), ev.ID); err != nil {
		t.Fatal(err)
	}
	if e.stored(ev.ID) {
		t.Fatal("still stored")
	}
	if got := m.of(e.member); got != EventSize(keep) {
		t.Fatalf("after the event expired its payer pays for %d bytes, want %d", got, EventSize(keep))
	}
	if _, ok := e.payer(ev.ID); ok {
		t.Fatal("the expired event still has a payer")
	}
	// what is not there relieves nobody
	if err := e.rl.DeleteEvent(context.Background(), ev.ID); err != nil || m.of(e.member) != EventSize(keep) {
		t.Fatalf("deleting it again: %v, bill %d", err, m.of(e.member))
	}
}
