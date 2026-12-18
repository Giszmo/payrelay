// Package payers remembers which key pays for each stored event, so the key
// that was charged when an event was stored is the one relieved when it goes
// (replaced, deleted or expired), whoever causes that. Events stored before
// billing started have no payer and relieve nobody.
//
// It also counts billed reads of old paid-for events: an event read often
// enough stops costing its payer, since its readers pay for it.
//
// And it remembers the last day somebody asked for each such event, for the
// relay to tell which events of a key nobody pays for are still wanted.
//
// A payer may let an event go (Drop): it stops paying for it, the event
// keeps its entry, marked so, and goes once nobody asked for it for a while.
package payers

import (
	"encoding/binary"
	"os"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"github.com/PowerDNS/lmdb-go/lmdb"
)

// Days is the read window: an event is free while its reads over the last
// Days days reach the threshold.
const Days = 7

// maxPending bounds the reads buffered between flushes; past it, reads of
// events not yet buffered are dropped.
const maxPending = 1 << 20

// Index is an LMDB map from event id to payer pubkey, in its own directory
// next to the event store.
type Index struct {
	env   *lmdb.Env
	dbi   lmdb.DBI // id -> payer, flags, when it was stored
	reads lmdb.DBI // id -> day, read counts of the last Days days, size
	asked lmdb.DBI // id -> the last day somebody asked for it

	// ReadAge is how long an event must have been stored before its reads
	// count. The gate checks created_at, which its author picks; this checks
	// when the relay stored it, so a backdated new post gains nothing.
	ReadAge time.Duration

	mu      sync.Mutex
	pending map[nostr.ID]pending
	wanted  map[nostr.ID]struct{} // asked for since the last flush
}

type pending struct{ n, size int }

func Open(path string) (*Index, error) {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, err
	}
	env, err := lmdb.NewEnv()
	if err != nil {
		return nil, err
	}
	env.SetMaxDBs(3)
	env.SetMapSize(1 << 34) // 16 GB of address space; ~80 bytes per event
	if err := env.Open(path, lmdb.NoTLS, 0o644); err != nil {
		return nil, err
	}
	ix := &Index{env: env, pending: map[nostr.ID]pending{}, wanted: map[nostr.ID]struct{}{}}
	err = env.Update(func(txn *lmdb.Txn) error {
		if ix.dbi, err = txn.OpenDBI("payers", lmdb.Create); err != nil {
			return err
		}
		if ix.reads, err = txn.OpenDBI("reads", lmdb.Create); err != nil {
			return err
		}
		// a database of its own, so that a relay from before it was there
		// reads the other two as it always did
		ix.asked, err = txn.OpenDBI("asked", lmdb.Create)
		return err
	})
	if err != nil {
		env.Close()
		return nil, err
	}
	return ix, nil
}

func (ix *Index) Close() { ix.env.Close() }

// A payer value is the payer's key, a flags byte and the unix time the event
// was stored. Values written before reads were counted hold only the key.
const (
	payerLen = 32 + 1 + 8
	flagFree    = 1 // the payer is not billed for the event: its readers carry it
	flagDropped = 2 // the payer let the event go: nobody pays for it, and stored is when that was
)

type payer struct {
	pk      nostr.PubKey
	free    bool
	dropped bool
	stored  int64 // 0: unknown, stored before reads were counted
}

// billed says that p.pk is billed for the event now.
func (p payer) billed() bool { return !p.free && !p.dropped }

func decodePayer(v []byte) (payer, bool) {
	var p payer
	if len(v) != 32 && len(v) != payerLen {
		return p, false
	}
	copy(p.pk[:], v)
	if len(v) == payerLen {
		p.free = v[32]&flagFree != 0
		p.dropped = v[32]&flagDropped != 0
		p.stored = int64(binary.BigEndian.Uint64(v[33:]))
	}
	return p, true
}

func (p payer) encode() []byte {
	v := make([]byte, payerLen)
	copy(v, p.pk[:])
	if p.free {
		v[32] |= flagFree
	}
	if p.dropped {
		v[32] |= flagDropped
	}
	binary.BigEndian.PutUint64(v[33:], uint64(p.stored))
	return v
}

// Set records pk as the payer of id, stored now.
func (ix *Index) Set(id nostr.ID, pk nostr.PubKey) error {
	return ix.setAt(id, pk, time.Now())
}

func (ix *Index) setAt(id nostr.ID, pk nostr.PubKey, at time.Time) error {
	return ix.env.Update(func(txn *lmdb.Txn) error { return ix.set(txn, id, pk, at) })
}

func (ix *Index) set(txn *lmdb.Txn, id nostr.ID, pk nostr.PubKey, at time.Time) error {
	return txn.Put(ix.dbi, id[:], payer{pk: pk, stored: at.Unix()}.encode(), 0)
}

// Payer is the key that pays, or paid, for id, if the index knows it.
func (ix *Index) Payer(id nostr.ID) (nostr.PubKey, bool) {
	var pk nostr.PubKey
	found := false
	ix.env.View(func(txn *lmdb.Txn) error {
		if v, err := txn.Get(ix.dbi, id[:]); err == nil {
			var p payer
			p, found = decodePayer(v)
			pk = p.pk
		}
		return nil
	})
	return pk, found
}

// Each calls fn for every event the index has a payer for; free says that
// the payer is not billed for it now, because its readers carry it or
// because the payer let it go. It is for checking the books and
// holds a read transaction throughout, so fn should be quick.
func (ix *Index) Each(fn func(id nostr.ID, pk nostr.PubKey, free bool)) error {
	return ix.env.View(func(txn *lmdb.Txn) error {
		cur, err := txn.OpenCursor(ix.dbi)
		if err != nil {
			return err
		}
		defer cur.Close()
		for k, v, err := cur.Get(nil, nil, lmdb.First); err == nil; k, v, err = cur.Get(nil, nil, lmdb.Next) {
			if p, ok := decodePayer(v); ok && len(k) == 32 {
				fn(nostr.ID(k), p.pk, !p.billed())
			}
		}
		return nil
	})
}

// Take removes id's payer and returns it if the payer is billed for id: a
// free event relieves nobody, since its payer no longer pays for it.
func (ix *Index) Take(id nostr.ID) (pk nostr.PubKey, billed bool) {
	ix.env.Update(func(txn *lmdb.Txn) (err error) {
		pk, billed, err = ix.take(txn, id)
		return err
	})
	return pk, billed
}

func (ix *Index) take(txn *lmdb.Txn, id nostr.ID) (pk nostr.PubKey, billed bool, err error) {
	if err := txn.Del(ix.reads, id[:], nil); err != nil && !lmdb.IsNotFound(err) {
		return pk, false, err
	}
	if err := txn.Del(ix.asked, id[:], nil); err != nil && !lmdb.IsNotFound(err) {
		return pk, false, err
	}
	v, err := txn.Get(ix.dbi, id[:])
	if err != nil {
		return pk, false, nil
	}
	p, ok := decodePayer(v)
	return p.pk, ok && p.billed(), txn.Del(ix.dbi, id[:], nil)
}

// Op is one change to who pays for what: Payer pays for the event ID from
// now on, or, if Gone, the event is gone and nobody does.
type Op struct {
	ID   nostr.ID
	Gone bool
	// Payer is given unless Gone. For a Gone one Apply sets it, and Billed,
	// which says that Payer was billed for the event up to now: a free
	// event, and one without a payer, relieve nobody.
	Payer  nostr.PubKey
	Billed bool
}

// Apply makes the changes in the order given and in one transaction: all of
// them or, with an error, none, and what it set in ops then means nothing.
// One transaction is one sync of the disk, which is most of what a change
// costs.
func (ix *Index) Apply(ops []Op) error {
	if len(ops) == 0 {
		return nil
	}
	now := time.Now()
	return ix.env.Update(func(txn *lmdb.Txn) error {
		for i := range ops {
			op := &ops[i]
			var err error
			if op.Gone {
				op.Payer, op.Billed, err = ix.take(txn, op.ID)
			} else {
				err = ix.set(txn, op.ID, op.Payer, now)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// Read counts one billed read of id, an event of size bytes. It only adds
// to a buffer, for the gate's hot path; Flush writes it.
func (ix *Index) Read(id nostr.ID, size int) {
	ix.mu.Lock()
	p, ok := ix.pending[id]
	if ok || len(ix.pending) < maxPending {
		ix.pending[id] = pending{p.n + 1, size}
	}
	ix.mu.Unlock()
}

type counts struct {
	day  int64 // the day n[0] counts
	n    [Days]uint32
	size uint32
}

func day(t time.Time) int64 { return t.Unix() / 86400 }

func decode(v []byte) counts {
	var c counts
	if len(v) != 8+4*Days+4 {
		return c
	}
	c.day = int64(binary.BigEndian.Uint64(v))
	for i := range c.n {
		c.n[i] = binary.BigEndian.Uint32(v[8+4*i:])
	}
	c.size = binary.BigEndian.Uint32(v[8+4*Days:])
	return c
}

func (c counts) encode() []byte {
	v := make([]byte, 8+4*Days+4)
	binary.BigEndian.PutUint64(v, uint64(c.day))
	for i, n := range c.n {
		binary.BigEndian.PutUint32(v[8+4*i:], n)
	}
	binary.BigEndian.PutUint32(v[8+4*Days:], c.size)
	return v
}

// shift moves c to today, dropping days that left the window.
func (c *counts) shift(today int64) {
	k := today - c.day
	if k <= 0 {
		return
	}
	for i := Days - 1; i >= 0; i-- {
		if j := int64(i) - k; j >= 0 {
			c.n[i] = c.n[j]
		} else {
			c.n[i] = 0
		}
	}
	c.day = today
}

func (c counts) sum() int {
	s := 0
	for _, n := range c.n {
		s += int(n)
	}
	return s
}

// Flush writes the buffered reads. Reads of events nobody pays for are
// dropped, as there is no bill to waive, and so are reads of events stored
// less than ReadAge ago.
func (ix *Index) Flush(now time.Time) error {
	ix.mu.Lock()
	p, w := ix.pending, ix.wanted
	ix.pending, ix.wanted = map[nostr.ID]pending{}, map[nostr.ID]struct{}{}
	ix.mu.Unlock()
	if len(p) == 0 && len(w) == 0 {
		return nil
	}
	today := day(now)
	return ix.env.Update(func(txn *lmdb.Txn) error {
		for id := range w {
			// only what somebody pays for is ever looked at, and an event
			// asked for a hundred times a day is written once that day
			if _, err := txn.Get(ix.dbi, id[:]); err != nil {
				continue
			}
			if v, err := txn.Get(ix.asked, id[:]); err == nil && decodeDay(v) >= today {
				continue
			}
			if err := txn.Put(ix.asked, id[:], encodeDay(today), 0); err != nil {
				return err
			}
		}
		for id, r := range p {
			v, err := txn.Get(ix.dbi, id[:])
			if err != nil {
				continue
			}
			if p, ok := decodePayer(v); !ok || p.dropped || p.stored > now.Add(-ix.ReadAge).Unix() {
				continue
			}
			var c counts
			if v, err := txn.Get(ix.reads, id[:]); err == nil {
				c = decode(v)
			}
			if c.day == 0 {
				c.day = today
			}
			c.shift(today)
			c.n[0] += uint32(r.n)
			c.size = uint32(r.size)
			if err := txn.Put(ix.reads, id[:], c.encode(), 0); err != nil {
				return err
			}
		}
		return nil
	})
}

// Change is an event becoming free for its payer, or billed again.
type Change struct {
	Payer nostr.PubKey
	Size  int
	Free  bool
}

// Roll decides which events are free: those read at least threshold times
// in the last Days days. A threshold of 0 or less frees nothing and bills
// every free event again, for when the waiver is turned off. It returns the events that changed, for the caller
// to bill, and how many are free now. Counts that fell to zero are dropped.
func (ix *Index) Roll(now time.Time, threshold int) (changes []Change, free int, err error) {
	today := day(now)
	err = ix.env.Update(func(txn *lmdb.Txn) error {
		changes, free = nil, 0
		cur, err := txn.OpenCursor(ix.reads)
		if err != nil {
			return err
		}
		defer cur.Close()
		for k, v, err := cur.Get(nil, nil, lmdb.First); err == nil; k, v, err = cur.Get(nil, nil, lmdb.Next) {
			c := decode(v)
			c.shift(today)
			pv, perr := txn.Get(ix.dbi, k)
			p, ok := decodePayer(pv)
			if perr != nil || !ok || p.dropped {
				if err := cur.Del(0); err != nil {
					return err
				}
				continue
			}
			was, is := p.free, threshold > 0 && c.sum() >= threshold
			if was != is {
				p.free = is
				if err := txn.Put(ix.dbi, k, p.encode(), 0); err != nil {
					return err
				}
				changes = append(changes, Change{Payer: p.pk, Size: int(c.size), Free: is})
			}
			if is {
				free++
			}
			if c.sum() == 0 && !is {
				err = cur.Del(0)
			} else {
				err = cur.Put(k, c.encode(), lmdb.Current)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		changes, free = nil, 0
	}
	return changes, free, err
}

// Asked notes that somebody asked for id and was sent it. It only adds to a
// buffer, like Read; Flush writes it. Past maxPending events between two
// flushes the rest is dropped: such an event may go a flush earlier than it
// should, and only if nobody asks for it again.
func (ix *Index) Asked(id nostr.ID) {
	ix.mu.Lock()
	if _, ok := ix.wanted[id]; ok || len(ix.wanted) < maxPending {
		ix.wanted[id] = struct{}{}
	}
	ix.mu.Unlock()
}

func encodeDay(d int64) []byte {
	v := make([]byte, 4)
	binary.BigEndian.PutUint32(v, uint32(d))
	return v
}

func decodeDay(v []byte) int64 {
	if len(v) != 4 {
		return 0
	}
	return int64(binary.BigEndian.Uint32(v))
}

// LastAsked is the start of the last day somebody asked for id, if anybody
// did since the relay began to note it.
func (ix *Index) LastAsked(id nostr.ID) (at time.Time, ok bool) {
	ix.env.View(func(txn *lmdb.Txn) error {
		if v, err := txn.Get(ix.asked, id[:]); err == nil {
			if d := decodeDay(v); d > 0 {
				at, ok = time.Unix(d*86400, 0), true
			}
		}
		return nil
	})
	return at, ok
}

// Due is an event that may go, and the key that pays for it.
type Due struct {
	ID    nostr.ID
	Payer nostr.PubKey
}

// Unwanted lists events that the keys in since pay for and that nobody
// wanted since the moment given for their payer: stored before it, and not
// asked for on its day or later. The zero time for a payer lists all it
// pays for, and all it let go of. It stops at limit events (0: no limit) and says whether there
// were more. Call Flush first, so that what was asked for a moment ago
// counts. It holds a read transaction throughout.
func (ix *Index) Unwanted(since map[nostr.PubKey]time.Time, limit int) (list []Due, more bool, err error) {
	if len(since) == 0 {
		return nil, false, nil
	}
	err = ix.env.View(func(txn *lmdb.Txn) error {
		cur, err := txn.OpenCursor(ix.dbi)
		if err != nil {
			return err
		}
		defer cur.Close()
		for k, v, err := cur.Get(nil, nil, lmdb.First); err == nil; k, v, err = cur.Get(nil, nil, lmdb.Next) {
			p, ok := decodePayer(v)
			if !ok || len(k) != 32 {
				continue
			}
			from, ok := since[p.pk]
			// what a key let go of is not its any more, unless it is to
			// go whatever happens
			if !ok || (p.dropped && !from.IsZero()) {
				continue
			}
			if !from.IsZero() {
				// stored without a time is from before reads were counted:
				// old enough for any moment the relay could ask about
				if p.stored >= from.Unix() {
					continue
				}
				if a, err := txn.Get(ix.asked, k); err == nil && decodeDay(a) >= day(from) {
					continue
				}
			}
			if limit > 0 && len(list) == limit {
				more = true
				return nil
			}
			list = append(list, Due{ID: nostr.ID(k), Payer: p.pk})
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return list, more, nil
}

// Entry is one event a key pays for, or let go of.
type Entry struct {
	ID nostr.ID
	// Stored is when the relay stored the event, the zero time if that is
	// not known; for one let go of, when it was let go of.
	Stored time.Time
	// Free: its readers carry it, so the payer is not billed for it now.
	Free bool
	// Dropped: the payer let it go and pays nothing for it any more.
	Dropped bool
	// Asked is the start of the last day somebody asked for it, the zero
	// time if nobody did since the relay began to note it.
	Asked time.Time
}

// Of lists the events pk pays for, and those it let go of that are still
// stored. It stops at limit events (0: no limit) and says whether there
// were more. It reads the whole index in one read transaction.
func (ix *Index) Of(pk nostr.PubKey, limit int) (list []Entry, more bool, err error) {
	err = ix.env.View(func(txn *lmdb.Txn) error {
		cur, err := txn.OpenCursor(ix.dbi)
		if err != nil {
			return err
		}
		defer cur.Close()
		for k, v, err := cur.Get(nil, nil, lmdb.First); err == nil; k, v, err = cur.Get(nil, nil, lmdb.Next) {
			p, ok := decodePayer(v)
			if !ok || len(k) != 32 || p.pk != pk {
				continue
			}
			if limit > 0 && len(list) == limit {
				more = true
				return nil
			}
			e := Entry{ID: nostr.ID(k), Free: p.free, Dropped: p.dropped}
			if p.stored > 0 {
				e.Stored = time.Unix(p.stored, 0)
			}
			if a, err := txn.Get(ix.asked, k); err == nil {
				if d := decodeDay(a); d > 0 {
					e.Asked = time.Unix(d*86400, 0)
				}
			}
			list = append(list, e)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return list, more, nil
}

// Drop lets pk go of those of ids it pays for: from now it pays nothing for
// them, and they go once nobody asked for them for a while (see Dropped).
// It returns those it let go of, and of them the ones pk was billed for up
// to now, which the caller relieves pk of. Events pk does not pay for, or
// let go of already, are left as they are. All in one transaction.
func (ix *Index) Drop(pk nostr.PubKey, ids []nostr.ID, now time.Time) (dropped []nostr.ID, billed map[nostr.ID]bool, err error) {
	billed = map[nostr.ID]bool{}
	err = ix.env.Update(func(txn *lmdb.Txn) error {
		dropped = dropped[:0]
		clear(billed)
		for _, id := range ids {
			v, err := txn.Get(ix.dbi, id[:])
			if err != nil {
				continue
			}
			p, ok := decodePayer(v)
			if !ok || p.pk != pk || p.dropped {
				continue
			}
			if p.billed() {
				billed[id] = true
			}
			p.free, p.dropped, p.stored = false, true, now.Unix()
			if err := txn.Put(ix.dbi, id[:], p.encode(), 0); err != nil {
				return err
			}
			// its reads no longer waive a bill: there is none
			if err := txn.Del(ix.reads, id[:], nil); err != nil && !lmdb.IsNotFound(err) {
				return err
			}
			dropped = append(dropped, id)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return dropped, billed, nil
}

// Dropped lists events their payers let go of before since and that
// nobody asked for on its day or later, with the key that let each go. It
// stops at limit events (0: no limit) and says whether there were more.
// Call Flush first, so that what was asked for a moment ago counts.
func (ix *Index) Dropped(since time.Time, limit int) (list []Due, more bool, err error) {
	err = ix.env.View(func(txn *lmdb.Txn) error {
		cur, err := txn.OpenCursor(ix.dbi)
		if err != nil {
			return err
		}
		defer cur.Close()
		for k, v, err := cur.Get(nil, nil, lmdb.First); err == nil; k, v, err = cur.Get(nil, nil, lmdb.Next) {
			p, ok := decodePayer(v)
			if !ok || len(k) != 32 || !p.dropped || p.stored >= since.Unix() {
				continue
			}
			if a, err := txn.Get(ix.asked, k); err == nil && decodeDay(a) >= day(since) {
				continue
			}
			if limit > 0 && len(list) == limit {
				more = true
				return nil
			}
			list = append(list, Due{ID: nostr.ID(k), Payer: p.pk})
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return list, more, nil
}
