package gate

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore"
	"fiatjaf.com/nostr/khatru"

	"github.com/Giszmo/payrelay/internal/payers"
)

// Everything the relay's hooks write to the event store goes through here:
// it waits for its key's turn (see line), is committed with the rest of its
// batch, and in that same turn the books are kept: who pays for an event
// that was stored, and who stops paying for one that went. The next batch
// starts after that, so the books see events come and go in the store's own
// order. An event that is replaced, deleted or expired right after it was
// stored finds its payer recorded and relieves it. When that record was
// made later and by itself, such an event stayed on its payer's bill for
// good.

// A write is one change to the event store, and what became of it.
type write struct {
	op    int
	e     nostr.Event   // to save or replace, or the lane note to bill
	id    nostr.ID      // to delete
	payer *nostr.PubKey // who pays for e if it is stored: the member its connection was admitted as when it came

	err     error
	stored  bool          // e went in
	removed []nostr.Event // what went out
}

const (
	opSave = iota
	opReplace
	opDelete
	// opBill stores nothing: a member took over a stranger's note (see
	// Lane.Claim) and pays for it from now on, if the store still has it.
	// It queues with the writes because it is a change to the books like
	// theirs.
	opBill
)

// batchBytes bounds the size of the events of one batch; a single larger
// event is a batch by itself.
const batchBytes = 1 << 20

var errGone = errors.New("error: the connection closed before the event was stored")

// lineUp makes the relay's writes wait for their key's turn and go to the
// store in batches. Without a Store that takes batches the relay's hooks
// stay as they are: nothing lines up and nothing is billed.
func (g *Gate) lineUp(rl *khatru.Relay) {
	if g.Store == nil {
		return
	}
	g.writes.Run, g.writes.Max, g.writes.MaxBytes = g.commit, g.cfg.WriteBatch, batchBytes
	result := func(w *write) error {
		if w.err == nil && w.op != opDelete && !w.stored {
			return eventstore.ErrDupEvent // the store has it, or a newer version of it
		}
		return w.err
	}
	save := func(op int) func(context.Context, nostr.Event) error {
		return func(ctx context.Context, e nostr.Event) error {
			key, c, ok := g.turn(ctx)
			if !ok {
				return errGone
			}
			w := &write{op: op, e: e}
			if c != nil {
				// the member is taken now, not after the save: by then the
				// connection may be gone, and the event would be stored for free
				w.payer = c.payer()
			}
			g.writes.Do(key, w, EventSize(e))
			return result(w)
		}
	}
	rl.StoreEvent, rl.ReplaceEvent = save(opSave), save(opReplace)
	rl.DeleteEvent = func(ctx context.Context, id nostr.ID) error {
		key, _, _ := g.turn(ctx) // a deletion bills nobody, so it needs no connection
		w := &write{op: opDelete, id: id}
		g.writes.Do(key, w, 0)
		return result(w)
	}
}

// turn is whose turn a write on ctx's connection waits for: the member that
// pays for it, the one turn all strangers share, or the relay's own if no
// connection asked for it (an expired event). ok is false if the connection
// is gone already, and with it the knowledge of who would pay.
func (g *Gate) turn(ctx context.Context) (key nostr.PubKey, c *conn, ok bool) {
	ws := khatru.GetConnection(ctx)
	if ws == nil {
		return ownTurn, nil, true
	}
	if c = g.byWS(ws); c == nil {
		return laneTurn, nil, false
	}
	if pk := c.payer(); pk != nil {
		return *pk, c, true
	}
	return laneTurn, c, true
}

// bill charges pk, if not nil, for the event e if the store has it.
func (g *Gate) bill(pk *nostr.PubKey, e nostr.Event) {
	if g.Meter == nil || pk == nil {
		return
	}
	if g.Store == nil {
		g.settle([]*write{{op: opBill, e: e, payer: pk, stored: true}})
		return
	}
	g.writes.Do(*pk, &write{op: opBill, e: e, payer: pk}, 0)
}

// apply makes w's change in tx. An event the store has already is no error
// here: it is not stored, and that is all.
func (w *write) apply(tx eventstore.Tx) (err error) {
	w.stored, w.removed = false, nil
	switch w.op {
	case opSave:
		if err = tx.SaveEvent(w.e); err == eventstore.ErrDupEvent {
			return nil
		}
		w.stored = err == nil
	case opReplace:
		w.removed, w.stored, err = tx.ReplaceEvent(w.e)
	case opDelete:
		var gone nostr.Event
		var found bool
		if gone, found, err = tx.DeleteEvent(w.id); found {
			w.removed = []nostr.Event{gone}
		}
	case opBill:
		// only what is there: the note may have been deleted since the
		// lane gave it away, and the upload that follows this stores it
		// again and is billed for it then
		w.stored, err = tx.HasEvent(w.e.ID)
	}
	return err
}

func (w *write) fail(err error) { w.err, w.stored, w.removed = err, false, nil }

// commit is the line's Run: the batch in one transaction, then the books.
// If the batch fails, each of its writes is tried alone, so that one event
// the store cannot take, or a commit that failed, costs the others nothing
// but time. Nothing here may call back into the line or take a lock that is
// held while waiting for the store.
func (g *Gate) commit(batch []*write) {
	err := g.Store.Batch(func(tx eventstore.Tx) error {
		for _, w := range batch {
			if err := w.apply(tx); err != nil {
				return err
			}
		}
		return nil
	})
	switch {
	case err == nil:
	case len(batch) == 1:
		batch[0].fail(err)
	default:
		for _, w := range batch {
			if err := g.Store.Batch(w.apply); err != nil {
				w.fail(err)
			}
		}
	}
	g.settle(batch)
}

// settle keeps the books for writes that are committed, in their order:
// the payer of each event that went out stops paying for it, and each that
// went in is billed to the member that sent it. A stranger's lane note is
// paid for by the relay.
func (g *Gate) settle(batch []*write) {
	var ops []payers.Op
	var sizes []int
	for _, w := range batch {
		for _, e := range w.removed {
			ops, sizes = append(ops, payers.Op{ID: e.ID, Gone: true}), append(sizes, EventSize(e))
		}
		if !w.stored {
			continue
		}
		// by id, not by the connection's state: a member AUTH landing
		// between the lane check and the save would bill it the note
		if w.op != opBill && g.Lane != nil && g.Lane.Saved(w.e.ID) {
			continue
		}
		if w.payer != nil {
			ops, sizes = append(ops, payers.Op{ID: w.e.ID, Payer: *w.payer}), append(sizes, EventSize(w.e))
		}
	}
	if g.Meter == nil || len(ops) == 0 {
		return
	}
	if g.Payers != nil {
		if err := g.Payers.Apply(ops); err != nil {
			// not recorded, so not billed: it could never be relieved
			log.Printf("billing: %d changes to who pays for what are lost: %v", len(ops), err)
			return
		}
	}
	for i, op := range ops {
		switch {
		case !op.Gone:
			g.Meter.Stored(op.Payer, sizes[i])
		case op.Billed:
			g.Meter.Unstored(op.Payer, sizes[i])
		}
	}
}

// WriteLine tells how members' writes are doing: how many wait for the event
// store and of how many keys, and the longest a write waited for the batch
// in the works since WriteLine was last asked (see line.Peak).
func (g *Gate) WriteLine() (waiting, keys int, peak time.Duration) {
	waiting, keys = g.writes.Waiting()
	return waiting, keys, g.writes.Peak()
}

// Remove takes the events ids out of the store, as the relay's own doing,
// and returns how many were there and what they weighed. Whoever paid for
// one stops paying, like for any event that goes. An event somebody stores
// again later is taken like a new one.
func (g *Gate) Remove(ids []nostr.ID) (removed int, bytes int64) {
	if g.Store == nil {
		return 0, 0
	}
	// several at a time, so that they share the store's batches; in the
	// relay's own turn, so that no member's write waits for more than one
	const atOnce = 32
	var wg sync.WaitGroup
	var mu sync.Mutex
	slots := make(chan struct{}, atOnce)
	for _, id := range ids {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			w := &write{op: opDelete, id: id}
			g.writes.Do(ownTurn, w, 0)
			if w.err != nil {
				log.Printf("remove %s: %v", id.Hex(), w.err)
				return
			}
			mu.Lock()
			for _, e := range w.removed {
				removed++
				bytes += int64(EventSize(e))
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	return removed, bytes
}
