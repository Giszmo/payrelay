package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"fiatjaf.com/nostr"
)

// StoredBook shows a member the events it pays for, and lets it remove its
// own or stop paying for any of them.
type StoredBook interface {
	List(pk nostr.PubKey) (StoredList, error)
	// RemoveOwn removes those of ids that pk pays for and signed itself,
	// and returns how many went and what they weighed.
	RemoveOwn(pk nostr.PubKey, ids []nostr.ID) (n int, bytes int64, err error)
	// LetGo makes pk stop paying for those of ids it pays for: they stay
	// as long as somebody asks for them.
	LetGo(pk nostr.PubKey, ids []nostr.ID) (n int, bytes int64, err error)
}

// StoredList is what a key pays for. More: there were more than listed.
// Keep is how long an event nobody pays for stays when nobody asks for it
// (0: it is never removed for that).
type StoredList struct {
	Events []StoredEvent
	More   bool
	Keep   time.Duration
}

// StoredEvent is one event a key pays for, or let go of.
type StoredEvent struct {
	ID        nostr.ID
	Author    nostr.PubKey
	Kind      nostr.Kind
	CreatedAt nostr.Timestamp
	Size      int
	// Stored is when the relay stored it, or when it was let go of; the
	// zero time if not known. Asked: the last day somebody asked for it.
	Stored, Asked time.Time
	// Free: its readers carry it. Dropped: the key let it go.
	Free, Dropped bool
}

// ErrNoLetGo: the relay keeps what nobody pays for, so it lets nothing go.
var ErrNoLetGo = errors.New("this relay keeps events nobody pays for, so you cannot stop paying for single events")

// storedMostIDs bounds the events one request removes or lets go of.
const storedMostIDs = 5000

// stored lists what the signer pays for. To keep the answer small, each
// event is an array: id, the author's place in authors, kind, created_at,
// size in bytes, when stored or let go of, the last day it was asked for
// (both unix seconds, 0: not known), and flags (1: its readers carry it,
// 2: let go of).
func (s *Server) stored(w http.ResponseWriter, r *http.Request) {
	pk, err := s.auth(r, nil)
	if err != nil {
		fail(w, http.StatusUnauthorized, err)
		return
	}
	l, err := s.Stored.List(pk)
	if err != nil {
		log.Printf("stored events of %s: %v", pk.Hex(), err)
		fail(w, http.StatusInternalServerError, errors.New("your events could not be listed just now. Try again later"))
		return
	}
	unix := func(t time.Time) int64 {
		if t.IsZero() {
			return 0
		}
		return t.Unix()
	}
	authors := []string{}
	place := map[nostr.PubKey]int{}
	events := make([][]any, 0, len(l.Events))
	for _, e := range l.Events {
		i, ok := place[e.Author]
		if !ok {
			i = len(authors)
			place[e.Author] = i
			authors = append(authors, e.Author.Hex())
		}
		flags := 0
		if e.Free {
			flags |= 1
		}
		if e.Dropped {
			flags |= 2
		}
		events = append(events, []any{e.ID.Hex(), i, int(e.Kind), int64(e.CreatedAt), e.Size, unix(e.Stored), unix(e.Asked), flags})
	}
	writeJSON(w, map[string]any{"pubkey": pk.Hex(), "authors": authors, "events": events, "more": l.More,
		"keep_days": int(l.Keep / (24 * time.Hour)), "most_per_request": storedMostIDs})
}

// changeStored removes the signer's own events of the ids in the body, or,
// with let-go, stops it paying for any of them.
func (s *Server) changeStored(w http.ResponseWriter, r *http.Request) {
	const most = storedMostIDs*67 + 64 // the ids as hex in a JSON array
	body, err := io.ReadAll(io.LimitReader(r.Body, most+1))
	if err != nil || len(body) > most {
		fail(w, http.StatusBadRequest, fmt.Errorf("at most %d events at once", storedMostIDs))
		return
	}
	pk, err := s.auth(r, body)
	if err != nil {
		fail(w, http.StatusUnauthorized, err)
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.IDs) == 0 {
		fail(w, http.StatusBadRequest, errors.New("expected {ids: [hex event ids]}"))
		return
	}
	if len(req.IDs) > storedMostIDs {
		fail(w, http.StatusBadRequest, fmt.Errorf("at most %d events at once", storedMostIDs))
		return
	}
	ids := make([]nostr.ID, len(req.IDs))
	for i, h := range req.IDs {
		if ids[i], err = nostr.IDFromHex(h); err != nil {
			fail(w, http.StatusBadRequest, fmt.Errorf("%q is not an event id", h))
			return
		}
	}
	do, what := s.Stored.RemoveOwn, "removed"
	switch r.PathValue("what") {
	case "remove":
	case "let-go":
		do, what = s.Stored.LetGo, "let go of"
	default:
		fail(w, http.StatusNotFound, errors.New("expected remove or let-go"))
		return
	}
	n, bytes, err := do(pk, ids)
	if errors.Is(err, ErrNoLetGo) {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err != nil {
		log.Printf("stored events of %s, %s: %v", pk.Hex(), what, err)
		fail(w, http.StatusInternalServerError, errors.New("nothing was changed: the relay could not save it. Try again later"))
		return
	}
	log.Printf("member page: %s %s %d of %d events (%d bytes)", pk.Hex(), what, n, len(ids), bytes)
	writeJSON(w, map[string]any{"done": n, "bytes": bytes})
}
