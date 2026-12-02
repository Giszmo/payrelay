package lmdb

import (
	"fmt"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/internal"
	"github.com/PowerDNS/lmdb-go/lmdb"
)

func (b *LMDBBackend) ReplaceEvent(evt nostr.Event) (deleted []nostr.Event, err error) {
	if !b.guard.Enter() {
		return nil, internal.ErrClosed
	}
	defer b.guard.Exit()

	err = b.lmdbEnv.Update(func(txn *lmdb.Txn) error {
		var err error
		deleted, _, err = b.replace(txn, evt)
		return err
	})

	return deleted, err
}

// replace deletes the versions older than evt and stores evt, unless the
// store has it already or holds a newer version.
func (b *LMDBBackend) replace(txn *lmdb.Txn, evt nostr.Event) (deleted []nostr.Event, stored bool, err error) {
	// check if we already have this id
	_, existsErr := txn.Get(b.indexId, evt.ID[0:8])
	if existsErr == nil {
		return nil, false, nil
	}
	if operr, ok := existsErr.(*lmdb.OpError); !ok || operr.Errno != lmdb.NotFound {
		return nil, false, existsErr
	}

	filter := nostr.Filter{Kinds: []nostr.Kind{evt.Kind}, Authors: []nostr.PubKey{evt.PubKey}}
	if evt.Kind.IsAddressable() {
		// when addressable, add the "d" tag to the filter
		filter.Tags = nostr.TagMap{"d": []string{evt.Tags.GetD()}}
	}

	// now we fetch the past events, whatever they are, delete them and then save the new
	shouldStore := true
	var delErr error
	if qerr := b.query(txn, filter, 10 /* could be just 1 */, func(previous nostr.Event) bool {
		if nostr.IsOlder(previous, evt) {
			if _, _, err := b.delete(txn, previous.ID); err != nil {
				delErr = fmt.Errorf("failed to delete event %s for replacing: %w", previous.ID, err)
				return false
			}
			deleted = append(deleted, previous)
		} else {
			// there is a newer event already stored, so we won't store this
			shouldStore = false
		}
		return true
	}); qerr != nil {
		return nil, false, fmt.Errorf("failed to query past events with %s: %w", filter, qerr)
	}
	if delErr != nil {
		return nil, false, delErr
	}
	if shouldStore {
		if err := b.save(txn, evt); err != nil {
			return nil, false, err
		}
	}

	return deleted, shouldStore, nil
}
