package notify

import (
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

// Teller tells keys that members sponsor that they are: nothing else does,
// and a client shows a relay's own notice only when its sign-in was refused.
// It writes to a key when the key signs in, so only to keys whose client
// came to this relay by itself, and it keeps to two rules: a key is told of
// each sponsor once, and it gets no more than one message in Every. What was
// told is kept in Path, so a restart does not tell anybody again.
type Teller struct {
	Path string
	// Every is the least time between two messages to one key (0: 30 days).
	Every time.Duration
	// PerHour is how many keys an hour are looked at, told or not (0: 60):
	// each look asks public relays for the key's relay list.
	PerHour int
	Now     func() time.Time
	// Sponsors are the members whose pools are open to pk right now.
	Sponsors func(pk nostr.PubKey) []nostr.PubKey
	// Skip, when set, names keys that are never written to and need no
	// look: it is asked on every sign-in, so it has to be quick.
	Skip func(pk nostr.PubKey) bool
	// Send writes to pk about sponsors it was not told of yet, three at
	// most, and says what came of it.
	Send func(pk nostr.PubKey, sponsors []nostr.PubKey) Outcome

	sent int64 // messages since the start

	saveMu sync.Mutex // one writer of Path at a time, in the order of their turns
	mu     sync.Mutex
	told   map[string]*told
	busy   map[nostr.PubKey]bool
	later  map[nostr.PubKey]time.Time // not before: looked at and not told
	window time.Time
	looked int
}

// Outcome is what Send came to.
type Outcome int

const (
	// NotSent: the key could not be reached or looked up just now. It is
	// tried again a day later at the earliest.
	NotSent Outcome = iota
	// Sent: the message went out. The key counts as told of these sponsors.
	Sent
	// NoNeed: the key needs no message as things are (its relay list names
	// the relay). It is not looked at again for as long as Every.
	NoNeed
)

// most is how many sponsors one message names. A key with more hears of the
// others in later messages: it is told of every sponsor, by name, once.
const most = 3

// told is what one key was told: when last, and of which sponsors ever.
type told struct {
	At int64    `json:"at"`
	Of []string `json:"of"`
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
	b, err = json.Marshal(t.told)
	if err != nil {
		return err
	}
	return billing.WriteAtomic(t.Path, b)
}

// Told is how many messages went out since the start.
func (t *Teller) Told() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sent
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

// signedIn decides whether pk is looked at now and returns the work, nil
// when there is none.
func (t *Teller) signedIn(pk nostr.PubKey) func() {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.told == nil {
		t.told = map[string]*told{}
	}
	rec := t.told[pk.Hex()]
	if rec != nil && now.Sub(time.Unix(rec.At, 0)) < t.every() {
		return nil
	}
	if t.busy[pk] || now.Before(t.later[pk]) || (t.Skip != nil && t.Skip(pk)) {
		return nil
	}
	var known []string
	if rec != nil {
		known = slices.Clone(rec.Of)
	}
	var fresh []nostr.PubKey
	for _, sp := range t.Sponsors(pk) {
		if !slices.Contains(known, sp.Hex()) && !slices.Contains(fresh, sp) && sp != pk {
			fresh = append(fresh, sp)
		}
	}
	if len(fresh) == 0 {
		return nil // told of each of them already
	}
	fresh = fresh[:min(len(fresh), most)]
	// only now the hour's count: a key with nothing new costs no look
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
		out := NotSent
		defer func() { // also when Send panics: the key is not left busy for good
			if out != Sent {
				t.mu.Lock()
				delete(t.busy, pk)
				if t.later == nil || len(t.later) > 100_000 {
					t.later = map[nostr.PubKey]time.Time{}
				}
				wait := 24 * time.Hour
				if out == NoNeed {
					wait = t.every()
				}
				t.later[pk] = t.now().Add(wait)
				t.mu.Unlock()
			}
		}()
		out = t.Send(pk, fresh)
		if out != Sent {
			return
		}
		t.saveMu.Lock() // taken before the record changes, so files are written in that order
		defer t.saveMu.Unlock()
		t.mu.Lock()
		delete(t.busy, pk)
		t.sent++
		rec := t.told[pk.Hex()]
		if rec == nil {
			rec = &told{}
			t.told[pk.Hex()] = rec
		}
		rec.At = t.now().Unix()
		for _, sp := range fresh {
			rec.Of = append(rec.Of, sp.Hex())
		}
		var b []byte
		var err error
		if t.Path != "" {
			b, err = json.Marshal(t.told)
		}
		t.mu.Unlock()
		// written without the lock sign-ins wait for: syncing a file takes its time
		if t.Path != "" && err == nil {
			err = billing.WriteAtomic(t.Path, b)
		}
		if err != nil {
			// the message is out; unsaved, a restart could send it again
			log.Printf("tell: saving %s: %v", t.Path, err)
		}
	}
}
