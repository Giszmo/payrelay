package gate

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"fiatjaf.com/nostr"
)

// LaneConfig is the stranger write lane: a T3 key may post a short note
// addressed to a member, so strangers can reply to members here. A note is a
// kind 1 or a NIP-22 comment (kind 1111) in a kind 1 thread, which is how
// Ditto, Snort and others reply to kind 1 now. The
// relay pays for these notes and deletes them after Keep unless their
// author has become a member by then. Keep is a day: a reply is read within
// hours or not at all, and a note that got past the rules should not stay
// up for long.
type LaneConfig struct {
	MaxChars    int // content length in characters
	MaxMentions int // p tags
	MaxTags     int
	PerKey      int // notes per author in 24 hours
	PerMember   int // notes mentioning one member in 24 hours
	PerIP       int // notes delivered from one IP in 24 hours: new keys are free
	Total       int // notes from all strangers in 24 hours
	Keep        time.Duration
}

func DefaultLaneConfig() LaneConfig {
	return LaneConfig{MaxChars: 280, MaxMentions: 2, MaxTags: 10, PerKey: 5, PerMember: 20, PerIP: 20, Total: 500, Keep: 24 * time.Hour}
}

// LaneNote is one note taken through the lane.
type LaneNote struct {
	ID       nostr.ID       `json:"id"`
	Author   nostr.PubKey   `json:"author"`
	Mentions []nostr.PubKey `json:"mentions"` // the members it was addressed to
	IP       string         `json:"ip"`       // who delivered it, which need not be its author
	At       time.Time      `json:"at"`
	Saved    bool           `json:"saved"` // the store kept it; only saved notes are ever deleted
	// Done: Keep is over and the note was deleted, or left to its author who
	// became a member. The record stays for the 24-hour counts.
	Done bool `json:"done,omitempty"`
}

// laneDay is the span the lane's caps count over.
const laneDay = 24 * time.Hour

// LaneStats counts what the lane saw, to judge how much slop arrives.
type LaneStats struct {
	Strained                                                                                                               atomic.Int64 // refused before the checks: the relay was strained
	Accepted, Kind, Long, Links, Tags, NoMember, Mentions, Dup, KeyCap, MemberCap, IPCap, TotalCap, Deleted, Kept, Claimed atomic.Int64

	kindsMu sync.Mutex
	kinds   map[nostr.Kind]int64 // what Kind counted, by kind
}

func (s *LaneStats) refusedKind(k nostr.Kind) {
	s.kindsMu.Lock()
	defer s.kindsMu.Unlock()
	if s.kinds == nil {
		s.kinds = map[nostr.Kind]int64{}
	}
	s.kinds[k]++
}

// Kinds is what Kind counted, by kind.
func (s *LaneStats) Kinds() map[nostr.Kind]int64 {
	s.kindsMu.Lock()
	defer s.kindsMu.Unlock()
	return maps.Clone(s.kinds)
}

// KindsText words Kinds most first, like "40 kind 7, 20 kind 6", naming at
// most n kinds and the rest as "3 other".
func (s *LaneStats) KindsText(n int) string {
	type kc struct {
		k nostr.Kind
		n int64
	}
	var all []kc
	for k, c := range s.Kinds() {
		all = append(all, kc{k, c})
	}
	slices.SortFunc(all, func(a, b kc) int {
		if a.n != b.n {
			return int(b.n - a.n)
		}
		return int(a.k) - int(b.k)
	})
	var parts []string
	var rest int64
	for i, c := range all {
		if i < n {
			parts = append(parts, strconv.FormatInt(c.n, 10)+" kind "+strconv.Itoa(int(c.k)))
		} else {
			rest += c.n
		}
	}
	if rest > 0 {
		parts = append(parts, strconv.FormatInt(rest, 10)+" other")
	}
	return strings.Join(parts, ", ")
}

// KindComment is a NIP-22 comment.
const KindComment nostr.Kind = 1111

// inTextNoteThread reports whether e is a note the lane takes: a kind 1, or
// a comment whose root (tag K) is a kind 1, whether it answers the note or
// another comment under it.
func inTextNoteThread(e nostr.Event) bool {
	if e.Kind == nostr.KindTextNote {
		return true
	}
	if e.Kind != KindComment {
		return false
	}
	k := e.Tags.Find("K")
	return k != nil && k[1] == "1"
}

// Lane checks stranger notes against LaneConfig and remembers the accepted
// ones in a file, which also carries the 24-hour counts across restarts.
type Lane struct {
	Cfg  LaneConfig
	Path string // "" keeps the notes in memory only (tests)

	mu    sync.Mutex
	notes []LaneNote

	Stats LaneStats
}

func (l *Lane) Load() error {
	b, err := os.ReadFile(l.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return json.Unmarshal(b, &l.notes)
}

func (l *Lane) save() error {
	if l.Path == "" {
		return nil
	}
	b, err := json.Marshal(l.notes)
	if err != nil {
		return err
	}
	tmp := l.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, l.Path)
}

// links finds URLs and bare domains ("example.com/x"), which clients link.
var links = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://|www\.|\b[a-z0-9-]+(\.[a-z0-9-]+)*\.[a-z]{2,24}\b`)

// mentionsInContent finds NIP-27 profile references, which clients render
// as mentions whether or not a p tag goes with them.
var mentionsInContent = regexp.MustCompile(`nostr:n(pub|profile)1`)

// Take checks e, from a stranger, delivered from ip, and records it if it
// passes. tier tells who is a member.
func (l *Lane) Take(e nostr.Event, ip string, tier func(nostr.PubKey) Tier, now time.Time) (bool, string) {
	refuse := func(c *atomic.Int64, why string) (bool, string) {
		c.Add(1)
		return false, "restricted: " + why
	}
	if !inTextNoteThread(e) {
		l.Stats.refusedKind(e.Kind)
		return refuse(&l.Stats.Kind, "non-members may only post short replies to members (kind 1, or kind 1111 on a kind 1)")
	}
	if utf8.RuneCountInString(e.Content) > l.Cfg.MaxChars {
		return refuse(&l.Stats.Long, "non-member notes are limited to "+strconv.Itoa(l.Cfg.MaxChars)+" characters")
	}
	if len(e.Tags) > l.Cfg.MaxTags {
		return refuse(&l.Stats.Tags, "too many tags for a non-member note")
	}
	if links.MatchString(e.Content) {
		return refuse(&l.Stats.Links, "non-member notes may not contain links")
	}
	var mentions, members []nostr.PubKey
	for _, t := range e.Tags {
		for i, v := range t[min(1, len(t)):] {
			if i == 1 && len(t) > 0 && strings.Contains("epqaEPA", t[0]) && len(t[0]) == 1 {
				continue // a relay hint, which every reply carries
			}
			if links.MatchString(v) {
				return refuse(&l.Stats.Links, "non-member notes may not contain links")
			}
		}
		if len(t) >= 2 && t[0] == "p" {
			pk, err := nostr.PubKeyFromHex(t[1])
			if err != nil || slices.Contains(mentions, pk) {
				continue
			}
			mentions = append(mentions, pk)
			if tier(pk) != T3 {
				members = append(members, pk)
			}
		}
	}
	if len(mentions) > l.Cfg.MaxMentions || len(mentionsInContent.FindAllStringIndex(e.Content, -1)) > l.Cfg.MaxMentions {
		return refuse(&l.Stats.Mentions, "non-member notes may mention at most "+strconv.Itoa(l.Cfg.MaxMentions)+" people")
	}
	if len(members) == 0 {
		return refuse(&l.Stats.NoMember, "non-members may only reply to members of this relay")
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	// a resend counts once, or anyone could replay a note to use up its
	// author's and its member's caps
	if slices.ContainsFunc(l.notes, func(n LaneNote) bool { return n.ID == e.ID }) {
		l.Stats.Dup.Add(1)
		return false, "duplicate: already have this event"
	}
	since := now.Add(-laneDay)
	total, byKey, byIP := 0, 0, 0
	byMember := make([]int, len(members))
	for _, n := range l.notes {
		if n.At.Before(since) {
			continue
		}
		total++
		if n.Author == e.PubKey {
			byKey++
		}
		if n.IP == ip {
			byIP++
		}
		for i, m := range members {
			if slices.Contains(n.Mentions, m) {
				byMember[i]++
			}
		}
	}
	if total >= l.Cfg.Total {
		return refuse(&l.Stats.TotalCap, "non-member notes are full for today")
	}
	if byKey >= l.Cfg.PerKey {
		return refuse(&l.Stats.KeyCap, "this key posted its "+strconv.Itoa(l.Cfg.PerKey)+" non-member notes for today")
	}
	if byIP >= l.Cfg.PerIP {
		return refuse(&l.Stats.IPCap, "non-member notes from this address are full for today")
	}
	if slices.Max(byMember) >= l.Cfg.PerMember {
		return refuse(&l.Stats.MemberCap, "this member got enough non-member notes today")
	}
	l.notes = append(l.notes, LaneNote{ID: e.ID, Author: e.PubKey, Mentions: members, IP: ip, At: now})
	l.Stats.Accepted.Add(1)
	l.save() // a lost write only forgets counts and lets the note stay
	return true, ""
}

// Notes is a copy of the notes the lane holds, oldest first.
func (l *Lane) Notes() []LaneNote {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.notes)
}

// Saved marks a lane note as kept by the store and reports whether id is a
// lane note. A note the store refused (a duplicate) was stored by someone
// else, so the lane never deletes it.
func (l *Lane) Saved(id nostr.ID) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.notes) - 1; i >= 0; i-- {
		if l.notes[i].ID == id {
			if l.notes[i].Done {
				return false // the lane's copy is gone: whoever stores it now pays for it
			}
			l.notes[i].Saved = true
			l.save()
			return true
		}
	}
	return false
}

// Claim hands a saved lane note to a member who uploads it again: the note
// leaves the lane, so the sweep never deletes it, and the member pays for
// it from now on. It reports whether id was such a note.
func (l *Lane) Claim(id nostr.ID) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	i := slices.IndexFunc(l.notes, func(n LaneNote) bool { return n.ID == id })
	if i < 0 || !l.notes[i].Saved || l.notes[i].Done {
		return false // not ours to give: a note the store refused was stored by someone else, a done one is gone
	}
	l.notes = slices.Delete(l.notes, i, i+1)
	l.Stats.Claimed.Add(1)
	l.save()
	return true
}

// Sweep ends notes older than Keep: it deletes saved ones whose author is
// still a stranger and leaves the rest. A note whose delete fails stays for
// the next sweep. An ended note's record is kept until it is a day old,
// since the caps count a day of notes however short Keep is. It holds the
// lock throughout, so a member cannot claim a note between the check and
// its delete; a day's notes are few.
func (l *Lane) Sweep(now time.Time, tier func(nostr.PubKey) Tier, del func(nostr.ID) error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []LaneNote
	changed := false
	for _, n := range l.notes {
		age := now.Sub(n.At)
		if age >= l.Cfg.Keep && !n.Done {
			switch {
			case !n.Saved:
			case tier(n.Author) != T3:
				l.Stats.Kept.Add(1)
			default:
				if err := del(n.ID); err != nil {
					out = append(out, n)
					continue
				}
				l.Stats.Deleted.Add(1)
			}
			n.Done, changed = true, true
		}
		if n.Done && age >= laneDay {
			changed = true
			continue
		}
		out = append(out, n)
	}
	if !changed {
		return
	}
	l.notes = out
	l.save()
}
