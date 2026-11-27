package gate

import (
	"bufio"
	"errors"
	"os"
	"strings"
	"sync/atomic"

	"fiatjaf.com/nostr"
)

// Members answers "may this pubkey use the relay fully". Paying users and
// the follows they sponsor are members; everyone else is a stranger.
// Phase 2 (trust job) and phase 4 (payments) produce the set.
type Members interface {
	IsMember(pk nostr.PubKey) bool
}

// FileMembers is a member set read from a file of hex pubkeys, one per line.
// Lookups are a map read through an atomic pointer, so Reload never blocks them.
type FileMembers struct {
	Path string
	set  atomic.Pointer[map[nostr.PubKey]struct{}]
}

func (m *FileMembers) IsMember(pk nostr.PubKey) bool {
	s := m.set.Load()
	if s == nil {
		return false
	}
	_, ok := (*s)[pk]
	return ok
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
	s := map[nostr.PubKey]struct{}{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if pk, err := nostr.PubKeyFromHex(strings.TrimSpace(sc.Text())); err == nil {
			s[pk] = struct{}{}
		}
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

func (m *FileMembers) Len() int {
	if s := m.set.Load(); s != nil {
		return len(*s)
	}
	return 0
}

// StaticMembers is a fixed set, for tests.
type StaticMembers map[nostr.PubKey]struct{}

func (s StaticMembers) IsMember(pk nostr.PubKey) bool { _, ok := s[pk]; return ok }
