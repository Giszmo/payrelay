// Package watch reads what comes back to the relay's own key: the relay
// writes to people in its name (notes to sponsored keys, replies), and
// nothing else would notice an answer, a report or a mute.
//
// Every so often it asks a few public relays, and the relay's own store,
// for events that name the key: private messages (gift wraps and old-style
// DMs), public replies and mentions, reports (kind 1984), reactions, and
// mute lists. What is new is logged, counted, handed to the hooks once, and
// sent to the admin in one message per pass at most.
//
// Everything read here was written by strangers and handed over by relays
// nobody vouches for. So every event is decoded strictly, checked against
// its id and signature, bounded in size and number, and whatever of it is
// logged or passed on has its control characters taken out. A relay that
// hides events makes the watcher miss them; that is all a relay can do.
package watch

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"log"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"

	"github.com/Giszmo/payrelay/internal/billing"
)

const (
	// keepInbox is how many events one relay may hand over per question
	// and pass, and what the question asks for.
	keepInbox = 300
	// keepMutes is the same for mute lists.
	keepMutes = 200
	// window is how far behind the last pass an event may be dated and
	// still count: a gift wrap is dated up to two days back on purpose.
	window = 3 * 24 * time.Hour
	// ahead is how far in the future an event may be dated.
	ahead = 24 * time.Hour
	// maxSeen bounds the ids remembered; when it is passed, the oldest go
	// and nothing dated like them is looked at again (state.Floor).
	maxSeen  = 20_000
	keepSeen = 15_000
	// maxKeys bounds the reporters and the muters kept by name.
	maxKeys = 10_000
	// maxPending is how many items wait for the next message to the admin.
	maxPending = 100
	// alertItems is how many of them one message spells out.
	alertItems = 10
	// maxText is how much of a text is logged and sent on, in characters;
	// hookText how much the OnPrivate hook is handed.
	maxText  = 300
	hookText = 1000
	// logLines is how many new items one pass logs one by one.
	logLines = 20
	// askMuters is how many known muters' lists are asked for by author,
	// to see who took the key off again.
	askMuters = 100
)

// The kinds that are looked for.
const (
	kindDM       = nostr.Kind(4)
	kindNote     = nostr.Kind(1)
	kindReaction = nostr.Kind(7)
	kindWrap     = nostr.Kind(1059)
	kindComment  = nostr.Kind(1111)
	kindReport   = nostr.Kind(1984)
	kindMutes    = nostr.Kind(10000)
)

// Watcher looks for what is sent to Key.
type Watcher struct {
	// Key is the relay's key.
	Key nostr.PubKey
	// Relays are asked every pass. They are the operator's choice.
	Relays []string
	// Local, when set, asks the relay's own store as well.
	Local func(nostr.Filter) iter.Seq[nostr.Event]
	// Path keeps what was handled, so that nothing is reported twice,
	// whatever is restarted.
	Path string
	// Every is the time between two passes; Run does nothing when it is 0.
	Every time.Duration
	// AlertEvery is the least time between two messages to the admin
	// (0: one hour). What is new meanwhile waits and goes out together.
	AlertEvery time.Duration
	// Wait is how long one relay has for its answer (0: 20 s).
	Wait time.Duration
	Now  func() time.Time
	// Open reads a gift wrap sent to the key: who wrote the message in it,
	// by the seal's signature, and what it says. Open4 reads an old-style
	// private message. Sign signs the AUTH a relay asks for; nil: no relay
	// gets one. Keyed sets all three.
	Open  func(wrap nostr.Event) (from nostr.PubKey, text string, ok bool)
	Open4 func(e nostr.Event) (text string, ok bool)
	Sign  func(e *nostr.Event) error
	// Told, when set, says whether the relay wrote to a key: a report by
	// such a key says more than one by a stranger.
	Told func(nostr.PubKey) bool
	// Alert sends text to the admin.
	Alert func(text string)
	// Name, when set, looks up the profile name of a key ("" when it has
	// none): the message to the admin then names its keys that way. It is
	// whatever the key's owner typed, so it is cleaned and shown in quotes.
	// NameWait is how long one message waits for all its names (0: 5 s).
	Name     func(ctx context.Context, pk nostr.PubKey) string
	NameWait time.Duration
	// OnPrivate is called once for every private message to the key, with
	// its verified author and its text (control characters taken out, cut
	// at 1000 characters). OnReport is called once for every report, and
	// once for every author whose mute list newly names the key. Neither is
	// called again for the same event after a restart.
	OnPrivate func(from nostr.PubKey, text string)
	OnReport  func(from nostr.PubKey)
	// Foot, when set, is asked for a last paragraph of every message to
	// the admin ("": none), after the hooks of the pass were called.
	Foot func() string

	passMu sync.Mutex // one pass at a time
	mu     sync.Mutex
	st     state

	nameMu  sync.Mutex
	named   map[string]named // names found lately, by hex key
	looking map[string]bool  // lookups that have not come back
}

// Item is one new thing, as it is logged and told to the admin.
type Item struct {
	What string `json:"what"` // "private", "dm", "note", "report", "mute"
	From string `json:"from"` // hex key of who wrote it
	Text string `json:"text,omitempty"`
	ID   string `json:"id,omitempty"`    // hex id of the event (for a private message: of its wrap)
	Type string `json:"type,omitempty"`  // of a report: "spam", "impersonation", ...
	Seen string `json:"relay,omitempty"` // a relay that had it
	Told bool   `json:"told,omitempty"`  // the relay wrote to this key
}

// mute is what is known of one author's mute list.
type mute struct {
	First int64 `json:"first"` // when a list of it first named the key
	At    int64 `json:"at"`    // the date of its newest list seen
	Off   bool  `json:"off,omitempty"`
}

// state is what the watcher remembers; it is the file at Path.
type state struct {
	// Seen are the events handled, id to date. Nothing dated at or before
	// Floor is looked at: its id may have been forgotten.
	Seen  map[string]int64 `json:"seen"`
	Floor int64            `json:"floor,omitempty"`
	// Last is when the last pass started that a relay answered.
	Last    int64 `json:"last,omitempty"`
	Alerted int64 `json:"alerted,omitempty"`
	// Counts since the file was made.
	Private     int64 `json:"private"`      // private messages
	PrivateTold int64 `json:"private_told"` // those from keys the relay wrote to
	Notes       int64 `json:"notes"`        // public replies and mentions
	Reactions   int64 `json:"reactions"`
	ReportsAll  int64 `json:"report_events"` // reports, also repeated ones
	// Reports is when each reporter last reported, Mutes what is known of
	// each author whose mute list named the key.
	Reports map[string]int64 `json:"reports"`
	Mutes   map[string]mute  `json:"mutes"`
	// Pending waits for the next message to the admin, More counts what
	// did not fit in.
	Pending []Item `json:"pending,omitempty"`
	More    int    `json:"more,omitempty"`
}

func (s *state) init() {
	if s.Seen == nil {
		s.Seen = map[string]int64{}
	}
	if s.Reports == nil {
		s.Reports = map[string]int64{}
	}
	if s.Mutes == nil {
		s.Mutes = map[string]mute{}
	}
}

func (s *state) clone() state {
	c := *s
	c.Seen, c.Reports, c.Mutes = map[string]int64{}, map[string]int64{}, map[string]mute{}
	for k, v := range s.Seen {
		c.Seen[k] = v
	}
	for k, v := range s.Reports {
		c.Reports[k] = v
	}
	for k, v := range s.Mutes {
		c.Mutes[k] = v
	}
	c.Pending = slices.Clone(s.Pending)
	return c
}

// cut is the date at or before which nothing is looked at.
func (s *state) cut() int64 {
	c := s.Floor
	if s.Last > 0 {
		c = max(c, s.Last-int64(window/time.Second)-1)
	}
	return c
}

// prune forgets the ids of events that are not looked at any more, and the
// oldest when there are too many.
func (s *state) prune() {
	cut := s.cut()
	for id, at := range s.Seen {
		if at <= cut {
			delete(s.Seen, id)
		}
	}
	if len(s.Seen) <= maxSeen {
		return
	}
	dates := make([]int64, 0, len(s.Seen))
	for _, at := range s.Seen {
		dates = append(dates, at)
	}
	slices.Sort(dates)
	// everything dated like the newest id that goes is not looked at again
	s.Floor = max(s.Floor, dates[len(dates)-keepSeen-1])
	for id, at := range s.Seen {
		if at <= s.Floor {
			delete(s.Seen, id)
		}
	}
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watcher) wait() time.Duration {
	if w.Wait > 0 {
		return w.Wait
	}
	return 20 * time.Second
}

func (w *Watcher) alertEvery() time.Duration {
	if w.AlertEvery > 0 {
		return w.AlertEvery
	}
	return time.Hour
}

// Load reads what was handled before and makes sure it can be written
// again: without the file everything would be reported once more after
// each restart, so a file that cannot be read or written is an error.
func (w *Watcher) Load() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var st state
	b, err := os.ReadFile(w.Path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		if err := json.Unmarshal(b, &st); err != nil {
			return fmt.Errorf("%s: %w", w.Path, err)
		}
	}
	st.init()
	if err := save(w.Path, &st); err != nil {
		return err
	}
	w.st = st
	return nil
}

func save(path string, st *state) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return billing.WriteAtomic(path, b)
}

// Run makes a pass half a minute after the start and then every Every,
// until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	if w.Every <= 0 {
		return
	}
	t := time.NewTimer(min(w.Every, 30*time.Second))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		w.Pass(ctx)
		t.Reset(w.Every)
	}
}

// names reports whether e has a p tag for key.
func names(e nostr.Event, key nostr.PubKey) bool {
	hex := key.Hex()
	for _, t := range e.Tags {
		if len(t) >= 2 && t[0] == "p" && t[1] == hex {
			return true
		}
	}
	return false
}

// clean makes a stranger's text fit for a log line and a message: valid
// UTF-8, no control or format characters (line breaks become spaces), cut
// at most characters.
func clean(s string, most int) string {
	s = strings.ToValidUTF8(s, "?")
	var b strings.Builder
	n, space := 0, false
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || unicode.IsSpace(r):
			r = ' '
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Co, r) || unicode.Is(unicode.Cs, r) || r == utf8.RuneError:
			continue
		}
		if r == ' ' {
			if space || n == 0 {
				continue
			}
			space = true
		} else {
			space = false
		}
		if n >= most {
			return strings.TrimRight(b.String(), " ") + "…"
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimRight(b.String(), " ")
}

// found is an event with the relay it came from.
type found struct {
	e   nostr.Event
	url string
}

// collect asks every relay both questions at once, each relay on its own
// time, and the relay's own store. It returns what came, without doubles,
// and whether anybody answered to the end.
func (w *Watcher) collect(ctx context.Context, inbox, mutes []nostr.Filter) (in, mu []found, answered bool) {
	type res struct {
		a     answer
		mutes bool
	}
	out := make(chan res, 2*len(w.Relays))
	n := 0
	for _, u := range w.Relays {
		u = nostr.NormalizeURL(u)
		if u == "" {
			continue
		}
		for _, m := range []bool{false, true} {
			n++
			go func() {
				// each relay has its own time: a silent one holds up nobody
				c, cancel := context.WithTimeout(ctx, w.wait())
				defer cancel()
				if m {
					out <- res{w.ask(c, u, mutes, mutesMessage, keepMutes), true}
				} else {
					out <- res{w.ask(c, u, inbox, inboxMessage, keepInbox), false}
				}
			}()
		}
	}
	seenIn, seenMu := map[nostr.ID]bool{}, map[nostr.ID]bool{}
	add := func(list *[]found, seen map[nostr.ID]bool, e nostr.Event, url string) {
		if seen[e.ID] {
			return
		}
		// checked here, before it counts as seen: a copy with a broken
		// signature must not stand in for the real one from another relay
		if !e.CheckID() || !e.VerifySignature() {
			return
		}
		seen[e.ID] = true
		*list = append(*list, found{e, url})
	}
	if w.Local != nil {
		answered = true
		for _, f := range inbox {
			k := 0
			for e := range w.Local(f) {
				if k++; k > keepInbox {
					break
				}
				add(&in, seenIn, e, "")
			}
		}
		for _, f := range mutes {
			k := 0
			for e := range w.Local(f) {
				if k++; k > keepMutes {
					break
				}
				add(&mu, seenMu, e, "")
			}
		}
	}
	for ; n > 0; n-- {
		r := <-out
		if r.a.ok && !r.mutes {
			answered = true
		}
		for _, e := range r.a.events {
			if r.mutes {
				add(&mu, seenMu, e, r.a.url)
			} else {
				add(&in, seenIn, e, r.a.url)
			}
		}
	}
	// the order relays answer in decides nothing
	order := func(l []found) {
		sort.Slice(l, func(i, j int) bool {
			if l[i].e.CreatedAt != l[j].e.CreatedAt {
				return l[i].e.CreatedAt < l[j].e.CreatedAt
			}
			return l[i].e.ID.Hex() < l[j].e.ID.Hex()
		})
	}
	order(in)
	order(mu)
	return in, mu, answered
}

// Pass asks once and handles what is new. What it found is written to Path
// before anybody hears of it: a pass that cannot write changes nothing and
// tells nobody, and the next one finds the same again.
func (w *Watcher) Pass(ctx context.Context) {
	w.passMu.Lock()
	defer w.passMu.Unlock()
	defer func() {
		if r := recover(); r != nil { // a watcher is never worth the relay
			log.Printf("watch: pass given up: %v", r)
		}
	}()
	now := w.now()
	w.mu.Lock()
	st := w.st.clone()
	w.mu.Unlock()
	st.init()
	cut := st.cut()
	tags := nostr.TagMap{"p": {w.Key.Hex()}}
	// wraps on their own: they must not be crowded out by public notes
	inbox := []nostr.Filter{
		{Kinds: []nostr.Kind{kindWrap}, Tags: tags, Limit: keepInbox / 2},
		{Kinds: []nostr.Kind{kindDM, kindNote, kindComment, kindReport, kindReaction}, Tags: tags, Limit: keepInbox / 2},
	}
	if cut > 0 {
		inbox[0].Since, inbox[1].Since = nostr.Timestamp(cut+1), nostr.Timestamp(cut+1)
	}
	mutes := []nostr.Filter{{Kinds: []nostr.Kind{kindMutes}, Tags: tags, Limit: keepMutes / 2}}
	if known := st.muters(askMuters); len(known) > 0 {
		// whoever named the key before: does its list still?
		mutes = append(mutes, nostr.Filter{Kinds: []nostr.Kind{kindMutes}, Authors: known, Limit: keepMutes / 2})
	}
	in, mu, answered := w.collect(ctx, inbox, mutes)
	if ctx.Err() != nil {
		return // called off half-way: the next pass does it all
	}

	var fresh []Item
	var after []func() // the hooks, once the state is on disk
	told := func(pk nostr.PubKey) bool { return w.Told != nil && w.Told(pk) }
	latest := now.Add(ahead).Unix()
	for _, f := range in {
		e := f.e
		at := int64(e.CreatedAt)
		id := e.ID.Hex()
		if at <= cut || at > latest || e.PubKey == w.Key || !names(e, w.Key) {
			continue
		}
		if _, have := st.Seen[id]; have {
			continue
		}
		switch e.Kind {
		case kindWrap, kindDM, kindNote, kindComment, kindReport, kindReaction:
		default:
			continue
		}
		if !e.CheckID() || !e.VerifySignature() {
			continue
		}
		st.Seen[id] = at
		it := Item{ID: id, Seen: f.url}
		switch e.Kind {
		case kindReaction:
			st.Reactions++
			continue
		case kindWrap:
			if w.Open == nil {
				continue
			}
			from, text, ok := w.Open(e)
			if !ok || from == w.Key {
				continue // not readable, not a message, or our own copy
			}
			it.What, it.From, it.Text, it.Told = "private", from.Hex(), clean(text, hookText), told(from)
		case kindDM:
			if w.Open4 == nil {
				continue
			}
			text, ok := w.Open4(e)
			if !ok {
				continue
			}
			it.What, it.From, it.Text, it.Told = "dm", e.PubKey.Hex(), clean(text, hookText), told(e.PubKey)
		case kindNote, kindComment:
			st.Notes++
			it.What, it.From, it.Text, it.Told = "note", e.PubKey.Hex(), clean(e.Content, maxText), told(e.PubKey)
		case kindReport:
			st.ReportsAll++
			hex := e.PubKey.Hex()
			if _, have := st.Reports[hex]; have || len(st.Reports) < maxKeys {
				st.Reports[hex] = max(st.Reports[hex], min(at, now.Unix()))
			}
			it.What, it.From, it.Text, it.Told = "report", hex, clean(e.Content, maxText), told(e.PubKey)
			it.Type = clean(reportType(e, w.Key), 30)
			if w.OnReport != nil {
				pk := e.PubKey
				after = append(after, func() { w.OnReport(pk) })
			}
		}
		if it.What == "private" || it.What == "dm" {
			st.Private++
			if it.Told {
				st.PrivateTold++
			}
			if w.OnPrivate != nil {
				from, _ := nostr.PubKeyFromHex(it.From)
				text := it.Text
				after = append(after, func() { w.OnPrivate(from, text) })
			}
			it.Text = clean(it.Text, maxText)
		}
		fresh = append(fresh, it)
	}

	// mute lists: the newest list of each author decides
	newest := map[nostr.PubKey]found{}
	for _, f := range mu {
		e := f.e
		if e.Kind != kindMutes || int64(e.CreatedAt) > latest || e.PubKey == w.Key {
			continue
		}
		m, known := st.Mutes[e.PubKey.Hex()]
		if (known && int64(e.CreatedAt) <= m.At) || (!known && !names(e, w.Key)) {
			continue // nothing newer than what is known, or a stranger's list without the key
		}
		if old, have := newest[e.PubKey]; have && (old.e.CreatedAt > e.CreatedAt || (old.e.CreatedAt == e.CreatedAt && old.e.ID.Hex() <= e.ID.Hex())) {
			continue
		}
		if !e.CheckID() || !e.VerifySignature() {
			continue
		}
		newest[e.PubKey] = f
	}
	authors := make([]nostr.PubKey, 0, len(newest))
	for pk := range newest {
		authors = append(authors, pk)
	}
	slices.SortFunc(authors, func(a, b nostr.PubKey) int { return strings.Compare(a.Hex(), b.Hex()) })
	for _, pk := range authors {
		f := newest[pk]
		hex, at := pk.Hex(), int64(f.e.CreatedAt)
		m, known := st.Mutes[hex]
		on := names(f.e, w.Key)
		switch {
		case !known && len(st.Mutes) >= maxKeys:
			continue
		case on && (!known || m.Off):
			st.Mutes[hex] = mute{First: min(at, now.Unix()), At: at}
			fresh = append(fresh, Item{What: "mute", From: hex, ID: f.e.ID.Hex(), Seen: f.url, Told: told(pk)})
			if w.OnReport != nil {
				after = append(after, func() { w.OnReport(pk) })
			}
		case on:
			m.At = at
			st.Mutes[hex] = m
		default: // a newer list without the key: taken off again
			st.Mutes[hex] = mute{First: m.First, At: at, Off: true}
		}
	}

	if answered {
		st.Last = now.Unix()
	}
	st.prune()
	for _, it := range fresh {
		if len(st.Pending) < maxPending {
			st.Pending = append(st.Pending, it)
		} else {
			st.More++
		}
	}
	alert := ""
	if w.Alert != nil && (len(st.Pending) > 0 || st.More > 0) && now.Unix()-st.Alerted >= int64(w.alertEvery()/time.Second) {
		// the names are looked up before anything is written: the lookup
		// is bounded, and a pass that then cannot write tells nobody
		alert = alertText(st.Pending, st.More, w.names(st.Pending))
		st.Pending, st.More, st.Alerted = nil, 0, now.Unix()
	}
	if w.Path != "" {
		if err := save(w.Path, &st); err != nil {
			log.Printf("watch: saving %s: %v; nothing of this pass counts", w.Path, err)
			return
		}
	}
	w.mu.Lock()
	w.st = st
	w.mu.Unlock()

	for i, it := range fresh {
		if i == logLines {
			log.Printf("watch: and %d more", len(fresh)-logLines)
			break
		}
		log.Printf("watch: %s", it.line(it.who()))
	}
	for _, f := range after {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("watch: hook: %v", r)
				}
			}()
			f()
		}()
	}
	if alert != "" {
		if w.Foot != nil {
			func() { // a foot that fails is not worth the message
				defer func() {
					if r := recover(); r != nil {
						log.Printf("watch: foot: %v", r)
					}
				}()
				if foot := w.Foot(); foot != "" {
					alert += "\n\n" + foot
				}
			}()
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("watch: alert: %v", r)
				}
			}()
			w.Alert(alert)
		}()
	}
}

// muters are up to n authors whose lists are asked for by name, those that
// name the key first.
func (s *state) muters(n int) []nostr.PubKey {
	var on, off []string
	for hex, m := range s.Mutes {
		if m.Off {
			off = append(off, hex)
		} else {
			on = append(on, hex)
		}
	}
	slices.Sort(on)
	slices.Sort(off)
	var out []nostr.PubKey
	for _, hex := range append(on, off...) {
		if len(out) == n {
			break
		}
		if pk, err := nostr.PubKeyFromHex(hex); err == nil {
			out = append(out, pk)
		}
	}
	return out
}

// reportType is what a report says is wrong with key ("spam", ...): the
// third value of the p tag that names it.
func reportType(e nostr.Event, key nostr.PubKey) string {
	hex := key.Hex()
	for _, t := range e.Tags {
		if len(t) >= 3 && t[0] == "p" && t[1] == hex {
			return t[2]
		}
	}
	return ""
}

func npub(hex string) string {
	pk, err := nostr.PubKeyFromHex(hex)
	if err != nil {
		return "?"
	}
	return nip19.EncodeNpub(pk)
}

// link names an event the way a client can open it.
func (it Item) link() string {
	id, err := nostr.IDFromHex(it.ID)
	pk, err2 := nostr.PubKeyFromHex(it.From)
	if err != nil || err2 != nil {
		return ""
	}
	var relays []string
	if it.Seen != "" {
		relays = []string{it.Seen}
	}
	return "nostr:" + nip19.EncodeNevent(id, relays, pk)
}

// who names who an item is from for the log: the whole npub, so that the
// key can be traced.
func (it Item) who() string {
	if it.Told {
		return npub(it.From) + " (a key the relay wrote to)"
	}
	return npub(it.From)
}

// line is the item for the log and for the admin, who being who it is
// from: who() for the log, by() for the admin.
func (it Item) line(who string) string {
	said := ""
	if it.Text != "" {
		said = fmt.Sprintf(": %q", it.Text)
	}
	switch it.What {
	case "private":
		return fmt.Sprintf("private message from %s%s (gift wrap %s)", who, said, it.ID)
	case "dm":
		return fmt.Sprintf("old-style private message from %s%s %s", who, said, it.link())
	case "note":
		return fmt.Sprintf("public note by %s%s %s", who, said, it.link())
	case "report":
		kind := ""
		if it.Type != "" {
			kind = " for " + it.Type
		}
		return fmt.Sprintf("REPORT%s by %s%s %s", kind, who, said, it.link())
	case "mute":
		return fmt.Sprintf("MUTED by %s: its public mute list names the relay's key %s", who, it.link())
	}
	return ""
}

// rank orders what the admin reads first: reports and mutes, then what
// keys the relay wrote to have to say, then the rest. Private messages of
// strangers come last: nearly all of them are advertising.
func (it Item) rank() int {
	switch {
	case it.What == "report":
		return 0
	case it.What == "mute":
		return 1
	case it.Told && (it.What == "private" || it.What == "dm"):
		return 2
	case it.Told:
		return 3
	case it.What == "note":
		return 4
	}
	return 5
}

// alertText is one message to the admin about everything that waits.
// names are the profile names of the keys it spells out, by hex key; a key
// without one is shown as its short npub.
func alertText(items []Item, more int, names map[string]string) string {
	total := len(items) + more
	var b strings.Builder
	fmt.Fprintf(&b, "%d new for the relay's key:", total)
	for i, it := range spelled(items) {
		fmt.Fprintf(&b, "\n%d. %s", i+1, it.line(it.by(names)))
	}
	if rest := total - min(len(items), alertItems); rest > 0 {
		fmt.Fprintf(&b, "\nand %d more, see the relay's log (\"watch:\").", rest)
	}
	return b.String()
}

// Line is the counts for the log: everything since the state file was
// made.
func (w *Watcher) Line() string {
	w.mu.Lock()
	st := w.st.clone()
	w.mu.Unlock()
	reporters, muters := 0, 0
	rTold, mTold := 0, 0
	told := func(hex string) bool {
		pk, err := nostr.PubKeyFromHex(hex)
		return err == nil && w.Told != nil && w.Told(pk)
	}
	for hex := range st.Reports {
		reporters++
		if told(hex) {
			rTold++
		}
	}
	for hex, m := range st.Mutes {
		if m.Off {
			continue
		}
		muters++
		if told(hex) {
			mTold++
		}
	}
	return fmt.Sprintf("private messages=%d (%d from keys we wrote to) public notes=%d reactions=%d reports=%d by %d keys (%d we wrote to) mute lists=%d (%d)",
		st.Private, st.PrivateTold, st.Notes, st.Reactions, st.ReportsAll, reporters, rTold, muters, mTold)
}

// Against reports whether pk reported the relay's key or names it on its
// public mute list, as far as the watcher saw.
func (w *Watcher) Against(pk nostr.PubKey) bool {
	hex := pk.Hex()
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.st.Reports[hex]; ok {
		return true
	}
	m, ok := w.st.Mutes[hex]
	return ok && !m.Off
}

// Reported is how many keys reported the relay's key or put it on their
// public mute list within the given time, and how many of those are keys
// the relay wrote to. A key that did both counts once.
func (w *Watcher) Reported(within time.Duration) (all, told int) {
	from := w.now().Add(-within).Unix()
	w.mu.Lock()
	keys := map[string]bool{}
	for hex, at := range w.st.Reports {
		if at >= from {
			keys[hex] = true
		}
	}
	for hex, m := range w.st.Mutes {
		if !m.Off && m.First >= from {
			keys[hex] = true
		}
	}
	w.mu.Unlock()
	for hex := range keys {
		all++
		if pk, err := nostr.PubKeyFromHex(hex); err == nil && w.Told != nil && w.Told(pk) {
			told++
		}
	}
	return all, told
}
