package billing

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
)

// renewLedger is a test ledger as the relay runs it: 1000 units paid are 500
// for the payer and a part of 500 for its follows that starts over every
// month, and few follows share a pool evenly.
func renewLedger() (*Ledger, *time.Time, *[]lapse) {
	l, now, lapsed := lifeLedger()
	l.PoolRenews, l.EvenSplit = true, true
	l.Renewed = func(pk nostr.PubKey, p PoolPart) { *lapsed = append(*lapsed, lapse{pk, p, true}) }
	return l, now, lapsed
}

// follows makes n keys and has sp sponsor all of them.
func followers(l *Ledger, sp nostr.PubKey, n int) []nostr.PubKey {
	fs := make([]nostr.PubKey, n)
	s := Sponsors{}
	for i := range fs {
		fs[i] = key()
		s[fs[i]] = []nostr.PubKey{sp}
	}
	l.SetSponsors(s)
	return fs
}

// Leo's rule: a tenth each, and more when the member follows fewer than
// ten: then they share the pool evenly
func TestFewFollowsShareThePoolEvenly(t *testing.T) {
	for _, c := range []struct {
		follows int
		room    int64
	}{{1, 500_000}, {2, 250_000}, {3, 166_666}, {9, 55_555}, {10, 50_000}, {11, 50_000}, {20, 50_000}} {
		l, _, _ := renewLedger()
		alice := key()
		l.Credit(alice, 1_000_000)
		fs := followers(l, alice, c.follows)
		for _, f := range fs {
			if _, room := l.SponsorsOf(f); room != c.room {
				t.Fatalf("%d follows: room %d, want %d", c.follows, room, c.room)
			}
		}
		// and it can be drawn, to the millisat
		use := (c.room/10 + 1) * 10 // queries cost 10 each
		queries(l, fs[0], use)
		cs := l.Flush()
		if len(cs) != 1 || cs[0].Paid[alice] != c.room || cs[0].Unpaid != use-c.room {
			t.Fatalf("%d follows: %+v", c.follows, cs)
		}
		if l.Tier(fs[0]) != gate.T3 {
			t.Fatalf("%d follows: a follow that drew its share is still let in", c.follows)
		}
	}
}

// Leo's rule of 2026-12-09: on a list the member made, a key gets a tenth
// however short the list is, so that a pool cannot be handed to one key. The
// trust job says whose keys are from a list, and the relay knows of a list
// before the job does and of its end before the job does.
func TestKeysOfAChosenListGetATenthEach(t *testing.T) {
	for _, n := range []int{1, 2, 9, 10, 20} {
		l, _, _ := renewLedger()
		alice := key()
		l.Credit(alice, 1_000_000)
		fs := followers(l, alice, n)
		even := max(int64(50_000), 500_000/int64(n))
		room := func() int64 { _, r := l.SponsorsOf(fs[0]); return r }
		if room() != even {
			t.Fatalf("%d follows: room %d, want %d", n, room(), even)
		}
		// the job's run that named the keys says they are from a list
		s := Sponsors{}
		for _, f := range fs {
			s[f] = []nostr.PubKey{alice}
		}
		l.SetSponsoring(s, map[nostr.PubKey]bool{alice: true})
		if room() != 50_000 {
			t.Fatalf("%d keys on a list: room %d", n, room())
		}
		// and it is all that can be drawn
		queries(l, fs[0], 60_000)
		if cs := l.Flush(); len(cs) != 1 || cs[0].Paid[alice] != 50_000 || cs[0].Unpaid != 10_000 {
			t.Fatalf("%d keys on a list: %+v", n, cs)
		}
		// somebody else's list changes nothing for alice's follows
		l.SetSponsoring(s, map[nostr.PubKey]bool{key(): true})
		if _, r := l.SponsorsOf(fs[n-1]); n > 1 && r != even {
			t.Fatalf("%d follows, another member's list: room %d, want %d", n, r, even)
		}
		// the relay's own word counts as well: a list the job has not read
		// yet, or one that was removed while its keys are still sponsored
		live := false
		l.SetListed(func(sp nostr.PubKey) bool { return live && sp == alice })
		if _, r := l.SponsorsOf(fs[n-1]); n > 1 && r != even {
			t.Fatalf("%d follows, no list: room %d, want %d", n, r, even)
		}
		live = true
		if _, r := l.SponsorsOf(fs[n-1]); n > 1 && r != 50_000 {
			t.Fatalf("%d keys, a list the relay knows of: room %d", n, r)
		}
	}
}

func TestWithoutEvenSplitFewFollowsGetATenthEach(t *testing.T) {
	l, _, _ := renewLedger()
	l.EvenSplit = false
	alice := key()
	l.Credit(alice, 1_000_000)
	for _, f := range followers(l, alice, 2) {
		if _, room := l.SponsorsOf(f); room != 50_000 {
			t.Fatalf("room %d", room)
		}
	}
}

// the same holds for a pool without a life
func TestFewFollowsShareAPoolWithoutALifeEvenly(t *testing.T) {
	l, _, _ := renewLedger()
	l.PoolLife = 0
	alice := key()
	l.Credit(alice, 1_000_000)
	fs := followers(l, alice, 4)
	if _, room := l.SponsorsOf(fs[0]); room != 125_000 {
		t.Fatalf("room %d", room)
	}
	queries(l, fs[0], 200_000)
	if cs := l.Flush(); cs[0].Paid[alice] != 125_000 || cs[0].Unpaid != 75_000 {
		t.Fatalf("%+v", cs[0])
	}
	if a, _ := l.Account(alice); a.Pool != 375_000 || len(a.Parts) != 0 {
		t.Fatalf("a pool without a life was touched: %+v", a)
	}
}

// with nobody followed the pool is a pool with no takers: it stays, and it
// is there when somebody is followed
func TestPoolWithNoFollowsWaits(t *testing.T) {
	l, now, lapsed := renewLedger()
	alice, stranger := key(), key()
	l.Credit(alice, 1_000_000)
	l.SetSponsors(Sponsors{})
	if l.Tier(stranger) != gate.T3 {
		t.Fatal("a stranger is let in on a pool nobody is followed for")
	}
	*now = now.Add(3*month + time.Hour)
	l.Flush()
	a, _ := l.Account(alice)
	if a.PoolLeft(*now) != 500_000 || a.Lapsed != 0 || len(a.Parts) != 1 || a.Parts[0].In != 500_000 {
		t.Fatalf("three months with no takers: %+v", a)
	}
	for _, x := range *lapsed {
		if !x.renewed {
			t.Fatalf("something went to the relay: %+v", x)
		}
	}
	f := followers(l, alice, 1)[0]
	if _, room := l.SponsorsOf(f); room != 500_000 {
		t.Fatalf("room of the first follow: %d", room)
	}
}

// the payer in its own list and a key named twice do not count as follows
func TestFollowsAreCountedOnce(t *testing.T) {
	l, _, _ := renewLedger()
	alice, f1, f2 := key(), key(), key()
	l.Credit(alice, 1_000_000)
	l.SetSponsors(Sponsors{f1: {alice, alice}, f2: {alice}, alice: {alice}})
	if _, room := l.SponsorsOf(f1); room != 250_000 {
		t.Fatalf("room %d: two follows share the pool", room)
	}
	if _, room := l.SponsorsOf(alice); room != 0 {
		t.Fatalf("the payer draws on its own pool: %d", room)
	}
}

// a member that follows more keys later gives each the smaller share from
// then on: who drew more than that before draws nothing more, and nothing
// is taken back
func TestMoreFollowsLaterShrinkTheShare(t *testing.T) {
	l, _, _ := renewLedger()
	alice := key()
	l.Credit(alice, 1_000_000)
	fs := followers(l, alice, 2)
	queries(l, fs[0], 200_000)
	l.Flush()
	s := Sponsors{fs[0]: {alice}, fs[1]: {alice}}
	for range 18 {
		s[key()] = []nostr.PubKey{alice}
	}
	l.SetSponsors(s)
	if _, room := l.SponsorsOf(fs[0]); room != 0 {
		t.Fatalf("room of the one that drew 200 of 500 with twenty follows: %d", room)
	}
	if _, room := l.SponsorsOf(fs[1]); room != 50_000 {
		t.Fatalf("room of the other: %d", room)
	}
	if a, _ := l.Account(alice); a.Parts[0].Left != 300_000 {
		t.Fatalf("pool %+v", a.Parts)
	}
}

// Leo's example: twenty follows, five of them use the relay. They draw
// their tenth in the first month, and when the month is over they can draw
// a tenth of what is left again, and nothing went to the relay.
func TestPartStartsOverWithWhatIsLeft(t *testing.T) {
	l, now, lapsed := renewLedger()
	alice := key()
	start := *now
	l.Credit(alice, 1_000_000)
	fs := followers(l, alice, 20)
	users := fs[:5]
	left := int64(500_000)
	for m := range 3 {
		share := left / 10
		for _, u := range users {
			if _, room := l.SponsorsOf(u); room != share {
				t.Fatalf("month %d: room %d, want %d", m, room, share)
			}
			queries(l, u, share+1000)
		}
		for _, c := range l.Flush() {
			if c.Paid[alice] != share || c.Unpaid != 1000 {
				t.Fatalf("month %d: %+v", m, c)
			}
		}
		left -= 5 * share
		for _, u := range users {
			if l.Tier(u) != gate.T3 {
				t.Fatalf("month %d: a user that drew its share is still let in", m)
			}
		}
		if l.Tier(fs[7]) != gate.T2 {
			t.Fatalf("month %d: a follow that drew nothing is not let in", m)
		}
		// a second before the end nothing has changed
		*now = start.Add(time.Duration(m+1)*month - time.Second)
		*lapsed = (*lapsed)[:0]
		if l.Flush(); len(*lapsed) != 0 || l.Tier(users[0]) != gate.T3 {
			t.Fatalf("month %d: started over early: %+v", m, *lapsed)
		}
		*now = start.Add(time.Duration(m+1) * month)
		l.Flush()
		a, _ := l.Account(alice)
		if len(a.Parts) != 1 {
			t.Fatalf("month %d: parts %+v", m, a.Parts)
		}
		p := a.Parts[0]
		if p.In != left || p.Left != left || len(p.By) != 0 || p.ToRelay ||
			p.At != start.Add(time.Duration(m+1)*month).Unix() || p.Ends != start.Add(time.Duration(m+2)*month).Unix() {
			t.Fatalf("month %d: the part that started over: %+v, want %d in it", m, p, left)
		}
		if len(*lapsed) != 1 || !(*lapsed)[0].renewed || (*lapsed)[0].pk != alice || (*lapsed)[0].part.Left != left {
			t.Fatalf("month %d: told %+v", m, *lapsed)
		}
		// nothing went to the relay, and nothing looks like a new payment
		if a.Lapsed != 0 || a.PartsIn != 500_000 || a.PoolPutIn() != 500_000 || l.PutIn(alice) != 500_000 || a.Balance != 500_000 {
			t.Fatalf("month %d: %+v", m, a)
		}
	}
	if left != 62_500 {
		t.Fatalf("left after three months: %d", left)
	}
}

// a relay that was away for more than one life starts the part over once,
// in step with its payment
func TestPartStartsOverInStepAfterALongSleep(t *testing.T) {
	l, now, _ := renewLedger()
	alice := key()
	start := *now
	l.Credit(alice, 1_000_000)
	f := followers(l, alice, 20)[0]
	queries(l, f, 50_000)
	l.Flush()
	*now = start.Add(2*month + 12*24*time.Hour)
	l.Flush()
	a, _ := l.Account(alice)
	if len(a.Parts) != 1 || a.Parts[0].At != start.Add(2*month).Unix() || a.Parts[0].Ends != start.Add(3*month).Unix() || a.Parts[0].In != 450_000 || a.Parts[0].Left != 450_000 {
		t.Fatalf("parts %+v", a.Parts)
	}
	if _, room := l.SponsorsOf(f); room != 45_000 {
		t.Fatalf("room %d", room)
	}
	// exactly at an end: the new life begins there
	*now = start.Add(3 * month)
	l.Flush()
	if a, _ = l.Account(alice); a.Parts[0].At != start.Add(3*month).Unix() || a.Parts[0].Ends != start.Add(4*month).Unix() {
		t.Fatalf("at the end: %+v", a.Parts)
	}
}

func TestEmptyPartDoesNotStartOver(t *testing.T) {
	l, now, lapsed := renewLedger()
	alice := key()
	l.Credit(alice, 1_000_000)
	f := followers(l, alice, 1)[0]
	queries(l, f, 500_000)
	l.Flush()
	*now = now.Add(month)
	l.Flush()
	if a, _ := l.Account(alice); len(a.Parts) != 0 || a.Lapsed != 0 || len(*lapsed) != 0 {
		t.Fatalf("%+v, told %+v", a, *lapsed)
	}
	if l.Tier(f) != gate.T3 {
		t.Fatal("let in on an empty pool")
	}
}

// what happens at a part's end is set when it is paid: the setting of a
// later day does not change it, either way
func TestWhatHappensAtTheEndIsSetWhenItIsPaid(t *testing.T) {
	l, now, lapsed := renewLedger()
	alice, bob := key(), key()
	l.Credit(alice, 1_000_000) // starts over
	l.PoolRenews = false
	l.Credit(bob, 1_000_000) // goes to the relay
	l.PoolRenews = true
	l.SetSponsors(Sponsors{key(): {alice, bob}})
	*now = now.Add(month)
	l.PoolRenews = false
	l.Flush()
	a, _ := l.Account(alice)
	b, _ := l.Account(bob)
	if len(a.Parts) != 1 || a.Parts[0].Left != 500_000 || a.Lapsed != 0 {
		t.Fatalf("paid to start over: %+v", a)
	}
	if len(b.Parts) != 0 || b.Lapsed != 500_000 {
		t.Fatalf("paid to end: %+v", b)
	}
	if len(*lapsed) != 2 {
		t.Fatalf("told %+v", *lapsed)
	}
	for _, x := range *lapsed {
		if x.renewed != (x.pk == alice) {
			t.Fatalf("told %+v", x)
		}
	}
	// and the one that starts over goes on doing so
	*now = now.Add(month)
	l.Flush()
	if a, _ = l.Account(alice); len(a.Parts) != 1 || a.Parts[0].Left != 500_000 || a.Lapsed != 0 {
		t.Fatalf("a month later: %+v", a)
	}
}

// a pool from before pools had a life is taken over as it is: nobody's
// share changes until a month is over, counted from the takeover, and then
// it starts over like the rest
func TestPoolWithoutALifeIsTakenOver(t *testing.T) {
	l, now, lapsed := renewLedger()
	l.PoolLife, l.PoolRenews = 0, false
	alice := key()
	paid := *now
	l.Credit(alice, 1_000_000)
	fs := followers(l, alice, 20)
	queries(l, fs[0], 30_000)
	queries(l, fs[1], 50_000)
	l.Flush()
	*now = paid.Add(5 * 24 * time.Hour)

	// a life alone takes nothing over, nor does starting over without a life
	l.PoolLife = month
	l.Flush()
	l.PoolLife, l.PoolRenews = 0, true
	l.Flush()
	if a, _ := l.Account(alice); a.Pool != 420_000 || len(a.Parts) != 0 {
		t.Fatalf("taken over too early: %+v", a)
	}

	l.PoolLife = month
	l.Flush()
	taken := *now
	a, _ := l.Account(alice)
	// the measure moved with the money, and what was put in is what it was
	if a.Pool != 0 || a.PoolIn != 0 || a.PartsIn != 500_000 || a.PoolPutIn() != 500_000 || l.PutIn(alice) != 500_000 || a.Lapsed != 0 || len(a.Parts) != 1 {
		t.Fatalf("taken over: %+v", a)
	}
	p := a.Parts[0]
	if p.In != 500_000 || p.Left != 420_000 || p.ToRelay || p.At != taken.Unix() || p.Ends != taken.Add(month).Unix() ||
		len(p.By) != 2 || p.By[fs[0].Hex()] != 30_000 || p.By[fs[1].Hex()] != 50_000 {
		t.Fatalf("the part: %+v", p)
	}
	if a.PoolLeft(*now) != 420_000 {
		t.Fatalf("left %d", a.PoolLeft(*now))
	}
	for i, want := range []int64{20_000, 0, 50_000} {
		if _, room := l.SponsorsOf(fs[i]); room != want {
			t.Fatalf("follow %d: room %d, want %d", i, room, want)
		}
	}
	if l.Tier(fs[1]) != gate.T3 || l.Tier(fs[0]) != gate.T2 {
		t.Fatal("tiers changed by the takeover")
	}
	// what a follow drew is a draw on a part now, and it still counts as sponsored
	if fa, _ := l.Account(fs[0]); len(fa.From) != 0 || fa.FromParts != 30_000 || !l.wasSponsored(fs[0]) {
		t.Fatalf("what was drawn before: %+v", fa)
	}
	// a second flush takes nothing over twice
	l.Flush()
	if a, _ = l.Account(alice); len(a.Parts) != 1 || a.Parts[0].Left != 420_000 {
		t.Fatalf("second flush: %+v", a)
	}
	// draws go on against the same caps
	queries(l, fs[0], 25_000)
	if cs := l.Flush(); cs[0].Paid[alice] != 20_000 || cs[0].Unpaid != 5_000 {
		t.Fatalf("%+v", cs[0])
	}
	// when its month is over, what is left starts over for everybody
	*now = taken.Add(month)
	*lapsed = (*lapsed)[:0]
	l.Flush()
	a, _ = l.Account(alice)
	if len(a.Parts) != 1 || a.Parts[0].In != 400_000 || a.Parts[0].Left != 400_000 || len(a.Parts[0].By) != 0 || a.Lapsed != 0 || a.PoolPutIn() != 500_000 {
		t.Fatalf("after its month: %+v", a)
	}
	for i := range 3 {
		if _, room := l.SponsorsOf(fs[i]); room != 40_000 {
			t.Fatalf("follow %d: room %d after the start over", i, room)
		}
	}
	if len(*lapsed) != 1 || !(*lapsed)[0].renewed {
		t.Fatalf("told %+v", *lapsed)
	}
	// a top-up now starts it over once more, with the top-up's share in it
	queries(l, fs[2], 40_000)
	l.Flush()
	*now = now.Add(24 * time.Hour)
	l.Credit(alice, 200_000)
	a, _ = l.Account(alice)
	if len(a.Parts) != 1 || a.Pool != 0 || a.PoolPutIn() != 600_000 || a.PartsIn != 600_000 {
		t.Fatalf("after a top-up: %+v", a)
	}
	if p := a.Parts[0]; p.In != 460_000 || p.Left != 460_000 || len(p.By) != 0 || p.At != now.Unix() || p.Ends != now.Add(month).Unix() {
		t.Fatalf("the pool after a top-up: %+v", p)
	}
}

// nothing a takeover writes ends before a whole life went by, however long
// ago the pool was paid: a binary from before parts started over, put back
// in that time, finds no part whose end it would take for the relay
func TestTakeoverCountsFromTheTakeover(t *testing.T) {
	l, now, lapsed := renewLedger()
	l.PoolLife, l.PoolRenews = 0, false
	alice, bob := key(), key()
	paid := *now
	l.Credit(alice, 1_000_000)
	l.Credit(bob, 1_000_000)
	f := key()
	s := Sponsors{f: {alice, bob}}
	for range 19 {
		s[key()] = []nostr.PubKey{alice, bob}
	}
	l.SetSponsors(s)
	queries(l, f, 100_000) // its tenth of both
	l.Flush()
	l.mu.Lock()
	l.accounts[bob].Payments = Days{} // as after a migration by hand
	l.mu.Unlock()
	*now = paid.Add(month + 36*time.Hour)
	l.PoolLife, l.PoolRenews = month, true
	l.Flush()
	for _, pk := range []nostr.PubKey{alice, bob} {
		a, _ := l.Account(pk)
		if len(a.Parts) != 1 || a.Parts[0].At != now.Unix() || a.Parts[0].Ends != now.Add(month).Unix() || a.Parts[0].In != 500_000 || a.Parts[0].Left != 450_000 || a.Parts[0].By[f.Hex()] != 50_000 {
			t.Fatalf("%+v", a.Parts)
		}
	}
	if _, room := l.SponsorsOf(f); room != 0 || len(*lapsed) != 0 {
		t.Fatalf("room %d, told %+v: the takeover started a pool over", room, *lapsed)
	}
	*now = now.Add(month - time.Second)
	if l.Flush(); len(*lapsed) != 0 {
		t.Fatalf("started over early: %+v", *lapsed)
	}
}

// a pool without a life that a payer gets after its first one was taken
// over (the life was off for a time) is measured by itself when its turn
// comes, not by all the payer ever paid
func TestSecondTakeoverMeasuresTheNewPoolByItself(t *testing.T) {
	l, now, _ := renewLedger()
	l.PoolLife, l.PoolRenews = 0, false
	alice := key()
	l.Credit(alice, 1_000_000)
	fs := followers(l, alice, 20)
	queries(l, fs[0], 50_000)
	l.Flush()
	l.PoolLife, l.PoolRenews = month, true
	l.Flush() // first takeover
	l.PoolLife = 0
	*now = now.Add(time.Hour)
	l.Credit(alice, 100_000) // 50 into a pool without a life
	if a, _ := l.Account(alice); a.Pool != 50_000 || a.PoolIn != 50_000 || len(a.Parts) != 1 || a.PoolPutIn() != 550_000 {
		t.Fatalf("with the life off: %+v", a)
	}
	queries(l, fs[1], 52_000) // its 5 of the new pool first, then 47 of its 50 of the part
	l.Flush()
	l.PoolLife = month
	l.Flush() // second takeover
	a, _ := l.Account(alice)
	if a.Pool != 0 || a.PoolIn != 0 || a.PartsIn != 550_000 || a.PoolPutIn() != 550_000 || len(a.Parts) != 2 {
		t.Fatalf("after the second takeover: %+v", a)
	}
	first, second := a.Parts[0], a.Parts[1]
	if first.In != 500_000 || first.Left != 403_000 || second.In != 50_000 || second.Left != 45_000 || second.By[fs[1].Hex()] != 5_000 || len(second.By) != 1 {
		t.Fatalf("parts %+v", a.Parts)
	}
	for i, want := range []int64{5_000, 3_000, 55_000} {
		if _, room := l.SponsorsOf(fs[i]); room != want {
			t.Fatalf("follow %d: room %d, want %d", i, room, want)
		}
	}
}

// Leo's example: Bob used all of his 250 last week. Alice tops up 5000: Bob
// gets his share of the fresh funds and all the other sponsor funds, and
// the 30 days count from the top-up.
func TestATopUpStartsThePoolOver(t *testing.T) {
	l, now, lapsed := renewLedger()
	alice := key()
	first := *now
	l.Credit(alice, 5_000_000)
	fs := followers(l, alice, 20)
	bob, carol := fs[0], fs[1]
	queries(l, bob, 250_000)
	queries(l, carol, 100_000)
	l.Flush()
	if l.Tier(bob) != gate.T3 {
		t.Fatal("bob has more than his 250")
	}
	*now = first.Add(7 * 24 * time.Hour)
	topped := *now
	l.Credit(alice, 5_000_000)
	a, _ := l.Account(alice)
	if len(a.Parts) != 1 || a.Balance != 5_000_000 || a.PartsIn != 5_000_000 || a.PoolPutIn() != 5_000_000 || l.PutIn(alice) != 5_000_000 || a.Lapsed != 0 {
		t.Fatalf("after the top-up: %+v", a)
	}
	// 2500 - 350 left, and 2500 fresh
	if p := a.Parts[0]; p.In != 4_650_000 || p.Left != 4_650_000 || len(p.By) != 0 || p.ToRelay || p.At != topped.Unix() || p.Ends != topped.Add(month).Unix() {
		t.Fatalf("the pool: %+v", p)
	}
	for _, f := range []nostr.PubKey{bob, carol, fs[2]} {
		if _, room := l.SponsorsOf(f); room != 465_000 {
			t.Fatalf("room %d: everybody a tenth of all of it", room)
		}
	}
	if l.Tier(bob) != gate.T2 {
		t.Fatal("bob is not let in after the top-up")
	}
	queries(l, bob, 465_000)
	l.Flush()
	// a month after the first payment nothing happens: the timer was set anew
	*now = first.Add(month)
	*lapsed = (*lapsed)[:0]
	l.Flush()
	if a, _ = l.Account(alice); len(*lapsed) != 0 || a.Parts[0].At != topped.Unix() || l.Tier(bob) != gate.T3 {
		t.Fatalf("a month after the first payment: %+v, told %+v", a, *lapsed)
	}
	// a month after the top-up it starts over
	*now = topped.Add(month)
	l.Flush()
	a, _ = l.Account(alice)
	if len(a.Parts) != 1 || a.Parts[0].In != 4_185_000 || a.Parts[0].At != topped.Add(month).Unix() || len(*lapsed) != 1 || a.Lapsed != 0 {
		t.Fatalf("a month after the top-up: %+v, told %+v", a, *lapsed)
	}
	if _, room := l.SponsorsOf(bob); room != 418_500 {
		t.Fatalf("bob's room after the month: %d", room)
	}
}

// a top-up before the relay took a pool without a life over takes it along
func TestATopUpTakesThePoolWithoutALifeAlong(t *testing.T) {
	l, now, _ := renewLedger()
	l.PoolLife, l.PoolRenews = 0, false
	alice := key()
	l.Credit(alice, 1_000_000)
	fs := followers(l, alice, 20)
	queries(l, fs[0], 50_000)
	l.Flush()
	l.PoolLife, l.PoolRenews = month, true
	l.Credit(alice, 1_000_000) // no flush in between
	a, _ := l.Account(alice)
	if a.Pool != 0 || a.PoolIn != 0 || a.PartsIn != 1_000_000 || a.PoolPutIn() != 1_000_000 || len(a.Parts) != 1 || a.Parts[0].In != 950_000 || a.Parts[0].Left != 950_000 || len(a.Parts[0].By) != 0 || a.Parts[0].At != now.Unix() {
		t.Fatalf("%+v", a)
	}
	if _, room := l.SponsorsOf(fs[0]); room != 95_000 {
		t.Fatalf("room %d", room)
	}
	l.Flush() // nothing left to take over
	if a, _ = l.Account(alice); len(a.Parts) != 1 || a.Parts[0].Left != 950_000 {
		t.Fatalf("after the flush: %+v", a)
	}
}

// what was paid to go to the relay at its end is no part of a pool that
// starts over: a later payment leaves it alone, with its end and its caps
func TestATopUpLeavesWhatGoesToTheRelayAlone(t *testing.T) {
	l, now, _ := renewLedger()
	alice := key()
	l.PoolRenews = false
	paid := *now
	l.Credit(alice, 1_000_000)
	fs := followers(l, alice, 20)
	queries(l, fs[0], 50_000)
	l.Flush()
	l.PoolRenews = true
	*now = paid.Add(24 * time.Hour)
	l.Credit(alice, 1_000_000)
	*now = paid.Add(48 * time.Hour)
	l.Credit(alice, 1_000_000)
	a, _ := l.Account(alice)
	if len(a.Parts) != 2 {
		t.Fatalf("%+v", a.Parts)
	}
	old, pool := a.Parts[0], a.Parts[1]
	if !old.ToRelay || old.In != 500_000 || old.Left != 450_000 || old.By[fs[0].Hex()] != 50_000 || old.Ends != paid.Add(month).Unix() {
		t.Fatalf("the part paid to end: %+v", old)
	}
	if pool.ToRelay || pool.In != 1_000_000 || pool.Left != 1_000_000 || pool.At != now.Unix() {
		t.Fatalf("the pool: %+v", pool)
	}
	if _, room := l.SponsorsOf(fs[0]); room != 100_000 {
		t.Fatalf("room %d: nothing more of the part it drew its tenth of, a tenth of the pool", room)
	}
	*now = paid.Add(month)
	l.Flush()
	if a, _ = l.Account(alice); len(a.Parts) != 1 || a.Lapsed != 450_000 || a.Parts[0].Left != 1_000_000 {
		t.Fatalf("at the end of the part paid to end: %+v", a)
	}
}

// anybody can pay into any key: a follow that used up its share must not
// get a new one for the smallest payment into its sponsor's key. A payment
// whose pool share is less than the most one follow can draw of what is
// left is added to the pool, and what was drawn stays drawn.
func TestASmallTopUpDoesNotStartThePoolOver(t *testing.T) {
	l, now, _ := renewLedger()
	alice := key()
	paid := *now
	l.Credit(alice, 1_000_000)
	fs := followers(l, alice, 20)
	bob := fs[0]
	queries(l, bob, 50_000)
	l.Flush()
	*now = paid.Add(24 * time.Hour)
	l.Credit(alice, 80_000) // 40 for the pool, less than a tenth of the 450 left
	a, _ := l.Account(alice)
	if len(a.Parts) != 1 || a.PartsIn != 540_000 || a.PoolPutIn() != 540_000 {
		t.Fatalf("%+v", a)
	}
	if p := a.Parts[0]; p.In != 540_000 || p.Left != 490_000 || p.By[bob.Hex()] != 50_000 || p.At != paid.Unix() || p.Ends != paid.Add(month).Unix() {
		t.Fatalf("the pool after a small top-up: %+v", p)
	}
	if _, room := l.SponsorsOf(bob); room != 4_000 {
		t.Fatalf("bob's room %d: a tenth of the 40 that came in", room)
	}
	if _, room := l.SponsorsOf(fs[1]); room != 54_000 {
		t.Fatalf("room of a follow that drew nothing: %d", room)
	}
	// one that is a tenth of what is left starts it over
	l.Credit(alice, 98_000)
	a, _ = l.Account(alice)
	if p := a.Parts[0]; len(a.Parts) != 1 || p.In != 539_000 || p.Left != 539_000 || len(p.By) != 0 || p.At != now.Unix() {
		t.Fatalf("the pool after a top-up of a tenth: %+v", a.Parts)
	}
	if _, room := l.SponsorsOf(bob); room != 53_900 {
		t.Fatalf("bob's room %d", room)
	}
}

// paying into a sponsor's key never gets a follow more room than it paid
// for, however many keys the sponsor follows and whatever is in the pool
func TestPayingIntoASponsorsKeyNeverPaysOff(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for _, n := range []int{1, 2, 3, 9, 10, 11, 20, 1000} {
		for range 200 {
			l, _, _ := renewLedger()
			alice := key()
			l.Credit(alice, int64(rng.Intn(2_000_000)+1000)*2)
			fs := followers(l, alice, min(n, 12))
			if n > 12 { // the rest are counted, not played
				l.mu.Lock()
				l.follows[alice] = n
				l.mu.Unlock()
			}
			bob := fs[0]
			for range rng.Intn(3) { // somebody else draws something or nothing
				queries(l, fs[rng.Intn(len(fs))], int64(rng.Intn(300_000)))
			}
			queries(l, bob, 5_000_000) // bob takes all he can
			l.Flush()
			_, before := l.SponsorsOf(bob)
			pay := int64(rng.Intn(3_000_000) + 1)
			l.Credit(alice, pay)
			_, after := l.SponsorsOf(bob)
			if after-before > pay {
				a, _ := l.Account(alice)
				t.Fatalf("%d follows: a payment of %d gave bob %d more room (%d -> %d): %+v", n, pay, after-before, before, after, a.Parts)
			}
		}
	}
}

// in the minute between a pool's end and the flush that starts it over
// nobody is turned away and the pool does not look empty
func TestNobodyIsTurnedAwayBetweenTheEndAndTheFlush(t *testing.T) {
	l, now, _ := renewLedger()
	alice := key()
	l.Credit(alice, 1_000_000)
	fs := followers(l, alice, 20)
	queries(l, fs[0], 50_000)
	l.Flush()
	*now = now.Add(month + 20*time.Second) // no flush yet
	if l.Tier(fs[0]) != gate.T2 || l.Tier(fs[1]) != gate.T2 {
		t.Fatal("a follow is turned away before the flush that starts the pool over")
	}
	if _, room := l.SponsorsOf(fs[0]); room != 45_000 {
		t.Fatalf("room %d", room)
	}
	if a, _ := l.Account(alice); a.PoolLeft(*now) != 450_000 {
		t.Fatalf("pool left %d", a.PoolLeft(*now))
	}
	queries(l, fs[0], 60_000)
	if cs := l.Flush(); cs[0].Paid[alice] != 45_000 || cs[0].Unpaid != 15_000 {
		t.Fatalf("%+v", cs[0])
	}
	// what goes to the relay at its end is gone at its end
	l2, now2, _ := renewLedger()
	l2.PoolRenews = false
	bob := key()
	l2.Credit(bob, 1_000_000)
	f := followers(l2, bob, 20)[0]
	*now2 = now2.Add(month)
	if b, _ := l2.Account(bob); l2.Tier(f) != gate.T3 || b.PoolLeft(*now2) != 0 {
		t.Fatal("a part that goes to the relay is drawn on after its end")
	}
}

func TestSaveLoadKeepsWhatStartsOver(t *testing.T) {
	l, now, _ := renewLedger()
	alice := key()
	l.Credit(alice, 1_000_000)
	l.PoolRenews = false
	l.Credit(alice, 1_000_000)
	path := filepath.Join(t.TempDir(), "ledger.json")
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	l2, _, _ := lifeLedger() // one that knows nothing of starting over
	l2.Now = func() time.Time { return *now }
	if err := l2.Load(path); err != nil {
		t.Fatal(err)
	}
	a, _ := l2.Account(alice)
	if len(a.Parts) != 2 || a.Parts[0].ToRelay || !a.Parts[1].ToRelay {
		t.Fatalf("loaded %+v", a.Parts)
	}
	*now = now.Add(month)
	l2.Flush()
	if a, _ = l2.Account(alice); len(a.Parts) != 1 || a.Parts[0].ToRelay || a.Lapsed != 500_000 {
		t.Fatalf("after a month: %+v", a)
	}
}

// through any order of payments, use, time, follow lists and settings, no
// millisat is made or lost, no part holds more than went into it, and
// nothing goes to the relay from a part that was paid to start over
func TestStartingOverLosesNoMillisat(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	l, now, lapsed := renewLedger()
	l.PoolLife, l.PoolRenews = 0, false // begins as the relay began
	keys := make([]nostr.PubKey, 14)
	for i := range keys {
		keys[i] = key()
	}
	payers := keys[:4]
	relist := func() {
		sp := Sponsors{}
		for _, f := range keys[2:] {
			for _, p := range payers {
				if rng.Intn(3) == 0 {
					sp[f] = append(sp[f], p)
				}
			}
		}
		l.SetSponsors(sp)
	}
	relist()
	var paidIn, lapsedTold, renewedTold int64
	for step := range 4000 {
		switch rng.Intn(12) {
		case 0:
			amt := int64(rng.Intn(400_000) + 1)
			if rng.Intn(3) == 0 {
				amt = int64(rng.Intn(4000) + 1) // too small to start a pool over
			}
			l.Credit(payers[rng.Intn(len(payers))], amt)
			paidIn += amt
		case 1:
			*now = now.Add(time.Duration(rng.Intn(9*24)) * time.Hour)
		case 2:
			switch {
			case step < 800: // no life yet
			case step < 2000:
				l.PoolLife, l.PoolRenews = month, true
			case step < 2200: // off for a while, as with a binary from before
				l.PoolLife, l.PoolRenews = 0, true
			case step < 2500:
				l.PoolLife, l.PoolRenews = month, true
			case step < 3000: // the introduction is over
				l.PoolLife, l.PoolRenews = month, false
			default:
				l.PoolLife, l.PoolRenews = month, true
			}
		case 3:
			relist()
		case 4:
			l.EvenSplit = rng.Intn(4) != 0
		default:
			queries(l, keys[rng.Intn(len(keys))], int64(rng.Intn(60_000)))
		}
		*lapsed = (*lapsed)[:0]
		var charged, paidBy, unpaid int64
		for _, c := range l.Flush() {
			charged += c.Amount
			unpaid += c.Unpaid
			for _, m := range c.Paid {
				paidBy += m
			}
		}
		if charged != paidBy+unpaid {
			t.Fatalf("step %d: charged %d, paid %d, unpaid %d", step, charged, paidBy, unpaid)
		}
		for _, x := range *lapsed {
			if x.renewed {
				renewedTold += x.part.Left
				if x.part.ToRelay {
					t.Fatalf("step %d: a part paid to end started over: %+v", step, x.part)
				}
			} else {
				lapsedTold += x.part.Left
				if !x.part.ToRelay {
					t.Fatalf("step %d: a part paid to start over went to the relay: %+v", step, x.part)
				}
			}
		}
		var held, drawn, lapsedBooked int64
		for _, pk := range keys {
			a, _ := l.Account(pk)
			held += a.Balance + a.Spent + a.Pool
			lapsedBooked += a.Lapsed
			drawn += a.FromParts
			if l.PoolLife > 0 && l.PoolRenews && a.Pool != 0 {
				t.Fatalf("step %d: a pool without a life was not taken over: %+v", step, a)
			}
			var parts int64
			for i, p := range a.Parts {
				if p.Left < 0 || p.Left > p.In || p.Ends <= p.At || !p.Live(*now) {
					t.Fatalf("step %d: part %+v at %d", step, p, now.Unix())
				}
				if i > 0 && a.Parts[i-1].Ends > p.Ends {
					t.Fatalf("step %d: parts out of order: %+v", step, a.Parts)
				}
				var sum int64
				for h, m := range p.By {
					if m <= 0 || m > p.In {
						t.Fatalf("step %d: %s drew %d of a part of %d", step, h, m, p.In)
					}
					sum += m
				}
				if sum != p.In-p.Left {
					t.Fatalf("step %d: part %+v, drawn %d", step, p, sum)
				}
				parts += p.Left
			}
			held += parts
			for _, m := range a.From {
				drawn += m
			}
			if a.Pool < 0 || a.PoolPutIn() < a.Pool+parts+a.Lapsed {
				t.Fatalf("step %d: account %+v", step, a)
			}
		}
		if lapsedBooked != lapsedTold {
			t.Fatalf("step %d: lapsed on the books %d, told %d", step, lapsedBooked, lapsedTold)
		}
		if paidIn != held+drawn+lapsedBooked {
			t.Fatalf("step %d: paid in %d, held %d + drawn %d + lapsed %d = %d", step, paidIn, held, drawn, lapsedBooked, held+drawn+lapsedBooked)
		}
	}
	if lapsedTold == 0 || renewedTold == 0 {
		t.Fatalf("lapsed %d, started over %d: the run shows nothing", lapsedTold, renewedTold)
	}
}

// a part in a ledger file that says nothing of its end starts over: a
// binary that does not know the field, and drops it, costs no payer its pool
func TestAPartThatSaysNothingStartsOver(t *testing.T) {
	l, now, lapsed := renewLedger()
	alice := key()
	path := filepath.Join(t.TempDir(), "ledger.json")
	at := now.Unix()
	file := fmt.Sprintf(`{%q: {"balance_nusd": 0, "spent_nusd": 0, "pool_parts_in_nusd": 300000, "pool_parts": [
	 {"at": %d, "ends": %d, "in_nusd": 100000, "left_nusd": 100000},
	 {"at": %d, "ends": %d, "in_nusd": 200000, "left_nusd": 200000, "to_relay": true}]}}`,
		alice.Hex(), at, at+60, at, at+60)
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.Load(path); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	l.Flush()
	a, _ := l.Account(alice)
	if len(a.Parts) != 1 || a.Parts[0].In != 100_000 || a.Parts[0].ToRelay || a.Lapsed != 200_000 || len(*lapsed) != 2 {
		t.Fatalf("%+v, told %+v", a, *lapsed)
	}
}

// The introductory offer has a last day (RenewsUntil): nobody changes a
// setting on it. What was paid before it keeps starting over for good, and
// the pool share of a payment made from then on goes to the relay at its
// end, also for a payer whose earlier pool starts over.
func TestTheOfferEndsOnItsDay(t *testing.T) {
	l, now, lapsed := renewLedger()
	end := now.Add(10 * 24 * time.Hour)
	l.RenewsUntil = end
	if !l.Renews(end.Add(-time.Second)) || l.Renews(end) || l.Renews(end.Add(time.Hour)) {
		t.Fatal("the offer does not end at its end")
	}
	alice, bob, carol := key(), key(), key()
	l.Credit(alice, 1_000_000) // long before the end
	*now = end.Add(-time.Second)
	l.Credit(bob, 1_000_000) // in the last second
	for name, pk := range map[string]nostr.PubKey{"alice": alice, "bob": bob} {
		if a, _ := l.Account(pk); len(a.Parts) != 1 || a.Parts[0].ToRelay || a.Parts[0].Left != 500_000 {
			t.Fatalf("%s paid before the end: %+v", name, a.Parts)
		}
	}
	f := followers(l, alice, 20)[0]
	queries(l, f, 50_000) // a follow uses up its tenth of alice's pool
	l.Flush()

	*now = end
	l.Credit(carol, 1_000_000) // the first payment after the offer
	l.Credit(alice, 1_000_000) // and one of a payer with a pool from before
	c, _ := l.Account(carol)
	if len(c.Parts) != 1 || !c.Parts[0].ToRelay || c.Parts[0].Ends != end.Add(month).Unix() {
		t.Fatalf("carol paid after the end: %+v", c.Parts)
	}
	a, _ := l.Account(alice)
	if len(a.Parts) != 2 {
		t.Fatalf("alice paid before and after: %+v", a.Parts)
	}
	old, late := a.Parts[0], a.Parts[1]
	if old.ToRelay {
		old, late = late, old
	}
	// the earlier pool is what it was: not merged, not started over by the
	// payment, and what the follow drew of it stays drawn
	if old.ToRelay || old.In != 500_000 || old.Left != 450_000 || old.By[f.Hex()] != 50_000 || old.Ends != now.Add(-10*24*time.Hour).Add(month).Unix() {
		t.Fatalf("alice's pool from before the end: %+v", old)
	}
	if !late.ToRelay || late.In != 500_000 || late.Left != 500_000 {
		t.Fatalf("alice's pool share from after the end: %+v", late)
	}

	// a month and a day on: what was paid after the end and not used went
	// to the relay, and nothing of what was paid before did
	*lapsed = nil
	*now = end.Add(month + 24*time.Hour)
	l.Flush()
	a, _ = l.Account(alice)
	b, _ := l.Account(bob)
	c, _ = l.Account(carol)
	if len(a.Parts) != 1 || a.Parts[0].ToRelay || a.Parts[0].Left != 450_000 || len(a.Parts[0].By) != 0 || a.Lapsed != 500_000 {
		t.Fatalf("alice a month on: %+v", a)
	}
	if len(b.Parts) != 1 || b.Parts[0].ToRelay || b.Parts[0].Left != 500_000 || b.Lapsed != 0 {
		t.Fatalf("bob a month on: %+v", b)
	}
	if len(c.Parts) != 0 || c.Lapsed != 500_000 {
		t.Fatalf("carol a month on: %+v", c)
	}
	var kept, gone int
	for _, x := range *lapsed {
		if x.renewed {
			kept++
		} else {
			gone++
		}
	}
	if kept != 2 || gone != 2 {
		t.Fatalf("told %+v", *lapsed)
	}
	// and a year on the pools from before the end are still there
	*now = end.Add(12 * month)
	l.Flush()
	if a, _ = l.Account(alice); len(a.Parts) != 1 || a.Parts[0].Left != 450_000 || a.Lapsed != 500_000 {
		t.Fatalf("alice a year on: %+v", a)
	}

	// without an end the offer runs on, and without the offer an end is nothing
	l.RenewsUntil = time.Time{}
	if !l.Renews(*now) {
		t.Fatal("an offer without an end has ended")
	}
	l.PoolRenews, l.RenewsUntil = false, now.Add(month)
	if l.Renews(*now) {
		t.Fatal("an end made an offer")
	}
}

// A member who topped up before and after the end of the offer has a pool
// that stays and a pool share that goes to the relay after its life. What
// the follows use comes out of the second first, whichever ends first, so
// that as little as can be goes to the relay.
func TestWhatWouldGoToTheRelayIsDrawnFirst(t *testing.T) {
	l, now, _ := renewLedger()
	end := now.Add(10 * 24 * time.Hour)
	l.RenewsUntil = end
	alice := key()
	l.Credit(alice, 1_000_000) // 500,000 that stay, ending first
	f := followers(l, alice, 20)[0]
	*now = end.Add(2 * 24 * time.Hour)
	l.Credit(alice, 1_000_000) // 500,000 that go to the relay in a month
	parts := func() (stays, goes PoolPart) {
		a, _ := l.Account(alice)
		if len(a.Parts) != 2 || a.Parts[0].ToRelay || !a.Parts[1].ToRelay || a.Parts[0].Ends >= a.Parts[1].Ends {
			t.Fatalf("parts %+v", a.Parts)
		}
		return a.Parts[0], a.Parts[1]
	}
	// the follow may draw a tenth of each: 100,000 in all
	if _, room := l.SponsorsOf(f); room != 100_000 {
		t.Fatalf("room %d, want 100000", room)
	}
	queries(l, f, 30_000)
	l.Flush()
	if stays, goes := parts(); stays.Left != 500_000 || goes.Left != 470_000 || goes.By[f.Hex()] != 30_000 {
		t.Fatalf("30,000 drawn: stays %+v, goes %+v", stays, goes)
	}
	// past its tenth of that share, the rest comes out of the pool that stays
	queries(l, f, 40_000)
	l.Flush()
	if stays, goes := parts(); stays.Left != 480_000 || goes.Left != 450_000 || stays.By[f.Hex()] != 20_000 || goes.By[f.Hex()] != 50_000 {
		t.Fatalf("70,000 drawn: stays %+v, goes %+v", stays, goes)
	}
	// and no more than the room of both: 30,000 are left of it
	queries(l, f, 50_000)
	cs := l.Flush()
	if stays, goes := parts(); stays.Left != 450_000 || goes.Left != 450_000 || len(cs) != 1 || cs[0].Paid[alice] != 30_000 || cs[0].Unpaid != 20_000 {
		t.Fatalf("120,000 asked: stays %+v, goes %+v, charges %+v", stays, goes, cs)
	}
}
