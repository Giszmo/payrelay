package main

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/web"
)

// What the member page does with the relay's own parts: a payer sees what
// it pays for, removes only its own events, and stops paying for any; its
// bill shrinks by exactly that, and what it let go of goes once nobody
// asked for it for 30 days, except what somebody asked for, a deletion
// request, and a paying author's own event.
func TestStoredBookWithTheRealBooks(t *testing.T) {
	b := newRealBooks(t)
	payer, author, stranger := nostr.Generate(), nostr.Generate(), nostr.Generate()
	pk, authorPK := nostr.GetPublicKey(payer), nostr.GetPublicKey(author)
	b.ledger.Credit(pk, 5_000_000)
	b.ledger.Credit(authorPK, 5_000_000)
	pad := fmt.Sprintf("%0100000d", 0)
	mine := b.store(pk, b.note(payer, 1, "mine "+pad))
	mine2 := b.store(pk, b.note(payer, 1, "mine too "+pad))
	deletion := b.store(pk, b.note(payer, 5, "", nostr.Tag{"e", mine2.ID.Hex()}))
	theirs := b.store(pk, b.note(stranger, 3, "a stranger's follow list "+pad))
	asked := b.store(pk, b.note(stranger, 1, "asked for "+pad))
	paying := b.store(pk, b.note(author, 1, "a paying author's note "+pad))
	other := b.store(authorPK, b.note(author, 1, "not the payer's "+pad))
	b.ledger.Flush()
	book := &storedBook{Payers: b.px, Query: b.db.QueryEvents, Remove: b.g.Remove, Unstored: b.ledger.Unstored, Lock: &sync.Mutex{},
		Keep: 30 * 24 * time.Hour, Now: func() time.Time { return b.now }}

	// a relay that keeps what nobody pays for lets nothing go
	if _, _, err := (&storedBook{Payers: b.px, Query: b.db.QueryEvents, Lock: &sync.Mutex{}}).LetGo(pk, []nostr.ID{mine.ID}); !errors.Is(err, web.ErrNoLetGo) {
		t.Fatalf("let go without a time: %v", err)
	}
	l, err := book.List(pk)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Events) != 6 || l.Keep != book.Keep {
		t.Fatalf("listed %d events", len(l.Events))
	}
	for _, e := range l.Events {
		if e.ID == other.ID {
			t.Fatal("listed an event another key pays for")
		}
		if e.Size <= 0 || e.Stored.IsZero() || e.Dropped {
			t.Fatalf("entry %+v", e)
		}
	}
	stored := func(k nostr.PubKey) int64 { a, _ := b.ledger.Account(k); return a.StoredBytes }
	before := stored(pk)

	// remove: only its own, never a deletion request
	n, bytes, _ := book.RemoveOwn(pk, []nostr.ID{mine.ID, deletion.ID, theirs.ID, other.ID})
	b.ledger.Flush()
	if n != 1 || bytes != int64(gate.EventSize(mine)) || b.has(mine.ID) || !b.has(deletion.ID) || !b.has(theirs.ID) || !b.has(other.ID) {
		t.Fatalf("removed %d (%d bytes)", n, bytes)
	}
	if got := stored(pk); got != before-bytes {
		t.Fatalf("stored %d after removing %d of %d", got, bytes, before)
	}
	// another key's events cannot be removed or let go of
	if n, _, _ := book.RemoveOwn(nostr.GetPublicKey(stranger), []nostr.ID{theirs.ID}); n != 0 {
		t.Fatal("a key that does not pay removed an event")
	}
	if n, _, _ := book.LetGo(pk, []nostr.ID{other.ID}); n != 0 {
		t.Fatal("let go of an event another key pays for")
	}

	// let go: the bill shrinks at once
	before = stored(pk)
	ids := []nostr.ID{mine2.ID, deletion.ID, theirs.ID, asked.ID, paying.ID}
	n, bytes, _ = book.LetGo(pk, ids)
	b.ledger.Flush()
	if n != 5 || stored(pk) != before-bytes || stored(pk) != 0 {
		t.Fatalf("let go of %d (%d bytes), stored %d of %d", n, bytes, stored(pk), before)
	}
	if n, _, _ := book.LetGo(pk, ids); n != 0 {
		t.Fatal("let go twice")
	}
	l, _ = book.List(pk)
	if len(l.Events) != 5 || slices.ContainsFunc(l.Events, func(e web.StoredEvent) bool { return !e.Dropped }) {
		t.Fatalf("after letting go: %+v", l.Events)
	}

	// nothing goes for 30 days; then what nobody asked for goes
	b.days(29)
	b.px.Asked(asked.ID)
	b.sw.pass()
	for _, id := range ids {
		if !b.has(id) {
			t.Fatalf("%s went before its time", id.Hex())
		}
	}
	b.days(2)
	b.sw.pass()
	if b.has(mine2.ID) || b.has(theirs.ID) {
		t.Fatal("an event let go of and not asked for stayed")
	}
	if !b.has(asked.ID) || !b.has(deletion.ID) || !b.has(paying.ID) || !b.has(other.ID) {
		t.Fatal("removed what must stay")
	}
	if stored(pk) != 0 || stored(authorPK) != int64(gate.EventSize(other)) {
		t.Fatalf("bills after the sweep: %d %d", stored(pk), stored(authorPK))
	}
}
