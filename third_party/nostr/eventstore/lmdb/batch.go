package lmdb

import (
	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore"
	"fiatjaf.com/nostr/eventstore/internal"
	"github.com/PowerDNS/lmdb-go/lmdb"
)

var _ eventstore.Batcher = (*LMDBBackend)(nil)

// Batch runs fn in one write transaction. Every write is otherwise a
// transaction of its own, and what a transaction costs is mostly its sync of
// the disk, so many writes in one are stored many times faster. The Tx is
// only good inside fn and on its goroutine.
func (b *LMDBBackend) Batch(fn func(eventstore.Tx) error) error {
	if !b.guard.Enter() {
		return internal.ErrClosed
	}
	defer b.guard.Exit()

	return b.lmdbEnv.Update(func(txn *lmdb.Txn) error {
		return fn(batch{b, txn})
	})
}

type batch struct {
	b   *LMDBBackend
	txn *lmdb.Txn
}

func (t batch) SaveEvent(evt nostr.Event) error { return t.b.saveNew(t.txn, evt) }

func (t batch) ReplaceEvent(evt nostr.Event) ([]nostr.Event, bool, error) {
	return t.b.replace(t.txn, evt)
}

func (t batch) DeleteEvent(id nostr.ID) (nostr.Event, bool, error) { return t.b.delete(t.txn, id) }

func (t batch) HasEvent(id nostr.ID) (bool, error) {
	_, err := t.txn.Get(t.b.indexId, id[0:8])
	if lmdb.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}
