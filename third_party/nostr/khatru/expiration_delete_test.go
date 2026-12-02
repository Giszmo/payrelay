package khatru

import (
	"context"
	"testing"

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
