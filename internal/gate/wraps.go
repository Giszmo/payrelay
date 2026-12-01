package gate

import (
	"iter"
	"slices"

	"fiatjaf.com/nostr"
)

// NIP-17: a gift wrap (kind 1059) is served only to its recipient, after
// AUTH. The content is encrypted, but who is sent wraps, when and how many
// is not, so nobody else is told. The recipient is whoever a p tag names;
// the proof is a valid AUTH on the same connection, a member's or not: a
// refused AUTH (a non-member) still proves the key, so a member whose
// balance ran out can read the messages kept here for it.
//
// Every way events leave the relay goes through hidden: stored queries in
// wrapQuery and live ones in PreventBroadcast. The checks on the filter
// itself are there to tell a client why it gets nothing.

const (
	wrapsAuthMsg  = "auth-required: gift wraps are served only to their recipient"
	wrapsOtherMsg = "restricted: gift wraps are served only to their recipient; ask with #p set to the key you authenticated"
	wrapsCountMsg = "restricted: gift wraps are counted only for their recipient"
)

// maxProved bounds the keys one connection may prove; the oldest go first.
const maxProved = 8

// prove records that the connection signed a valid AUTH as pk.
func (c *conn) prove(pk nostr.PubKey) {
	c.provedMu.Lock()
	defer c.provedMu.Unlock()
	if slices.Contains(c.proved, pk) {
		return
	}
	if len(c.proved) >= maxProved {
		c.proved = slices.Delete(c.proved, 0, 1)
	}
	c.proved = append(c.proved, pk)
}

// provedKeys is a copy of the keys the connection proved.
func (c *conn) provedKeys() []nostr.PubKey {
	c.provedMu.Lock()
	defer c.provedMu.Unlock()
	return slices.Clone(c.proved)
}

// hidden reports whether e must not be sent on c: a gift wrap that names
// none of the keys c proved.
func hidden(c *conn, e nostr.Event) bool {
	if e.Kind != nostr.KindGiftWrap {
		return false
	}
	if c == nil {
		return true
	}
	keys := c.provedKeys()
	if len(keys) == 0 {
		return true
	}
	for tag := range e.Tags.FindAll("p") {
		if pk, err := nostr.PubKeyFromHex(tag[1]); err == nil && slices.Contains(keys, pk) {
			return false
		}
	}
	return true
}

// hide drops from src what c may not be sent.
func hide(c *conn, src iter.Seq[nostr.Event]) iter.Seq[nostr.Event] {
	return func(yield func(nostr.Event) bool) {
		for e := range src {
			if !hidden(c, e) && !yield(e) {
				return
			}
		}
	}
}

// ownTags reports whether f names recipients with #p and c proved them all.
func ownTags(c *conn, f nostr.Filter) bool {
	ps := f.Tags["p"]
	if len(ps) == 0 {
		return false
	}
	keys := c.provedKeys()
	for _, p := range ps {
		pk, err := nostr.PubKeyFromHex(p)
		if err != nil || !slices.Contains(keys, pk) {
			return false
		}
	}
	return true
}

// refuseWraps answers a REQ filter that asks for gift wraps and nothing
// else: auth-required until the connection proved a key, so the client
// authenticates and asks again, and a plain refusal when it asks for
// somebody else's. "" lets the filter through; a filter mixing kinds, or
// one by id, is served with the wraps of others left out.
func refuseWraps(c *conn, f nostr.Filter) string {
	if len(f.Kinds) == 0 || f.IDs != nil || slices.ContainsFunc(f.Kinds, func(k nostr.Kind) bool { return k != nostr.KindGiftWrap }) {
		return ""
	}
	if len(c.provedKeys()) == 0 {
		return wrapsAuthMsg
	}
	if !ownTags(c, f) {
		return wrapsOtherMsg
	}
	return ""
}

// refuseWrapCount answers a COUNT that could count somebody else's gift
// wraps: the store counts without showing the events, so there is nothing
// to leave out afterwards. That is a filter naming the kind, or one naming
// no kind while picking events by who they tag.
func refuseWrapCount(c *conn, f nostr.Filter) string {
	names := slices.Contains(f.Kinds, nostr.KindGiftWrap)
	byTag := len(f.Kinds) == 0 && len(f.Tags["p"]) > 0
	if (names || byTag) && !ownTags(c, f) {
		return wrapsCountMsg
	}
	return ""
}
