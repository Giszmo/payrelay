package gate

import (
	"context"
	"fmt"
	"iter"
	"slices"

	"fiatjaf.com/nostr"
)

// NIP-09: an event its author deleted stays deleted. khatru removes the event
// when the kind 5 arrives and keeps the kind 5, but would store the event
// again if anyone re-uploads it. The kind 5s are the blacklist: an event is
// refused when a kind 5 by its author names its id, or names its address and
// is no older than it. Only its author's kind 5 counts, so nobody can block
// an event in advance by deleting it before it reaches us. A gift wrap is
// signed by a throwaway key, so its recipient may delete it as well.

// deletedMsg is the refusal for a re-uploaded deleted event.
const deletedMsg = "blocked: this event has been deleted"

// deleted reports whether a stored kind 5 deletes e.
func deleted(ctx context.Context, query func(context.Context, nostr.Filter) iter.Seq[nostr.Event], e nostr.Event) bool {
	if query == nil || e.Kind == nostr.KindDeletion {
		return false // deleting a deletion has no effect
	}
	found := func(f nostr.Filter) bool {
		f.Kinds = []nostr.Kind{nostr.KindDeletion}
		f.Limit = 1
		for range query(ctx, f) {
			return true
		}
		return false
	}
	if found(nostr.Filter{Authors: deleters(e), Tags: nostr.TagMap{"e": {e.ID.Hex()}}}) {
		return true
	}
	if e.Kind.IsReplaceable() || e.Kind.IsAddressable() {
		addr := fmt.Sprintf("%d:%s:%s", e.Kind, e.PubKey.Hex(), e.Tags.GetD())
		return found(nostr.Filter{Authors: []nostr.PubKey{e.PubKey}, Tags: nostr.TagMap{"a": {addr}}, Since: e.CreatedAt})
	}
	return false
}

// deleters are the keys whose kind 5 deletes e: its author, and a gift
// wrap's recipient. NIP-59 wraps for one recipient, so only the first p tag
// counts, which also keeps a wrap with thousands of them a cheap lookup.
func deleters(e nostr.Event) []nostr.PubKey {
	keys := []nostr.PubKey{e.PubKey}
	if e.Kind == nostr.KindGiftWrap {
		if tag := e.Tags.Find("p"); tag != nil {
			if pk, err := nostr.PubKeyFromHex(tag[1]); err == nil && pk != e.PubKey {
				keys = append(keys, pk)
			}
		}
	}
	return keys
}

// allowDeleting lets the same keys delete a stored event that deleted
// would refuse: khatru alone lets only the author delete.
func allowDeleting(_ context.Context, target, deletion nostr.Event) bool {
	return slices.Contains(deleters(target), deletion.PubKey)
}
