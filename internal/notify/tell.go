package notify

import (
	"encoding/json"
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
	// Send writes to pk about the sponsors it was not told of yet, and
	// reports whether the message went out. False, for a key that needs no
	// message or could not be reached, leaves the key for another day.
	Send func(pk nostr.PubKey, sponsors []nostr.PubKey) bool

	Sent int64 // messages since the start; read it with Told

	mu     sync.Mutex
	told   map[string]*told
	busy   map[nostr.PubKey]bool
	later  map[nostr.PubKey]time.Time // not before: looked at and not told
	window time.Time
	looked int
}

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

func (t *Teller) Load() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.told = map[string]*told{}
	b, err := os.ReadFile(t.Path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, &t.told)
}

// Told is how many messages went out since the start.
func (t *Teller) Told() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.Sent
}

// SignedIn is called when a sponsored key's connection was admitted. It
// returns at once; what takes time runs in the background.
func (t *Teller) SignedIn(pk nostr.PubKey) {
	if done := t.signedIn(pk); done != nil {
		go done()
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
	if t.busy[pk] || now.Before(t.later[pk]) {
		return nil
	}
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
	t.looked++
	if t.busy == nil {
		t.busy = map[nostr.PubKey]bool{}
	}
	t.busy[pk] = true
	return func() {
		sent := t.Send(pk, fresh)
		t.mu.Lock()
		defer t.mu.Unlock()
		delete(t.busy, pk)
		if !sent {
			if t.later == nil || len(t.later) > 100_000 {
				t.later = map[nostr.PubKey]time.Time{}
			}
			t.later[pk] = t.now().Add(24 * time.Hour)
			return
		}
		t.Sent++
		rec := t.told[pk.Hex()]
		if rec == nil {
			rec = &told{}
			t.told[pk.Hex()] = rec
		}
		rec.At = t.now().Unix()
		for _, sp := range fresh {
			rec.Of = append(rec.Of, sp.Hex())
		}
		if t.Path == "" {
			return
		}
		b, err := json.Marshal(t.told)
		if err == nil {
			err = billing.WriteAtomic(t.Path, b)
		}
		if err != nil {
			// the message is out; unsaved, a restart could send it again
			log.Printf("tell: saving %s: %v", t.Path, err)
		}
	}
}
