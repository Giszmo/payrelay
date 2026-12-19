package web

import (
	"cmp"
	"context"
	"iter"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"

	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/pay"
)

// The tiers page shows the newest text notes the relay stores in three
// columns, by the tier of their author: paying members, the people they
// sponsor, and everyone else. It is there to judge by eye whether the rules
// for writing keep spam out. Per-tier read-only relay addresses
// (gate/views.go) serve the same split to clients.

// Tiers is where the tiers page gets its notes.
type Tiers struct {
	// Query is the store's own query, newest first.
	Query func(context.Context, nostr.Filter) iter.Seq[nostr.Event]
	Tier  func(nostr.PubKey) gate.Tier
	// Keys names the keys of a member tier, T1 or T2.
	Keys func(gate.Tier) ([]nostr.PubKey, bool)
	// Count, when set, counts the stored events a filter matches.
	Count func(nostr.Filter) int
	// Lane, when set, is the reply lane: its notes are shown in the third
	// column whatever their date, with what it took and refused.
	Lane *gate.Lane
	// Payer, when set, tells who paid for a stored event.
	Payer   func(nostr.ID) (nostr.PubKey, bool)
	Started time.Time // when the lane's counters began

	mu    sync.Mutex
	board *board
}

const (
	tierNotes     = 40                  // notes shown per column
	tierPerAuthor = 3                   // of them, by one author
	tierScan      = 5_000               // the newest notes searched for non-members' notes
	tierWindow    = 24 * time.Hour      // what the counts cover
	tierFresh     = time.Minute         // a board is kept this long
	noteRunes     = 600                 // a longer note is cut
	njump         = "https://njump.me/" // where a note or profile can be looked at
)

type tierNote struct {
	Name    string // the author's profile name here, or a short npub
	Profile string // link
	Link    string
	At      time.Time
	Ago     string
	Text    string
	Cut     bool
	Via     string // third column: how the note got in
	More    int    // more notes of the author in the window than the column shows
}

type tierColumn struct {
	ID      string // t1, t2, t3
	Path    string // of the tier's read-only relay address, if it has one
	Title   string
	Who     string
	Notes   []tierNote
	Count   int // notes within Covers
	Authors int
}

type laneCount struct {
	Reason string
	N      int64
}

type board struct {
	At        time.Time
	PerTier   int // the most notes a column shows
	PerAuthor int // and of one author
	Columns   []tierColumn
	Covers    string // what the counts span, like "24 hours"
	Whole     bool   // the search for non-members' notes reached back over all of that
	Partial   bool   // the store took too long: the reading was cut short
	Scanned   int    // notes it read
	// the reply lane
	Lane     bool
	Since    string // when the relay started, like "3 hours ago"
	Accepted int64
	Refused  int64
	Reasons  []laneCount
	Deleted  int64
}

// Ago words a time span coarsely.
func Ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return unitOf(int(d.Minutes()), "minute") + " ago"
	case d < 48*time.Hour:
		return unitOf(int(d.Hours()), "hour") + " ago"
	}
	return unitOf(int(d.Hours()/24), "day") + " ago"
}

func unitOf(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return num(n, 0) + " " + unit + "s"
}

// build reads the store, which Board does at most once in tierFresh.
//
// The member columns ask the store for each member key's newest notes, so
// that one busy author can neither fill a column nor push the others out
// of it. Non-members cannot be listed: their column holds the reply lane's
// notes, which the lane knows by id, and what a scan of the newest notes
// finds besides.
func (t *Tiers) build(ctx context.Context, now time.Time) *board {
	start := time.Now()
	b := &board{At: now, PerTier: tierNotes, PerAuthor: tierPerAuthor}
	cols := []tierColumn{
		{ID: "t1", Path: "/tier1", Title: "Paying members", Who: "Keys with a prepaid balance. They pay for what they store."},
		{ID: "t2", Path: "/tier2", Title: "Sponsored", Who: "Keys a paying member follows, or named to sponsor instead. They write on that member's sponsor pool."},
		{ID: "t3", Title: "Everyone else", Who: "Keys nobody pays for. Their notes get in as a short reply to a member, or when a member uploads them."},
	}
	type picked struct {
		e    nostr.Event
		via  string
		more int   // notes of the author in the window besides the ones shown
		at   int64 // what the column is sorted by
	}
	var notes [3][]picked
	since := nostr.Timestamp(now.Add(-tierWindow).Unix())
	soon := nostr.Timestamp(now.Add(10 * time.Minute).Unix()) // a date further ahead is a note pinning itself to the top
	text := []nostr.Kind{nostr.KindTextNote}
	calls := 0

	for i, tier := range []gate.Tier{gate.T1, gate.T2} {
		keys, ok := t.Keys(tier)
		if !ok {
			continue
		}
		for _, pk := range keys {
			if ctx.Err() != nil {
				break
			}
			calls++
			var got []nostr.Event
			for e := range t.Query(ctx, nostr.Filter{Kinds: text, Authors: []nostr.PubKey{pk}, Until: soon, Limit: tierPerAuthor}) {
				got = append(got, e)
			}
			recent := 0
			for _, e := range got {
				if e.CreatedAt >= since {
					recent++
				}
			}
			n := recent
			if recent == tierPerAuthor && t.Count != nil {
				// it may have written more in the window than is shown
				calls++
				n = max(n, t.Count(nostr.Filter{Kinds: text, Authors: []nostr.PubKey{pk}, Since: since, Until: soon}))
			}
			if n > 0 {
				cols[i].Count += n
				cols[i].Authors++
			}
			for j, e := range got {
				p := picked{e: e, at: int64(e.CreatedAt)}
				if j == 0 {
					p.more = n - recent
				}
				notes[i] = append(notes[i], p)
			}
		}
	}

	// the lane's notes, by id: they belong to the third column whatever
	// their date says, since a reply delivered today may be dated weeks ago
	lane := map[nostr.ID]time.Time{}
	strangers := map[nostr.PubKey]int{} // notes in the window, by author
	seen := map[nostr.ID]bool{}
	if t.Lane != nil {
		var ids []nostr.ID
		for _, n := range t.Lane.Notes() {
			if n.Saved && !n.Done && t.Tier(n.Author) == gate.T3 {
				lane[n.ID] = n.At
				ids = append(ids, n.ID)
				if n.At.After(now.Add(-tierWindow)) {
					strangers[n.Author]++
				}
			}
		}
		slices.Reverse(ids) // the newest arrivals first
		if len(ids) > 500 {
			ids = ids[:500]
		}
		if len(ids) > 0 {
			calls++
			for e := range t.Query(ctx, nostr.Filter{IDs: ids}) {
				at := lane[e.ID]
				notes[2] = append(notes[2], picked{e: e, at: at.Unix(), via: "reply to a member, arrived " + Ago(now.Sub(at))})
				seen[e.ID] = true
			}
		}
	}
	// what else non-members wrote: found among the newest notes only, so a
	// burst of members' notes hides it
	shown := map[nostr.PubKey]int{}
	oldest := nostr.Timestamp(now.Unix())
	cut := false
	for e := range gate.Pages(t.Query, ctx, nostr.Filter{Kinds: text, Until: soon, Limit: -1}, 500, 0) {
		if b.Scanned >= tierScan {
			cut = true
			break
		}
		b.Scanned++
		oldest = min(oldest, e.CreatedAt)
		if seen[e.ID] || t.Tier(e.PubKey) != gate.T3 {
			continue
		}
		if e.CreatedAt >= since {
			strangers[e.PubKey]++
		}
		if shown[e.PubKey]++; shown[e.PubKey] > tierPerAuthor {
			continue
		}
		p := picked{e: e, at: int64(e.CreatedAt)}
		if t.Payer != nil {
			if pk, ok := t.Payer(e.ID); ok && pk == e.PubKey {
				p.via = "written while its author was a member"
			} else if ok {
				p.via = "uploaded by a member"
			}
		}
		notes[2] = append(notes[2], p)
	}
	calls += (b.Scanned + 499) / 500
	b.Whole = !cut || oldest < since
	for _, n := range strangers {
		cols[2].Count += n
		cols[2].Authors++
	}
	b.Covers = Span(tierWindow)

	for i := range notes {
		slices.SortStableFunc(notes[i], func(a, c picked) int { return cmp.Compare(c.at, a.at) })
		if len(notes[i]) > tierNotes {
			notes[i] = notes[i][:tierNotes]
		}
	}
	if t.Lane != nil {
		b.Lane = true
		b.Since = Ago(now.Sub(t.Started))
		s := &t.Lane.Stats
		b.Accepted, b.Deleted = s.Accepted.Load(), s.Deleted.Load()
		for _, r := range []laneCount{
			{"were not a text note or a comment on one", s.Kind.Load()},
			{"mentioned no member", s.NoMember.Load()},
			{"contained a link", s.Links.Load()},
			{"were too long", s.Long.Load()},
			{"had too many tags", s.Tags.Load()},
			{"mentioned too many people", s.Mentions.Load()},
			{"came from a key that used up its notes for the day", s.KeyCap.Load()},
			{"came from an address that used up its notes for the day", s.IPCap.Load()},
			{"were to a member who got enough notes for the day", s.MemberCap.Load()},
			{"came when all notes for the day were used up", s.TotalCap.Load()},
			{"came while the relay was busy", s.Strained.Load()},
		} {
			b.Refused += r.N
			if r.N > 0 && r.Reason == "were not a text note or a comment on one" {
				r.Reason += " (" + s.KindsText(5) + ")"
			}
			if r.N > 0 {
				b.Reasons = append(b.Reasons, r)
			}
		}
		slices.SortStableFunc(b.Reasons, func(a, c laneCount) int { return cmp.Compare(c.N, a.N) })
	}

	// profile names, from the profiles the relay stores itself
	names := map[nostr.PubKey]string{}
	var who []nostr.PubKey
	for _, col := range notes {
		for _, p := range col {
			if _, ok := names[p.e.PubKey]; !ok {
				names[p.e.PubKey] = ""
				who = append(who, p.e.PubKey)
			}
		}
	}
	if len(who) > 0 {
		for e := range t.Query(ctx, nostr.Filter{Kinds: []nostr.Kind{nostr.KindProfileMetadata}, Authors: who}) {
			names[e.PubKey] = pay.CleanName(pay.ProfileName(e))
		}
	}
	for i := range cols {
		for _, p := range notes[i] {
			name := names[p.e.PubKey]
			if name == "" {
				name = pay.ShortNpub(p.e.PubKey)
			}
			text, cut := strings.TrimSpace(p.e.Content), false
			if utf8.RuneCountInString(text) > noteRunes {
				text, cut = strings.TrimSpace(string([]rune(text)[:noteRunes])), true
			}
			cols[i].Notes = append(cols[i].Notes, tierNote{
				Name:    name,
				Profile: njump + nip19.EncodeNpub(p.e.PubKey),
				Link:    njump + nip19.EncodeNevent(p.e.ID, nil, p.e.PubKey),
				At:      p.e.CreatedAt.Time().UTC(),
				Ago:     Ago(now.Sub(p.e.CreatedAt.Time())),
				Text:    text,
				Cut:     cut,
				Via:     p.via,
				More:    p.more,
			})
		}
	}
	b.Columns = cols
	b.Partial = ctx.Err() != nil
	log.Printf("tiers: page read in %v with %d store calls (%d notes scanned for non-members)", time.Since(start).Round(time.Millisecond), calls, b.Scanned)
	return b
}

// Board is the current board, read from the store at most once a minute
// however many ask.
func (t *Tiers) Board(ctx context.Context) *board {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now := time.Now(); t.board == nil || now.Sub(t.board.At) >= tierFresh {
		// not the request's context: the board is for everyone, and the one
		// who happened to ask first may leave
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		t.board = t.build(ctx, now)
	}
	return t.board
}

func (s *Server) tiers(w http.ResponseWriter, r *http.Request) {
	// the page shows what the relay stores: not where non-members may not read
	if !s.Site.Strangers {
		http.NotFound(w, r)
		return
	}
	s.Funnel.saw(&s.Funnel.Tiers, s.addr(r))
	v := s.view(r)
	v.Canonical = v.HomeURL + "/tiers"
	v.Title = "Who writes on " + v.Name + ": the newest notes by tier"
	v.Desc = "The newest notes stored on " + v.Name + ", split by who wrote them: paying members, the people they sponsor, and everyone else."
	v.Board = s.Tiers.Board(r.Context())
	v.NoIndex = true
	s.renderFor(w, "tiers.html", v, "public, max-age=60")
}
