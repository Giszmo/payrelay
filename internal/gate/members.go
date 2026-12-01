package gate

import (
	"bufio"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"sync/atomic"

	"fiatjaf.com/nostr"
)

// Tier is what a pubkey may do here.
type Tier int32

const (
	// T3 strangers: read-only, inside the allotment. The zero value, so an
	// unknown key and a member whose funding ran out are both strangers.
	T3 Tier = iota
	// T2 follows of paying users, funded from their sponsor pools: full
	// access, but behind T1 for stored queries while the relay is strained.
	T2
	// T1 paying users.
	T1
)

func (t Tier) String() string { return [...]string{"t3", "t2", "t1"}[t] }

// Members gives each pubkey its tier. Phase 2 (trust job) and phase 4
// (payments) produce the set; a key drops to T3 when its funding runs out.
type Members interface {
	Tier(pk nostr.PubKey) Tier
}

// Lister is a member set that can name its keys: every key that may be a
// member now, which Tier then decides. The per-tier addresses and the tiers
// page use it to ask the store for one tier's authors instead of sifting
// everything, which one busy author would otherwise crowd out.
type Lister interface {
	MemberKeys() []nostr.PubKey
}

// FileMembers is a member set read from a file of hex pubkeys, one per line,
// each optionally followed by its tier ("t1" or "t2"; t1 when omitted).
// Lookups are a map read through an atomic pointer, so Reload never blocks them.
type FileMembers struct {
	Path string
	set  atomic.Pointer[map[nostr.PubKey]Tier]
}

func (m *FileMembers) Tier(pk nostr.PubKey) Tier {
	s := m.set.Load()
	if s == nil {
		return T3
	}
	return (*s)[pk]
}

// Reload replaces the set with the file's contents. Writers must replace the
// file atomically (write a temp file, then rename), or a reload can catch it
// half-written. As a backstop, a read error or an empty file keeps the old set.
func (m *FileMembers) Reload() (int, error) {
	f, err := os.Open(m.Path)
	if err != nil {
		return m.Len(), err
	}
	defer f.Close()
	s := map[nostr.PubKey]Tier{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 {
			continue
		}
		pk, err := nostr.PubKeyFromHex(fields[0])
		if err != nil {
			continue
		}
		t := T1
		if len(fields) > 1 && fields[1] == "t2" {
			t = T2
		}
		s[pk] = t
	}
	if err := sc.Err(); err != nil {
		return m.Len(), err
	}
	if len(s) == 0 && m.Len() > 0 {
		return m.Len(), errors.New("member file is empty, keeping the old set")
	}
	m.set.Store(&s)
	return len(s), nil
}

// Keys lists the keys of tier t.
func (m *FileMembers) Keys(t Tier) []nostr.PubKey {
	var out []nostr.PubKey
	if s := m.set.Load(); s != nil {
		for pk, tt := range *s {
			if tt == t {
				out = append(out, pk)
			}
		}
	}
	return out
}

func (m *FileMembers) MemberKeys() []nostr.PubKey {
	s := m.set.Load()
	if s == nil {
		return nil
	}
	return slices.Collect(maps.Keys(*s))
}

func (m *FileMembers) Len() int {
	if s := m.set.Load(); s != nil {
		return len(*s)
	}
	return 0
}

// StaticMembers is a fixed set, for tests.
type StaticMembers map[nostr.PubKey]Tier

func (s StaticMembers) Tier(pk nostr.PubKey) Tier { return s[pk] }

func (s StaticMembers) MemberKeys() []nostr.PubKey { return slices.Collect(maps.Keys(s)) }
