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
	Pool  *nostr.Pool

	Wait time.Duration // per relay (0: 5 s)
	// MaxOwn is how many of the relays a found list writes to are asked for
	// a newer copy of it (0: 8): that is where its owner's client puts one
	// first.
	MaxOwn int
	// MinAnswers is how many outside relays must have answered to the end
	// before a list counts as the newest (0: 2).
	MinAnswers int
	// Outside decides whether a relay named in somebody's list is one to
	// connect to; nil: wss only, and no address of this machine or of a
	// private network.
	Outside func(ctx context.Context, relay string) bool
}

// Found is what a lookup came to.
type Found struct {
	// List is the newest relay list found, nil when there was none.
	List *nostr.Event
	// Asked and Answered count the outside relays asked and those that
	// answered to the end. A relay that did not answer may hold a newer list.
	Asked, Answered int
	// Listed: the list names this relay.
	Listed bool
	// Sure: enough relays answered to take List for the newest one.
	Sure bool
}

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
	var out []string
	for _, t := range e.Tags {
		if len(t) >= 2 && t[0] == "r" {
			out = append(out, t[1])
		}
	}
	return out
}

// writes are the relays the list e writes to: no marker, or "write".
func writes(e nostr.Event) []string {
	var out []string
	for _, t := range e.Tags {
		if len(t) >= 2 && t[0] == "r" && (len(t) == 2 || t[2] == "" || t[2] == "write") {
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

// Find looks for pk's relay list: in the own store, on the lookup relays,
// and then on the relays the list found there writes to, which may hold a
// newer one.
func (f *Finder) Find(ctx context.Context, pk nostr.PubKey) Found {
	var out Found
	filter := nostr.Filter{Kinds: []nostr.Kind{nostr.KindRelayListMetadata}, Authors: []nostr.PubKey{pk}, Limit: 2}
	take := func(e nostr.Event) {
		if e.Kind != nostr.KindRelayListMetadata || e.PubKey != pk || !e.CheckID() || !e.VerifySignature() {
			return // a relay may send anything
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
	round := func(relays []string) {
		var urls []string
		for _, u := range relays {
			n := nostr.NormalizeURL(u)
			if n == "" || asked[n] {
				continue
			}
			asked[n] = true
			urls = append(urls, n)
		}
		// a list is one event
		events, answered := f.ask(ctx, urls, filter, f.wait(), 20)
		out.Asked += len(urls)
		out.Answered += answered
		for _, e := range events {
			take(e)
		}
	}
	round(f.Lookup)
	if out.List != nil {
		var own []string
		for _, u := range writes(*out.List) {
			if len(own) < f.or(f.MaxOwn, 8) && !asked[nostr.NormalizeURL(u)] && f.outside(ctx, u) {
				own = append(own, u)
			}
		}
		round(own)
	}
	out.Sure = out.Answered >= f.or(f.MinAnswers, 2)
	out.Listed = out.List != nil && Lists(*out.List, f.Relay)
	return out
}

// outside reports whether a relay address from somebody's list is one to
// connect to: wss, and no address of this machine or its private network.
func (f *Finder) outside(ctx context.Context, relay string) bool {
	if f.Outside != nil {
		return f.Outside(ctx, relay)
	}
	u, err := url.Parse(nostr.NormalizeURL(relay))
	if err != nil || u.Scheme != "wss" || u.Hostname() == "" {
		return false
	}
	var ips []net.IP
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		ips = []net.IP{ip}
	} else {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, u.Hostname())
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
		if err != nil || len(ips) == 0 {
			return false
		}
	}
	for _, ip := range ips {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
			return false
		}
	}
	return true
}

// ask sends filter to every relay at once and returns what they sent and
// how many answered to the end (EOSE) within wait. Of one relay at most keep
// events are read.
func (f *Finder) ask(ctx context.Context, relays []string, filter nostr.Filter, wait time.Duration, keep int) (events []nostr.Event, answered int) {
	if len(relays) == 0 {
		return nil, 0
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	type answer struct {
		events []nostr.Event
		ok     bool
	}
	got := make(chan answer, len(relays))
	for _, u := range relays {
		go func() {
			var a answer
			defer func() { got <- a }()
			r, err := f.Pool.EnsureRelay(u)
			if err != nil {
				return
			}
			// our own deadline decides: the library's would end a slow
			// answer early and pass it off as complete
			sub, err := r.Subscribe(ctx, filter, nostr.SubscriptionOptions{MaxWaitForEOSE: 2 * wait})
			if err != nil {
				return
			}
			defer sub.Unsub()
			for {
				select {
				case e, ok := <-sub.Events:
					if !ok {
						return
					}
					if len(a.events) < keep { // a relay that sends more than was asked for is not kept forever
						a.events = append(a.events, e)
					}
				case <-sub.EndOfStoredEvents:
					a.ok = true
					return
				case <-sub.ClosedReason:
					return
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	for range relays {
		select {
		case a := <-got:
			if a.ok {
				answered++
				events = append(events, a.events...)
			}
		case <-ctx.Done():
			return events, answered
		}
	}
	return events, answered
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
// did not.
func (f *Finder) Publish(ctx context.Context, cur, signed nostr.Event) (took, failed []string) {
	seen := map[string]bool{nostr.NormalizeURL(f.Relay): true}
	var relays []string
	add := func(u string) {
		if n := nostr.NormalizeURL(u); n != "" && !seen[n] {
			seen[n] = true
			relays = append(relays, n)
		}
	}
	for _, u := range f.Lookup {
		add(u)
	}
	own := 0
	for _, u := range writes(cur) {
		if own < f.or(f.MaxOwn, 8) && !seen[nostr.NormalizeURL(u)] && f.outside(ctx, u) {
			add(u)
			own++
		}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, u := range relays {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, 2*f.wait())
			defer cancel()
			err := func() error {
				r, err := f.Pool.EnsureRelay(u)
				if err != nil {
					return err
				}
				return r.Publish(ctx, signed)
			}()
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed = append(failed, u)
			} else {
				took = append(took, u)
			}
		})
	}
	wg.Wait()
	slices.Sort(took)
	slices.Sort(failed)
	return took, failed
}

// Count asks the lookup relays which keys' relay lists name this relay and
// returns how many keys they know of; ok is false when none answered.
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
		if e.Kind != nostr.KindRelayListMetadata || !e.CheckID() || !e.VerifySignature() {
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
	events, answered := f.ask(ctx, urls, filter, 3*f.wait(), 2*filter.Limit)
	for _, e := range events {
		take(e)
	}
	for _, e := range lists {
		if Lists(e, f.Relay) {
			keys++
		}
	}
	return keys, answered > 0 || f.Local != nil
}
