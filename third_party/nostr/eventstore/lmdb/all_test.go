package lmdb

import (
	"fmt"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/stretchr/testify/require"
)

func TestAll(t *testing.T) {
	b := &LMDBBackend{Path: t.TempDir()}
	require.NoError(t, b.Init())
	defer b.Close()
	for range b.All() {
		t.Fatal("an empty store yielded an event")
	}
	sk := nostr.Generate()
	const n = 1200
	var ids []nostr.ID
	for i := range n {
		// all in one second, where paging by time gets nowhere
		evt := nostr.Event{Kind: 1, CreatedAt: 1000, Content: fmt.Sprint(i)}
		require.NoError(t, evt.Sign(sk))
		require.NoError(t, b.SaveEvent(evt))
		ids = append(ids, evt.ID)
	}
	require.NoError(t, b.DeleteEvent(ids[7]))
	var got []nostr.ID
	for evt := range b.All() {
		require.True(t, evt.CheckID())
		got = append(got, evt.ID)
	}
	require.Equal(t, append(ids[:7:7], ids[8:]...), got) // in the order stored, without the deleted one
	seen := 0
	for range b.All() {
		if seen++; seen == 10 {
			break
		}
	}
	require.Equal(t, 10, seen)
	// the store is still usable after a walk that was left early
	require.NoError(t, b.DeleteEvent(ids[8]))
}
