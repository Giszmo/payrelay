package gate

import (
	"context"
	"sync"
	"time"

	"fiatjaf.com/nostr"
)

// A line is the queue in front of a store that takes one write at a time.
// Every key with writes waiting gets one turn in rotation, so a member's note
// goes in after at most one write of each other waiting key, while somebody
// else's twenty thousand wait behind their own. Nobody is refused and nothing
// is slowed: a key that is alone gets every turn.
//
// Without it each waiting write sits in the store's own lock, which serves in
// no order and holds an OS thread per waiter: ten thousand of them end the
// process.
type line struct {
	mu         sync.Mutex
	keys       map[nostr.PubKey]*waiting // keys with jobs waiting
	head, tail *waiting                  // the rotation: head is next
	running    bool                      // a goroutine is serving the line
	jobs       int                       // waiting, the one being run not counted
	peak       time.Duration             // see Peak
}

// waiting is one key's jobs, oldest first.
type waiting struct {
	key        nostr.PubKey
	head, tail *job
	next       *waiting
}

type job struct {
	fn    func() error
	err   error
	at    time.Time
	alone bool // its key had nothing else waiting when it came
	done  chan struct{}
	next  *job
}

// laneTurn is the turn all strangers' notes share: no member key is zero.
var laneTurn nostr.PubKey

// Do runs fn in key's turn and returns what it returned.
func (l *line) Do(key nostr.PubKey, fn func() error) error {
	j := &job{fn: fn, at: time.Now(), done: make(chan struct{})}
	l.mu.Lock()
	if l.keys == nil {
		l.keys = map[nostr.PubKey]*waiting{}
	}
	w := l.keys[key]
	if w == nil {
		j.alone = true
		w = &waiting{key: key}
		l.keys[key] = w
		l.push(w)
	}
	if w.tail == nil {
		w.head = j
	} else {
		w.tail.next = j
	}
	w.tail = j
	l.jobs++
	if !l.running {
		l.running = true
		go l.serve()
	}
	l.mu.Unlock()
	<-j.done
	return j.err
}

// push puts w at the end of the rotation. l.mu is held.
func (l *line) push(w *waiting) {
	w.next = nil
	if l.tail == nil {
		l.head = w
	} else {
		l.tail.next = w
	}
	l.tail = w
}

// serve runs one job of each waiting key in turn until none waits.
func (l *line) serve() {
	for {
		l.mu.Lock()
		w := l.head
		if w == nil {
			l.running = false
			l.mu.Unlock()
			return
		}
		if l.head = w.next; l.head == nil {
			l.tail = nil
		}
		j := w.head
		if w.head = j.next; w.head == nil {
			delete(l.keys, w.key) // a later job of this key joins at the end
		} else {
			l.push(w)
		}
		l.jobs--
		if d := time.Since(j.at); j.alone && d > l.peak {
			l.peak = d
		}
		l.mu.Unlock()
		j.err = j.fn()
		close(j.done)
	}
}

// Waiting is how many jobs wait for a turn, and of how many keys.
func (l *line) Waiting() (jobs, keys int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.jobs, len(l.keys)
}

// Peak is the longest a job waited for its turn whose key had nothing else
// waiting when it came, since Peak was last asked. That is what a member
// feels who writes a note now and then: the time the other keys' turns take.
// What a flood waits behind its own writes does not count.
func (l *line) Peak() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	d := l.peak
	l.peak = 0
	return d
}

// A backlog bounds how many messages of one member key are being handled at
// once. The line makes a flood wait, and what waits holds memory: past the
// bound the member's connections are not read from until some of its
// messages are done. That refuses nothing and slows nothing either, since
// the bound is far more than the store has taken by the time the next
// message is read; the sender merely learns the store's pace from TCP.
type backlog struct {
	max      int   // messages
	maxBytes int64 // and their size; one message is always let in
	mu       sync.Mutex
	keys     map[nostr.PubKey]*held
}

type held struct {
	n     int
	bytes int64
	freed chan struct{} // closed when one is done while somebody waits
}

// enter waits until key is under its bound, counts a message of size bytes
// in and returns the function that counts it out. It returns nil if ctx
// ended first.
func (b *backlog) enter(ctx context.Context, key nostr.PubKey, size int) func() {
	var h *held
	for {
		b.mu.Lock()
		if b.keys == nil {
			b.keys = map[nostr.PubKey]*held{}
		}
		if h = b.keys[key]; h == nil {
			h = &held{}
			b.keys[key] = h
		}
		if h.n == 0 || (h.n < b.max && h.bytes+int64(size) <= b.maxBytes) {
			h.n++
			h.bytes += int64(size)
			b.mu.Unlock()
			break
		}
		if h.freed == nil {
			h.freed = make(chan struct{})
		}
		freed := h.freed
		b.mu.Unlock()
		select {
		case <-freed:
		case <-ctx.Done():
			return nil
		}
	}
	return func() {
		b.mu.Lock()
		h.n--
		h.bytes -= int64(size)
		if h.freed != nil {
			close(h.freed)
			h.freed = nil
		}
		if h.n == 0 {
			delete(b.keys, key) // nobody waits on it: a waiter saw n > 0
		}
		b.mu.Unlock()
	}
}
