package gate

import (
	"bufio"
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"fiatjaf.com/nostr"
)

// KeyList is a set of hex pubkeys read from a file the operator keeps, one per
// line, with anything after the key ignored. Unlike FileMembers, an empty or
// missing file is an empty set: emptying a blacklist must unban everyone.
type KeyList struct {
	Path string
	set  atomic.Pointer[map[nostr.PubKey]bool]
}

func (l *KeyList) Has(pk nostr.PubKey) bool {
	if l == nil {
		return false
	}
	s := l.set.Load()
	return s != nil && (*s)[pk]
}

// Reload replaces the set with the file's contents. A read error other than
// a missing file keeps the old set.
func (l *KeyList) Reload() (int, error) {
	f, err := os.Open(l.Path)
	if errors.Is(err, os.ErrNotExist) {
		l.set.Store(&map[nostr.PubKey]bool{})
		return 0, nil
	}
	if err != nil {
		return l.Len(), err
	}
	defer f.Close()
	s := map[nostr.PubKey]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 {
			continue
		}
		if pk, err := nostr.PubKeyFromHex(fields[0]); err == nil {
			s[pk] = true
		}
	}
	if err := sc.Err(); err != nil {
		return l.Len(), err
	}
	l.set.Store(&s)
	return len(s), nil
}

// Keys are the keys of the set, in the order of their hex.
func (l *KeyList) Keys() []nostr.PubKey {
	if l == nil {
		return nil
	}
	s := l.set.Load()
	if s == nil {
		return nil
	}
	keys := make([]nostr.PubKey, 0, len(*s))
	for pk := range *s {
		keys = append(keys, pk)
	}
	slices.SortFunc(keys, func(a, b nostr.PubKey) int { return bytes.Compare(a[:], b[:]) })
	return keys
}

func (l *KeyList) Len() int {
	if s := l.set.Load(); s != nil {
		return len(*s)
	}
	return 0
}

// Listed puts the operator's lists over another member set: a blacklisted
// key is a stranger whatever it paid, a whitelisted one (and the relay's own
// key) is T1 whatever it paid. Blacklist wins.
type Listed struct {
	Inner Members
	White *KeyList
	Black *KeyList
	Self  *nostr.PubKey // the relay's own key, a member without being listed
}

func (m *Listed) Tier(pk nostr.PubKey) Tier {
	if m.Banned(pk) {
		return T3
	}
	if m.Free(pk) {
		return T1
	}
	return m.Inner.Tier(pk)
}

// MemberKeys are the inner set's keys, the whitelisted ones and the relay's own.
// It is nil when the inner set cannot name its keys.
func (m *Listed) MemberKeys() []nostr.PubKey {
	in, ok := m.Inner.(Lister)
	if !ok {
		return nil
	}
	keys := in.MemberKeys()
	if m.White != nil {
		if s := m.White.set.Load(); s != nil {
			for pk := range *s {
				keys = append(keys, pk)
			}
		}
	}
	if m.Self != nil {
		keys = append(keys, *m.Self)
	}
	return keys
}

// Banned tells whether pk is blacklisted. The gate also keeps such keys out of
// the stranger lane, so they can only read.
func (m *Listed) Banned(pk nostr.PubKey) bool { return m.Black.Has(pk) }

// Free tells whether pk is a member that is never billed.
func (m *Listed) Free(pk nostr.PubKey) bool {
	return !m.Banned(pk) && ((m.Self != nil && *m.Self == pk) || m.White.Has(pk))
}

// FreeMeter passes usage on to Inner except for keys Free says are not billed.
type FreeMeter struct {
	Inner Meter
	Free  func(nostr.PubKey) bool
}

func (f FreeMeter) Stored(pk nostr.PubKey, bytes int) {
	if !f.Free(pk) {
		f.Inner.Stored(pk, bytes)
	}
}

func (f FreeMeter) Unstored(pk nostr.PubKey, bytes int) {
	if !f.Free(pk) {
		f.Inner.Unstored(pk, bytes)
	}
}

func (f FreeMeter) Served(pk nostr.PubKey, bytes int) {
	if !f.Free(pk) {
		f.Inner.Served(pk, bytes)
	}
}

func (f FreeMeter) Queried(pk nostr.PubKey, work time.Duration) {
	if !f.Free(pk) {
		f.Inner.Queried(pk, work)
	}
}

func (f FreeMeter) Connected(pk nostr.PubKey) {
	if !f.Free(pk) {
		f.Inner.Connected(pk)
	}
}
