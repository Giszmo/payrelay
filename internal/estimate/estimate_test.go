package estimate

import (
	"context"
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
	st := &slicestore.SliceStore{}
	st.Init()
	rl := khatru.NewRelay()
	rl.UseEventstore(st, page)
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

	res, err := w.source().Estimate(context.Background(), nostr.GetPublicKey(me))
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
	if !res.MentionsMore || res.MentionsMonth != 100*tagged/3 {
		t.Errorf("mentions %d a month (more: %v), want the %d read, as a month of the window", res.MentionsMonth, res.MentionsMore, 100*tagged/3)
	}
	// 100 notes read, taken to cover a day: 9,000 in the window, 3,000 a month
	if want := 3000 * note; res.FeedMonth < want-want/100 || res.FeedMonth > want+want/100 {
		t.Errorf("feed %d a month, want %d", res.FeedMonth, want)
	}
}
