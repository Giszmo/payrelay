package trust

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"os"
	"slices"
	"sync"
	"time"

	"fiatjaf.com/nostr"
)

// Listener keeps one connection open to each public relay, with the payers'
// follow lists (kind 3) subscribed: a changed list arrives when its owner
// publishes it, and nothing is downloaded that the job already has.
//
// What a relay is asked for:
//   - a payer it has not answered for, or of whom the job has no list:
//     every list it has (no "since");
//   - the others: lists made since the last time it answered for them,
//     less Margin. That is asked again every Again and after a lost
//     connection, in case a subscription went quiet without a word;
//   - everybody without "since" once every All: a list made before the
//     last asking and brought to the relay after it (a client that sends
//     old lists to a new relay) is found by nothing else.
//
// A relay that refuses a subscription, or does not answer one, is asked
// again after Redo, then after twice as long, up to Again.
//
// What each relay answered for is kept in StatePath, so a restarted job
// does not download every list again. It is written by Keep, which the job
// calls once the lists themselves are saved: a list is never noted as
// heard before it is on disk.
type Listener struct {
	Relays    []string
	Again     time.Duration // 0: one hour
	All       time.Duration // 0: one day
	Margin    time.Duration // 0: one hour
	Redo      time.Duration // 0: two minutes
	Answer    time.Duration // how long a relay has to answer a subscription; 0: two minutes
	StatePath string        // "" keeps nothing between starts

	retry time.Duration // before the first new try after a lost connection; 0: five seconds

	mu      sync.Mutex
	want    []nostr.PubKey            // sorted
	noList  map[nostr.PubKey]struct{} // wanted keys the job has no list of
	waited  bool                      // Want has been called
	ready   chan struct{}             // closed by the first Want
	lists   map[nostr.PubKey]nostr.Event
	relays  map[string]*heard
	pending []byte // the state as of the last Lists, for Keep
	bytes   int64  // of the lists received, for the log
	events  int64
}

// heard is what one relay has answered for.
type heard struct {
	// Since is when the last asking for every wanted key was sent that the
	// relay answered in full (an EOSE for each subscription). Have holds
	// the keys of that asking and the ones answered for since: lists of
	// theirs made after Since came over an open subscription, or will be
	// asked for.
	Since int64 `json:"since"`
	// All is when it last answered for every wanted key without "since".
	All  int64    `json:"all"`
	Have []string `json:"have"` // hex, sorted

	have      map[nostr.PubKey]struct{}
	connected bool
	tried     bool                  // connected or failed to at least once since the start
	live      map[nostr.PubKey]int8 // the asking that is open: asked, answered or lost
	kick      chan struct{}         // new keys are wanted
}

const (
	asked int8 = iota + 1
	answered
	lost
)

// extraAskings is how many times new payers are asked about on top of an
// asking before everything is asked again in as few subscriptions as it
// takes: relays cap the subscriptions of one connection.
const extraAskings = 8

func (l *Listener) again() time.Duration  { return orDefault(l.Again, time.Hour) }
func (l *Listener) all() time.Duration    { return orDefault(l.All, 24*time.Hour) }
func (l *Listener) margin() time.Duration { return orDefault(l.Margin, time.Hour) }
func (l *Listener) redo() time.Duration   { return orDefault(l.Redo, 2*time.Minute) }
func (l *Listener) answer() time.Duration { return orDefault(l.Answer, 2*time.Minute) }

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// Start reads the kept state and begins listening. It returns at once; the
// connections last until ctx ends. Nothing is asked before the first Want.
func (l *Listener) Start(ctx context.Context) {
	l.mu.Lock()
	l.lists = map[nostr.PubKey]nostr.Event{}
	l.relays = map[string]*heard{}
	l.ready = make(chan struct{})
	kept := map[string]*heard{}
	if l.StatePath != "" {
		if b, err := os.ReadFile(l.StatePath); err == nil {
			if err := json.Unmarshal(b, &kept); err != nil {
				log.Printf("trust: %s: %v (every list is asked for again)", l.StatePath, err)
				kept = map[string]*heard{}
			}
		}
	}
	for _, url := range l.Relays {
		h := kept[url]
		if h == nil {
			h = &heard{}
		}
		h.have = make(map[nostr.PubKey]struct{}, len(h.Have))
		for _, hex := range h.Have {
			if pk, err := nostr.PubKeyFromHex(hex); err == nil {
				h.have[pk] = struct{}{}
			}
		}
		h.kick = make(chan struct{}, 1)
		l.relays[url] = h
	}
	l.mu.Unlock()
	for _, url := range l.Relays {
		go l.loop(ctx, url)
	}
}

// Want tells the listener whose lists to follow; has says of which of them
// the job holds a list (nil: of all). When the keys are not the ones of the
// call before, it waits, wait at most, until every relay has answered for
// them, has refused, or cannot be reached: a new payer's list is there in
// the run that first sees the payment. A relay that answers later is still
// heard: its lists are there on the next call.
func (l *Listener) Want(ctx context.Context, authors []nostr.PubKey, has func(nostr.PubKey) bool, wait time.Duration) {
	sorted := slices.Clone(authors)
	slices.SortFunc(sorted, comparePK)
	noList := map[nostr.PubKey]struct{}{}
	if has != nil {
		for _, a := range sorted {
			if !has(a) {
				noList[a] = struct{}{}
			}
		}
	}
	l.mu.Lock()
	same := l.waited && slices.Equal(l.want, sorted)
	l.want, l.noList = sorted, noList
	if !l.waited {
		l.waited = true
		close(l.ready)
	}
	for _, h := range l.relays {
		tell(h.kick)
	}
	l.mu.Unlock()
	if same {
		return
	}
	deadline := time.Now().Add(wait)
	for !l.settled(sorted) && time.Now().Before(deadline) && ctx.Err() == nil {
		time.Sleep(50 * time.Millisecond)
	}
}

// settled: no relay is still about to answer for one of these keys.
func (l *Listener) settled(authors []nostr.PubKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, h := range l.relays {
		if !h.tried {
			return false
		}
		if !h.connected {
			continue
		}
		for _, a := range authors {
			if s := h.live[a]; s != answered && s != lost { // asked, or not even that yet
				return false
			}
		}
	}
	return true
}

// Lists returns the newest list heard for each of authors, and notes what
// the relays have answered for at this moment: Keep writes that down.
func (l *Listener) Lists(authors []nostr.PubKey) []nostr.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]nostr.Event, 0, len(authors))
	for _, a := range authors {
		if e, ok := l.lists[a]; ok {
			out = append(out, e)
		}
	}
	for _, h := range l.relays {
		h.Have = make([]string, 0, len(h.have))
		for pk := range h.have {
			h.Have = append(h.Have, pk.Hex())
		}
		slices.Sort(h.Have)
	}
	if b, err := json.Marshal(l.relays); err == nil {
		l.pending = b
	}
	return out
}

// Keep writes what the relays had answered for at the last Lists. The job
// calls it when the lists of that moment are saved: what a relay is noted
// to have answered for is then never ahead of the lists on disk.
func (l *Listener) Keep() error {
	l.mu.Lock()
	b := l.pending
	l.mu.Unlock()
	if l.StatePath == "" || b == nil {
		return nil
	}
	return WriteAtomic(l.StatePath, b)
}

// Heard counts the lists received since the start, and their bytes.
func (l *Listener) Heard() (events, bytes int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.events, l.bytes
}

func (l *Listener) loop(ctx context.Context, url string) {
	select { // nothing to ask before the job says whose lists it wants
	case <-ctx.Done():
		return
	case <-l.ready:
	}
	first := orDefault(l.retry, 5*time.Second)
	pause := first
	for ctx.Err() == nil {
		t0 := time.Now()
		err := l.session(ctx, url)
		if ctx.Err() != nil {
			return
		}
		if time.Since(t0) > time.Minute {
			pause = first
		}
		log.Printf("trust: %s: %v (again in %v)", url, err, pause)
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		pause = min(pause*2, 5*time.Minute)
	}
}

// session is one connection: it asks, listens, asks again every Again (or
// sooner when something was refused), and returns when the connection is
// lost.
func (l *Listener) session(ctx context.Context, url string) error {
	h := l.relays[url]
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	r, err := nostr.RelayConnect(cctx, url, nostr.RelayOptions{NoticeHandler: func(_ *nostr.Relay, notice string) {
		log.Printf("trust: %s says: %s", url, notice)
	}})
	cancel()
	l.mu.Lock()
	h.tried = true
	l.mu.Unlock()
	if err != nil {
		return err
	}
	defer r.Close()
	l.mu.Lock()
	h.connected = true
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		h.connected, h.live = false, nil
		l.mu.Unlock()
	}()
	gone := r.Context().Done()
	redo := l.redo()
	for {
		// one asking: every subscription of the one before ends first
		actx, stop := context.WithCancel(ctx)
		round := &asking{at: time.Now(), whole: true, live: map[nostr.PubKey]int8{}, trouble: make(chan struct{}, 1)}
		l.mu.Lock()
		h.live = round.live
		l.mu.Unlock()
		l.ask(actx, r, h, round)
		next := time.NewTimer(l.again())
		sooner, extra := false, 0
	listen:
		for {
			select {
			case <-ctx.Done():
				stop()
				next.Stop()
				return ctx.Err()
			case <-gone:
				stop()
				next.Stop()
				return context.Cause(r.Context())
			case <-h.kick:
				if !l.unasked(round) {
					continue
				}
				// keys wanted since the asking: those alone, on top. After
				// several such, everything is asked again in one go, the
				// new keys with it.
				if extra++; extra >= extraAskings {
					break listen
				}
				l.ask(actx, r, h, &asking{at: time.Now(), live: round.live, trouble: round.trouble})
			case <-round.trouble:
				// refused or not answered: asked again sooner than in Again
				if !sooner {
					sooner = true
					next.Stop()
					next = time.NewTimer(redo)
					redo = min(redo*2, l.again())
				}
			case <-next.C:
				break listen
			}
		}
		stop()
		next.Stop()
		if !sooner {
			redo = l.redo()
		}
	}
}

// unasked: a wanted key has not been asked about on this connection's asking.
func (l *Listener) unasked(round *asking) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, a := range l.want {
		if round.live[a] == 0 {
			return true
		}
	}
	return false
}

// asking is one round of subscriptions sent at the same moment.
type asking struct {
	at      time.Time
	whole   bool                  // it asks for every wanted key: when all of it is answered, the relay's Since moves to at
	all     bool                  // and without "since" for any of them
	open    int                   // subscriptions not answered yet
	live    map[nostr.PubKey]int8 // the heard.live it was sent under
	trouble chan struct{}         // tells the session of a refusal
}

// ask subscribes, on r, to the lists of the wanted keys this connection has
// not asked for yet.
func (l *Listener) ask(ctx context.Context, r *nostr.Relay, h *heard, round *asking) {
	l.mu.Lock()
	var fresh, known []nostr.PubKey
	// a relay that never answered a whole asking has no time to ask from
	everybody := h.Since == 0 || round.whole && round.at.Sub(time.Unix(h.All, 0)) >= l.all()
	for _, a := range l.want {
		if round.live[a] != 0 {
			continue
		}
		round.live[a] = asked
		_, have := h.have[a]
		if _, none := l.noList[a]; none {
			if _, heard := l.lists[a]; !heard {
				have = false // answered for, but the list is not with the job (any more)
			}
		}
		if have && !everybody {
			known = append(known, a)
		} else {
			fresh = append(fresh, a)
		}
	}
	round.all = everybody && round.whole
	since := nostr.Timestamp(time.Unix(h.Since, 0).Add(-l.margin()).Unix())
	type part struct {
		authors []nostr.PubKey
		since   nostr.Timestamp // 0: none
	}
	var parts []part
	for batch := range slices.Chunk(fresh, authorsPerFilter) {
		parts = append(parts, part{authors: batch})
	}
	for batch := range slices.Chunk(known, authorsPerFilter) {
		parts = append(parts, part{authors: batch, since: since})
	}
	round.open = len(parts)
	if round.whole && len(parts) == 0 {
		l.done(h, round) // nobody is wanted
	}
	l.mu.Unlock()
	for _, p := range parts {
		f := nostr.Filter{Kinds: []nostr.Kind{3}, Authors: p.authors, Since: p.since}
		sub, err := r.Subscribe(ctx, f, nostr.SubscriptionOptions{Label: "lists", MaxWaitForEOSE: time.Duration(math.MaxInt64)})
		if err != nil {
			log.Printf("trust: %s: %v", r.URL, err)
			l.mu.Lock()
			l.refused(round, p.authors)
			l.mu.Unlock()
			continue
		}
		go l.follow(sub, h, round, p.authors)
	}
}

// follow takes what one subscription sends until it ends.
func (l *Listener) follow(sub *nostr.Subscription, h *heard, round *asking, authors []nostr.PubKey) {
	mine := make(map[nostr.PubKey]struct{}, len(authors))
	for _, a := range authors {
		mine[a] = struct{}{}
	}
	eose := sub.EndOfStoredEvents
	late := time.NewTimer(l.answer())
	defer late.Stop()
	for {
		select {
		case e, ok := <-sub.Events:
			if !ok {
				return
			}
			if _, ok := mine[e.PubKey]; !ok || e.Kind != 3 { // a relay may send what was not asked for
				continue
			}
			b, _ := json.Marshal(e)
			l.mu.Lock()
			l.events++
			l.bytes += int64(len(b))
			if old, ok := l.lists[e.PubKey]; !ok || e.CreatedAt > old.CreatedAt {
				l.lists[e.PubKey] = e
			}
			l.mu.Unlock()
		case <-eose:
			eose = nil
			late.Stop()
			l.mu.Lock()
			for _, a := range authors {
				h.have[a] = struct{}{}
				round.live[a] = answered
			}
			round.open--
			if round.whole && round.open == 0 {
				l.done(h, round) // a refused subscription never gets here: its part stays open
			}
			l.mu.Unlock()
		case <-late.C:
			// no answer: the subscription stays, in case the relay is only slow,
			// and its keys are asked about again
			log.Printf("trust: %s has not answered for %d follow lists in %v", sub.Relay.URL, len(authors), l.answer())
			l.mu.Lock()
			l.refused(round, authors)
			l.mu.Unlock()
		case reason := <-sub.ClosedReason:
			log.Printf("trust: %s closed the subscription for %d follow lists: %s", sub.Relay.URL, len(authors), reason)
			l.mu.Lock()
			if eose != nil {
				l.refused(round, authors)
			} else {
				tell(round.trouble) // answered, then closed: nothing more comes over it
			}
			l.mu.Unlock()
			return
		case <-sub.Context.Done():
			return
		}
	}
}

// refused notes that the relay did not answer for authors. With l.mu held.
func (l *Listener) refused(round *asking, authors []nostr.PubKey) {
	for _, a := range authors {
		if round.live[a] == asked {
			round.live[a] = lost
		}
	}
	tell(round.trouble)
}

func tell(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// done notes a whole asking that the relay answered in full: from its
// moment on the relay has every wanted key subscribed. Keys it did not ask
// for (payers of earlier days) are forgotten: should they come back, the
// relay is asked for everything of theirs. With l.mu held.
func (l *Listener) done(h *heard, round *asking) {
	h.Since = round.at.Unix()
	if round.all {
		h.All = round.at.Unix()
	}
	for a := range h.have {
		if round.live[a] != answered {
			delete(h.have, a)
		}
	}
}
