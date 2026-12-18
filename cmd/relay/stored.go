package main

import (
	"iter"
	"slices"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/payers"
	"github.com/Giszmo/payrelay/internal/web"
)

// storedBook is what the member page shows of the events a key pays for,
// and what it does with them: remove the key's own events now, or let any
// of them go (see payers.Index.Drop), after which the sweeper removes them
// once nobody asked for them for Keep.
type storedBook struct {
	Payers *payers.Index
	Query  func(nostr.Filter, int) iter.Seq[nostr.Event]
	Remove func(ids []nostr.ID) (removed int, bytes int64)
	// Unstored relieves a key of an event it was billed for, as the gate's
	// Meter does: a listed key was never billed.
	Unstored func(pk nostr.PubKey, bytes int)
	// Lock is held while the index and the ledger change together, as the
	// read waiver's roll does: the ledger's save sees both or neither.
	Lock sync.Locker
	// Keep is how long what was let go of stays when nobody asks for it.
	// 0: nothing can be let go of, since it would stay for good, unpaid.
	Keep time.Duration
	Now  func() time.Time // nil: time.Now
}

// storedMost bounds the events one key is shown, and what one look keeps
// in memory: well above what the busiest key stores now.
const storedMost = 200_000

// events fetches ids from the store, a few hundred at a time.
func (b *storedBook) events(ids []nostr.ID, fn func(e nostr.Event)) {
	for chunk := range slices.Chunk(ids, 500) {
		for e := range b.Query(nostr.Filter{IDs: chunk}, len(chunk)) {
			fn(e)
		}
	}
}

func (b *storedBook) List(pk nostr.PubKey) (web.StoredList, error) {
	entries, more, err := b.Payers.Of(pk, storedMost)
	if err != nil {
		return web.StoredList{}, err
	}
	by := make(map[nostr.ID]payers.Entry, len(entries))
	ids := make([]nostr.ID, len(entries))
	for i, e := range entries {
		by[e.ID], ids[i] = e, e.ID
	}
	out := web.StoredList{More: more, Keep: b.Keep}
	b.events(ids, func(e nostr.Event) {
		en := by[e.ID]
		out.Events = append(out.Events, web.StoredEvent{ID: e.ID, Author: e.PubKey, Kind: e.Kind, CreatedAt: e.CreatedAt,
			Size: gate.EventSize(e), Stored: en.Stored, Asked: en.Asked, Free: en.Free, Dropped: en.Dropped})
	})
	return out, nil
}

// mine are those of ids that pk pays for, or let go of, and that it may
// remove: its own events, except its deletion requests, which are the
// relay's record of what it deleted.
func (b *storedBook) mine(pk nostr.PubKey, ids []nostr.ID) (out []nostr.ID) {
	b.events(ids, func(e nostr.Event) {
		if e.PubKey != pk || e.Kind == nostr.KindDeletion {
			return
		}
		if payer, ok := b.Payers.Payer(e.ID); ok && payer == pk {
			out = append(out, e.ID)
		}
	})
	return out
}

func (b *storedBook) RemoveOwn(pk nostr.PubKey, ids []nostr.ID) (int, int64, error) {
	own := b.mine(pk, ids)
	if len(own) == 0 {
		return 0, 0, nil
	}
	n, bytes := b.Remove(own)
	return n, bytes, nil
}

func (b *storedBook) LetGo(pk nostr.PubKey, ids []nostr.ID) (int, int64, error) {
	if b.Keep <= 0 {
		return 0, 0, web.ErrNoLetGo
	}
	size := map[nostr.ID]int{}
	b.events(ids, func(e nostr.Event) { size[e.ID] = gate.EventSize(e) })
	have := make([]nostr.ID, 0, len(size))
	for _, id := range ids {
		if _, ok := size[id]; ok {
			have = append(have, id)
		}
	}
	b.Lock.Lock()
	defer b.Lock.Unlock()
	now := time.Now
	if b.Now != nil {
		now = b.Now
	}
	dropped, billed, err := b.Payers.Drop(pk, have, now())
	if err != nil {
		return 0, 0, err
	}
	var bytes int64
	for _, id := range dropped {
		bytes += int64(size[id])
		if billed[id] {
			b.Unstored(pk, size[id])
		}
	}
	return len(dropped), bytes, nil
}
