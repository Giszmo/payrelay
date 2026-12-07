// Package relaylist finds a key's relay list (NIP-65, kind 10002) and helps
// its owner add this relay to it. A relay list is replaceable: whoever
// publishes a new one replaces the old one everywhere. So the only change
// made here is one tag added to the newest list that could be found, and a
// list that could not be found for sure is not touched at all.
package relaylist

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
)

// Finder looks relay lists up.
type Finder struct {
	// Relay is this relay's address as it goes into a list.
	Relay string
	// Lookup are public relays that keep relay lists, asked first.
	Lookup []string
	// Local, when set, is the relay's own store.
	Local func(nostr.Filter) iter.Seq[nostr.Event]

	Wait time.Duration // per relay (0: 5 s)
	// MaxOwn is how many of the relays that lists of a key write to are
	// asked for a newer copy (0: 16): that is where its owner's client puts
	// one first. A list that writes to more is never taken for the newest.
	MaxOwn int
	// MinAnswers is how many lookup relays must have answered to the end
	// before anything is said about a key's list (0: 2).
	MinAnswers int
	// Private lets relays named in a list be at ws:// and at addresses of
	// this machine and of private networks: for tests only.
	Private bool
}

// Found is what a lookup came to.
type Found struct {
	// List is the newest relay list found, nil when there was none.
	List *nostr.Event
	// Asked and Answered count the outside relays asked and those that
	// answered to the end.
	Asked, Answered int
	// Listed: the list names this relay.
	Listed bool
	// Looked: enough lookup relays answered to say what the key's list
	// says, or that it has none.
	Looked bool
	// Sure: List is the key's newest list as far as anybody can tell, so
	// that a list made from it drops nothing. That takes Looked; an answer
	// to the end from every relay that a list found on the way writes to
	// (a newer list is published there first, and a relay that did not
	// answer may hold one); every such relay being one that could be asked;
	// and nothing seen that could not be read, which might have been a
	// newer list: too big, not verifiable, not parseable.
	Sure bool
}

// Lists larger than this are not read: no list of relays needs it, and the
// event is kept in memory for a while. One that large is never built on.
const (
	maxTags  = 500
	maxBytes = 64 << 10
)

func (f *Finder) wait() time.Duration {
	if f.Wait > 0 {
		return f.Wait
	}
	return 5 * time.Second
}

func (f *Finder) or(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// same reports whether two relay addresses name the same relay, however they
// are written (case of the host, a trailing slash).
func same(a, b string) bool {
	na, nb := nostr.NormalizeURL(a), nostr.NormalizeURL(b)
	return na != "" && na == nb
}

// Lists reports whether the relay list e names relay, with any marker.
func Lists(e nostr.Event, relay string) bool {
	for _, t := range e.Tags {
		if len(t) >= 2 && t[0] == "r" && same(t[1], relay) {
			return true
		}
	}
	return false
}

// Relays are the addresses in the relay list e, as written there.
func Relays(e nostr.Event) []string {
	out := []string{}
	for _, t := range e.Tags {
		if len(t) >= 2 && t[0] == "r" {
			out = append(out, t[1])
		}
	}
	return out
}

// writes are the relays the list e writes to: every one that is not marked
// exactly "read". A marker nobody knows is taken for one that writes: a
// relay asked for nothing costs a moment, one not asked may hide a list.
func writes(e nostr.Event) []string {
	var out []string
	for _, t := range e.Tags {
		if len(t) >= 2 && t[0] == "r" && (len(t) == 2 || t[2] != "read") {
			out = append(out, t[1])
		}
	}
	return out
}

// newer reports whether a replaces b as NIP-01 has it: the later one, and
// of two made in the same second the one with the lower id.
func newer(a, b nostr.Event) bool {
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt > b.CreatedAt
	}
	return slices.Compare(a.ID[:], b.ID[:]) < 0
}

// size is roughly what e takes in memory.
func size(e nostr.Event) int {
	n := len(e.Content)
	for _, t := range e.Tags {
		for _, v := range t {
			n += len(v) + 16
		}
	}
	return n
}

// Find looks for pk's relay list: in the own store, on the lookup relays,
// and then on the relays the list found there writes to, which may hold a
// newer one, and on those that one writes to.
func (f *Finder) Find(ctx context.Context, pk nostr.PubKey) Found {
	var out Found
	filter := nostr.Filter{Kinds: []nostr.Kind{nostr.KindRelayListMetadata}, Authors: []nostr.PubKey{pk}, Limit: 2}
	// unread: a relay list of pk was seen that cannot be built on. It may
	// be the newest one, so nothing older may replace it.
	unread := false
	take := func(e nostr.Event) {
		if e.Kind != nostr.KindRelayListMetadata || e.PubKey != pk {
			return // a relay may send anything
		}
		if len(e.Tags) > maxTags || size(e) > maxBytes || !e.CheckID() || !e.VerifySignature() {
			unread = true
			return
		}
		if out.List == nil || newer(e, *out.List) {
			out.List = &e
		}
	}
	if f.Local != nil {
		for e := range f.Local(filter) {
			take(e)
		}
	}
	asked := map[string]bool{nostr.NormalizeURL(f.Relay): true}
	heard := map[string]bool{} // those that answered to the end
	// complete: every relay that had to be asked was asked and answered
	// to the end
	complete := true
	round := func(own bool, relays []string) (answered int) {
		for _, r := range f.ask(ctx, own, relays, filter, f.wait(), 20) {
			out.Asked++
			if r.ok {
				out.Answered++
				answered++
				heard[r.url] = true
			} else if own {
				complete = false // also a relay only an older list wrote to
			}
			if r.odd {
				unread = true
			}
			// also what a relay sent that then did not come to the end
			for _, e := range r.events {
				take(e)
			}
		}
		return answered
	}
	var lookup []string
	for _, u := range f.Lookup {
		if n := nostr.NormalizeURL(u); n != "" && !asked[n] {
			asked[n] = true
			lookup = append(lookup, n)
		}
	}
	out.Looked = round(false, lookup) >= f.or(f.MinAnswers, 2)
	// a newer list found on a list's own relays may write to other relays
	// again; three rounds follow that as far as it is worth
	left := f.or(f.MaxOwn, 16)
	for range 3 {
		if out.List == nil {
			break
		}
		var next []string
		for _, u := range writes(*out.List) {
			if n := nostr.NormalizeURL(u); n != "" && !asked[n] && left > 0 && f.outside(u) {
				asked[n] = true
				next = append(next, n)
				left--
			}
		}
		if len(next) == 0 {
			break
		}
		round(true, next)
	}
	if out.List != nil {
		for _, u := range writes(*out.List) {
			if !same(u, f.Relay) && !heard[nostr.NormalizeURL(u)] {
				complete = false // could not be asked, was one too many, or is a lookup relay that did not answer
			}
		}
	}
	out.Listed = out.List != nil && Lists(*out.List, f.Relay)
	// a lookup that was called off found what it found by then, no more
	out.Looked = out.Looked && ctx.Err() == nil
	out.Sure = out.Looked && complete && !unread
	return out
}

// outside reports whether a relay address from somebody's list is one to
// connect to: wss, and not plainly an address of this machine or of a
// private network. What the name resolves to is checked when connecting.
func (f *Finder) outside(relay string) bool {
	if f.Private {
		return true
	}
	u, err := url.Parse(nostr.NormalizeURL(relay))
	if err != nil || u.Scheme != "wss" || u.Hostname() == "" || strings.EqualFold(u.Hostname(), "localhost") {
		return false
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		return public(ip)
	}
	return true
}

// ask sends filter to every relay at once and returns what each sent.
// Every one is done when wait is over.
func (f *Finder) ask(ctx context.Context, own bool, relays []string, filter nostr.Filter, wait time.Duration, keep int) []reply {
	if len(relays) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	got := make(chan reply, len(relays))
	for _, u := range relays {
		go func() { got <- f.query(ctx, own, u, filter, keep) }()
	}
	out := make([]reply, 0, len(relays))
	for range relays {
		out = append(out, <-got)
	}
	return out
}

// Add is the relay list old with relay added: every tag of old as it was
// and in its order, one more at the end, the same content.
func Add(old nostr.Event, relay string, now nostr.Timestamp) nostr.Event {
	tags := make(nostr.Tags, 0, len(old.Tags)+1)
	for _, t := range old.Tags {
		tags = append(tags, slices.Clone(t))
	}
	return nostr.Event{Kind: nostr.KindRelayListMetadata, PubKey: old.PubKey, Content: old.Content,
		CreatedAt: max(now, old.CreatedAt+1), Tags: append(tags, nostr.Tag{"r", relay})}
}

// Check reports why signed must not replace cur, the newest list found: it
// has to be cur with one tag added that names relay, signed by the same
// key, and nothing else. nil means it takes nothing away.
func Check(cur, signed nostr.Event, relay string, now nostr.Timestamp) error {
	switch {
	case signed.Kind != nostr.KindRelayListMetadata:
		return errors.New("not a relay list (kind 10002)")
	case signed.PubKey != cur.PubKey:
		return errors.New("signed by another key than the list it replaces")
	case !signed.CheckID() || !signed.VerifySignature():
		return errors.New("bad signature")
	case Lists(cur, relay):
		return errors.New("the relay list names this relay already")
	case signed.CreatedAt <= cur.CreatedAt:
		return errors.New("not newer than the relay list it replaces")
	case signed.CreatedAt > now+600:
		return errors.New("dated in the future")
	case signed.Content != cur.Content:
		return errors.New("the content differs from the relay list it replaces")
	case len(signed.Tags) != len(cur.Tags)+1:
		return fmt.Errorf("the relay list it replaces has %d entries, this one %d: only one may be added", len(cur.Tags), len(signed.Tags))
	}
	for i, t := range cur.Tags {
		if !slices.Equal(t, signed.Tags[i]) {
			return fmt.Errorf("entry %d differs from the relay list it replaces", i+1)
		}
	}
	if last := signed.Tags[len(cur.Tags)]; len(last) != 2 || last[0] != "r" || !same(last[1], relay) {
		return errors.New("the added entry does not name this relay")
	}
	return nil
}

// Publish sends the signed list to the lookup relays and to the relays the
// list it replaces writes to, and returns those that took it and those that
// did not say so in time.
func (f *Finder) Publish(ctx context.Context, cur, signed nostr.Event) (took, failed []string) {
	seen := map[string]bool{nostr.NormalizeURL(f.Relay): true}
	type target struct {
		url string
		own bool
	}
	var relays []target
	for _, u := range f.Lookup {
		if n := nostr.NormalizeURL(u); n != "" && !seen[n] {
			seen[n] = true
			relays = append(relays, target{n, false})
		}
	}
	left := f.or(f.MaxOwn, 16)
	for _, u := range writes(cur) {
		if n := nostr.NormalizeURL(u); n != "" && !seen[n] && left > 0 && f.outside(u) {
			seen[n] = true
			relays = append(relays, target{n, true})
			left--
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*f.wait())
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, t := range relays {
		wg.Go(func() {
			ok := f.send(ctx, t.own, t.url, signed)
			mu.Lock()
			defer mu.Unlock()
			if ok {
				took = append(took, t.url)
			} else {
				failed = append(failed, t.url)
			}
		})
	}
	wg.Wait()
	slices.Sort(took)
	slices.Sort(failed)
	return took, failed
}

// Count asks the lookup relays which keys' relay lists name this relay and
// returns how many keys they know of; ok is false when none answered. A key
// that took the relay off its list again still counts while a relay holds
// its older list: no relay sends the newer one for this question.
func (f *Finder) Count(ctx context.Context) (keys int, ok bool) {
	n := strings.TrimSuffix(nostr.NormalizeURL(f.Relay), "/")
	// clients write the address with and without the slash, and a relay
	// matches a tag value letter by letter
	filter := nostr.Filter{Kinds: []nostr.Kind{nostr.KindRelayListMetadata}, Tags: nostr.TagMap{"r": {n, n + "/"}}, Limit: 500}
	var urls []string
	for _, u := range f.Lookup {
		if nu := nostr.NormalizeURL(u); nu != "" {
			urls = append(urls, nu)
		}
	}
	lists := map[nostr.PubKey]nostr.Event{}
	take := func(e nostr.Event) {
		if e.Kind != nostr.KindRelayListMetadata || len(e.Tags) > maxTags || !e.CheckID() || !e.VerifySignature() {
			return
		}
		if old, have := lists[e.PubKey]; !have || newer(e, old) {
			lists[e.PubKey] = e
		}
	}
	if f.Local != nil {
		for e := range f.Local(filter) {
			take(e)
		}
	}
	answered := 0
	for _, r := range f.ask(ctx, false, urls, filter, 3*f.wait(), 2*filter.Limit) {
		if r.ok {
			answered++
		}
		for _, e := range r.events {
			take(e)
		}
	}
	for _, e := range lists {
		if Lists(e, f.Relay) {
			keys++
		}
	}
	return keys, answered > 0 || f.Local != nil
}

// Reads are the relays the list e reads on, where others leave what is
// meant for its owner: every one that is not marked exactly "write".
func Reads(e nostr.Event) []string {
	var out []string
	for _, t := range e.Tags {
		if len(t) >= 2 && t[0] == "r" && (len(t) == 2 || t[2] != "write") {
			out = append(out, t[1])
		}
	}
	return out
}

// Send publishes e to relays that somebody's list names, the first most of
// them, and returns those that said they took it, and how many more may
// hold it without having said so: e went out to them and no answer came in
// time. Like every relay a list names, they are only connected to at public
// addresses, and this relay itself is left out.
func (f *Finder) Send(ctx context.Context, relays []string, e nostr.Event, most int) (took []string, unsure int) {
	seen := map[string]bool{nostr.NormalizeURL(f.Relay): true}
	var urls []string
	for _, u := range relays {
		if n := nostr.NormalizeURL(u); n != "" && !seen[n] && len(urls) < most && f.outside(u) {
			seen[n] = true
			urls = append(urls, n)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*f.wait())
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, u := range urls {
		wg.Go(func() {
			ok, maybe := f.sendTo(ctx, true, u, e)
			mu.Lock()
			defer mu.Unlock()
			if ok {
				took = append(took, u)
			} else if maybe {
				unsure++
			}
		})
	}
	wg.Wait()
	slices.Sort(took)
	return took, unsure
}
