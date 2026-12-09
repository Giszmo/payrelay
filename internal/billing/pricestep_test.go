package billing

import (
	"math"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

// An announced change of all prices comes at its moment by itself: use
// before it is charged at the old prices, to the flush, and use after it at
// the new ones.
func TestAnAnnouncedChangeOfPricesComesAtItsMoment(t *testing.T) {
	l, now := newTestLedger()
	step := now.Add(10 * 24 * time.Hour)
	l.NextMarkup, l.NextFrom = 2, step
	pk := key()
	l.Credit(pk, 1_000_000)
	spent := func() int64 { a, _ := l.Account(pk); return a.Spent }
	use := func(queries int64) int64 {
		before := spent()
		l.Use(pk, Usage{Queries: queries})
		l.Flush()
		return spent() - before
	}
	if from, factor, ok := l.Step(*now); !ok || !from.Equal(step) || factor != 2 {
		t.Fatalf("ten days ahead: %v %v %v", from, factor, ok)
	}
	if p := l.Prices(); p.Markup != 1 {
		t.Fatalf("the prices of now have markup %v", p.Markup)
	}
	if got := use(100); got != 1000 {
		t.Fatalf("100 queries before the change cost %d, want 1000", got)
	}
	if got := l.PriceNow(0, 3, 0, 0); math.Abs(got-30) > 1e-9 {
		t.Fatalf("3 queries cost %v before the change, want 30", got)
	}
	// the flush that spans the change: what was used since the last one is
	// charged at the prices of when it began
	*now = step.Add(-30 * time.Second)
	l.Flush()
	*now = step.Add(30 * time.Second)
	if got := use(100); got != 1000 {
		t.Fatalf("100 queries in the minute of the change cost %d, want 1000", got)
	}
	// from the next flush on everything costs twice as much
	*now = now.Add(time.Minute)
	if got := use(100); got != 2000 {
		t.Fatalf("100 queries after the change cost %d, want 2000", got)
	}
	if p := l.Prices(); p.Markup != 2 {
		t.Fatalf("the prices after the change have markup %v", p.Markup)
	}
	// what public reads are reckoned with follows: 3 queries were 30
	if got := l.PriceNow(0, 3, 0, 0); math.Abs(got-60) > 1e-9 {
		t.Fatalf("3 queries cost %v now, want 60", got)
	}
	if _, factor, ok := l.Step(*now); ok || factor != 1 {
		t.Fatal("a change that came is still announced")
	}
	// storage follows: a MB kept for a period is 20,000 before, 40,000 after
	l2, now2 := newTestLedger()
	l2.NextMarkup, l2.NextFrom = 2, now2.Add(Period)
	l2.Credit(pk, 1_000_000)
	l2.Stored(pk, 1_000_000)
	l2.Flush()
	month := func() int64 {
		a, _ := l2.Account(pk)
		before := a.Spent
		*now2 = now2.Add(Period)
		l2.Flush()
		a, _ = l2.Account(pk)
		return a.Spent - before
	}
	if first, second := month(), month(); first != 20_000 || second != 40_000 {
		t.Fatalf("a MB for a period: %d before the change, %d after; want 20000 and 40000", first, second)
	}
}

// Without both a markup and a moment, or with the markup it already has,
// nothing is announced and nothing changes.
func TestNoChangeOfPricesWithoutBoth(t *testing.T) {
	for name, set := range map[string]func(l *Ledger, now time.Time){
		"nothing":     func(l *Ledger, now time.Time) {},
		"markup only": func(l *Ledger, now time.Time) { l.NextMarkup = 2 },
		"moment only": func(l *Ledger, now time.Time) { l.NextFrom = now.Add(-time.Hour) },
		"the same":    func(l *Ledger, now time.Time) { l.NextMarkup, l.NextFrom = 1, now.Add(time.Hour) },
	} {
		l, now := newTestLedger()
		set(l, *now)
		if _, factor, ok := l.Step(*now); ok || factor != 1 {
			t.Errorf("%s: a change is announced", name)
		}
		if p := l.PricesAt(now.Add(24 * time.Hour)); p != l.Base {
			t.Errorf("%s: prices change to %+v", name, p)
		}
		if got := l.Lasts(100, *now); got != 100 {
			t.Errorf("%s: 100 days last %v", name, got)
		}
	}
}

// What a balance lasts counts the change: the days up to it stay, and a day
// after it uses the balance of factor days.
func TestLastsCountsTheChange(t *testing.T) {
	for _, c := range []struct{ days, until, factor, want float64 }{
		{5, 10, 2, 5},       // gone before the change
		{10, 10, 2, 10},     // gone on its day
		{100, 10, 2, 55},    // ten days, then 90 days' worth in 45
		{100, 0, 2, 50},     // the change is now
		{100, 10, 0.5, 190}, // prices that fall stretch it
		{math.Inf(1), 10, 2, math.Inf(1)},
		{100, 10, 0, 100}, // no factor, no change
	} {
		if got := Stretch(c.days, c.until, c.factor); got != c.want {
			t.Errorf("Stretch(%v, %v, %v) = %v, want %v", c.days, c.until, c.factor, got, c.want)
		}
	}
	l, now := newTestLedger()
	l.NextMarkup, l.NextFrom = 2, now.Add(10*24*time.Hour)
	if got := l.Lasts(100, *now); got != 55 {
		t.Fatalf("100 days with the change in 10: %v, want 55", got)
	}
	if got := l.Lasts(100, now.Add(11*24*time.Hour)); got != 100 {
		t.Fatalf("after the change days are days: %v", got)
	}
}

// The warning that a balance runs low counts the change too: a balance that
// lasts eleven days at this week's use lasts six and a half when prices
// double in two.
func TestLowBalanceWarningCountsTheChange(t *testing.T) {
	warned := func(step bool) []string {
		l, now := newTestLedger()
		if step {
			l.NextMarkup, l.NextFrom = 2, now.Add(2*24*time.Hour)
		}
		var got []string
		l.Warn = func(_ nostr.PubKey, state string, _ Account) { got = append(got, state) }
		pk := key()
		l.Credit(pk, 18_000)
		l.Use(pk, Usage{Queries: 700}) // 7,000 this week: 11,000 left last eleven days
		l.Flush()
		return got
	}
	if got := warned(false); len(got) != 0 {
		t.Fatalf("eleven days left and no change ahead: warned %v", got)
	}
	if got := warned(true); len(got) != 1 || got[0] != "low" {
		t.Fatalf("six and a half days left with the change: warned %v", got)
	}
}
