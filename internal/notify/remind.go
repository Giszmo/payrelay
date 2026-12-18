package notify

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"slices"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/billing"
)

// Reminder reminds paying members whose relay list does not name the relay
// that the one step is still open: a client only uses a relay that is in
// the list, so until then the payment does little. A member hears of it
// when it pays (the greeting); this comes back to it once in Every for as
// long as the list lacks the relay, and never once its reminders are ended.
// When each key was written to is kept in Path, so a restart does not
// write to anybody again.
type Reminder struct {
	Path string
	// Every is the least time between two reminders to one key, and
	// between a key's last payment and its first one (0: 7 days).
	Every time.Duration
	// Max is how many reminders one key gets in all (0: no end). A
	// payment does not start the count again: anybody can pay into a
	// stranger's key.
	Max int
	// PerPass is how many reminders one pass sends at most (0: 5), Looks
	// how many keys it looks at, written to or not (0: 20): each look asks
	// public relays for the key's relay list.
	PerPass, Looks int
	// Again is how long a key that could not be looked up or written to
	// waits for its next look (0: a day). It is kept in memory only.
	Again time.Duration
	Now   func() time.Time
	// Members are the keys to look at: the members with a balance, each
	// with the time of its last payment (zero: long ago).
	Members func() []billing.Payer
	// Skip, when set, names keys that are never written to.
	Skip func(pk nostr.PubKey) bool
	// Hold, when set and true, stops all writing for now.
	Hold func() bool
	// Send looks the key's relay list up and writes to it if the list
	// lacks the relay. Right before the message leaves it has to call
	// commit, which writes down that the key was written to, and it must
	// not send when commit fails: so a relay that stops in the middle, or
	// a file that cannot be written, never leads to a second message. A
	// Send that comes back with anything but Sent after commit takes that
	// back: it knows that the message did not leave.
	Send func(pk nostr.PubKey, commit func() error) Outcome

	passMu sync.Mutex // one pass at a time
	saveMu sync.Mutex // one writer of Path at a time, in the order of their turns
	mu     sync.Mutex
	recs   map[string]*reminded
	later  map[nostr.PubKey]time.Time // not before: looked at and not written to
	sent   int64
}

// reminded is what is known of one key.
type reminded struct {
	// At is when it was last reminded, N how often it was in all.
	At int64 `json:"at,omitempty"`
	N  int   `json:"n,omitempty"`
	// Stop: the reminders to the key are ended: it answered one in private,
	// or reported or muted the relay's key.
	Stop bool `json:"stop,omitempty"`
}

func (r *Reminder) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Reminder) every() time.Duration {
	if r.Every > 0 {
		return r.Every
	}
	return 7 * 24 * time.Hour
}

func (r *Reminder) again() time.Duration {
	if r.Again > 0 {
		return r.Again
	}
	return 24 * time.Hour
}

func orInt(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// Load reads who was reminded before and makes sure that can be written
// again: a file that cannot be read or written is an error, since without
// it every member would be reminded once more after each restart.
func (r *Reminder) Load() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recs = map[string]*reminded{}
	b, err := os.ReadFile(r.Path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil && len(bytes.TrimSpace(b)) > 0 {
		if err := json.Unmarshal(b, &r.recs); err != nil {
			return fmt.Errorf("%s: %w", r.Path, err)
		}
	}
	for h, rec := range r.recs {
		if rec == nil {
			delete(r.recs, h)
		}
	}
	b, err = json.Marshal(r.recs)
	if err != nil {
		return err
	}
	return billing.WriteAtomic(r.Path, b)
}

// Sent is how many reminders went out since the start.
func (r *Reminder) Sent() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sent
}

// Wrote reports whether pk was ever sent a reminder.
func (r *Reminder) Wrote(pk nostr.PubKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec := r.recs[pk.Hex()]
	return rec != nil && rec.At > 0
}

// Stopped is how many keys get no more reminders because they said so.
func (r *Reminder) Stopped() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, rec := range r.recs {
		if rec.Stop {
			n++
		}
	}
	return n
}

// Stop ends the reminders to pk for good, and reports whether that is new.
// It is kept in Path like the rest.
func (r *Reminder) Stop(pk nostr.PubKey) (bool, error) {
	h := pk.Hex()
	was, had := false, false
	err := r.change(func() {
		rec := r.recs[h]
		had = rec != nil
		if rec == nil {
			rec = &reminded{}
			r.recs[h] = rec
		}
		was = rec.Stop
		rec.Stop = true
	}, func() {
		if !had {
			delete(r.recs, h)
		} else if rec := r.recs[h]; rec != nil {
			rec.Stop = was
		}
	})
	return err == nil && !was, err
}

// change applies f to the records and writes them to Path. When the write
// fails it applies undo and returns the error.
func (r *Reminder) change(f, undo func()) error {
	r.saveMu.Lock()
	defer r.saveMu.Unlock()
	r.mu.Lock()
	if r.recs == nil {
		r.recs = map[string]*reminded{}
	}
	f()
	var b []byte
	var err error
	if r.Path != "" {
		b, err = json.Marshal(r.recs)
	}
	r.mu.Unlock()
	if err == nil && r.Path != "" {
		err = billing.WriteAtomic(r.Path, b)
	}
	if err != nil && undo != nil {
		r.mu.Lock()
		undo()
		r.mu.Unlock()
	}
	return err
}

// due reports whether a key whose last payment was at paid and whose
// record is rec is to be reminded at now: not within Every of its last
// payment, which brought it the greeting, nor within Every of its last
// reminder, nor once it had Max of them.
func (r *Reminder) due(rec *reminded, paid, now time.Time) bool {
	if rec != nil && (rec.Stop || (r.Max > 0 && rec.N >= r.Max)) {
		return false
	}
	last := paid
	if rec != nil && rec.At > 0 && time.Unix(rec.At, 0).After(last) {
		last = time.Unix(rec.At, 0)
	}
	return last.IsZero() || now.Sub(last) >= r.every()
}

// Pass looks at the members that are due, those that waited longest
// first, and writes to those whose list lacks the relay. It returns how
// many reminders it sent.
func (r *Reminder) Pass() (sent int) {
	if r.Members == nil || r.Send == nil || (r.Hold != nil && r.Hold()) {
		return 0
	}
	r.passMu.Lock()
	defer r.passMu.Unlock()
	now := r.now()
	type cand struct {
		pk   nostr.PubKey
		last int64
	}
	var cands []cand
	members := r.Members()
	r.mu.Lock()
	if r.recs == nil {
		r.recs = map[string]*reminded{}
	}
	for _, m := range members {
		rec := r.recs[m.Key.Hex()]
		if !r.due(rec, m.LastPaid, now) || now.Before(r.later[m.Key]) {
			continue
		}
		last := int64(0)
		if !m.LastPaid.IsZero() {
			last = m.LastPaid.Unix()
		}
		if rec != nil {
			last = max(last, rec.At)
		}
		cands = append(cands, cand{m.Key, last})
	}
	r.mu.Unlock()
	slices.SortStableFunc(cands, func(a, b cand) int { return cmp.Compare(a.last, b.last) })
	looks := 0
	for _, c := range cands {
		if sent >= orInt(r.PerPass, 5) || looks >= orInt(r.Looks, 20) {
			break
		}
		if r.Skip != nil && r.Skip(c.pk) {
			continue
		}
		if r.Hold != nil && r.Hold() {
			break
		}
		looks++
		if r.one(c.pk) {
			sent++
		}
	}
	return sent
}

// one looks at pk and reports whether it was written to.
func (r *Reminder) one(pk nostr.PubKey) (sent bool) {
	h := pk.Hex()
	var before *reminded
	committed := false
	commit := func() error {
		at := r.now().Unix()
		stopped := false
		err := r.change(func() {
			rec := r.recs[h]
			if rec != nil {
				c := *rec
				before = &c
				if rec.Stop { // it said stop while its reminder was being made
					stopped = true
					return
				}
			} else {
				rec = &reminded{}
				r.recs[h] = rec
			}
			rec.At, rec.N = at, rec.N+1
		}, func() { r.restore(h, before) })
		if err == nil && stopped {
			return errStopped
		}
		committed = err == nil
		return err
	}
	out := NotSent
	func() {
		defer func() {
			if p := recover(); p != nil { // a message is never worth the relay
				log.Printf("remind %s: %v", h, p)
				out = NotSent
			}
		}()
		out = r.Send(pk, commit)
	}()
	if out == Sent && committed {
		r.mu.Lock()
		r.sent++
		r.mu.Unlock()
		return true
	}
	if out == Sent {
		// against the rule: what left without being written down cannot
		// be told from what never left, so the key waits like one that
		// could not be reached
		log.Printf("remind %s: sent without writing it down first", h)
	}
	wait := r.again()
	if out == NoNeed {
		wait = r.every() // its list names the relay: no need to look again soon
	}
	r.mu.Lock()
	if r.later == nil {
		r.later = map[nostr.PubKey]time.Time{}
	}
	r.later[pk] = r.now().Add(wait)
	r.mu.Unlock()
	if committed {
		// written down and then not sent: take that back. If the file
		// cannot be written now, the key waits a time it need not have.
		if err := r.change(func() { r.restore(h, before) }, nil); err != nil {
			log.Printf("remind %s: not sent, and that could not be written down: %v", h, err)
		}
	}
	return false
}

// restore puts the record of the key with hex h back to what it was before
// a commit (nil: it had none). A stop that came in the meantime stays. The
// caller holds the lock.
func (r *Reminder) restore(h string, before *reminded) {
	stop := false
	if cur := r.recs[h]; cur != nil {
		stop = cur.Stop
	}
	switch {
	case before != nil:
		rec := *before
		rec.Stop = rec.Stop || stop
		r.recs[h] = &rec
	case stop:
		r.recs[h] = &reminded{Stop: true}
	default:
		delete(r.recs, h)
	}
}

// Run makes a pass every so often until ctx ends, the first one after
// first.
func (r *Reminder) Run(ctx context.Context, first, every time.Duration) {
	t := time.NewTimer(first)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		func() {
			defer func() {
				if p := recover(); p != nil {
					log.Printf("remind: %v", p)
				}
			}()
			if n := r.Pass(); n > 0 {
				log.Printf("remind: %d members reminded to add the relay to their relay list", n)
			}
		}()
		t.Reset(every)
	}
}
