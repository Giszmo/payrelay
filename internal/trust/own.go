package trust

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"fiatjaf.com/nostr"
)

// OwnEntry is one key of a member's own list, with what the member wrote
// next to it to know whose key it is.
type OwnEntry struct {
	Key  string `json:"key"` // hex
	Note string `json:"note,omitempty"`
}

// OwnList is the list a member made for its sponsor pool on the member
// page. With one, the pool is open to the keys on it and not to the keys
// the member follows; an empty one sponsors nobody.
type OwnList struct {
	Keys []OwnEntry `json:"keys"`
	At   int64      `json:"at"` // when it was saved, in unix seconds
}

// ErrNotSaved is Set's and Remove's error for a list that was fine and
// could not be written.
var ErrNotSaved = errors.New("the list could not be saved")

const (
	// MaxOwn is the most keys a list holds, MaxOwnNote the most characters
	// of the note next to one.
	MaxOwn     = 500
	MaxOwnNote = 60
)

// OwnFile holds the members' own lists, by hex key. The relay writes the
// file and the trust job reads it (LoadOwn) on every run, so a list counts
// a run later.
type OwnFile struct {
	Path string

	// wmu is held by the one change at a time, over its write to the disk;
	// mu only while the lists in memory are read or swapped, so that who
	// asks (the ledger, on every draw) does not wait for a disk
	wmu   sync.Mutex
	mu    sync.Mutex
	lists map[string]OwnList
	// dropped is when a key's list was removed, kept in memory for
	// ownLinger: see Listed
	dropped map[string]time.Time
	clock   func() time.Time // time.Now, but for tests
}

// ownLinger is how long a key that removed its list still counts as having
// one in Listed: longer than the trust job and the relay's reload of its
// output take to follow.
const ownLinger = 15 * time.Minute

// OpenOwn reads the lists saved at path; no file yet is no lists.
func OpenOwn(path string) (*OwnFile, error) {
	lists, err := readOwn(path)
	if err != nil {
		return nil, err
	}
	return &OwnFile{Path: path, lists: lists}, nil
}

func readOwn(path string) (map[string]OwnList, error) {
	lists := map[string]OwnList{}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return lists, nil
	} else if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &lists); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return lists, nil
}

// Get returns pk's own list; ok is false when it has none and its follow
// list counts.
func (f *OwnFile) Get(pk nostr.PubKey) (l OwnList, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok = f.lists[pk.Hex()]
	return l, ok
}

// Set makes keys pk's own list, saved at now. It refuses more than MaxOwn
// keys, what is no public key, pk itself, and a note that is too long or
// not plain text; a key named twice is kept once, with its first note.
func (f *OwnFile) Set(pk nostr.PubKey, keys []OwnEntry, now time.Time) error {
	clean := make([]OwnEntry, 0, len(keys))
	seen := make(map[string]bool, len(keys))
	for i, e := range keys {
		k, err := nostr.PubKeyFromHex(e.Key)
		if err != nil {
			return fmt.Errorf("entry %d is not a public key", i+1)
		}
		if k == pk {
			return fmt.Errorf("entry %d is your own key: a sponsor pool pays for others", i+1)
		}
		note := strings.TrimSpace(e.Note)
		if utf8.RuneCountInString(note) > MaxOwnNote {
			return fmt.Errorf("entry %d: the note is longer than %d characters", i+1, MaxOwnNote)
		}
		if !utf8.ValidString(note) || strings.ContainsFunc(note, unicode.IsControl) {
			return fmt.Errorf("entry %d: the note is not plain text", i+1)
		}
		if seen[k.Hex()] {
			continue
		}
		seen[k.Hex()] = true
		clean = append(clean, OwnEntry{Key: k.Hex(), Note: note})
	}
	if len(clean) > MaxOwn {
		return fmt.Errorf("a list holds %d keys at most, this one has %d", MaxOwn, len(clean))
	}
	return f.change(pk.Hex(), &OwnList{Keys: clean, At: now.Unix()})
}

// Listed says whether pk has a list of its own, or had one until a moment
// ago. The keys a pool is open to are the trust job's word and lag a few
// minutes behind this file, in both directions. Until the job has caught up
// with a list that was removed, the relay still sponsors the keys that were
// on it, and they are still held to what the keys of a list may draw.
func (f *OwnFile) Listed(pk nostr.PubKey) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	hex := pk.Hex()
	if _, ok := f.lists[hex]; ok {
		return true
	}
	at, ok := f.dropped[hex]
	if !ok {
		return false
	}
	if f.now().Sub(at) < ownLinger {
		return true
	}
	delete(f.dropped, hex)
	return false
}

func (f *OwnFile) now() time.Time {
	if f.clock != nil {
		return f.clock()
	}
	return time.Now()
}

// Remove drops pk's own list: its follow list counts again.
func (f *OwnFile) Remove(pk nostr.PubKey) error { return f.change(pk.Hex(), nil) }

// change saves the file with hex's list replaced (nil: removed), and only
// then holds what it saved: what Get says is what the trust job reads.
func (f *OwnFile) change(hex string, l *OwnList) error {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	f.mu.Lock()
	next := make(map[string]OwnList, len(f.lists)+1)
	for k, v := range f.lists {
		next[k] = v
	}
	f.mu.Unlock()
	if l == nil {
		if _, ok := next[hex]; !ok {
			return nil
		}
		delete(next, hex)
	} else {
		next[hex] = *l
	}
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := WriteAtomic(f.Path, b); err != nil {
		return fmt.Errorf("%w: %v", ErrNotSaved, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists = next
	if l == nil {
		if f.dropped == nil {
			f.dropped = map[string]time.Time{}
		}
		f.dropped[hex] = f.now()
	}
	return nil
}

// LoadOwn reads the members' own lists for the trust job: for each key
// with one, the keys its pool is open to. No file is no lists. A file
// that cannot be read is an error and never no lists: without its list a
// member would sponsor everyone it follows, which it chose not to.
func LoadOwn(path string) (map[nostr.PubKey][]nostr.PubKey, error) {
	lists, err := readOwn(path)
	if err != nil {
		return nil, err
	}
	out := make(map[nostr.PubKey][]nostr.PubKey, len(lists))
	for h, l := range lists {
		pk, err := nostr.PubKeyFromHex(h)
		if err != nil {
			return nil, fmt.Errorf("%s: key %q: %w", path, h, err)
		}
		keys := make([]nostr.PubKey, 0, len(l.Keys))
		for _, e := range l.Keys {
			k, err := nostr.PubKeyFromHex(e.Key)
			if err != nil {
				return nil, fmt.Errorf("%s: list of %s: key %q: %w", path, h, e.Key, err)
			}
			keys = append(keys, k)
		}
		out[pk] = keys
	}
	return out, nil
}

// Open lists whom each payer's pool is open to, before bans: the keys of
// its own list when it made one, else the keys of its follow list.
func Open(lists map[nostr.PubKey]nostr.Event, own map[nostr.PubKey][]nostr.PubKey) map[nostr.PubKey][]nostr.PubKey {
	out := make(map[nostr.PubKey][]nostr.PubKey, len(lists)+len(own))
	for pk, e := range lists {
		out[pk] = Follows(e)
	}
	for pk, keys := range own {
		out[pk] = keys
	}
	return out
}
