package trust

import (
	"context"
	"encoding/json"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"fiatjaf.com/nostr"
)

// Source finds payers' follow lists (kind 3): in the relay's own store, and
// on public relays for payers who keep theirs elsewhere. The newest list per
// payer wins wherever it came from.
//
// The public relays are either listened to (Live: an open subscription per
// relay, for a job that runs again and again) or asked once per call (Pool
// and Relays, which downloads every list every time).
type Source struct {
	Local   Store       // the relay's own event store; nil to skip
	Live    *Listener   // nil to skip; Pool and Relays are not used with it
	Pool    *nostr.Pool // nil to skip
	Relays  []string
	Timeout time.Duration // per batch of authors on the public relays; with Live, for new payers' lists to arrive
}

// Store is the read half of an eventstore (lmdb, slicestore, ...).
type Store interface {
	QueryEvents(f nostr.Filter, maxLimit int) iter.Seq[nostr.Event]
}

const authorsPerFilter = 500

// Fetch returns the newest follow list per author, starting from known (the
// lists a previous run found, so a relay that is down this time loses nothing).
func (s Source) Fetch(ctx context.Context, authors []nostr.PubKey, known map[nostr.PubKey]nostr.Event) map[nostr.PubKey]nostr.Event {
	out := make(map[nostr.PubKey]nostr.Event, len(authors))
	for _, a := range authors {
		if e, ok := known[a]; ok {
			out[a] = e
		}
	}
	keep := func(e nostr.Event) {
		if e.Kind != 3 {
			return
		}
		if old, ok := out[e.PubKey]; !ok || e.CreatedAt > old.CreatedAt {
			out[e.PubKey] = e
		}
	}
	for batch := range slices.Chunk(authors, authorsPerFilter) {
		f := nostr.Filter{Kinds: []nostr.Kind{3}, Authors: batch}
		if s.Local != nil {
			for e := range s.Local.QueryEvents(f, 2*len(batch)) {
				keep(e)
			}
		}
		if s.Live == nil && s.Pool != nil && len(s.Relays) > 0 {
			bctx, cancel := context.WithTimeout(ctx, max(s.Timeout, time.Second))
			for re := range s.Pool.FetchMany(bctx, s.Relays, f, nostr.SubscriptionOptions{}) {
				if slices.Contains(batch, re.PubKey) { // a relay may answer with authors we did not ask for
					keep(re.Event)
				}
			}
			cancel()
		}
	}
	if s.Live != nil {
		has := func(pk nostr.PubKey) bool { _, ok := out[pk]; return ok }
		s.Live.Want(ctx, authors, has, max(s.Timeout, time.Second))
		for _, e := range s.Live.Lists(authors) {
			keep(e)
		}
	}
	return out
}

// Follows reads the followed pubkeys from a kind 3 list.
func Follows(e nostr.Event) []nostr.PubKey {
	var out []nostr.PubKey
	for t := range e.Tags.FindAll("p") {
		if pk, err := nostr.PubKeyFromHex(t[1]); err == nil {
			out = append(out, pk)
		}
	}
	return out
}

// LoadLists and SaveLists keep the follow lists between runs.
func LoadLists(path string) (map[nostr.PubKey]nostr.Event, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[nostr.PubKey]nostr.Event{}, nil
	} else if err != nil {
		return nil, err
	}
	var evs []nostr.Event
	if err := json.Unmarshal(b, &evs); err != nil {
		return nil, err
	}
	out := make(map[nostr.PubKey]nostr.Event, len(evs))
	for _, e := range evs {
		out[e.PubKey] = e
	}
	return out, nil
}

func SaveLists(path string, lists map[nostr.PubKey]nostr.Event) error {
	evs := make([]nostr.Event, 0, len(lists))
	for _, e := range lists {
		evs = append(evs, e)
	}
	b, err := json.Marshal(evs)
	if err != nil {
		return err
	}
	return WriteAtomic(path, b)
}

// WriteAtomic writes via a synced temp file and a rename, so a reader (the
// relay's member reload) never sees half a file.
func WriteAtomic(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	// synced: a member's list, or who sponsors whom, cut off by a power
	// loss would stop the next start or the next run
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ListsFile is the relay's view of the follow lists the job keeps: read
// again when the file changed, looked at once a second at most.
type ListsFile struct {
	Path string

	mu     sync.Mutex
	looked time.Time
	mod    time.Time
	size   int64
	lists  map[nostr.PubKey]nostr.Event
}

// Get returns the keys pk follows as the job last read them: each once, and
// without pk itself, as the job counts them. ok is false for a key the job
// has no follow list of.
func (f *ListsFile) Get(pk nostr.PubKey) (follows []nostr.PubKey, ok bool) {
	f.mu.Lock()
	if now := time.Now(); now.Sub(f.looked) >= time.Second {
		f.looked = now
		if st, err := os.Stat(f.Path); err == nil && (!st.ModTime().Equal(f.mod) || st.Size() != f.size) {
			if fresh, err := LoadLists(f.Path); err == nil {
				f.lists, f.mod, f.size = fresh, st.ModTime(), st.Size()
			}
		}
	}
	e, ok := f.lists[pk]
	f.mu.Unlock()
	if !ok {
		return nil, false
	}
	return distinct(Follows(e), pk), true // long lists take a while: not under the lock
}
