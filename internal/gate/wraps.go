package gate

import (
	"iter"
	"maps"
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
// Every way events leave the relay goes through Gate.shows, which asks
// hidden: stored queries in wrapQuery and live ones in PreventBroadcast. A dropped event must not show
// in what is left either: a store that returned limit events of which some
// were dropped would tell, by coming up short, that they exist. So forStore
// first words the query so that the store returns no wraps of others, and
// where a filter cannot say that (one naming no kind), the query is run in
// pages until the limit is met with events the connection may see.

const (
	wrapsAuthMsg  = "auth-required: gift wraps are served only to their recipient"
	wrapsOtherMsg = "restricted: gift wraps are served only to their recipient; ask with #p set to the key you authenticated"
	wrapsCountMsg = "restricted: gift wraps are counted only for their recipient; name the kinds to count others"
)

// maxProved bounds the keys one connection may prove; the oldest go first.
const maxProved = 8

// prove records that the connection signed a valid AUTH as pk. Proving a
// key again makes it the newest.
func (c *conn) prove(pk nostr.PubKey) {
	c.provedMu.Lock()
	defer c.provedMu.Unlock()
	if i := slices.Index(c.proved, pk); i >= 0 {
		c.proved = slices.Delete(c.proved, i, i+1)
	} else if len(c.proved) >= maxProved {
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

// only passes on the events of src that keep accepts.
func only(src iter.Seq[nostr.Event], keep func(nostr.Event) bool) iter.Seq[nostr.Event] {
	return func(yield func(nostr.Event) bool) {
		for e := range src {
			if keep(e) && !yield(e) {
				return
			}
		}
	}
}

// provedTags are the #p values of f that name a key in keys.
func provedTags(keys []nostr.PubKey, f nostr.Filter) []string {
	var own []string
	for _, p := range f.Tags["p"] {
		if pk, err := nostr.PubKeyFromHex(p); err == nil && slices.Contains(keys, pk) {
			own = append(own, p)
		}
	}
	return own
}

// ownTags reports whether f names recipients with #p and c proved them all:
// whatever such a filter matches is addressed to c.
func ownTags(c *conn, f nostr.Filter) bool {
	ps := f.Tags["p"]
	return len(ps) > 0 && len(provedTags(c.provedKeys(), f)) == len(ps)
}

func namesWraps(f nostr.Filter) bool { return slices.Contains(f.Kinds, nostr.KindGiftWrap) }

func onlyWraps(f nostr.Filter) bool {
	return len(f.Kinds) > 0 && !slices.ContainsFunc(f.Kinds, func(k nostr.Kind) bool { return k != nostr.KindGiftWrap })
}

// refuseWraps answers a REQ filter that names gift wraps, so a client
// learns why it gets none. Before the connection proved any key that is
// auth-required, for a filter asking for wraps alone or for events tagging
// someone, which is a client fetching its inbox: it authenticates and asks
// again. Afterwards a filter for wraps alone is refused when its #p names
// no key the connection proved. "" lets the filter through; forStore then
// sees to it that only the connection's own wraps come back.
func refuseWraps(c *conn, f nostr.Filter) string {
	if !namesWraps(f) || f.IDs != nil {
		return ""
	}
	keys := c.provedKeys()
	if len(keys) == 0 {
		if onlyWraps(f) || len(f.Tags["p"]) > 0 {
			return wrapsAuthMsg
		}
		return ""
	}
	if onlyWraps(f) && len(provedTags(keys, f)) == 0 {
		return wrapsOtherMsg
	}
	return ""
}

// forStore words f for the store so that it returns no wraps c may not see,
// where a filter can say so. refill reports that it cannot: the filter names
// no kind, so wraps of others may match and be dropped, and the query must
// be refilled up to its limit. A filter by id is left alone: its limit is
// the ids it names.
func forStore(c *conn, f nostr.Filter) (_ nostr.Filter, refill bool) {
	if f.IDs != nil {
		return f, false
	}
	if len(f.Kinds) == 0 {
		return f, !ownTags(c, f)
	}
	if !namesWraps(f) {
		return f, false
	}
	own := provedTags(c.provedKeys(), f)
	switch {
	case len(own) > 0 && len(own) == len(f.Tags["p"]):
		// everything it matches is addressed to c
	case onlyWraps(f):
		// wraps for several keys, some of them proved: those are served
		f.Tags = maps.Clone(f.Tags)
		if f.Tags == nil {
			f.Tags = nostr.TagMap{}
		}
		f.Tags["p"] = own // none proved: refuseWraps refused it, and hide drops what an empty #p lets through
	default:
		// other kinds as well, tagging anyone: served without the wraps
		f.Kinds = slices.DeleteFunc(slices.Clone(f.Kinds), func(k nostr.Kind) bool { return k == nostr.KindGiftWrap })
	}
	return f, false
}

// refuseWrapCount answers a COUNT that could count somebody else's gift
// wraps: the store counts without showing the events, so there is nothing
// to leave out afterwards. That is a filter naming the kind, or one naming
// no kind, no author and no id, which counts every kind. Wraps are signed
// by throwaway keys, so a count by author says nothing about recipients.
func refuseWrapCount(c *conn, f nostr.Filter) string {
	anyKind := len(f.Kinds) == 0 && len(f.Authors) == 0 && f.IDs == nil
	if (namesWraps(f) || anyKind) && !ownTags(c, f) {
		return wrapsCountMsg
	}
	return ""
}
