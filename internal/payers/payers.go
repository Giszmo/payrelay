// Package payers remembers which key pays for each stored event, so the key
// that was charged when an event was stored is the one relieved when it goes
// (replaced, deleted or expired), whoever causes that. Events stored before
// billing started have no payer and relieve nobody.
package payers

import (
	"os"

	"fiatjaf.com/nostr"
	"github.com/PowerDNS/lmdb-go/lmdb"
)

// Index is an LMDB map from event id to payer pubkey, in its own directory
// next to the event store.
type Index struct {
	env *lmdb.Env
	dbi lmdb.DBI
}

func Open(path string) (*Index, error) {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, err
	}
	env, err := lmdb.NewEnv()
	if err != nil {
		return nil, err
	}
	env.SetMaxDBs(1)
	env.SetMapSize(1 << 34) // 16 GB of address space; ~80 bytes per event
	if err := env.Open(path, lmdb.NoTLS, 0o644); err != nil {
		return nil, err
	}
	ix := &Index{env: env}
	err = env.Update(func(txn *lmdb.Txn) error {
		ix.dbi, err = txn.OpenDBI("payers", lmdb.Create)
		return err
	})
	if err != nil {
		env.Close()
		return nil, err
	}
	return ix, nil
}

func (ix *Index) Close() { ix.env.Close() }

// Set records pk as the payer of id.
func (ix *Index) Set(id nostr.ID, pk nostr.PubKey) error {
	return ix.env.Update(func(txn *lmdb.Txn) error {
		return txn.Put(ix.dbi, id[:], pk[:], 0)
	})
}

// Take removes and returns id's payer.
func (ix *Index) Take(id nostr.ID) (nostr.PubKey, bool) {
	var pk nostr.PubKey
	found := false
	ix.env.Update(func(txn *lmdb.Txn) error {
		v, err := txn.Get(ix.dbi, id[:])
		if err != nil || len(v) != 32 {
			return nil
		}
		copy(pk[:], v)
		found = true
		return txn.Del(ix.dbi, id[:], nil)
	})
	return pk, found
}
