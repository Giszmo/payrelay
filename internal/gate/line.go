package gate

import (
	"context"
	"sync"
	"time"

	"fiatjaf.com/nostr"
)

// A line is the queue in front of a store that takes one write transaction
// at a time. Every key with writes waiting gets a turn in rotation, and a
// batch is one write of each waiting key, round after round, until it is
// full or nothing waits. So a member's note goes into the batch after the one
// in the works, while somebody else's twenty thousand wait behind their own.
// Nobody is refused and nothing is slowed: a key that is alone gets every
// turn, and a write that finds the store idle is a batch by itself.
//
// Without it each waiting write sits in the store's own lock, which serves in
// no order and holds an OS thread per waiter: ten thousand of them end the
// process.
type line[T any] struct {
	// Run does the writes of a batch, in the order given, and tells each
	// what became of it.
	Run func(batch []T)
	// Max and MaxBytes bound a batch: it takes writes until it has Max of
	// them or the next would take it past MaxBytes. It always takes one.
	// Zero is a batch of one write.
	Max      int
	MaxBytes int

	mu         sync.Mutex
	keys       map[nostr.PubKey]*waiting[T] // keys with jobs waiting
	head, tail *waiting[T]                  // the rotation: head is next
	running    bool                         // a goroutine is serving the line
	jobs       int                          // waiting, those being run not counted
	peak       time.Duration                // see Peak
}

// waiting is one key's jobs, oldest first.
type waiting[T any] struct {
	key        nostr.PubKey
	head, tail *job[T]
	next       *waiting[T]
}

type job[T any] struct {
	item  T
	size  int
	at    time.Time
	alone bool // its key had nothing else waiting when it came
	done  chan struct{}
	next  *job[T]
}

// laneTurn is the turn all strangers' notes share, and ownTurn the one of
// what the relay writes by itself: neither is a member's key, being no
// point on the curve.
var laneTurn, ownTurn = nostr.PubKey{}, func() (k nostr.PubKey) {
	for i := range k {
		k[i] = 0xff
	}
	return k
}()

// Do has item, of size bytes, done in key's turn and returns when it is.
func (l *line[T]) Do(key nostr.PubKey, item T, size int) {
	j := &job[T]{item: item, size: size, at: time.Now(), done: make(chan struct{})}
	l.mu.Lock()
	if l.keys == nil {
		l.keys = map[nostr.PubKey]*waiting[T]{}
	}
	w := l.keys[key]
	if w == nil {
		j.alone = true
		w = &waiting[T]{key: key}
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
}

// push puts w at the end of the rotation. l.mu is held.
func (l *line[T]) push(w *waiting[T]) {
	w.next = nil
	if l.tail == nil {
		l.head = w
	} else {
		l.tail.next = w
	}
	l.tail = w
}

// serve runs batch after batch until nothing waits.
func (l *line[T]) serve() {
	var batch []*job[T]
	var items []T
	for {
		batch, items = batch[:0], items[:0]
		size := 0
		l.mu.Lock()
		for w := l.head; w != nil; w = l.head {
			j := w.head
			if len(batch) > 0 && (len(batch) >= l.Max || size+j.size > l.MaxBytes) {
				break
			}
			if l.head = w.next; l.head == nil {
				l.tail = nil
			}
			if w.head = j.next; w.head == nil {
				delete(l.keys, w.key) // a later job of this key joins at the end
			} else {
				l.push(w)
			}
			l.jobs--
			if d := time.Since(j.at); j.alone && d > l.peak {
				l.peak = d
			}
			batch, items, size = append(batch, j), append(items, j.item), size+j.size
		}
		if len(batch) == 0 {
			l.running = false
			l.mu.Unlock()
			return
		}
		l.mu.Unlock()
		l.Run(items)
		for i, j := range batch {
			close(j.done)
			batch[i] = nil
		}
		clear(items)
	}
}

// Waiting is how many jobs wait for a turn, and of how many keys.
func (l *line[T]) Waiting() (jobs, keys int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.jobs, len(l.keys)
}

// Peak is the longest a job waited for its batch whose key had nothing else
// waiting when it came, since Peak was last asked. That is what a member
// feels who writes a note now and then: the time the batch in the works
// takes. What a flood waits behind its own writes does not count.
func (l *line[T]) Peak() time.Duration {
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
