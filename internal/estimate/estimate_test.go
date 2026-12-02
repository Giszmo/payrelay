package estimate

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/slicestore"
	"fiatjaf.com/nostr/khatru"

	"github.com/Giszmo/payrelay/internal/gate"
)

type world struct {
	t     *testing.T
	store *slicestore.SliceStore
	url   string
	now   time.Time
}

// newWorld is a public relay that gives at most page events per query.
func newWorld(t *testing.T, page int) *world {
	return newWorldWith(t, page, nil)
}

// newWorldWith lets setup change the relay before it serves.
func newWorldWith(t *testing.T, page int, setup func(*khatru.Relay)) *world {
	st := &slicestore.SliceStore{}
	st.Init()
	rl := khatru.NewRelay()
	rl.UseEventstore(st, page)
	if setup != nil {
		setup(rl)
	}
	srv := httptest.NewServer(rl)
	t.Cleanup(srv.Close)
	return &world{t: t, store: st, url: "ws" + strings.TrimPrefix(srv.URL, "http"), now: time.Unix(1_800_000_000, 0)}
}

// post stores an event of sk, age before now, and returns its billed size.
func (w *world) post(sk nostr.SecretKey, kind nostr.Kind, age time.Duration, content string, tags ...nostr.Tag) int64 {
	e := nostr.Event{Kind: kind, CreatedAt: nostr.Timestamp(w.now.Add(-age).Unix()), Content: content, Tags: tags}
	e.Sign(sk)
	if err := w.store.SaveEvent(e); err != nil {
		w.t.Fatal(err)
	}
	return int64(gate.EventSize(e))
}

func (w *world) source() Source {
	return Source{Relays: []string{"ws://127.0.0.1:1", w.url}, Pool: nostr.NewPool(), Now: func() time.Time { return w.now }, PageWait: 3 * time.Second}
}

const day = 24 * time.Hour

func TestEstimateAddsUpWhatAKeyDidInPublic(t *testing.T) {
	w := newWorld(t, 7) // a small page: everything is read in several
	me := nostr.Generate()
	var published int64
	for i := range 40 {
		published += w.post(me, 1, time.Duration(i)*2*day, strings.Repeat("x", 100+i))
	}
	w.post(me, 1, 100*day, "before the window")
	w.post(me, 1, 400*day, "long before")

	// six follows: f0 posts 20 notes in the window, f1 30, ..., f5 nothing
	var follows []nostr.SecretKey
	var feed int64
	tags := nostr.Tags{{"p", "not a key"}, {"p", nostr.GetPublicKey(me).Hex()}} // neither counts
	for i := range 6 {
		f := nostr.Generate()
		follows = append(follows, f)
		tags = append(tags, nostr.Tag{"p", nostr.GetPublicKey(f).Hex()})
		if i == 5 {
			continue
		}
		for j := range 20 + 10*i {
			feed += w.post(f, 1, time.Duration(j)*day, fmt.Sprint("note ", i, j))
		}
		w.post(f, 1, 91*day, "too old to count")
	}
	// the follow list is older than the window, and still the one that counts
	w.post(me, 3, 200*day, "", tags...)
	stranger := nostr.Generate()
	var mentions int64
	for i := range 9 {
		mentions += w.post(stranger, 1, time.Duration(i)*5*day, "hello", nostr.Tag{"p", nostr.GetPublicKey(me).Hex()})
	}
	w.post(stranger, 1, day, "not about me")
	// a stranger's follow list names the key as well, and is no mention
	w.post(stranger, 3, day, "", nostr.Tag{"p", nostr.GetPublicKey(me).Hex()})

	src := w.source()
	src.SmallPage = 1 // this relay's pages are smaller than any real one's: none is taken for the last
	res, err := src.Estimate(context.Background(), nostr.GetPublicKey(me))
	if err != nil {
		t.Fatal(err)
	}
	if res.Days != 90 || res.Relay != w.url {
		t.Errorf("window %d days on %q", res.Days, res.Relay)
	}
	if res.Events != 40 || res.Published != published || res.OwnScaled {
		t.Errorf("own: %d events, %d bytes (scaled %v), want 40 and %d", res.Events, res.Published, res.OwnScaled, published)
	}
	if res.Follows != 6 || res.Sampled != 6 {
		t.Errorf("follows %d, sampled %d, want 6 and 6", res.Follows, res.Sampled)
	}
	// three months of feed and mentions, as one month
	if res.FeedMonth != feed/3 || res.MentionsMonth != mentions/3 {
		t.Errorf("feed %d a month, mentions %d; want %d and %d", res.FeedMonth, res.MentionsMonth, feed/3, mentions/3)
	}
}

// a key that follows more people than are measured, some of whom publish
// more than is read: both are scaled, and come out about right
func TestEstimateScalesFromASample(t *testing.T) {
	w := newWorld(t, 50)
	me := nostr.Generate()
	var tags nostr.Tags
	var size int64
	for i := range 40 {
		f := nostr.Generate()
		tags = append(tags, nostr.Tag{"p", nostr.GetPublicKey(f).Hex()})
		n := 30 // a note every three days
		if i%4 == 0 {
			n = 360 // four a day: more than the 100 that are read
		}
		for j := range n {
			size = w.post(f, 1, time.Duration(j)*90*day/time.Duration(n), "a note of some length")
		}
	}
	w.post(me, 3, day, "", tags...)
	for j := range 700 { // more of its own than the 200 that are read
		w.post(me, 1, time.Duration(j)*90*day/700, "a note of some length")
	}
	s := w.source()
	s.Sample, s.MaxFollow, s.MaxOwn = 20, 100, 200
	res, err := s.Estimate(context.Background(), nostr.GetPublicKey(me))
	if err != nil {
		t.Fatal(err)
	}
	if res.Follows != 40 || res.Sampled != 20 {
		t.Fatalf("follows %d, sampled %d", res.Follows, res.Sampled)
	}
	// 10 follows post 360 and 30 post 30 in 90 days: 4500 notes, 1500 a month.
	// The sample has 5 busy ones on average, so allow for its luck.
	want := float64(1500 * size)
	if got := float64(res.FeedMonth); got < want*0.6 || got > want*1.4 {
		t.Errorf("feed %.0f a month, want about %.0f", got, want)
	}
	// the follow list is among the newest 200 and is scaled with them: a few percent over
	if got, want := float64(res.Published), float64(700*size); !res.OwnScaled || got < want*0.95 || got > want*1.1 {
		t.Errorf("own: %.0f bytes (scaled %v), want about %.0f", got, res.OwnScaled, want)
	}
	if res.MentionsMore {
		t.Error("no mentions, yet more of them than were read")
	}
	// asked again, the same sample gives the same answer
	again, _ := s.Estimate(context.Background(), nostr.GetPublicKey(me))
	if again.FeedMonth != res.FeedMonth {
		t.Errorf("a second estimate differs: %d, then %d", res.FeedMonth, again.FeedMonth)
	}
}

func TestEstimateOfAnUnknownKeyAndWithoutRelays(t *testing.T) {
	w := newWorld(t, 50)
	nobody := nostr.GetPublicKey(nostr.Generate())
	res, err := w.source().Estimate(context.Background(), nobody)
	if err != nil || res.Events != 0 || res.Published != 0 || res.Follows != 0 || res.FeedMonth != 0 || res.MentionsMonth != 0 {
		t.Fatalf("a key nobody knows: %+v, %v", res, err)
	}
	s := w.source()
	s.Relays = []string{"ws://127.0.0.1:1"}
	if _, err := s.Estimate(context.Background(), nobody); err != ErrNoRelay {
		t.Fatalf("no relay: %v", err)
	}
}

// what a member keeps on this relay counts although no public relay has it
func TestEstimateCountsTheLocalStore(t *testing.T) {
	w := newWorld(t, 50)
	me, f := nostr.Generate(), nostr.Generate()
	local := &slicestore.SliceStore{}
	local.Init()
	mk := func(kind nostr.Kind, age time.Duration, content string, tags ...nostr.Tag) nostr.Event {
		e := nostr.Event{Kind: kind, CreatedAt: nostr.Timestamp(w.now.Add(-age).Unix()), Content: content, Tags: tags}
		e.Sign(me)
		return e
	}
	both := mk(1, day, "on both")
	w.store.SaveEvent(both)
	local.SaveEvent(both)
	here := mk(1, 2*day, "only here")
	local.SaveEvent(here)
	local.SaveEvent(mk(3, 3*day, "", nostr.Tag{"p", nostr.GetPublicKey(f).Hex()}))
	there := w.post(me, 1, 4*day, "only there")
	s := w.source()
	s.Local = func(f nostr.Filter) iter.Seq[nostr.Event] { return local.QueryEvents(f, 500) }
	res, err := s.Estimate(context.Background(), nostr.GetPublicKey(me))
	if err != nil {
		t.Fatal(err)
	}
	list := mk(3, 3*day, "", nostr.Tag{"p", nostr.GetPublicKey(f).Hex()})
	want := int64(gate.EventSize(both)+gate.EventSize(here)+gate.EventSize(list)) + there
	if res.Events != 4 || res.Published != want || res.Follows != 1 {
		t.Fatalf("%d events, %d bytes, %d follows; want 4, %d, 1", res.Events, res.Published, res.Follows, want)
	}
}

// a burst of events that tag the key (one thread, one spammer) is counted
// as what was read of it, not as three months of bursts; and a follow's
// busiest hour is not taken for more than a day's worth
func TestEstimateDoesNotScaleABurst(t *testing.T) {
	w := newWorld(t, 50)
	me, f, spammer := nostr.Generate(), nostr.Generate(), nostr.Generate()
	w.post(me, 3, day, "", nostr.Tag{"p", nostr.GetPublicKey(f).Hex()})
	var tagged, note int64
	for i := range 300 { // all within the last five minutes
		tagged = w.post(spammer, 1, time.Duration(i)*time.Second, "buy now", nostr.Tag{"p", nostr.GetPublicKey(me).Hex()})
		note = w.post(f, 1, time.Duration(i)*time.Second, "live from the match")
	}
	s := w.source()
	s.MaxTagged, s.MaxFollow = 100, 100
	res, err := s.Estimate(context.Background(), nostr.GetPublicKey(me))
	if err != nil {
		t.Fatal(err)
	}
	// the 100 that were read all came today: a month has at least those, not a third of them
	if !res.MentionsMore || res.MentionsMonth != 100*tagged {
		t.Errorf("mentions %d a month (more: %v), want the %d read", res.MentionsMonth, res.MentionsMore, 100*tagged)
	}
	// 100 notes read, taken to cover a day: 9,000 in the window, 3,000 a month
	if want := 3000 * note; res.FeedMonth < want-want/100 || res.FeedMonth > want+want/100 {
		t.Errorf("feed %d a month, want %d", res.FeedMonth, want)
	}
}

// more mentions than are read, spread over more than a month: the newest
// are brought down to a month by the time they cover, never up
func TestEstimateOfSteadyMentionsPastTheLimit(t *testing.T) {
	w := newWorld(t, 50)
	me, fan := nostr.Generate(), nostr.Generate()
	var tagged int64
	for i := range 200 { // one every 9.6 hours over 80 days
		tagged = w.post(fan, 7, time.Duration(i)*80*day/200, "+", nostr.Tag{"p", nostr.GetPublicKey(me).Hex()})
	}
	s := w.source()
	s.MaxTagged = 100
	res, err := s.Estimate(context.Background(), nostr.GetPublicKey(me))
	if err != nil {
		t.Fatal(err)
	}
	// the newest 100 cover 39.6 days: 75.8 of them a month
	want := float64(100*tagged) * 30 / 39.6
	if got := float64(res.MentionsMonth); !res.MentionsMore || got < want*0.98 || got > want*1.02 {
		t.Errorf("mentions %.0f a month (more: %v), want about %.0f", got, res.MentionsMore, want)
	}
}

// a relay that answers the first small question and refuses the rest (a
// rate limit) gives no estimate: half an answer would read as a key that
// does nothing, and be kept as that
func TestEstimateFromARelayThatRefusesIsAnError(t *testing.T) {
	refuse := func(what func(nostr.Filter) bool) func(*khatru.Relay) {
		return func(rl *khatru.Relay) {
			rl.OnRequest = func(_ context.Context, f nostr.Filter) (bool, string) {
				if what(f) {
					return true, "rate-limited: slow down"
				}
				return false, ""
			}
		}
	}
	seed := func(w *world) nostr.PubKey {
		me := nostr.Generate()
		var tags nostr.Tags
		for range 6 {
			f := nostr.Generate()
			tags = append(tags, nostr.Tag{"p", nostr.GetPublicKey(f).Hex()})
			w.post(f, 1, day, "a note")
		}
		w.post(me, 3, day, "", tags...)
		w.post(me, 1, day, "mine")
		return nostr.GetPublicKey(me)
	}
	isList := func(f nostr.Filter) bool { return len(f.Kinds) == 1 && f.Kinds[0] == 3 }
	for name, what := range map[string]func(nostr.Filter) bool{
		"everything but the follow list": func(f nostr.Filter) bool { return !isList(f) },
		"what tags the key":              func(f nostr.Filter) bool { return len(f.Tags) > 0 },
	} {
		w := newWorldWith(t, 50, refuse(what))
		res, err := w.source().Estimate(context.Background(), seed(w))
		if !errors.Is(err, ErrIncomplete) {
			t.Errorf("%s refused: %+v, %v; want ErrIncomplete", name, res, err)
		}
	}
	// most of the follows unanswered: the sample says nothing
	n := 0
	w := newWorldWith(t, 50, refuse(func(f nostr.Filter) bool {
		if len(f.Authors) == 1 && len(f.Kinds) == 0 && len(f.Tags) == 0 {
			n++
			return n > 3 // the key itself and two of its six follows get through
		}
		return false
	}))
	s := w.source()
	s.Parallel = 1
	if res, err := s.Estimate(context.Background(), seed(w)); !errors.Is(err, ErrIncomplete) {
		t.Errorf("four of six follows refused: %+v, %v; want ErrIncomplete", res, err)
	}
	// one follow in six unanswered is a smaller sample, not a failure
	n = 0
	w = newWorldWith(t, 50, refuse(func(f nostr.Filter) bool {
		if len(f.Authors) == 1 && len(f.Kinds) == 0 && len(f.Tags) == 0 {
			n++
			return n == 4
		}
		return false
	}))
	s = w.source()
	s.Parallel = 1
	if res, err := s.Estimate(context.Background(), seed(w)); err != nil || res.Sampled != 5 || res.Follows != 6 || res.FeedMonth == 0 {
		t.Errorf("one of six follows refused: %+v, %v", res, err)
	}
}

// a query refused after a first page: with enough read it is scaled from
// what came, with a handful it has failed
func TestEstimateOfAQueryThatBreaksOff(t *testing.T) {
	for _, c := range []struct {
		notes, page int
		fails       bool
	}{{400, 150, false}, {120, 60, true}} {
		n := 0
		w := newWorldWith(t, c.page, func(rl *khatru.Relay) {
			rl.OnRequest = func(_ context.Context, f nostr.Filter) (bool, string) {
				if len(f.Authors) == 1 && len(f.Kinds) == 0 {
					n++
					return n > 1, "rate-limited: slow down"
				}
				return false, ""
			}
		})
		me := nostr.Generate()
		var size int64
		for i := range c.notes {
			size = w.post(me, 1, time.Duration(i)*80*day/time.Duration(c.notes), "a note")
		}
		res, err := w.source().Estimate(context.Background(), nostr.GetPublicKey(me))
		if c.fails {
			if !errors.Is(err, ErrIncomplete) {
				t.Errorf("%d notes read before the refusal: %+v, %v; want ErrIncomplete", c.page, res, err)
			}
			continue
		}
		// 150 of 400 notes over 80 days were read: scaled to the 90, as if it went on like that
		want := float64(int64(c.notes)*size) * 90 / 80
		if got := float64(res.Published); err != nil || !res.OwnScaled || got < want*0.97 || got > want*1.03 {
			t.Errorf("%d notes read before the refusal: %.0f bytes (scaled %v, %v), want about %.0f", c.page, got, res.OwnScaled, err, want)
		}
	}
}
