package billing

import (
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
)

const month = 30 * 24 * time.Hour

// lifeLedger is a test ledger whose pools last a month: 1000 msat paid are
// 500 for the payer and a part of 500 for its follows, 50 for each.
func lifeLedger() (*Ledger, *time.Time, *[]lapse) {
	l, now := newTestLedger()
	l.Share, l.MaxDraw, l.PoolLife = DefaultShare, DefaultMaxDraw, month
	var lapsed []lapse
	l.Lapse = func(pk nostr.PubKey, p PoolPart) { lapsed = append(lapsed, lapse{pk: pk, part: p}) }
	return l, now, &lapsed
}

// queries makes pk use msat millisats at the test prices (10 a query).
func queries(l *Ledger, pk nostr.PubKey, msat int64) { l.Use(pk, Usage{Queries: msat / 10}) }

func TestPoolShareWithALifeIsAPartOfItsOwn(t *testing.T) {
	l, now, _ := lifeLedger()
	alice, f := key(), key()
	l.Credit(alice, 1_000_000)
	a, _ := l.Account(alice)
	if a.Balance != 500_000 || a.Pool != 0 || a.PoolIn != 0 || a.PartsIn != 500_000 || len(a.Parts) != 1 {
		t.Fatalf("1000 sats paid: %+v", a)
	}
	if p := a.Parts[0]; p.At != now.Unix() || p.Ends != now.Add(month).Unix() || p.In != 500_000 || p.Left != 500_000 || len(p.By) != 0 {
		t.Fatalf("part %+v", p)
	}
	if a.PoolLeft(*now) != 500_000 || a.PoolPutIn() != 500_000 {
		t.Fatalf("left %d put in %d", a.PoolLeft(*now), a.PoolPutIn())
	}
	if !l.Known(alice) || !l.Paid(alice) {
		t.Fatal("a payer with a part is not known")
	}
	l.SetSponsors(Sponsors{f: {alice}})
	if l.Tier(f) != gate.T2 {
		t.Fatal("the follow of a payer with a part is not T2")
	}
	if sp, room := l.SponsorsOf(f); len(sp) != 1 || room != 50_000 {
		t.Fatalf("sponsors %v room %d", sp, room)
	}
	queries(l, f, 40_000)
	if cs := l.Flush(); cs[0].Paid[alice] != 40_000 || cs[0].Unpaid != 0 {
		t.Fatalf("draw %+v", cs[0])
	}
	a, _ = l.Account(alice)
	if a.Balance != 500_000 || a.Parts[0].Left != 460_000 || a.Parts[0].By[f.Hex()] != 40_000 || a.PartsIn != 500_000 {
		t.Fatalf("after the draw: %+v", a)
	}
	fa, _ := l.Account(f)
	if fa.FromParts != 40_000 || len(fa.From) != 0 || fa.Drawn.Sum(*now) != 40_000 {
		t.Fatalf("follow %+v", fa)
	}
	// a correction never makes a part
	l.Credit(alice, -1000)
	if a, _ := l.Account(alice); len(a.Parts) != 1 || a.Balance != 499_000 {
		t.Fatalf("after a correction: %+v", a)
	}
}

// a follow's cap is a tenth of every part, part by part: what it did not
// draw from one part does not raise what it may draw from another
func TestFollowIsCappedPartByPart(t *testing.T) {
	l, now, _ := lifeLedger()
	alice, f, g := key(), key(), key()
	l.Credit(alice, 1_000_000) // part of 500 sats: 50 each
	l.SetSponsors(Sponsors{f: {alice}, g: {alice}})
	queries(l, f, 80_000)
	if cs := l.Flush(); cs[0].Paid[alice] != 50_000 || cs[0].Unpaid != 30_000 {
		t.Fatalf("capped draw %+v", cs[0])
	}
	if l.Tier(f) != gate.T3 {
		t.Fatal("a follow that drew its tenth of the only part is not T3")
	}
	*now = now.Add(24 * time.Hour)
	l.Credit(alice, 100_000) // part of 50 sats: 5 each
	if _, room := l.SponsorsOf(f); room != 5_000 {
		t.Fatalf("room of the follow that used up the first part: %d, want its tenth of the second", room)
	}
	// g drew nothing so far: 50 of the first part and 5 of the second, and
	// not a tenth of both together out of whichever has it
	if _, room := l.SponsorsOf(g); room != 55_000 {
		t.Fatalf("room of the other follow: %d", room)
	}
	queries(l, f, 80_000)
	if cs := l.Flush(); cs[0].Paid[alice] != 5_000 || cs[0].Unpaid != 75_000 {
		t.Fatalf("draw after the top-up %+v", cs[0])
	}
	a, _ := l.Account(alice)
	if a.Parts[0].Left != 450_000 || a.Parts[1].Left != 45_000 || a.Parts[0].By[f.Hex()] != 50_000 || a.Parts[1].By[f.Hex()] != 5_000 {
		t.Fatalf("parts %+v", a.Parts)
	}
	// the first part ends: g is left with its tenth of the second
	*now = time.Unix(a.Parts[0].Ends, 0)
	if _, room := l.SponsorsOf(g); room != 5_000 {
		t.Fatalf("room once the first part ended: %d", room)
	}
}

// what a sponsor pays comes out of its pool without a life first, then out
// of the oldest part
func TestDrawsTakeTheOldPoolFirstThenTheOldestPart(t *testing.T) {
	l, now, _ := lifeLedger()
	l.MaxDraw = 1 // no cap in the way
	alice, f := key(), key()
	l.PoolLife = 0
	l.Credit(alice, 200_000) // 100 without a life
	l.PoolLife = month
	*now = now.Add(time.Hour)
	l.Credit(alice, 200_000) // part of 100
	*now = now.Add(time.Hour)
	l.Credit(alice, 200_000) // part of 100
	l.SetSponsors(Sponsors{f: {alice}})
	state := func() [3]int64 {
		a, _ := l.Account(alice)
		return [3]int64{a.Pool, a.Parts[0].Left, a.Parts[1].Left}
	}
	if _, room := l.SponsorsOf(f); room != 300_000 {
		t.Fatalf("room %d", room)
	}
	for i, want := range [][3]int64{{30_000, 100_000, 100_000}, {0, 60_000, 100_000}, {0, 0, 90_000}, {0, 0, 20_000}} {
		queries(l, f, 70_000)
		if cs := l.Flush(); cs[0].Paid[alice] != 70_000 || cs[0].Unpaid != 0 {
			t.Fatalf("draw %d: %+v", i, cs[0])
		}
		if got := state(); got != want {
			t.Fatalf("after draw %d: old pool and parts hold %v, want %v", i, got, want)
		}
	}
	fa, _ := l.Account(f)
	if fa.From[alice.Hex()] != 100_000 || fa.FromParts != 180_000 {
		t.Fatalf("follow %+v", fa)
	}
	queries(l, f, 70_000)
	if cs := l.Flush(); cs[0].Paid[alice] != 20_000 || cs[0].Unpaid != 50_000 {
		t.Fatalf("last draw %+v", cs[0])
	}
}

// what was in a pool before pools had a life stays there without end
func TestPoolFromBeforeNeverLapses(t *testing.T) {
	l, now, lapsed := lifeLedger()
	alice, f := key(), key()
	l.PoolLife = 0
	l.Credit(alice, 1_000_000)
	l.PoolLife = month
	l.SetSponsors(Sponsors{f: {alice}})
	*now = now.Add(10 * 365 * 24 * time.Hour)
	l.Flush()
	a, _ := l.Account(alice)
	if a.Pool != 500_000 || a.PoolIn != 500_000 || a.Lapsed != 0 || len(a.Parts) != 0 || len(*lapsed) != 0 {
		t.Fatalf("ten years later: %+v, lapsed %v", a, *lapsed)
	}
	if a.PoolLeft(*now) != 500_000 || l.Tier(f) != gate.T2 {
		t.Fatal("the pool from before is gone")
	}
	queries(l, f, 60_000)
	if cs := l.Flush(); cs[0].Paid[alice] != 50_000 {
		t.Fatalf("draw %+v", cs[0])
	}
}

func TestPartLapsesWhenItsLifeIsOver(t *testing.T) {
	l, now, lapsed := lifeLedger()
	alice, f := key(), key()
	l.Credit(alice, 1_000_000)
	paid := *now
	l.SetSponsors(Sponsors{f: {alice}})
	queries(l, f, 20_000)
	l.Flush()
	// the last second of its life
	*now = paid.Add(month - time.Second)
	a, _ := l.Account(alice)
	if _, room := l.SponsorsOf(f); room != 30_000 || l.Tier(f) != gate.T2 || a.PoolLeft(*now) != 480_000 {
		t.Fatalf("a second before the end: room %d tier %v left %d", room, l.Tier(f), a.PoolLeft(*now))
	}
	if l.Flush(); len(*lapsed) != 0 {
		t.Fatalf("lapsed a second early: %+v", *lapsed)
	}
	// its life is over: it counts for nothing at once, before any flush
	*now = paid.Add(month)
	a, _ = l.Account(alice)
	if sp, room := l.SponsorsOf(f); room != 0 || len(sp) != 0 || l.Tier(f) != gate.T3 || a.PoolLeft(*now) != 0 {
		t.Fatalf("at the end: sponsors %v room %d tier %v left %d", sp, room, l.Tier(f), a.PoolLeft(*now))
	}
	if len(a.Parts) != 1 || a.Lapsed != 0 {
		t.Fatalf("booked without a flush: %+v", a)
	}
	// the flush books it: what was left is the relay's
	l.Flush()
	a, _ = l.Account(alice)
	if len(a.Parts) != 0 || a.Lapsed != 480_000 || a.PartsIn != 500_000 || a.Balance != 500_000 || a.PoolPutIn() != 500_000 {
		t.Fatalf("after the flush: %+v", a)
	}
	if len(*lapsed) != 1 || (*lapsed)[0].pk != alice || (*lapsed)[0].part.Left != 480_000 || (*lapsed)[0].part.At != paid.Unix() || (*lapsed)[0].part.Ends != paid.Add(month).Unix() {
		t.Fatalf("lapsed %+v", *lapsed)
	}
	l.Flush()
	if a, _ := l.Account(alice); a.Lapsed != 480_000 || len(*lapsed) != 1 {
		t.Fatalf("booked twice: %+v", a)
	}
	// the payer still knows the relay, and a new payment is a new part
	if !l.Known(alice) || !l.Paid(alice) {
		t.Fatal("a payer whose parts lapsed is not known")
	}
	l.Credit(alice, 1_000_000)
	if _, room := l.SponsorsOf(f); room != 50_000 {
		t.Fatalf("room after a new payment: %d", room)
	}
}

// a part that was drawn to the last millisat goes without a word
func TestEmptyPartLapsesSilently(t *testing.T) {
	l, now, lapsed := lifeLedger()
	l.MaxDraw = 1
	alice, f := key(), key()
	l.Credit(alice, 100_000)
	l.SetSponsors(Sponsors{f: {alice}})
	queries(l, f, 50_000)
	l.Flush()
	// empty, and kept: By is the cap for as long as it lives
	if a, _ := l.Account(alice); len(a.Parts) != 1 || a.Parts[0].Left != 0 {
		t.Fatalf("drawn empty: %+v", a)
	}
	*now = now.Add(month)
	l.Flush()
	if a, _ := l.Account(alice); len(a.Parts) != 0 || a.Lapsed != 0 || len(*lapsed) != 0 {
		t.Fatalf("after its life: %+v, lapsed %v", a, *lapsed)
	}
}

// a follow that was let in while the part lived, and whose use is priced
// after its end, draws nothing from it
func TestPartThatEndedBeforeTheFlushIsNotDrawnOn(t *testing.T) {
	l, now, lapsed := lifeLedger()
	alice, bob, f := key(), key(), key()
	l.Credit(alice, 1_000_000)
	l.SetSponsors(Sponsors{f: {alice, bob}})
	*now = now.Add(month - time.Minute)
	l.Credit(bob, 1_000_000) // a part that lives on
	if l.Tier(f) != gate.T2 {
		t.Fatal("not T2 while the part lives")
	}
	queries(l, f, 30_000)
	*now = now.Add(2 * time.Minute)
	cs := l.Flush()
	if len(cs) != 1 || cs[0].Paid[alice] != 0 || cs[0].Paid[bob] != 30_000 || cs[0].Unpaid != 0 {
		t.Fatalf("charge %+v", cs)
	}
	a, _ := l.Account(alice)
	if a.Lapsed != 500_000 || len(a.Parts) != 0 || len(*lapsed) != 1 {
		t.Fatalf("payer of the ended part: %+v", a)
	}
	// with nobody else to pay, the use goes unpaid
	*now = now.Add(month)
	queries(l, f, 30_000)
	if cs := l.Flush(); cs[0].Unpaid != 30_000 || len(cs[0].Paid) != 0 {
		t.Fatalf("charge after every part ended %+v", cs[0])
	}
}

// parts end whatever the price feed does
func TestPartLapsesWithoutAPrice(t *testing.T) {
	l, now, lapsed := lifeLedger()
	alice := key()
	l.Credit(alice, 1_000_000)
	l.BTCUSD = func() float64 { return 0 }
	*now = now.Add(month)
	l.Flush()
	if a, _ := l.Account(alice); a.Lapsed != 500_000 || len(a.Parts) != 0 || len(*lapsed) != 1 {
		t.Fatalf("%+v", a)
	}
}

func TestSaveLoadKeepsParts(t *testing.T) {
	l, now, _ := lifeLedger()
	alice, f := key(), key()
	l.Credit(alice, 100_000) // part of 50 sats, 5 each
	l.SetSponsors(Sponsors{f: {alice}})
	queries(l, f, 3_000)
	l.Flush()
	path := filepath.Join(t.TempDir(), "ledger.json")
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	var file map[string]map[string]json.RawMessage
	if err := json.Unmarshal(b, &file); err != nil {
		t.Fatal(err)
	}
	// what the trust job reads: nothing without a life, 47 in parts
	if got := string(file[alice.Hex()]["pool_parts_left_msat"]); got != "47000" || file[alice.Hex()]["pool_msat"] != nil {
		t.Fatalf("pool_parts_left_msat %q pool_msat %q in %s", got, file[alice.Hex()]["pool_msat"], b)
	}
	if file[f.Hex()]["pool_parts_left_msat"] != nil {
		t.Fatalf("the follow has a pool in the file: %s", b)
	}
	l2, now2, _ := lifeLedger()
	*now2 = *now
	if err := l2.Load(path); err != nil {
		t.Fatal(err)
	}
	l2.SetSponsors(Sponsors{f: {alice}})
	a, _ := l2.Account(alice)
	if len(a.Parts) != 1 || a.Parts[0].Left != 47_000 || a.Parts[0].In != 50_000 || a.Parts[0].At != now.Unix() || a.Parts[0].Ends != now.Add(month).Unix() || a.Parts[0].By[f.Hex()] != 3_000 || a.PartsIn != 50_000 || a.Balance != 50_000 {
		t.Fatalf("payer %+v", a)
	}
	if fa, _ := l2.Account(f); fa.FromParts != 3_000 {
		t.Fatalf("follow %+v", fa)
	}
	queries(l2, f, 3_000) // 3 more: 2 are left of its 5
	if cs := l2.Flush(); cs[0].Paid[alice] != 2_000 || cs[0].Unpaid != 1_000 {
		t.Fatalf("the cap forgot the draws before the restart: %+v", cs[0])
	}
	// saved after its life and before the flush that books it: the file
	// counts it for nothing already
	*now2 = now2.Add(month)
	l2.Credit(f, 1) // something to save
	if err := l2.Save(path); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(path)
	if strings.Contains(string(b), "pool_parts_left_msat") || !strings.Contains(string(b), `"pool_parts"`) {
		t.Fatalf("an ended part counts in the file: %s", b)
	}
	// and the copy handed out is no window into the ledger
	a, _ = l2.Account(alice)
	a.Parts[0].Left, a.Parts[0].By[f.Hex()] = 1, 1
	if a2, _ := l2.Account(alice); a2.Parts[0].Left != 45_000 || a2.Parts[0].By[f.Hex()] != 5_000 {
		t.Fatalf("the ledger changed through a copy: %+v", a2)
	}
}

// a part keeps the end it got when it was paid: taking the life away later
// does not make it last, and does not end it early
func TestLifeTakenAwayLeavesThePartsEndAlone(t *testing.T) {
	l, now, lapsed := lifeLedger()
	alice, f := key(), key()
	l.Credit(alice, 1_000_000)
	paid := *now
	l.SetSponsors(Sponsors{f: {alice}})
	l.PoolLife = 0
	// the payment made without a life goes where it went before
	*now = paid.Add(24 * time.Hour)
	l.Credit(alice, 1_000_000)
	a, _ := l.Account(alice)
	if len(a.Parts) != 1 || a.Parts[0].Ends != paid.Add(month).Unix() || a.Pool != 500_000 || a.PoolIn != 500_000 || a.PoolPutIn() != 1_000_000 {
		t.Fatalf("payment without a life: %+v", a)
	}
	// a second before its end the part is as it was
	*now = paid.Add(month - time.Second)
	l.Flush()
	a, _ = l.Account(alice)
	if _, room := l.SponsorsOf(f); len(a.Parts) != 1 || a.Lapsed != 0 || len(*lapsed) != 0 || a.PoolLeft(*now) != 1_000_000 || room != 100_000 {
		t.Fatalf("a second before the part's end: %+v, room %d", a, room)
	}
	// at its end it is over, though pools have no life now
	*now = paid.Add(month)
	if _, room := l.SponsorsOf(f); a.PoolLeft(*now) != 500_000 || room != 50_000 {
		t.Fatalf("at the part's end: left %d room %d", a.PoolLeft(*now), room)
	}
	l.Flush()
	a, _ = l.Account(alice)
	if len(a.Parts) != 0 || a.Lapsed != 500_000 || len(*lapsed) != 1 || a.Pool != 500_000 {
		t.Fatalf("after the part's end: %+v", a)
	}
}

// a life that is changed holds for the payments made from then on: the
// parts paid before keep their ends, a shorter life does not cut them and a
// longer one does not stretch them
func TestLifeChangedLeavesTheEndsOfPaidPartsAlone(t *testing.T) {
	l, now, lapsed := lifeLedger()
	alice, f := key(), key()
	l.Credit(alice, 1_000_000) // ends a month from here
	first := *now
	l.SetSponsors(Sponsors{f: {alice}})
	l.PoolLife = 7 * 24 * time.Hour
	*now = first.Add(24 * time.Hour)
	l.Credit(alice, 1_000_000) // ends a week from here
	second := *now
	l.PoolLife = 3 * month
	*now = first.Add(2 * 24 * time.Hour)
	l.Credit(alice, 1_000_000) // ends three months from here
	third := *now
	a, _ := l.Account(alice)
	// the one that ends first comes first, whenever it was paid
	if len(a.Parts) != 3 || a.Parts[0].At != second.Unix() || a.Parts[0].Ends != second.Add(7*24*time.Hour).Unix() ||
		a.Parts[1].At != first.Unix() || a.Parts[1].Ends != first.Add(month).Unix() ||
		a.Parts[2].At != third.Unix() || a.Parts[2].Ends != third.Add(3*month).Unix() {
		t.Fatalf("ends %+v", a.Parts)
	}
	// ten days in: a shorter life since did not cut the first part, and
	// the second went at its own week
	*now = first.Add(10 * 24 * time.Hour)
	l.Flush()
	a, _ = l.Account(alice)
	if len(a.Parts) != 2 || a.Parts[0].At != first.Unix() || a.Parts[1].At != third.Unix() || a.Lapsed != 500_000 || len(*lapsed) != 1 || (*lapsed)[0].part.At != second.Unix() {
		t.Fatalf("ten days in: %+v, lapsed %+v", a, *lapsed)
	}
	if _, room := l.SponsorsOf(f); room != 100_000 {
		t.Fatalf("room ten days in: %d", room)
	}
	// the first part ends at its month, though the life is three now
	*now = first.Add(month)
	l.Flush()
	a, _ = l.Account(alice)
	if len(a.Parts) != 1 || a.Parts[0].At != third.Unix() || a.Lapsed != 1_000_000 {
		t.Fatalf("a month in: %+v", a)
	}
	// and the third lives its three months
	*now = third.Add(3*month - time.Second)
	if l.Flush(); l.Tier(f) != gate.T2 {
		t.Fatal("the part paid with three months of life ended early")
	}
	*now = third.Add(3 * month)
	if l.Flush(); l.Tier(f) != gate.T3 {
		t.Fatal("the part paid with three months of life outlived them")
	}
	if a, _ = l.Account(alice); len(a.Parts) != 0 || a.Lapsed != 1_500_000 {
		t.Fatalf("at the end: %+v", a)
	}
}

// a key that drew on parts only, and has no room left, hears that its
// sponsored access is used up, not that it is a stranger
func TestInviterKnowsAKeySponsoredByParts(t *testing.T) {
	l, now, _ := lifeLedger()
	alice, f := key(), key()
	l.Credit(alice, 1_000_000)
	l.SetSponsors(Sponsors{f: {alice}})
	queries(l, f, 10_000)
	l.Flush()
	*now = now.Add(month)
	l.Flush()
	l.SetSponsors(Sponsors{}) // the trust job no longer reads alice's list
	iv := &Inviter{Ledger: l, Relay: "relay.example"}
	if text := iv.Text(f); !strings.Contains(text, "sponsor on relay.example is used up") {
		t.Fatalf("invitation: %s", text)
	}
	// and alice, with nothing but a lapsed part to her name, is a payer
	a, _ := l.Account(alice)
	l.Credit(alice, -a.Balance)
	*now = now.Add(2 * month)
	path := filepath.Join(t.TempDir(), "ledger.json")
	l.Save(path) // prunes the payments
	if a, _ := l.Account(alice); len(a.Payments) != 0 || a.Balance != 0 || a.Spent != 0 {
		t.Fatalf("payer %+v", a)
	}
	if !l.Known(alice) || !l.Paid(alice) {
		t.Fatal("not known")
	}
	if text := iv.Text(alice); !strings.Contains(text, "has run out") {
		t.Fatalf("invitation for the payer: %s", text)
	}
}

// every millisat paid is somewhere: a balance, spent, a pool, a part, drawn
// by a follow, or lapsed to the relay
func TestPoolLifeLosesNoMillisat(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	l, now, lapsed := lifeLedger()
	keys := make([]nostr.PubKey, 12)
	for i := range keys {
		keys[i] = key()
	}
	payers, follows := keys[:4], keys[2:] // two payers are followed themselves
	sp := Sponsors{}
	for _, f := range follows {
		for _, p := range payers {
			if rng.Intn(2) == 0 {
				sp[f] = append(sp[f], p)
			}
		}
	}
	l.SetSponsors(sp)
	var paidIn, lapsedTold int64
	for step := range 3000 {
		switch rng.Intn(10) {
		case 0:
			msat := int64(rng.Intn(400_000) + 1)
			l.Credit(payers[rng.Intn(len(payers))], msat)
			paidIn += msat
		case 1:
			*now = now.Add(time.Duration(rng.Intn(5*24)) * time.Hour)
		case 2:
			if step > 1000 && step < 1500 {
				l.PoolLife = 0 // a while without a life: payments go to the pool without end
			} else {
				l.PoolLife = month
			}
		default:
			queries(l, keys[rng.Intn(len(keys))], int64(rng.Intn(30_000)))
		}
		*lapsed = (*lapsed)[:0]
		var charged, paidBy, unpaid int64
		for _, c := range l.Flush() {
			charged += c.Msat
			unpaid += c.Unpaid
			for _, m := range c.Paid {
				paidBy += m
			}
		}
		if charged != paidBy+unpaid {
			t.Fatalf("step %d: charged %d, paid %d, unpaid %d", step, charged, paidBy, unpaid)
		}
		for _, x := range *lapsed {
			lapsedTold += x.part.Left
		}
		var held, drawn, lapsedBooked int64
		for _, pk := range keys {
			a, _ := l.Account(pk)
			held += a.Balance + a.Spent + a.Pool
			lapsedBooked += a.Lapsed
			drawn += a.FromParts
			var parts, by int64
			for _, p := range a.Parts {
				if p.Left < 0 || p.Left > p.In {
					t.Fatalf("step %d: part %+v", step, p)
				}
				var sum int64
				for h, m := range p.By {
					if m <= 0 || m > int64(l.MaxDraw*float64(p.In)) {
						t.Fatalf("step %d: %s drew %d of a part of %d", step, h, m, p.In)
					}
					sum += m
				}
				if sum != p.In-p.Left {
					t.Fatalf("step %d: part %+v, drawn %d", step, p, sum)
				}
				parts += p.Left
				by += sum
			}
			held += parts
			for _, m := range a.From {
				drawn += m
			}
			if a.Pool < 0 || a.PartsIn < parts+by+a.Lapsed {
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
	if lapsedTold == 0 {
		t.Fatal("nothing lapsed: the run shows nothing")
	}
}
