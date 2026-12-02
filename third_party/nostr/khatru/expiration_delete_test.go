package khatru

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/lmdb"
)

// An expired event is deleted through the relay's DeleteEvent as it is set
// when the event expires: a relay that keeps books on what it stores wraps
// that hook, after UseEventstore, and relies on seeing expired events go.
// (OnEventDeleted is no place for it: it is not called for them, since the
// event is asked for after it was deleted.)
func TestExpiredEventsGoThroughDeleteEvent(t *testing.T) {
	rl := NewRelay()
	db := &lmdb.LMDBBackend{Path: t.TempDir()}
	if err := db.Init(); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rl.UseEventstore(db, 500)
	var deleted []nostr.ID
	inner := rl.DeleteEvent
	rl.DeleteEvent = func(ctx context.Context, id nostr.ID) error {
		if GetConnection(ctx) != nil {
			t.Error("an expired event is deleted on a connection")
		}
		deleted = append(deleted, id)
		return inner(ctx, id)
	}
	evt := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "x", Tags: nostr.Tags{{"expiration", "1"}}}
	evt.Sign(nostr.Generate())
	if err := db.SaveEvent(evt); err != nil {
		t.Fatal(err)
	}
	rl.expirationManager.trackEvent(evt.ID, 1)
	rl.expirationManager.checkExpiredEvents(context.Background())
	if len(deleted) != 1 || deleted[0] != evt.ID {
		t.Fatalf("deleted through the hook: %v, want %s", deleted, evt.ID)
	}
	for range db.QueryEvents(nostr.Filter{IDs: []nostr.ID{evt.ID}}, 1) {
		t.Fatal("the expired event is still stored")
	}
}

// After a restart the relay still knows which stored events expire, however
// many it stores. The scan used to see one page, the newest events: with
// 2,000 expired events and a page of 500, 1,500 were kept for good.
func TestExpirationsSurviveARestart(t *testing.T) {
	db := &lmdb.LMDBBackend{Path: t.TempDir()}
	if err := db.Init(); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sk := nostr.Generate()
	keep := nostr.Event{Kind: 1, CreatedAt: 500, Content: "no expiration"}
	keep.Sign(sk)
	later := nostr.Event{Kind: 1, CreatedAt: 501, Content: "not yet", Tags: nostr.Tags{{"expiration", fmt.Sprint(nostr.Now() + 3600)}}}
	later.Sign(sk)
	for _, evt := range []nostr.Event{keep, later} {
		if err := db.SaveEvent(evt); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2000 {
		evt := nostr.Event{Kind: 1, CreatedAt: nostr.Timestamp(1000 + i), Content: fmt.Sprint(i), Tags: nostr.Tags{{"expiration", "5"}}}
		evt.Sign(sk)
		if err := db.SaveEvent(evt); err != nil {
			t.Fatal(err)
		}
	}

	rl := NewRelay() // the restart: nothing is tracked
	rl.UseEventstore(db, 500)
	rl.expirationManager.initialScan(context.Background())
	rl.expirationManager.checkExpiredEvents(context.Background())
	var left []string
	for evt := range db.QueryEvents(nostr.Filter{}, 5000) {
		left = append(left, evt.Content)
	}
	slices.Sort(left)
	if !slices.Equal(left, []string{"no expiration", "not yet"}) {
		t.Fatalf("%d events left, want the two that have not expired", len(left))
	}
	if n := rl.expirationManager.events.Len(); n != 1 {
		t.Fatalf("%d events still tracked, want the one that expires later", n)
	}
}

// While expired events are deleted, an event that arrives with an expiration
// and a deletion request are not held up: both need the manager's lock, which
// used to be held for the whole pass, a store write per expired event.
func TestExpiryPassDoesNotHoldUpWrites(t *testing.T) {
	rl := NewRelay()
	db := &lmdb.LMDBBackend{Path: t.TempDir()}
	if err := db.Init(); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rl.UseEventstore(db, 500)
	entered, release := make(chan struct{}, 10), make(chan struct{})
	inner := rl.DeleteEvent
	rl.DeleteEvent = func(ctx context.Context, id nostr.ID) error {
		entered <- struct{}{}
		<-release
		return inner(ctx, id)
	}
	em := rl.expirationManager
	for i := range 3 {
		em.trackEvent(nostr.ID{byte(i + 1)}, 1)
	}
	passed := make(chan struct{})
	go func() { em.checkExpiredEvents(context.Background()); close(passed) }()
	<-entered // the pass is in its first delete, and stays there

	free := make(chan struct{})
	go func() {
		em.trackEvent(nostr.ID{0xaa}, nostr.Now()+3600)
		em.removeEvent(nostr.ID{0xaa})
		close(free)
	}()
	select {
	case <-free:
	case <-time.After(2 * time.Second):
		t.Fatal("a write waited for the expiry pass")
	}
	close(release)
	<-passed
	if n := em.events.Len(); n != 0 {
		t.Fatalf("%d events still tracked after the pass", n)
	}
}
