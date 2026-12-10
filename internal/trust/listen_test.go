package trust

import (
	"context"
	"encoding/json"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore"
	"fiatjaf.com/nostr/eventstore/slicestore"
	"fiatjaf.com/nostr/khatru"
	ws "github.com/coder/websocket"
)

// oneAtATime is a store the test writes to while the relay reads it.
type oneAtATime struct {
	eventstore.Store
	mu sync.Mutex
}

func (o *oneAtATime) QueryEvents(f nostr.Filter, max int) iter.Seq[nostr.Event] {
	o.mu.Lock()
	evs := slices.Collect(o.Store.QueryEvents(f, max))
	o.mu.Unlock()
	return slices.Values(evs)
}

func (o *oneAtATime) SaveEvent(e nostr.Event) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.Store.SaveEvent(e)
}

func (o *oneAtATime) ReplaceEvent(e nostr.Event) ([]nostr.Event, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.Store.ReplaceEvent(e)
}

// listRelay is a relay that notes every filter it is asked with.
type listRelay struct {
	t     *testing.T
	store *oneAtATime
	rl    *khatru.Relay
	srv   *httptest.Server
	url   string

	mu     sync.Mutex
	reqs   []nostr.Filter
	refuse int // so many of the next requests are refused
}

func newListRelay(t *testing.T) *listRelay {
	lr := &listRelay{t: t, store: &oneAtATime{Store: &slicestore.SliceStore{}}}
	lr.store.Init()
	rl := khatru.NewRelay()
	lr.rl = rl
	rl.UseEventstore(lr.store, 500)
	rl.OnRequest = func(_ context.Context, f nostr.Filter) (bool, string) {
		lr.mu.Lock()
		defer lr.mu.Unlock()
		lr.reqs = append(lr.reqs, f)
		if lr.refuse > 0 {
			lr.refuse--
			return true, "rate-limited: slow down"
		}
		return false, ""
	}
	lr.srv = httptest.NewServer(rl)
	t.Cleanup(lr.srv.Close)
	lr.url = "ws" + strings.TrimPrefix(lr.srv.URL, "http")
	return lr
}

// count is how many filters came since the last asked().
func (lr *listRelay) count() int {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	return len(lr.reqs)
}

// asked returns the filters since the last call.
func (lr *listRelay) asked() []nostr.Filter {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	out := lr.reqs
	lr.reqs = nil
	return out
}

// publish sends e as a client would: subscribers hear it.
func (lr *listRelay) publish(e nostr.Event) {
	lr.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := nostr.RelayConnect(ctx, lr.url, nostr.RelayOptions{})
	if err != nil {
		lr.t.Fatal(err)
	}
	defer r.Close()
	if err := r.Publish(ctx, e); err != nil {
		lr.t.Fatal(err)
	}
}

func followList(sk nostr.SecretKey, at nostr.Timestamp, follows ...nostr.PubKey) nostr.Event {
	e := nostr.Event{Kind: 3, CreatedAt: at}
	for _, pk := range follows {
		e.Tags = append(e.Tags, nostr.Tag{"p", pk.Hex()})
	}
	e.Sign(sk)
	return e
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

func authorsOf(fs []nostr.Filter) []nostr.PubKey {
	var out []nostr.PubKey
	for _, f := range fs {
		out = append(out, f.Authors...)
	}
	slices.SortFunc(out, comparePK)
	return out
}

// A changed list arrives over the open subscription, with no new question;
// a new payer is asked about alone; an older list never replaces a newer.
func TestListenerHearsAChangeWithoutAsking(t *testing.T) {
	lr, other := newListRelay(t), newListRelay(t)
	a, b, c := nostr.Generate(), nostr.Generate(), nostr.Generate()
	f := keys(4)
	now := nostr.Now()
	lr.store.SaveEvent(followList(a, now-1000, f[0]))
	lr.store.SaveEvent(followList(c, now-900, f[3]))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := &Listener{Relays: []string{lr.url, other.url, "ws://127.0.0.1:1"}, Again: time.Hour, Margin: 10 * time.Second}
	l.Start(ctx)
	src := Source{Live: l, Timeout: 3 * time.Second}
	ab := []nostr.PubKey{a.Public(), b.Public()}
	slices.SortFunc(ab, comparePK)

	// the first run has a's list although one relay is down, and keeps b's known one
	known := map[nostr.PubKey]nostr.Event{b.Public(): followList(b, now-2000, f[1])}
	t0 := time.Now()
	got := src.Fetch(ctx, ab, known)
	if took := time.Since(t0); took > 2*time.Second {
		t.Errorf("the first run waited %v for a relay that is down", took)
	}
	if len(got) != 2 || got[a.Public()].CreatedAt != now-1000 || got[b.Public()].CreatedAt != now-2000 {
		t.Fatalf("first run: %v", got)
	}
	first := lr.asked()
	if len(first) != 1 || !slices.Equal(authorsOf(first), ab) || first[0].Since != 0 || !slices.Equal(first[0].Kinds, []nostr.Kind{3}) {
		t.Fatalf("first asking: %v", first)
	}

	// a publishes a new list, b its first: both arrive, and nobody asked
	lr.publish(followList(a, now, f[1], f[2]))
	lr.publish(followList(b, now, f[0]))
	eventually(t, "the changed lists arrive", func() bool {
		ls := l.Lists(ab)
		return len(ls) == 2 && ls[0].CreatedAt == now && ls[1].CreatedAt == now
	})
	got = src.Fetch(ctx, ab, known)
	if fs := Follows(got[a.Public()]); len(fs) != 2 || fs[0] != f[1] {
		t.Fatalf("a after the change: %v", fs)
	}
	if again := lr.asked(); len(again) != 0 {
		t.Fatalf("asked again for a change that was pushed: %v", again)
	}
	// an older list of a's reaches the other relay now: heard, and not taken
	heard, _ := l.Heard()
	other.publish(followList(a, now-500, f[3]))
	eventually(t, "the older list is heard", func() bool { n, _ := l.Heard(); return n == heard+1 })
	if ls := l.Lists([]nostr.PubKey{a.Public()}); len(ls) != 1 || ls[0].CreatedAt != now {
		t.Fatalf("an older list replaced a's newer one: %v", ls)
	}

	// c pays: its list is there in the same run, and only c was asked about
	abc := append(slices.Clone(ab), c.Public())
	got = src.Fetch(ctx, abc, known)
	if got[c.Public()].CreatedAt != now-900 {
		t.Fatalf("c's list is not there in the run that first wants it: %v", got[c.Public()])
	}
	third := lr.asked()
	if len(third) != 1 || !slices.Equal(third[0].Authors, []nostr.PubKey{c.Public()}) || third[0].Since != 0 {
		t.Fatalf("asking for the new payer: %v", third)
	}
}

// After a lost connection, and every Again, a relay is asked for the lists
// made since it last answered, less the margin: what was made meanwhile
// arrives, and the lists the job has are not sent again. A new start asks
// the same way, from what was kept.
func TestListenerAsksAgainForWhatIsNew(t *testing.T) {
	lr := newListRelay(t)
	a, b := nostr.Generate(), nostr.Generate()
	f := keys(3)
	now := nostr.Now()
	lr.store.SaveEvent(followList(a, now-1000, f[0]))
	lr.store.SaveEvent(followList(b, now-1000, f[0]))
	state := filepath.Join(t.TempDir(), "heard.json")

	ctx, cancel := context.WithCancel(context.Background())
	l := &Listener{Relays: []string{lr.url}, Again: time.Hour, Margin: 10 * time.Second, StatePath: state, retry: 300 * time.Millisecond}
	l.Start(ctx)
	ab := []nostr.PubKey{a.Public(), b.Public()}
	slices.SortFunc(ab, comparePK)
	l.Want(ctx, ab, nil, 3*time.Second)
	if n, _ := l.Heard(); n != 2 {
		t.Fatalf("%d lists heard at first, want 2", n)
	}
	lr.asked()

	// the connection is lost; while it is, a makes a new list
	lr.rl.DisconnectAll()
	lr.store.ReplaceEvent(followList(a, nostr.Now(), f[1]))
	eventually(t, "asked again after the lost connection", func() bool { return lr.count() > 0 })
	eventually(t, "a's new list arrives", func() bool {
		ls := l.Lists([]nostr.PubKey{a.Public()})
		return len(ls) == 1 && slices.Equal(Follows(ls[0]), []nostr.PubKey{f[1]})
	})
	again := lr.asked()
	if len(again) != 1 || !slices.Equal(authorsOf(again), ab) {
		t.Fatalf("asking after the lost connection: %v", again)
	}
	if s := again[0].Since; s < now-15 || s > now {
		t.Fatalf("asked for lists since %d, want about %d less the 10 s margin", s, now)
	}
	if n, _ := l.Heard(); n != 3 {
		t.Errorf("%d lists heard, want 3: b's unchanged list was sent again", n)
	}
	// the job saves its lists and then what the relays answered for
	l.Lists(ab)
	if err := l.Keep(); err != nil {
		t.Fatal(err)
	}
	cancel()
	time.Sleep(100 * time.Millisecond)

	lr.asked()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	l2 := &Listener{Relays: []string{lr.url}, Again: 300 * time.Millisecond, Margin: 10 * time.Second, StatePath: state}
	l2.Start(ctx2)
	l2.Want(ctx2, ab, nil, 3*time.Second)
	restart := lr.asked()
	if len(restart) != 1 || restart[0].Since == 0 || !slices.Equal(authorsOf(restart), ab) {
		t.Fatalf("asking after a new start: %v", restart)
	}
	if n, _ := l2.Heard(); n != 1 {
		t.Errorf("%d lists heard after a new start, want a's of the last seconds alone", n)
	}
	// and every Again it asks again, the same way
	eventually(t, "asked again", func() bool { return lr.count() >= 2 })
	for _, f := range lr.asked() {
		if f.Since == 0 || !slices.Equal(authorsOf([]nostr.Filter{f}), ab) {
			t.Errorf("asking again: %v", f)
		}
	}
}

// A list made long ago and brought to the relay only now is not found by an
// asking with "since": the asking for everything finds it.
func TestListenerFindsALateOldListWhenItAsksForAll(t *testing.T) {
	lr := newListRelay(t)
	a := nostr.Generate()
	f := keys(2)
	now := nostr.Now()
	lr.store.SaveEvent(followList(a, now-5000, f[0]))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// the time of the last asking for all is kept in whole seconds
	l := &Listener{Relays: []string{lr.url}, Again: 300 * time.Millisecond, All: 3 * time.Second, Margin: 10 * time.Second}
	l.Start(ctx)
	as := []nostr.PubKey{a.Public()}
	l.Want(ctx, as, nil, 3*time.Second)
	lr.store.ReplaceEvent(followList(a, now-1000, f[1])) // not published: no subscriber hears it
	time.Sleep(700 * time.Millisecond)                    // two askings with since
	if got := l.Lists(as); len(got) != 1 || got[0].CreatedAt != now-5000 {
		t.Fatalf("before the asking for all: %v", got)
	}
	lr.asked()
	eventually(t, "the late old list is found", func() bool { return l.Lists(as)[0].CreatedAt == now-1000 })
	// after the asking for all, "since" again
	eventually(t, "since again", func() bool {
		lr.mu.Lock()
		defer lr.mu.Unlock()
		n := len(lr.reqs)
		return n >= 2 && lr.reqs[n-1].Since != 0 && slices.ContainsFunc(lr.reqs, func(f nostr.Filter) bool { return f.Since == 0 })
	})
}

func keptState(t *testing.T, path, url string, since nostr.Timestamp, have ...nostr.PubKey) {
	t.Helper()
	hs := make([]string, len(have))
	for i, pk := range have {
		hs[i] = pk.Hex()
	}
	b, _ := json.Marshal(map[string]any{url: map[string]any{"since": since, "all": since, "have": hs}})
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The job was stopped for ten hours. Its first asking reaches back to when
// the relay last answered, also when the connection is there before the job
// has read whose lists it wants.
func TestListenerAfterALongStop(t *testing.T) {
	lr := newListRelay(t)
	a := nostr.Generate()
	f := keys(1)
	now := nostr.Now()
	lr.store.SaveEvent(followList(a, now-5*3600, f[0])) // made while the job was down
	state := filepath.Join(t.TempDir(), "heard.json")
	keptState(t, state, lr.url, now-10*3600, a.Public())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := &Listener{Relays: []string{lr.url}, StatePath: state}
	l.Start(ctx)
	time.Sleep(700 * time.Millisecond) // the ledger and the lists are read
	if n := lr.count(); n != 0 {
		t.Fatalf("%d askings before the job said whose lists it wants", n)
	}
	as := []nostr.PubKey{a.Public()}
	l.Want(ctx, as, nil, 3*time.Second)
	got := l.Lists(as)
	if len(got) != 1 || got[0].CreatedAt != now-5*3600 {
		t.Fatalf("the list made while the job was down: %v", got)
	}
	if fs := lr.asked(); len(fs) != 1 || fs[0].Since != now-11*3600 {
		t.Fatalf("asked %v, want since ten hours ago less the hour of margin (%d)", fs, now-11*3600)
	}
}

// A payer whose pool ran out is not asked about; when it pays again, the
// relay is asked for everything of it, not for what is new since an asking
// it was not part of.
func TestListenerForgetsAPayerThatLeft(t *testing.T) {
	lr := newListRelay(t)
	a, b := nostr.Generate(), nostr.Generate()
	f := keys(2)
	now := nostr.Now()
	lr.store.SaveEvent(followList(a, now-1000, f[0]))
	lr.store.SaveEvent(followList(b, now-1000, f[0]))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := &Listener{Relays: []string{lr.url}, Again: 300 * time.Millisecond, Margin: 10 * time.Second}
	l.Start(ctx)
	ab := []nostr.PubKey{a.Public(), b.Public()}
	slices.SortFunc(ab, comparePK)
	l.Want(ctx, ab, nil, 3*time.Second)
	// b's pool runs out; two askings pass without it
	l.Want(ctx, []nostr.PubKey{a.Public()}, nil, 3*time.Second)
	lr.asked()
	eventually(t, "two askings without b", func() bool { return lr.count() >= 2 })
	for _, f := range lr.asked() {
		if slices.Contains(f.Authors, b.Public()) {
			t.Fatalf("asked about b, which is not wanted: %v", f)
		}
	}
	// b changes its list (a minute ago, as the relay has it) and pays again
	lr.store.ReplaceEvent(followList(b, now-60, f[1]))
	time.Sleep(400 * time.Millisecond)
	lr.asked()
	l.Want(ctx, ab, nil, 3*time.Second)
	if ls := l.Lists([]nostr.PubKey{b.Public()}); len(ls) != 1 || ls[0].CreatedAt != now-60 {
		t.Fatalf("b's list after it came back: %v", ls)
	}
	var forB []nostr.Filter
	for _, f := range lr.asked() {
		if slices.Equal(f.Authors, []nostr.PubKey{b.Public()}) {
			forB = append(forB, f)
		}
	}
	if len(forB) != 1 || forB[0].Since != 0 {
		t.Fatalf("asking for b when it came back: %v", forB)
	}
}

// What a relay answered for is written down only when the job says its
// lists are saved; and a key the job holds no list of is asked about in
// full whatever was written down.
func TestListenerNotesNothingBeforeTheListsAreSaved(t *testing.T) {
	lr := newListRelay(t)
	a := nostr.Generate()
	f := keys(1)
	now := nostr.Now()
	lr.store.SaveEvent(followList(a, now-5000, f[0]))
	state := filepath.Join(t.TempDir(), "heard.json")
	as := []nostr.PubKey{a.Public()}
	start := func(has func(nostr.PubKey) bool) (*Listener, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		l := &Listener{Relays: []string{lr.url}, StatePath: state}
		l.Start(ctx)
		l.Want(ctx, as, has, 3*time.Second)
		return l, cancel
	}
	// the job hears the list and is killed before it saved anything
	l, stop := start(nil)
	if n, _ := l.Heard(); n != 1 {
		t.Fatalf("%d lists heard, want 1", n)
	}
	stop()
	if _, err := os.Stat(state); err == nil {
		t.Fatal("what the relay answered for was written before the lists were saved")
	}
	lr.asked()
	// the next start asks for everything again, and this time saves
	l, stop = start(nil)
	if fs := lr.asked(); len(fs) != 1 || fs[0].Since != 0 {
		t.Fatalf("asking after a start with nothing kept: %v", fs)
	}
	if got := l.Lists(as); len(got) != 1 {
		t.Fatalf("lists: %v", got)
	}
	if err := l.Keep(); err != nil {
		t.Fatal(err)
	}
	stop()
	// now a start asks with since
	l, stop = start(nil)
	if fs := lr.asked(); len(fs) != 1 || fs[0].Since == 0 {
		t.Fatalf("asking after a start with the answer kept: %v", fs)
	}
	stop()
	// unless the job has lost the list itself
	l, stop = start(func(nostr.PubKey) bool { return false })
	defer stop()
	if fs := lr.asked(); len(fs) != 1 || fs[0].Since != 0 {
		t.Fatalf("asking for a key the job holds no list of: %v", fs)
	}
	if n, _ := l.Heard(); n != 1 {
		t.Fatalf("%d lists heard, want 1", n)
	}
	// and a state file that cannot be read is like none
	stop()
	os.WriteFile(state, []byte(`{"`+lr.url+`": {"since": 17, "have": [`), 0o600)
	lr.asked()
	_, stop = start(nil)
	defer stop()
	if fs := lr.asked(); len(fs) != 1 || fs[0].Since != 0 {
		t.Fatalf("asking after a state file that cannot be read: %v", fs)
	}
}

// A relay that refuses a subscription does not hold the run up, and is
// asked again soon, not in an hour.
func TestListenerAsksAgainSoonWhenRefused(t *testing.T) {
	lr := newListRelay(t)
	a := nostr.Generate()
	f := keys(1)
	lr.store.SaveEvent(followList(a, nostr.Now()-1000, f[0]))
	lr.refuse = 2
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := &Listener{Relays: []string{lr.url}, Redo: 200 * time.Millisecond}
	l.Start(ctx)
	as := []nostr.PubKey{a.Public()}
	t0 := time.Now()
	l.Want(ctx, as, nil, 5*time.Second)
	if took := time.Since(t0); took > 2*time.Second {
		t.Errorf("the run waited %v for a relay that had refused", took)
	}
	if got := l.Lists(as); len(got) != 0 {
		t.Fatalf("a list from a relay that refused: %v", got)
	}
	// refused twice (after 0.2 s and 0.4 s more), answered the third time
	eventually(t, "the list arrives once the relay answers", func() bool { return len(l.Lists(as)) == 1 })
	fs := lr.asked()
	if len(fs) != 3 {
		t.Fatalf("%d askings, want 3", len(fs))
	}
	for _, f := range fs {
		if f.Since != 0 {
			t.Errorf("an asking after a refusal had since: %v", f)
		}
	}
	// answered: the next asking is not before Again
	time.Sleep(time.Second)
	if n := lr.count(); n != 0 {
		t.Errorf("%d askings in the second after the answer", n)
	}
}

// A relay that takes a subscription and never answers it: the run goes on
// without it, and it is asked again.
func TestListenerAsksAgainWhenThereIsNoAnswer(t *testing.T) {
	var mu sync.Mutex
	reqs := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			_, msg, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if strings.HasPrefix(string(msg), `["REQ"`) {
				mu.Lock()
				reqs++
				mu.Unlock()
			}
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := &Listener{Relays: []string{"ws" + strings.TrimPrefix(srv.URL, "http")}, Answer: 300 * time.Millisecond, Redo: 300 * time.Millisecond}
	l.Start(ctx)
	t0 := time.Now()
	l.Want(ctx, keys(1), nil, 5*time.Second)
	if took := time.Since(t0); took > 2*time.Second {
		t.Errorf("the run waited %v for a relay that does not answer", took)
	}
	eventually(t, "asked again", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return reqs >= 3
	})
}

// Payers are asked about 500 to a subscription, and new payers, asked about
// on top, are folded in before the subscriptions of the connection get many.
func TestListenerKeepsTheSubscriptionsFew(t *testing.T) {
	lr := newListRelay(t)
	payers := keys(1100)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := &Listener{Relays: []string{lr.url}}
	l.Start(ctx)
	l.Want(ctx, payers, nil, 5*time.Second)
	first := lr.asked()
	if len(first) != 3 || len(authorsOf(first)) != 1100 {
		t.Fatalf("%d subscriptions for 1100 payers, want 3", len(first))
	}
	for _, f := range first {
		if len(f.Authors) > 500 {
			t.Fatalf("%d authors in one subscription", len(f.Authors))
		}
	}
	for i := range extraAskings + 2 {
		payers = append(payers, keys(1)...)
		l.Want(ctx, payers, nil, 5*time.Second)
		_, subs := lr.rl.Stats()
		if subs > 3+extraAskings {
			t.Fatalf("%d subscriptions open after %d new payers", subs, i+1)
		}
	}
	// 3 for the first 1100 and those asked about on top, 1 for the payer the folding began with, 2 on top since
	eventually(t, "the subscriptions are folded", func() bool { _, subs := lr.rl.Stats(); return subs <= 6 })
	want := slices.Clone(payers)
	slices.SortFunc(want, comparePK)
	eventually(t, "every payer is subscribed", func() bool {
		var as []nostr.PubKey
		for _, f := range lr.rl.GetListeningFilters() {
			as = append(as, f.Authors...)
		}
		slices.SortFunc(as, comparePK)
		return slices.Equal(as, want)
	})
}
