package lmdb

import (
	"iter"
	"log"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/codec/betterbinary"
	"github.com/PowerDNS/lmdb-go/lmdb"
)

// All yields every stored event, in the order they were stored. A query
// returns at most its limit and holds that many events at once; this walks
// the store itself, however large. The read transaction stays open while the
// caller iterates, so the caller should be quick about each event.
func (b *LMDBBackend) All() iter.Seq[nostr.Event] {
	return func(yield func(nostr.Event) bool) {
		if !b.guard.Enter() {
			return
		}
		defer b.guard.Exit()

		if err := b.lmdbEnv.View(func(txn *lmdb.Txn) error {
			txn.RawRead = true
			cursor, err := txn.OpenCursor(b.rawEventStore)
			if err != nil {
				return err
			}
			defer cursor.Close()
			for _, val, err := cursor.Get(nil, nil, lmdb.First); ; _, val, err = cursor.Get(nil, nil, lmdb.Next) {
				if lmdb.IsNotFound(err) {
					return nil
				}
				if err != nil {
					return err
				}
				var evt nostr.Event
				if err := betterbinary.Unmarshal(val, &evt); err != nil {
					continue
				}
				if !yield(evt) {
					return nil
				}
			}
		}); err != nil {
			log.Printf("lmdb: unexpected error walking the store: %s\n", err)
		}
	}
}
