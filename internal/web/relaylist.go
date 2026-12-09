package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/relaylist"
)

// Lists answers what the member page asks about a key's relay list (kind
// 10002): whether it names this relay, and, for a member without a client
// at hand, publishing the list with this relay added. Each lookup asks a
// handful of public relays on anybody's request, so answers are kept for a
// moment and fresh lookups are limited per minute, for everybody and for
// one address.
type Lists struct {
	Finder    *relaylist.Finder
	PerMinute int           // fresh lookups a minute (0: 120)
	PerIP     int           // of them, for one address (0: 6)
	Keep      time.Duration // how long an answer is kept (0: 30 s)

	mu     sync.Mutex
	cache  map[nostr.PubKey]listFound
	window time.Time
	issued int
	perIP  map[string]int
}

type listFound struct {
	found relaylist.Found
	at    time.Time
}

var errListsBusy = errors.New("too many relay list lookups right now; try again in a minute")

func (l *Lists) or(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// find looks pk's list up, or returns an answer kept from a moment ago
// unless fresh is asked for.
func (l *Lists) find(ctx context.Context, pk nostr.PubKey, addr string, fresh bool) (relaylist.Found, error) {
	keep := l.Keep
	if keep <= 0 {
		keep = 30 * time.Second
	}
	now := time.Now()
	l.mu.Lock()
	if c, ok := l.cache[pk]; ok && !fresh && now.Sub(c.at) < keep {
		l.mu.Unlock()
		return c.found, nil
	}
	if now.Sub(l.window) >= time.Minute {
		l.window, l.issued, l.perIP = now, 0, map[string]int{}
	}
	if l.issued >= l.or(l.PerMinute, 120) || l.perIP[addr] >= l.or(l.PerIP, 6) {
		l.mu.Unlock()
		return relaylist.Found{}, errListsBusy
	}
	l.issued++
	l.perIP[addr]++
	l.mu.Unlock()

	found := l.Finder.Find(ctx, pk)
	if ctx.Err() != nil { // called off: the visitor left, and what was found by then is no answer to keep
		return found, nil
	}
	l.mu.Lock()
	if l.cache == nil || len(l.cache) >= 500 { // a full table starts over rather than grow: a list may be 64 kB
		l.cache = map[nostr.PubKey]listFound{}
	}
	l.cache[pk] = listFound{found, time.Now()}
	l.mu.Unlock()
	return found, nil
}

// forget drops what is kept for pk: its list just changed.
func (l *Lists) forget(pk nostr.PubKey) {
	l.mu.Lock()
	delete(l.cache, pk)
	l.mu.Unlock()
}

// listInfo is what the page hears about a key's relay list.
type listInfo struct {
	Relay string `json:"relay"` // this relay, as it goes into a list
	Found bool   `json:"found"` // a relay list was found
	// Listed: it names this relay. Looked: enough lookup relays answered to
	// say what the list says, or that there is none. Sure: the list is the
	// key's newest as far as anybody can tell (relaylist.Found).
	Listed    bool            `json:"listed"`
	Looked    bool            `json:"looked"`
	Sure      bool            `json:"sure"`
	Relays    []string        `json:"relays,omitempty"`     // what the list names
	CreatedAt nostr.Timestamp `json:"created_at,omitempty"` // when the list was made
	// Event is the list itself, given only when this relay may be added to
	// it here: found, sure, and not named yet.
	Event *nostr.Event `json:"event,omitempty"`
}

func (s *Server) listInfo(f relaylist.Found) listInfo {
	out := listInfo{Relay: s.Lists.Finder.Relay, Found: f.List != nil, Listed: f.Listed, Looked: f.Looked, Sure: f.Sure}
	if f.List != nil {
		out.Relays, out.CreatedAt = relaylist.Relays(*f.List), f.List.CreatedAt
		if f.Sure && !f.Listed {
			out.Event = f.List
		}
	}
	return out
}

// relayList answers GET /api/relay-list/<npub or hex>.
func (s *Server) relayList(w http.ResponseWriter, r *http.Request) {
	pk, err := parseKey(r.PathValue("key"))
	if err != nil {
		fail(w, http.StatusBadRequest, errors.New("expected an npub or hex key"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	f, err := s.Lists.find(ctx, pk, s.addr(r), false)
	if err != nil {
		s.Funnel.Busy.Add(1)
		fail(w, http.StatusTooManyRequests, err)
		return
	}
	s.Funnel.Looked.Add(1)
	switch {
	case f.Listed:
		s.Funnel.Listed.Add(1)
	case !f.Looked:
		s.Funnel.Unsure.Add(1)
	case f.List == nil:
		s.Funnel.NoList.Add(1)
	}
	writeJSON(w, s.listInfo(f))
}

// addRelay answers POST /api/relay-list {event}: a relay list its owner
// signed on the page, to be published. It is published only if it is the
// newest list that can be found right now with this relay added and nothing
// else changed: a list read a while ago, or one made by something other
// than the page, could take relays away that its owner never meant to drop.
func (s *Server) addRelay(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Event nostr.Event `json:"event"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, errors.New("expected {event}"))
		return
	}
	// before any lookup: nobody gets relays asked in a key's name without its signature
	if req.Event.Kind != nostr.KindRelayListMetadata || !req.Event.CheckID() || !req.Event.VerifySignature() {
		s.Funnel.AddRefused.Add(1)
		fail(w, http.StatusBadRequest, errors.New("expected a signed relay list (kind 10002)"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	f, err := s.Lists.find(ctx, req.Event.PubKey, s.addr(r), true)
	if err != nil {
		s.Funnel.Busy.Add(1)
		fail(w, http.StatusTooManyRequests, err)
		return
	}
	refuse := func(why string) {
		s.Funnel.AddRefused.Add(1)
		fail(w, http.StatusConflict, errors.New(why+" Nothing was published. Add the relay in your client instead."))
	}
	switch {
	case f.Listed:
		writeJSON(w, map[string]any{"listed": true})
		return
	case !f.Looked:
		refuse("Too few relays answered just now to tell what your relay list says.")
		return
	case f.List == nil:
		refuse("No relay list of yours was found, and this page does not make a new one: it could replace a list we cannot see.")
		return
	case !f.Sure:
		refuse("Not every relay your list writes to answered just now, so nobody can tell whether the list we found is your newest.")
		return
	}
	if err := relaylist.Check(*f.List, req.Event, s.Lists.Finder.Relay, nostr.Now()); err != nil {
		refuse("This is not your newest relay list with one relay added (" + err.Error() + "); it may have changed since the page read it.")
		return
	}
	took, failed := s.Lists.Finder.Publish(ctx, *f.List, req.Event)
	s.Lists.forget(req.Event.PubKey)
	if len(took) == 0 {
		s.Funnel.AddRefused.Add(1)
		fail(w, http.StatusBadGateway, errors.New("No relay confirmed the list in time. Check your relay list again in a minute; if this relay is still missing, add it in your client."))
		return
	}
	s.Funnel.Added.Add(1)
	writeJSON(w, map[string]any{"listed": true, "took": took, "failed": failed})
}
