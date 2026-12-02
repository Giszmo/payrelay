// Package estimate looks at what a key did in public over the last months
// and says what that use would come to here: the events it published, which
// it would store, and what the people it follows publish, which it would
// download. It asks public relays, so it sees no private messages and only
// what those relays have.
package estimate

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
)

// Source is where the numbers come from.
type Source struct {
	// Relays are asked in order until one answers: an aggregator first,
	// since it holds most of what anybody's follows publish.
	Relays []string
	Pool   *nostr.Pool
	// Local, when set, is the relay's own store, which knows its members'
	// events and follow lists best.
	Local func(nostr.Filter) iter.Seq[nostr.Event]
	Now   func() time.Time

	Window    time.Duration // how far back to look (0: 90 days)
	Sample    int           // follows measured, the rest scaled from them (0: 25)
	MaxOwn    int           // events of the key itself read at most (0: 3000)
	MaxFollow int           // events read per follow (0: 500)
	MaxTagged int           // events tagging the key read at most (0: 2000)
	Parallel  int           // queries at once (0: 6)
	PageWait  time.Duration // per page (0: 8 s)
	// SmallPage is fewer events than any relay caps a page at, so a page
	// smaller than this, and than what was asked for, is the last one and
	// no further page is asked for to hear so (0: 50).
	SmallPage int
}

// Result is what was found, in bytes over the window unless it says a month.
type Result struct {
	Days int `json:"days"` // the window
	// Events and Published are the key's own events in the window. With
	// OwnScaled they were more than MaxOwn and Published is scaled up from
	// the newest of them.
	Events    int   `json:"events"`
	Published int64 `json:"published_bytes"`
	OwnScaled bool  `json:"published_scaled,omitempty"`
	// Follows is the size of the key's follow list, Sampled how many of
	// them were measured. FeedMonth is what all of them publish in 30 days,
	// scaled from the sample.
	Follows   int   `json:"follows"`
	Sampled   int   `json:"sampled"`
	FeedMonth int64 `json:"feed_bytes_month"`
	// MentionsMonth is the notes, reactions, zaps and messages that tag the
	// key, in 30 days. With
	// MentionsMore there were more than MaxTagged of them and this is the
	// newest only, not scaled: they come in bursts, from one thread or one
	// spammer, and a burst scaled to three months is not what anybody reads.
	MentionsMonth int64  `json:"mention_bytes_month"`
	MentionsMore  bool   `json:"mentions_more,omitempty"`
	Relay         string `json:"relay"` // where it was measured
}

// tagged are the kinds a client fetches as its user's notifications and
// messages: notes, reposts, reactions, comments, zap receipts, direct
// messages and gift wraps. Everybody's follow list tags the key too, and
// nobody downloads those.
var tagged = []nostr.Kind{1, 4, 6, 7, 16, 1059, 1111, 9735}

// Month is 30 days, the billing period.
const Month = 30 * 24 * time.Hour

var ErrNoRelay = errors.New("none of the public relays answered")

// ErrIncomplete: the relay answered some questions and not others. Half an
// answer would read as a key that does little, so there is none.
var ErrIncomplete = errors.New("the public relay did not answer everything")

func (s Source) or(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// Estimate measures pk. It fails only when no relay answers at all; a key
// nobody knows gives a Result of zeros.
func (s Source) Estimate(ctx context.Context, pk nostr.PubKey) (Result, error) {
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	window := s.Window
	if window <= 0 {
		window = 90 * 24 * time.Hour
	}
	since := nostr.Timestamp(now.Add(-window).Unix())
	res := Result{Days: int(window / (24 * time.Hour))}

	var relay *nostr.Relay
	for _, u := range s.Relays {
		r, err := s.Pool.EnsureRelay(u)
		if err != nil {
			continue
		}
		// sizes are all that is read off these events, and checking tens of
		// thousands of signatures for a guess would cost more than it is worth
		r.AssumeValid = true
		// a relay that answers a small question is one to ask the big ones
		if _, _, _, _, err := s.collect(ctx, r, nostr.Filter{Authors: []nostr.PubKey{pk}, Kinds: []nostr.Kind{3}, Since: since}, 1); err == nil {
			relay, res.Relay = r, u
			break
		}
	}
	if relay == nil {
		return res, ErrNoRelay
	}

	// the key's own events: on the public relay and in our own store
	// a relay that answered the small question and refuses this one (a rate
	// limit, a dropped connection) must not pass for a key that did nothing
	own, _, oldest, scaled, err := s.collect(ctx, relay, nostr.Filter{Authors: []nostr.PubKey{pk}, Since: since}, s.or(s.MaxOwn, 3000))
	if err != nil {
		return res, fmt.Errorf("%w: its own events: %v", ErrIncomplete, err)
	}
	var list nostr.Event // the newest follow list, which may be older than the window
	if s.Local != nil {
		n := 0
		for e := range s.Local(nostr.Filter{Authors: []nostr.PubKey{pk}, Since: since, Limit: s.or(s.MaxOwn, 3000)}) {
			if !scaled || e.CreatedAt >= oldest { // within what the public relay covered
				own[e.ID] = gate.EventSize(e)
			}
			if n++; n >= s.or(s.MaxOwn, 3000) {
				break
			}
		}
		for e := range s.Local(nostr.Filter{Authors: []nostr.PubKey{pk}, Kinds: []nostr.Kind{3}, Limit: 1}) {
			list = e
		}
	}
	for _, size := range own {
		res.Published += int64(size)
	}
	res.Events = len(own)
	if scaled {
		res.OwnScaled = true
		res.Published = int64(float64(res.Published) * stretch(now, since, oldest))
	}

	lctx, cancel := context.WithTimeout(ctx, s.wait())
	for re := range s.Pool.FetchMany(lctx, s.Relays, nostr.Filter{Authors: []nostr.PubKey{pk}, Kinds: []nostr.Kind{3}, Limit: 1}, nostr.SubscriptionOptions{}) {
		if re.Event.PubKey == pk && re.Event.Kind == 3 && re.Event.CreatedAt > list.CreatedAt {
			list = re.Event
		}
	}
	cancel()
	follows := map[nostr.PubKey]bool{}
	for t := range list.Tags.FindAll("p") {
		if f, err := nostr.PubKeyFromHex(t[1]); err == nil && f != pk {
			follows[f] = true
		}
	}
	res.Follows = len(follows)

	// a sample of the follows, the same one each time the key is asked about
	all := make([]nostr.PubKey, 0, len(follows))
	for f := range follows {
		all = append(all, f)
	}
	slices.SortFunc(all, func(a, b nostr.PubKey) int { return slices.Compare(a[:], b[:]) })
	rng := rand.New(rand.NewPCG(uint64(pk[0])<<56|uint64(pk[1])<<48|uint64(pk[2])<<40|uint64(pk[3])<<32|uint64(pk[4])<<24|uint64(pk[5])<<16|uint64(pk[6])<<8|uint64(pk[7]), 1))
	rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	sample := all[:min(len(all), s.or(s.Sample, 25))]

	var mu sync.Mutex
	var wg sync.WaitGroup
	var feed float64 // bytes over the window
	var tagErr error
	sem := make(chan struct{}, s.or(s.Parallel, 6))
	run := func(f nostr.Filter, max int, add func(bytes int64, cut bool, oldest nostr.Timestamp, err error)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			_, b, oldest, cut, err := s.collect(ctx, relay, f, max)
			mu.Lock()
			add(b, cut, oldest, err)
			mu.Unlock()
		}()
	}
	for _, f := range sample {
		run(nostr.Filter{Authors: []nostr.PubKey{f}, Since: since}, s.or(s.MaxFollow, 500), func(b int64, cut bool, oldest nostr.Timestamp, err error) {
			if err != nil {
				return // not in the sample
			}
			res.Sampled++
			if cut {
				feed += float64(b) * stretch(now, since, oldest)
			} else {
				feed += float64(b)
			}
		})
	}
	perMonth := float64(Month) / float64(window)
	run(nostr.Filter{Tags: nostr.TagMap{"p": {pk.Hex()}}, Kinds: tagged, Since: since}, s.or(s.MaxTagged, 2000), func(b int64, cut bool, oldest nostr.Timestamp, err error) {
		tagErr = err
		res.MentionsMore = cut
		res.MentionsMonth = int64(float64(b) * perMonth)
		// more than were read: not scaled up, and not shrunk either. The
		// newest that were read are a month's worth unless they took
		// longer than a month to arrive.
		if covered := now.Unix() - int64(oldest); cut {
			res.MentionsMonth = int64(float64(b) * min(float64(Month/time.Second)/float64(max(covered, 1)), 1))
		}
	})
	wg.Wait()
	if tagErr != nil {
		return res, fmt.Errorf("%w: what tags it: %v", ErrIncomplete, tagErr)
	}
	// a sample of which most went unanswered says nothing about the rest
	if res.Sampled*2 < len(sample) {
		return res, fmt.Errorf("%w: %d of %d follows answered for", ErrIncomplete, res.Sampled, len(sample))
	}
	if res.Sampled > 0 {
		res.FeedMonth = int64(feed / float64(res.Sampled) * float64(len(all)) * perMonth)
	}
	return res, nil
}

func (s Source) wait() time.Duration {
	if s.PageWait > 0 {
		return s.PageWait
	}
	return 8 * time.Second
}

// enough is how many events a query that broke off must have brought for
// them to be scaled to the window; with fewer it has failed.
const enough = 100

// stretch is the factor that scales events read back to oldest up to the
// whole window since since: whoever publishes more than is read does so
// steadily enough for it. What was read counts as covering a day at least,
// so that one busy hour is not taken for three months of them.
func stretch(now time.Time, since, oldest nostr.Timestamp) float64 {
	covered := max(now.Unix()-int64(oldest), 86400)
	return max(float64(now.Unix()-int64(since))/float64(covered), 1)
}

// collect pages through f on r, newest first, until the relay has no more
// or max events were read. Whatever limit the relay applies, a page that
// brings nothing new ends it, and so does one too small to have been cut
// short by the relay. cut reports that older events were left unread: max
// was reached, or a page broke off (it did not come in time, the relay
// refused it, the connection ended) after enough events to scale from. A
// query that broke off before that is an error, not a key with few events.
func (s Source) collect(ctx context.Context, r *nostr.Relay, f nostr.Filter, max int) (seen map[nostr.ID]int, bytes int64, oldest nostr.Timestamp, cut bool, err error) {
	seen = map[nostr.ID]int{}
	f.Limit = min(max, 500)
	for {
		pctx, cancel := context.WithTimeout(ctx, s.wait())
		// our own deadline decides: the library's would end a slow page early
		// and pass it off as complete
		sub, serr := r.Subscribe(pctx, f, nostr.SubscriptionOptions{MaxWaitForEOSE: 2 * s.wait()})
		if serr != nil {
			cancel()
			return seen, bytes, oldest, false, serr
		}
		var page []nostr.Event
		var broke error // the page did not end with the relay saying that was all
		for done := false; !done; {
			select {
			case e, ok := <-sub.Events:
				if !ok {
					done, broke = true, errors.New("the connection ended")
					break
				}
				page = append(page, e)
				if len(page) > 2*f.Limit+10 { // a relay that ignores the limit is not read for as long as it sends
					done, broke = true, errors.New("the relay ignores the limit")
				}
			case <-sub.EndOfStoredEvents:
				done = true
			case reason := <-sub.ClosedReason:
				done, broke = true, fmt.Errorf("refused: %s", reason)
			case <-pctx.Done():
				done, broke = true, context.DeadlineExceeded
			}
		}
		sub.Unsub()
		cancel()
		// the library hands events over in no particular order: newest
		// first, so that the ones counted up to max are the newest
		slices.SortFunc(page, func(a, b nostr.Event) int {
			if a.CreatedAt != b.CreatedAt {
				return int(b.CreatedAt - a.CreatedAt)
			}
			return slices.Compare(a.ID[:], b.ID[:])
		})
		fresh := 0
		for _, e := range page {
			if _, dup := seen[e.ID]; dup || len(seen) >= max {
				continue
			}
			size := gate.EventSize(e)
			seen[e.ID] = size
			bytes += int64(size)
			fresh++
			// only counted events: one past max must not stretch the
			// time the counted ones are taken to cover
			if oldest == 0 || e.CreatedAt < oldest {
				oldest = e.CreatedAt
			}
		}
		switch {
		case broke != nil && len(seen) < enough:
			// too little to scale from: one note read before a refusal is
			// not a rate
			return seen, bytes, oldest, false, broke
		case broke != nil:
			return seen, bytes, oldest, true, nil // what came counts, for the time it covers
		case len(page) == 0 || fresh == 0 || len(seen) >= max:
			return seen, bytes, oldest, len(seen) >= max, nil
		case len(page) < f.Limit && len(page) < s.or(s.SmallPage, 50):
			// fewer than was asked for, and fewer than any relay's own
			// limit: that was all, and asking again to hear so is a query
			// the relay can do without
			return seen, bytes, oldest, false, nil
		}
		f.Until = oldest // inclusive: the ids seen drop the overlap
	}
}
