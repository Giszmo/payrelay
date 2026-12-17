package notify

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/billing"
)

// Teller tells keys that members sponsor that they are: nothing else does,
// and a client shows a relay's own notice only when its sign-in was refused.
// It writes to a key when the key signs in, so only to keys whose client
// came to this relay by itself. A key hears of news: a sponsor it was not
// told of, or one that topped up its pool since. A key with no news is
// reminded, a few times and ever more rarely. Whatever the reason, it gets
// no more than one message in Every, and none once it asked for that. What
// was told is kept in Path, so a restart does not tell anybody again.
type Teller struct {
	Path string
	// Every is the least time between two messages to one key (0: 30 days).
	Every time.Duration
	// Remind is how long after a message a key with no news is reminded
	// (0: never). Each further reminder waits twice as long as the one
	// before, and after Reminders of them in a row the key hears nothing
	// until there is news.
	Remind    time.Duration
	Reminders int
	// PerHour is how many keys an hour are looked at, told or not (0: 60):
	// each look asks public relays for the key's relay list.
	PerHour int
	Now     func() time.Time
	// Sponsors are the members whose pools are open to pk right now.
	Sponsors func(pk nostr.PubKey) []nostr.PubKey
	// PutIn is all a sponsor ever put into its pool: when that grew since a
	// key was told of the sponsor, the sponsor topped up, which is news.
	// Without it top-ups go unnoticed.
	PutIn func(sponsor nostr.PubKey) int64
	// Skip, when set, names keys that are never written to and need no
	// look: it is asked on every sign-in, so it has to be quick.
	Skip func(pk nostr.PubKey) bool
	// Hold, when set and true, stops all writing for now. It is asked on
	// every sign-in, without any lock held.
	Hold func() bool
	// Send writes the note and says what came of it. Right before the
	// message leaves it has to call commit, which writes down that the key
	// was told, and it must not send when commit fails: so a relay that
	// stops in the middle, or a file that cannot be written, never leads
	// to a second message. A Send that comes back with anything but Sent
	// after commit takes that back: it knows that the message reached
	// nobody.
	Send func(n Note, commit func() error) Outcome

	sent, reminded int64 // messages since the start, and how many of them were reminders

	saveMu sync.Mutex // one writer of Path at a time, in the order of their turns
	mu     sync.Mutex
	told   map[string]*told
	busy   map[nostr.PubKey]bool
	later  map[nostr.PubKey]time.Time // not before: looked at and not told
	window time.Time
	looked int
}

// Note is one message to a sponsored key: either news (New, Again) or a
// reminder.
type Note struct {
	Key nostr.PubKey
	// New are the sponsors the key was never told of, Again those that
	// topped up since it was. Both are complete, however many there are.
	New, Again []nostr.PubKey
	// Reminder: there is no news, and All are the key's sponsors now.
	Reminder bool
	All      []nostr.PubKey
}

// Outcome is what Send came to.
type Outcome int

const (
	// NotSent: the key could not be looked up just now, or the message
	// reached no relay for sure. It is tried again a day later at the
	// earliest.
	NotSent Outcome = iota
	// Sent: the message went out, or may have: a relay that was sent it
	// and did not answer counts. The key is told of these sponsors.
	Sent
	// NoNeed: the key needs no message as things are (its relay list names
	// the relay). It is not looked at again for as long as Every.
	NoNeed
)

// told is what one key was told.
type told struct {
	// At is when it was last written to.
	At int64 `json:"at"`
	// Of are the sponsors it was told of, as the first version of this
	// file listed them. It is kept in step with In, so that the version
	// before this one, started on this file, still knows whom it told.
	Of []string `json:"of,omitempty"`
	// In is, for each sponsor it was told of, what that sponsor had put
	// into its pool then; unknownPool when nobody could tell.
	In map[string]int64 `json:"in,omitempty"`
	// Old: the key's last note was the first text, which promised to
	// write once about each sponsor. Until a new sponsor brings a note in
	// today's words, it hears of no top-up and gets no reminder.
	Old bool `json:"old,omitempty"`
	// Again counts the reminders since the last news.
	Again int `json:"again,omitempty"`
	// Quiet is a time before which the key gets no message: what an
	// earlier text promised it.
	Quiet int64 `json:"quiet,omitempty"`
	// Stop: the notes to the key are ended: it answered one in private, or
	// reported or muted the relay's key.
	Stop bool `json:"stop,omitempty"`
}

// unknownPool stands in a record for a sponsor whose pool was not known
// when the record was taken over. The first look that finds a pool puts
// that in its place, without news.
const unknownPool = -1

// list brings Of in step with In.
func (r *told) list() {
	r.Of = slices.Sorted(maps.Keys(r.In))
}

func (r *told) clone() *told {
	if r == nil {
		return nil
	}
	c := *r
	c.Of, c.In = slices.Clone(r.Of), maps.Clone(r.In)
	return &c
}

func (t *Teller) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Teller) every() time.Duration {
	if t.Every > 0 {
		return t.Every
	}
	return billing.Period
}

// Load reads what was told before and makes sure it can be written again:
// a file that cannot be read or written is an error, since without it every
// key would be told once more after each restart.
//
// A record from before pool sizes were kept names its sponsors only. Each
// of them counts as told with the pool the sponsor has now, or with
// unknownPool when it has none on the ledger as loaded. The key keeps what
// the text of that time promised it: no message for 30 days, and one about
// each sponsor only (Old).
func (t *Teller) Load() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.told = map[string]*told{}
	b, err := os.ReadFile(t.Path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		if err := json.Unmarshal(b, &t.told); err != nil {
			return fmt.Errorf("%s: %w", t.Path, err)
		}
	}
	for h, rec := range t.told {
		if rec == nil {
			delete(t.told, h)
			continue
		}
		took := false
		for _, sh := range rec.Of {
			if _, ok := rec.In[sh]; ok {
				continue
			}
			in := int64(unknownPool)
			if sp, err := nostr.PubKeyFromHex(sh); err == nil && t.PutIn != nil {
				if put := t.PutIn(sp); put > 0 {
					in = put
				}
			}
			if rec.In == nil {
				rec.In = map[string]int64{}
			}
			rec.In[sh] = in
			took = true
		}
		if took {
			rec.Old = true
			rec.Quiet = max(rec.Quiet, rec.At+int64(billing.Period/time.Second))
		}
		rec.list()
	}
	b, err = json.Marshal(t.told)
	if err != nil {
		return err
	}
	return billing.WriteAtomic(t.Path, b)
}

// Told is how many messages went out since the start, reminders included.
func (t *Teller) Told() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sent
}

// Reminded is how many of the messages since the start were reminders.
func (t *Teller) Reminded() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.reminded
}

// Wrote reports whether the relay ever wrote to pk.
func (t *Teller) Wrote(pk nostr.PubKey) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := t.told[pk.Hex()]
	return rec != nil && rec.At > 0
}

// Stopped is how many keys get no more messages because they said so.
func (t *Teller) Stopped() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, rec := range t.told {
		if rec.Stop {
			n++
		}
	}
	return n
}

// Stop ends the messages to pk for good, and reports whether that is new.
// It is kept in Path like the rest.
func (t *Teller) Stop(pk nostr.PubKey) (bool, error) {
	was, had := false, false
	err := t.change(func() {
		rec := t.told[pk.Hex()]
		had = rec != nil
		if rec == nil {
			rec = &told{}
			t.told[pk.Hex()] = rec
		}
		was = rec.Stop
		rec.Stop = true
	}, func() {
		if !had {
			delete(t.told, pk.Hex())
		} else if rec := t.told[pk.Hex()]; rec != nil {
			rec.Stop = was
		}
	})
	return err == nil && !was, err
}

// SignedIn is called when a sponsored key's connection was admitted. It
// returns at once; what takes time runs in the background.
func (t *Teller) SignedIn(pk nostr.PubKey) {
	if work := t.signedIn(pk); work != nil {
		go func() {
			defer func() {
				if r := recover(); r != nil { // a message is never worth the relay
					log.Printf("tell %s: %v", pk.Hex(), r)
				}
			}()
			work()
		}()
	}
}

// remindDue reports whether rec's key, which has no news, is due a
// reminder at now.
func (t *Teller) remindDue(rec *told, now time.Time) bool {
	if rec == nil || rec.At == 0 || t.Remind <= 0 || rec.Again >= t.Reminders {
		return false
	}
	wait := t.Remind
	for i := 0; i < rec.Again && wait < 10*365*24*time.Hour; i++ {
		wait *= 2
	}
	return now.Sub(time.Unix(rec.At, 0)) >= wait
}

// signedIn decides whether pk is looked at now and returns the work, nil
// when there is none.
func (t *Teller) signedIn(pk nostr.PubKey) func() {
	if t.Hold != nil && t.Hold() {
		return nil
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.told == nil {
		t.told = map[string]*told{}
	}
	rec := t.told[pk.Hex()]
	if rec != nil && (rec.Stop || now.Unix() < rec.Quiet || (rec.At > 0 && now.Sub(time.Unix(rec.At, 0)) < t.every())) {
		return nil
	}
	if t.busy[pk] || now.Before(t.later[pk]) || (t.Skip != nil && t.Skip(pk)) {
		return nil
	}
	n := Note{Key: pk}
	var again []nostr.PubKey
	in := map[string]int64{} // what each sponsor in the news has put in, as of this look
	for _, sp := range t.Sponsors(pk) {
		if sp == pk || slices.Contains(n.All, sp) {
			continue
		}
		n.All = append(n.All, sp)
		var put int64
		if t.PutIn != nil {
			put = t.PutIn(sp)
		}
		var before int64
		known := false
		if rec != nil {
			before, known = rec.In[sp.Hex()]
		}
		switch {
		case !known:
			n.New = append(n.New, sp)
		case before == unknownPool:
			if t.PutIn != nil && put > 0 {
				rec.In[sp.Hex()] = put // now it is known; saved with the next change
			}
			continue
		case t.PutIn != nil && put > before:
			again = append(again, sp)
		default:
			continue
		}
		in[sp.Hex()] = put
	}
	old := rec != nil && rec.Old
	if !old || len(n.New) > 0 {
		// a key still under the first text's word hears of top-ups only
		// next to a new sponsor
		n.Again = again
	} else {
		for _, sp := range again {
			delete(in, sp.Hex())
		}
	}
	if len(n.New)+len(n.Again) == 0 {
		if old || len(n.All) == 0 || !t.remindDue(rec, now) {
			return nil // nobody sponsors it now, or it heard all there is
		}
		n.Reminder = true
	}
	// only now the hour's count: a key with nothing to hear costs no look
	if now.Sub(t.window) >= time.Hour {
		t.window, t.looked = now, 0
	}
	perHour := t.PerHour
	if perHour <= 0 {
		perHour = 60
	}
	if t.looked >= perHour {
		return nil // its turn comes at a later sign-in
	}
	t.looked++
	if t.busy == nil {
		t.busy = map[nostr.PubKey]bool{}
	}
	t.busy[pk] = true
	return func() {
		out, done := NotSent, false
		var before *told // the key's record as it was (nil: it had none), once commit changed it
		committed := false
		commit := func() error {
			if committed {
				return nil
			}
			// the look took its time: what came meanwhile counts
			if t.Hold != nil && t.Hold() {
				return errStopped
			}
			stopped := false
			err := t.change(func() {
				rec := t.told[pk.Hex()]
				if stopped = rec != nil && rec.Stop; stopped {
					return
				}
				before = rec.clone()
				if rec == nil {
					rec = &told{}
					t.told[pk.Hex()] = rec
				}
				rec.At = t.now().Unix()
				if n.Reminder {
					rec.Again++
					return
				}
				rec.Again, rec.Old = 0, false
				if rec.In == nil {
					rec.In = map[string]int64{}
				}
				maps.Copy(rec.In, in)
				rec.list()
			}, func() {
				if !stopped {
					t.restore(pk, before)
				}
			})
			if stopped {
				return errStopped
			}
			if err != nil {
				return fmt.Errorf("saving %s: %w", t.Path, err)
			}
			committed = true
			return nil
		}
		defer func() {
			// Send came back and says the message reached nobody: the key
			// is not told. After a panic nobody knows, and it stays told.
			if committed && done && out != Sent {
				if err := t.change(func() { t.restore(pk, before) }, nil); err != nil {
					log.Printf("tell: saving %s: %v", t.Path, err) // told stays on file: no second message after a restart
				}
			}
			t.mu.Lock()
			defer t.mu.Unlock()
			delete(t.busy, pk)
			if out == Sent {
				t.sent++
				if n.Reminder {
					t.reminded++
				}
				return
			}
			if t.later == nil || len(t.later) > 100_000 {
				t.later = map[nostr.PubKey]time.Time{}
			}
			wait := 24 * time.Hour
			if out == NoNeed {
				wait = t.every()
			}
			t.later[pk] = t.now().Add(wait)
		}()
		res := t.Send(n, commit)
		if res == Sent && !committed {
			// a Send that did not write it down first: do it now, late
			if err := commit(); err != nil {
				log.Printf("tell: %v", err)
			}
		}
		out, done = res, true
	}
}

// errStopped is what commit says when the key asked for no more notes, or
// all notes were put on hold, while its note was being made.
var errStopped = errors.New("no notes to this key any more")

// change applies f to what was told and writes that to Path. When the
// write fails it applies undo, if there is one, and returns the error. The
// file is written without the lock that sign-ins wait for.
func (t *Teller) change(f, undo func()) error {
	t.saveMu.Lock() // one writer at a time, in the order of their changes
	defer t.saveMu.Unlock()
	t.mu.Lock()
	if t.told == nil {
		t.told = map[string]*told{}
	}
	f()
	var b []byte
	var err error
	if t.Path != "" {
		b, err = json.Marshal(t.told)
	}
	t.mu.Unlock()
	if err == nil && t.Path != "" {
		err = billing.WriteAtomic(t.Path, b)
	}
	if err != nil && undo != nil {
		t.mu.Lock()
		undo()
		t.mu.Unlock()
	}
	return err
}

// restore puts pk's record back to what it was before a commit (nil: it
// had none). A stop that came in the meantime stays. The caller holds the
// lock.
func (t *Teller) restore(pk nostr.PubKey, before *told) {
	stop := false
	if cur := t.told[pk.Hex()]; cur != nil {
		stop = cur.Stop
	}
	switch {
	case before != nil:
		rec := before.clone()
		rec.Stop = rec.Stop || stop
		t.told[pk.Hex()] = rec
	case stop:
		t.told[pk.Hex()] = &told{Stop: true}
	default:
		delete(t.told, pk.Hex())
	}
}
