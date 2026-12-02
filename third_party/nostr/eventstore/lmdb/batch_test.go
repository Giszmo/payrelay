package lmdb

import (
	"errors"
	"fmt"
	"testing"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore"
	"github.com/stretchr/testify/require"
)

func TestBatch(t *testing.T) {
	b := &LMDBBackend{Path: t.TempDir()}
	require.NoError(t, b.Init())
	defer b.Close()
	sk := nostr.Generate()
	signed := func(evt nostr.Event) nostr.Event {
		require.NoError(t, evt.Sign(sk))
		return evt
	}
	has := func(id nostr.ID) bool {
		for range b.QueryEvents(nostr.Filter{IDs: []nostr.ID{id}}, 1) {
			return true
		}
		return false
	}
	var notes []nostr.Event
	for i := range 5 {
		notes = append(notes, signed(nostr.Event{Kind: 1, CreatedAt: nostr.Timestamp(1000 + i), Content: fmt.Sprint("note ", i)}))
	}
	v1 := signed(nostr.Event{Kind: 0, CreatedAt: 1000, Content: "v1"})
	v2 := signed(nostr.Event{Kind: 0, CreatedAt: 1001, Content: "v2"})

	// several writes in one transaction, each seeing those before it
	require.NoError(t, b.Batch(func(tx eventstore.Tx) error {
		for _, evt := range notes {
			require.NoError(t, tx.SaveEvent(evt))
		}
		require.ErrorIs(t, tx.SaveEvent(notes[0]), eventstore.ErrDupEvent)

		deleted, stored, err := tx.ReplaceEvent(v1)
		require.NoError(t, err)
		require.True(t, stored)
		require.Empty(t, deleted)
		deleted, stored, err = tx.ReplaceEvent(v2)
		require.NoError(t, err)
		require.True(t, stored)
		require.Len(t, deleted, 1)
		require.Equal(t, v1.ID, deleted[0].ID)
		// an older version than the one kept, and the one kept again
		_, stored, err = tx.ReplaceEvent(v1)
		require.NoError(t, err)
		require.False(t, stored)
		_, stored, err = tx.ReplaceEvent(v2)
		require.NoError(t, err)
		require.False(t, stored)

		for _, id := range []nostr.ID{notes[4].ID, v2.ID} {
			has, err := tx.HasEvent(id)
			require.NoError(t, err)
			require.True(t, has) // stored in this transaction
		}
		has, err := tx.HasEvent(v1.ID)
		require.NoError(t, err)
		require.False(t, has) // replaced in this transaction

		gone, found, err := tx.DeleteEvent(notes[4].ID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, notes[4].ID, gone.ID)
		require.Equal(t, notes[4].Content, gone.Content)
		_, found, err = tx.DeleteEvent(notes[4].ID)
		require.NoError(t, err)
		require.False(t, found)
		has, err = tx.HasEvent(notes[4].ID)
		require.NoError(t, err)
		require.False(t, has)
		return nil
	}))
	for _, evt := range notes[:4] {
		require.True(t, has(evt.ID))
	}
	require.False(t, has(notes[4].ID))
	require.False(t, has(v1.ID))
	require.True(t, has(v2.ID))

	// nothing of a batch that fails is kept
	extra := signed(nostr.Event{Kind: 1, CreatedAt: 2000, Content: "extra"})
	failed := errors.New("failed")
	require.ErrorIs(t, b.Batch(func(tx eventstore.Tx) error {
		require.NoError(t, tx.SaveEvent(extra))
		_, found, err := tx.DeleteEvent(notes[0].ID)
		require.NoError(t, err)
		require.True(t, found)
		return failed
	}), failed)
	require.False(t, has(extra.ID))
	require.True(t, has(notes[0].ID))

	// the single writes still do what they did
	require.ErrorIs(t, b.SaveEvent(notes[0]), eventstore.ErrDupEvent)
	require.NoError(t, b.SaveEvent(extra))
	v3 := signed(nostr.Event{Kind: 0, CreatedAt: 1002, Content: "v3"})
	deleted, err := b.ReplaceEvent(v3)
	require.NoError(t, err)
	require.Len(t, deleted, 1)
	require.Equal(t, v2.ID, deleted[0].ID)
	require.NoError(t, b.DeleteEvent(extra.ID))
	require.False(t, has(extra.ID))
	require.NoError(t, b.DeleteEvent(extra.ID))
}
