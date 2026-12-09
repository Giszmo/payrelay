package web

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
)

// Funnel counts the steps from opening a page to using the relay, since the
// process started: the web server in front keeps no log, and without these
// nobody knows whether a change to the pages moved anything. Only numbers
// are kept; the addresses seen stay in memory, to count each once.
type Funnel struct {
	Home, Pay, PayInvited, Terms, Tiers atomic.Int64
	// What the relay list lookups came to, and what people did then.
	// Unsure: too few lookup relays answered to say anything.
	Looked, Listed, NoList, Unsure, Busy atomic.Int64
	CopiedRelay, Added, AddRefused       atomic.Int64
	// The note that tells a member's follows about its sponsor pool.
	NoteShown, CopiedNote atomic.Int64
	// A remote signer (NIP-46) was connected on the member page.
	SignerConnected atomic.Int64

	mu    sync.Mutex
	addrs map[string]struct{}
}

// saw counts a page view from addr.
func (f *Funnel) saw(n *atomic.Int64, addr string) {
	n.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addrs == nil {
		f.addrs = map[string]struct{}{}
	}
	if len(f.addrs) < 200_000 { // past that the count stands still rather than grow
		f.addrs[addr] = struct{}{}
	}
}

// Addresses is how many different addresses opened a page.
func (f *Funnel) Addresses() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.addrs)
}

// Line is the page side of the funnel for the log.
func (f *Funnel) Line() string {
	return fmt.Sprintf("views home=%d pay=%d (with an npub in the link %d) terms=%d tiers=%d addresses=%d; relay list looked up=%d: named=%d not-named=%d none=%d unsure=%d, busy=%d; address copied=%d, added here=%d (refused %d); sponsor note shown=%d copied=%d; remote signer connected=%d",
		f.Home.Load(), f.Pay.Load(), f.PayInvited.Load(), f.Terms.Load(), f.Tiers.Load(), f.Addresses(),
		f.Looked.Load(), f.Listed.Load(), f.Looked.Load()-f.Listed.Load()-f.NoList.Load()-f.Unsure.Load(), f.NoList.Load(), f.Unsure.Load(), f.Busy.Load(),
		f.CopiedRelay.Load(), f.Added.Load(), f.AddRefused.Load(), f.NoteShown.Load(), f.CopiedNote.Load(), f.SignerConnected.Load())
}

// addr names where a request comes from.
func (s *Server) addr(r *http.Request) string {
	if s.ClientIP != nil {
		return s.ClientIP(r)
	}
	return r.RemoteAddr
}

// did counts what a page reports a visitor did there, which no request
// shows otherwise. Anybody can post it, so these are counts to read next to
// the others, not to rely on.
func (s *Server) did(w http.ResponseWriter, r *http.Request) {
	switch r.PathValue("what") {
	case "copied-relay":
		s.Funnel.CopiedRelay.Add(1)
	case "copied-note":
		s.Funnel.CopiedNote.Add(1)
	case "note-shown":
		s.Funnel.NoteShown.Add(1)
	case "signer-connected":
		s.Funnel.SignerConnected.Add(1)
	default:
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
