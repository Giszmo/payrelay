package gate

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip11"
)

// The per-tier addresses: /tier1 and /tier2 are the same relay, read-only,
// showing only the events whose author is in that tier right now: what
// paying members wrote, and what the people they sponsor wrote, without
// what members brought in from others. There is no such address for
// non-members: they cannot be listed, so their events could only be sifted
// out of everything, and whoever writes most would crowd them out.
//
// A connection made at such an address is admitted and limited like any
// other. It is not asked to authenticate when it connects: a client signs
// AUTH for the address it dialed, which is not the relay's, so it would
// only fail. (khatru still sends the challenge with an auth-required
// refusal, and an AUTH signed for the relay's own address is accepted; the
// connection stays read-only and one tier's.) That leaves members without
// their priority there when the relay is busy.

const (
	viewWriteMsg = "restricted: this address is read-only"
	viewCountMsg = "restricted: COUNT is not served at this read-only address"
	viewKindsMsg = "restricted: name the kinds you want at this address"
)

type viewKey struct{}

// viewPaths are the per-tier addresses.
var viewPaths = map[string]Tier{"/tier1": T1, "/tier2": T2}

// viewRequest turns a websocket upgrade or a NIP-11 request for a per-tier
// address into one for the relay itself that carries the tier. Everything
// else is returned as it came: the paths belong to the relay protocol only.
func viewRequest(r *http.Request) *http.Request {
	t, ok := viewPaths[strings.TrimSuffix(r.URL.Path, "/")]
	if !ok || (r.Header.Get("Upgrade") != "websocket" && r.Header.Get("Accept") != "application/nostr+json") {
		return r
	}
	r = r.Clone(context.WithValue(r.Context(), viewKey{}, t))
	r.URL.Path = "/"
	return r
}

// viewOf is the tier a request made at a per-tier address is for.
func viewOf(r *http.Request) *Tier {
	if r == nil {
		return nil
	}
	if t, ok := r.Context().Value(viewKey{}).(Tier); ok {
		return &t
	}
	return nil
}

// shows reports whether e may be sent on c: no gift wrap of someone else,
// and at a per-tier address only what a key of that tier wrote.
func (g *Gate) shows(c *conn, e nostr.Event) bool {
	if hidden(c, e) {
		return false
	}
	return c == nil || c.view == nil || g.members.Tier(e.PubKey) == *c.view
}

// forView words f for the store at a per-tier address. Of the authors f
// names, those of the tier are kept. A filter that names none gets the
// tier's keys as its authors: then the store returns the tier's events
// only, and another tier's busy author cannot crowd them out of the result.
// some is false when no author that could match is of the tier.
//
// sift reports that the store could not be asked that way, so what it
// returns holds other tiers' events, to be dropped and refilled: the member
// set cannot name its keys, the keys are too many, or the filter goes by
// tags, where the store would check every tagged event against the list.
func (g *Gate) forView(t Tier, f nostr.Filter) (_ nostr.Filter, some, sift bool) {
	if f.IDs != nil {
		return f, true, false // the store goes by the ids alone
	}
	if len(f.Authors) > 0 {
		f.Authors = slices.DeleteFunc(slices.Clone(f.Authors), func(pk nostr.PubKey) bool { return g.members.Tier(pk) != t })
		return f, len(f.Authors) > 0, false
	}
	keys, ok := g.TierKeys(t)
	if ok && len(keys) == 0 {
		return f, false, false
	}
	// the store runs one index walk per author and kind
	if !ok || len(f.Tags) > 0 || len(keys)*max(len(f.Kinds), 1) > maxViewWalks {
		return f, true, true
	}
	f.Authors = keys
	return f, true, false
}

// refuseView answers a REQ filter a per-tier address does not serve: one
// that would be sifted and names no kind. Sifting reads what the store
// returns, and without kinds that includes other people's gift wraps, whose
// number would show in how far the reading got.
func (g *Gate) refuseView(t Tier, f nostr.Filter) string {
	if _, _, sift := g.forView(t, f); sift && len(f.Kinds) == 0 {
		return viewKindsMsg
	}
	return ""
}

// maxViewWalks bounds the index walks one filter without authors may start
// at a per-tier address.
const maxViewWalks = 10_000

type tierKeys struct {
	at   time.Time
	keys [3][]nostr.PubKey // by Tier
}

// TierKeys are the keys that are in tier t now, T1 or T2. ok is false when
// the member set cannot name its keys. The answer is up to 5 seconds old:
// events are still checked against the tier of their author as they go out.
func (g *Gate) TierKeys(t Tier) (keys []nostr.PubKey, ok bool) {
	l, ok := g.members.(Lister)
	if !ok || (t != T1 && t != T2) {
		return nil, false
	}
	tk := g.tierKeys.Load()
	if tk == nil || time.Since(tk.at) > 5*time.Second {
		all := l.MemberKeys()
		if all == nil {
			return nil, false
		}
		tk = &tierKeys{at: time.Now()}
		seen := make(map[nostr.PubKey]bool, len(all))
		for _, pk := range all {
			if seen[pk] {
				continue
			}
			seen[pk] = true
			if mt := g.members.Tier(pk); mt == T1 || mt == T2 {
				tk.keys[mt] = append(tk.keys[mt], pk)
			}
		}
		g.tierKeys.Store(tk)
	}
	return tk.keys[t], true
}

// viewInfo is the relay's NIP-11 document as a per-tier address gives it.
func viewInfo(r *http.Request, info nip11.RelayInformationDocument) nip11.RelayInformationDocument {
	t := viewOf(r)
	if t == nil {
		return info
	}
	who := map[Tier]string{
		T1: "its paying members",
		T2: "the people its paying members follow and sponsor",
	}[*t]
	info.Description = "A read-only view of " + info.Name + ": only events written by " + who + "."
	info.Name += " " + strings.ToUpper(t.String())
	if l := info.Limitation; l != nil {
		l := *l
		l.PaymentRequired, l.RestrictedWrites = false, true
		info.Limitation = &l
	}
	info.PaymentsURL = ""
	return info
}
