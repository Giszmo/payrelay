package main

import (
	"fmt"
	"iter"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/payers"
	"github.com/Giszmo/payrelay/internal/web"
)

// A sweeper removes stored events that nobody pays for and nobody wants.
//
// A key's events are unpaid from the flush that found neither its balance
// nor a sponsor's pool to charge (billing.Account.UnpaidSince). They stay
// for Keep, or KeepSponsored for a key that never had a balance of its own.
// From then on each pass removes those that nobody asked the relay for in
// the last Keep (or KeepSponsored): an event somebody still asks for stays,
// for as long as somebody does. A key that is paid for again before its
// time is up loses nothing, and its time starts anew when it next runs out.
//
// Events a payer let go of on the member page (payers.Index.Drop) are
// nobody's from that moment. They stay for Keep as well, and go once nobody
// asked for them in that time.
//
// The keys in Purge are another matter: every event such a key pays for is
// removed at the next pass, asked for or not, paid or not. That is the
// operator's word that what the key stored is spam.
type sweeper struct {
	Keep, KeepSponsored time.Duration // 0: such keys' events are never removed for being unpaid
	Purge               func() []nostr.PubKey
	Unpaid              func() map[nostr.PubKey]billing.Unpaid
	// Flush writes what was asked for a moment ago, so that it counts.
	Flush func(now time.Time) error
	// Unwanted lists up to limit events that the keys pay for and nobody
	// wanted since the moment given for each (see payers.Index.Unwanted).
	Unwanted func(since map[nostr.PubKey]time.Time, limit int) (list []payers.Due, more bool, err error)
	// Dropped, when set, lists up to limit events their payers let go of
	// before since and nobody asked for since (see payers.Index.Dropped).
	Dropped func(since time.Time, limit int) (list []payers.Due, more bool, err error)
	// SpareDropped, when set, names those of ids that stay although their
	// payer let them go: Payer is the key that did.
	SpareDropped func(list []payers.Due) map[nostr.ID]bool
	Remove   func(ids []nostr.ID) (removed int, bytes int64)
	// Spare, when set, names those of ids that are never removed for being
	// unpaid (see spareUnpaid). A purged key's events are not asked about.
	Spare func(ids []nostr.ID) map[nostr.ID]bool
	Now   func() time.Time
	// Tell, when set, gets a summary of a pass that removed something.
	Tell func(text string)
	// Chunk is how many events are removed between two looks at who is
	// unpaid; 0 is 64. A payment that lands while a chunk is in the works
	// does not save that chunk.
	Chunk int
}

// newSweeper puts a sweeper together from the relay's parts: the ledger
// says who is unpaid, listed who is never billed and who pays, purge whose
// events are spam, and px, g and db are the payers index, the gate and the
// event store.
func newSweeper(keep, keepSponsored time.Duration, ledger *billing.Ledger, listed *gate.Listed, purge *gate.KeyList, px *payers.Index, g *gate.Gate, db interface {
	QueryEvents(nostr.Filter, int) iter.Seq[nostr.Event]
}) *sweeper {
	s := &sweeper{Keep: keep, KeepSponsored: keepSponsored, Purge: purge.Keys,
		// a whitelisted key is never billed, so nothing of it is unpaid,
		// whatever the ledger kept from before it was listed
		Unpaid: func() map[nostr.PubKey]billing.Unpaid {
			out := ledger.Unpaid()
			maps.DeleteFunc(out, func(pk nostr.PubKey, _ billing.Unpaid) bool { return listed.Free(pk) })
			return out
		},
		Flush: px.Flush, Unwanted: px.Unwanted, Dropped: px.Dropped, Remove: g.Remove, Now: time.Now}
	paying := func(waiting map[nostr.PubKey]bool) func(nostr.PubKey) bool {
		return func(pk nostr.PubKey) bool { return listed.Tier(pk) == gate.T1 || waiting[pk] }
	}
	s.Spare = func(ids []nostr.ID) map[nostr.ID]bool {
		return spareUnpaid(db.QueryEvents, paying(s.waiting(s.Now())))(ids)
	}
	s.SpareDropped = func(list []payers.Due) map[nostr.ID]bool {
		return spareDropped(db.QueryEvents, paying(s.waiting(s.Now())))(list)
	}
	return s
}

// spareDropped is spareUnpaid for events their payers let go of, with one
// difference: a paying author's events stay, except where the author let
// them go itself.
func spareDropped(query func(f nostr.Filter, max int) iter.Seq[nostr.Event], paying func(nostr.PubKey) bool) func(list []payers.Due) map[nostr.ID]bool {
	return func(list []payers.Due) map[nostr.ID]bool {
		spare := map[nostr.ID]bool{}
		if len(list) == 0 {
			return spare
		}
		by := map[nostr.ID]nostr.PubKey{}
		ids := make([]nostr.ID, len(list))
		for i, d := range list {
			by[d.ID], ids[i] = d.Payer, d.ID
		}
		seen := map[nostr.ID]bool{}
		for e := range query(nostr.Filter{IDs: ids}, len(ids)) {
			seen[e.ID] = true
			if e.Kind == nostr.KindDeletion || (e.PubKey != by[e.ID] && paying(e.PubKey)) {
				spare[e.ID] = true
			}
		}
		for _, id := range ids {
			if !seen[id] {
				spare[id] = true
			}
		}
		return spare
	}
}

// waiting names the unpaid keys whose time is not up at now. Their own
// events stay for now, and so do those that somebody else brought here
// first: to their author both are what it stored on the relay.
func (s *sweeper) waiting(now time.Time) map[nostr.PubKey]bool {
	out := map[nostr.PubKey]bool{}
	if s.Unpaid == nil {
		return out
	}
	for pk, u := range s.Unpaid() {
		if keep := s.keepFor(u); keep <= 0 || now.Sub(u.Since) < keep {
			out[pk] = true
		}
	}
	return out
}

// swept is what a pass removed of one key, and how many it spared.
type swept struct {
	events int
	bytes  int64
	spared int
	why    string
}

// keepFor is how long u's unpaid events stay.
func (s *sweeper) keepFor(u billing.Unpaid) time.Duration {
	if u.Paid {
		return s.Keep
	}
	return s.KeepSponsored
}

// due lists whose events may go at now: for each key the moment since which
// nobody may have wanted an event for it to be removed; the zero time for a
// purged key, all of whose events go.
func (s *sweeper) due(now time.Time) (since map[nostr.PubKey]time.Time, why map[nostr.PubKey]string) {
	since, why = map[nostr.PubKey]time.Time{}, map[nostr.PubKey]string{}
	if s.Unpaid != nil {
		for pk, u := range s.Unpaid() {
			keep := s.keepFor(u)
			if keep <= 0 || now.Sub(u.Since) < keep {
				continue
			}
			since[pk] = now.Add(-keep)
			why[pk] = fmt.Sprintf("nobody has paid for them since %s and nobody asked for them in the last %s", u.Since.UTC().Format("2006-01-02"), web.Span(keep))
		}
	}
	if s.Purge != nil {
		for _, pk := range s.Purge() {
			since[pk] = time.Time{}
			why[pk] = "the key is on the purge list"
		}
	}
	return since, why
}

// pass removes what is due and returns what went, by the key that paid.
func (s *sweeper) pass() map[nostr.PubKey]*swept {
	out := map[nostr.PubKey]*swept{}
	now := s.Now()
	since, why := s.due(now)
	letGo := s.Dropped != nil && s.Keep > 0
	if len(since) == 0 && !letGo {
		return out
	}
	if s.Flush != nil {
		if err := s.Flush(now); err != nil {
			log.Printf("unpaid: what was asked for lately could not be written, nothing is removed this time: %v", err)
			return out
		}
	}
	lets := map[nostr.PubKey]*swept{}
	if letGo {
		s.passDropped(now, lets)
	}
	// one line in the summary for a key that also let events go
	defer func() {
		for pk, l := range lets {
			if x := out[pk]; x != nil {
				x.events, x.bytes, x.spared, x.why = x.events+l.events, x.bytes+l.bytes, x.spared+l.spared, x.why+", or "+l.why
			} else {
				out[pk] = l
			}
		}
		s.tell(out)
	}()
	if len(since) == 0 {
		return out
	}
	list, more, err := s.Unwanted(since, sweepMost)
	if err != nil {
		log.Printf("unpaid: %v", err)
		return out
	}
	by := map[nostr.PubKey][]nostr.ID{}
	for _, d := range list {
		by[d.Payer] = append(by[d.Payer], d.ID)
	}
	chunk := s.Chunk
	if chunk <= 0 {
		chunk = 64
	}
	for pk, ids := range by {
		x := &swept{why: why[pk]}
		out[pk] = x
		purged := since[pk].IsZero()
		for len(ids) > 0 {
			// who is due is asked again before every chunk: a key that
			// paid a moment ago keeps what the pass did not get to yet
			if again, _ := s.due(s.Now()); len(again) == 0 {
				break
			} else if _, still := again[pk]; !still {
				break
			}
			n := min(chunk, len(ids))
			take := ids[:n]
			if s.Spare != nil && !purged {
				spare := s.Spare(take)
				take = slices.DeleteFunc(slices.Clone(take), func(id nostr.ID) bool { return spare[id] })
				x.spared += n - len(take)
			}
			removed, bytes := s.Remove(take)
			x.events, x.bytes, ids = x.events+removed, x.bytes+bytes, ids[n:]
		}
		if x.events > 0 {
			log.Printf("unpaid: removed %d events (%s) that %s paid for: %s", x.events, mb(x.bytes), pk.Hex(), x.why)
		}
		if missed := len(by[pk]) - x.events - x.spared; missed > 0 && len(ids) == 0 {
			// listed and not there any more: replaced, deleted or expired
			// in this moment, or the books are off (cmd/books tells)
			log.Printf("unpaid: %d events that %s pays for were gone from the store already", missed, pk.Hex())
		}
	}
	if more {
		log.Printf("unpaid: more than %d events were due, the rest goes with the next pass", sweepMost)
	}
	return out
}

// sweepMost bounds what one pass lists, and so what it keeps in memory.
const sweepMost = 1_000_000

// tell sends the admin the summary of a pass, if it removed something.
func (s *sweeper) tell(out map[nostr.PubKey]*swept) {
	if s.Tell != nil {
		if text := sweptText(out); text != "" {
			s.Tell(text)
		}
	}
}

// passDropped removes the events their payers let go of at least Keep ago
// that nobody asked for since, into out by the key that let them go.
func (s *sweeper) passDropped(now time.Time, out map[nostr.PubKey]*swept) {
	list, more, err := s.Dropped(now.Add(-s.Keep), sweepMost)
	if err != nil {
		log.Printf("unpaid: events let go of: %v", err)
		return
	}
	chunk := s.Chunk
	if chunk <= 0 {
		chunk = 64
	}
	why := fmt.Sprintf("they were let go of on the member page and nobody asked for them in the last %s", web.Span(s.Keep))
	by := map[nostr.PubKey]*swept{}
	for len(list) > 0 {
		n := min(chunk, len(list))
		take := list[:n]
		list = list[n:]
		var spare map[nostr.ID]bool
		if s.SpareDropped != nil {
			spare = s.SpareDropped(take)
		}
		ids := map[nostr.PubKey][]nostr.ID{}
		for _, d := range take {
			x := by[d.Payer]
			if x == nil {
				x = &swept{why: why}
				by[d.Payer] = x
			}
			if spare[d.ID] {
				x.spared++
				continue
			}
			ids[d.Payer] = append(ids[d.Payer], d.ID)
		}
		for pk, ids := range ids {
			removed, bytes := s.Remove(ids)
			by[pk].events += removed
			by[pk].bytes += bytes
		}
	}
	for pk, x := range by {
		if x.events > 0 {
			log.Printf("unpaid: removed %d events (%s) that %s let go of: %s", x.events, mb(x.bytes), pk.Hex(), x.why)
		}
		out[pk] = x
	}
	if more {
		log.Printf("unpaid: more than %d events let go of were due, the rest goes with the next pass", sweepMost)
	}
}

// spareUnpaid makes a sweeper's Spare: of the events it is asked about,
// those that stay however long nobody pays for them and nobody asks.
//
// Deletion requests (kind 5) stay: they are the relay's only record of what
// its authors deleted, and with one gone anybody could store the deleted
// event here again (see deleted in internal/gate).
//
// Events written by a key that has a balance of its own stay: somebody else
// brought them here first and pays for them, so when the author sends them
// too, the relay answers that it has them and bills the author nothing. To
// the author they are stored on the relay it pays, and they are not removed
// because the first uploader ran dry.
//
// An event the store does not return stays as well: when the store fails to
// answer, nothing tells a deletion request from any other event.
func spareUnpaid(query func(f nostr.Filter, max int) iter.Seq[nostr.Event], paying func(nostr.PubKey) bool) func(ids []nostr.ID) map[nostr.ID]bool {
	return func(ids []nostr.ID) map[nostr.ID]bool {
		spare := map[nostr.ID]bool{}
		if len(ids) == 0 {
			return spare
		}
		seen := map[nostr.ID]bool{}
		for e := range query(nostr.Filter{IDs: ids}, len(ids)) {
			seen[e.ID] = true
			if e.Kind == nostr.KindDeletion || paying(e.PubKey) {
				spare[e.ID] = true
			}
		}
		for _, id := range ids {
			if !seen[id] {
				spare[id] = true
			}
		}
		return spare
	}
}

// standing is the log line on what is stored unpaid right now, for whoever
// decides what is spam: the keys with the most, and since when.
func (s *sweeper) standing(now time.Time) string {
	if s.Unpaid == nil {
		return ""
	}
	type row struct {
		pk nostr.PubKey
		u  billing.Unpaid
	}
	var rows []row
	var total int64
	for pk, u := range s.Unpaid() {
		rows = append(rows, row{pk, u})
		total += u.StoredBytes
	}
	if len(rows) == 0 {
		return "unpaid: nobody keeps events stored that nobody pays for"
	}
	slices.SortFunc(rows, func(a, b row) int {
		if a.u.StoredBytes != b.u.StoredBytes {
			return int(min(max(b.u.StoredBytes-a.u.StoredBytes, -1), 1))
		}
		return strings.Compare(a.pk.Hex(), b.pk.Hex())
	})
	line := fmt.Sprintf("unpaid: %d keys keep %s stored that nobody pays for; the most:", len(rows), mb(total))
	for i, r := range rows {
		if i == 5 {
			break
		}
		kind, keep := "sponsored", s.KeepSponsored
		if r.u.Paid {
			kind, keep = "payer", s.Keep
		}
		from := "never"
		if keep > 0 {
			from = r.u.Since.Add(keep).UTC().Format("2006-01-02")
		}
		line += fmt.Sprintf(" %s %s (%s, unpaid since %s, removal from %s)", r.pk.Hex(), mb(r.u.StoredBytes), kind, r.u.Since.UTC().Format("2006-01-02"), from)
	}
	return line
}

func mb(bytes int64) string {
	if bytes < 100_000 {
		return fmt.Sprintf("%.1f kB", float64(bytes)/1e3)
	}
	return fmt.Sprintf("%.1f MB", float64(bytes)/1e6)
}

// sweptText is the admin's summary of a pass, "" when nothing went. Keys
// are named as npubs: the admin's client shows a name for them.
func sweptText(out map[nostr.PubKey]*swept) string {
	var keys []nostr.PubKey
	for pk, x := range out {
		if x.events > 0 {
			keys = append(keys, pk)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	slices.SortFunc(keys, func(a, b nostr.PubKey) int {
		if out[a].bytes != out[b].bytes {
			return int(min(max(out[b].bytes-out[a].bytes, -1), 1))
		}
		return strings.Compare(a.Hex(), b.Hex())
	})
	var b strings.Builder
	b.WriteString("events were removed from the relay.")
	for i, pk := range keys {
		if i == 10 {
			fmt.Fprintf(&b, "\nAnd of %d more keys.", len(keys)-i)
			break
		}
		x := out[pk]
		fmt.Fprintf(&b, "\n%d events (%s) that nostr:%s paid for: %s.", x.events, mb(x.bytes), nip19.EncodeNpub(pk), x.why)
	}
	return b.String()
}

// unpaidRule words the rule for the member it concerns, "" when the relay
// removes nothing for being unpaid.
func unpaidRule(keep time.Duration) string {
	if keep <= 0 {
		return ""
	}
	return fmt.Sprintf("What you stored here stays for %s. After that the relay removes the events that nobody asked it for in that time. A top-up before then keeps them all.", web.Span(keep))
}
