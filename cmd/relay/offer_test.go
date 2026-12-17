package main

import (
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/billing"
)

func TestOfferEnd(t *testing.T) {
	day, until, err := offerEnd("2027-02-01")
	if err != nil || !day.Equal(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)) || !until.Equal(time.Date(2027, 2, 1, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("2027-02-01: %v %v %v", day, until, err)
	}
	// 12:00 UTC is midnight where the day begins last, so "before 1
	// February" holds in every time zone until then
	last := time.FixedZone("UTC-12", -12*3600)
	if got := until.In(last); got.Day() != 1 || got.Hour() != 0 {
		t.Fatalf("the offer ends at %v where the day begins last", got)
	}
	if day, until, err = offerEnd(""); err != nil || !day.IsZero() || !until.IsZero() {
		t.Fatalf("no day: %v %v %v", day, until, err)
	}
	for _, bad := range []string{"1 February 2027", "2027-02-30", "2027-2-1", "2027-02-01T00:00:00Z", "soon"} {
		if day, until, err = offerEnd(bad); err == nil || !day.IsZero() || !until.IsZero() {
			t.Errorf("%q: %v %v %v", bad, day, until, err)
		}
	}
}

func TestOfferLine(t *testing.T) {
	_, until, _ := offerEnd("2027-02-01")
	for now, want := range map[time.Time]string{
		time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC): "ends on 1 February 2027 12:00 UTC, in 54 days;",
		time.Date(2027, 2, 11, 12, 0, 0, 0, time.UTC): "ended on 1 February 2027 12:00 UTC, 10 days ago;",
	} {
		if got := offerLine(until, now); !strings.Contains(got, want) {
			t.Errorf("at %v: %q lacks %q", now, got, want)
		}
	}
}

func TestPriceLine(t *testing.T) {
	_, from, _ := offerEnd("2027-02-01")
	for now, want := range map[time.Time]string{
		time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC): "prices: markup 50 until 1 February 2027 12:00 UTC, in 54 days, then 100 (all prices times 2)",
		time.Date(2027, 2, 11, 12, 0, 0, 0, time.UTC): "prices: markup 100 since 1 February 2027 12:00 UTC, 10 days ago (50 before)",
	} {
		if got := priceLine(50, 100, from, now); got != want {
			t.Errorf("at %v: %q, want %q", now, got, want)
		}
	}
}

// A warning names an announced change of prices where it makes the days
// another number, and only then.
func TestWarningNamesTheChangeOfPrices(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	day := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	l := billing.NewLedger(billing.DefaultPrices())
	l.Now = func() time.Time { return now }
	week := billing.Days{}
	week.Add(now, 7_000) // 1,000 a day
	account := func(balance int64) billing.Account { return billing.Account{Balance: balance, Used: week} }
	pk := nostr.GetPublicKey(nostr.Generate())
	// no change announced
	if days, why := warnDays(l, account(10_000), now, time.Time{}); days != 10 || why != "" {
		t.Fatalf("no change: %v %q", days, why)
	}
	// prices double in 2 days: 10 days become 2 + 8/2
	l.NextMarkup, l.NextFrom = 2*l.Base.Markup, now.Add(48*time.Hour)
	days, why := warnDays(l, account(10_000), now, day)
	if days != 6 || why != ", counting the higher prices from 1 February 2027" {
		t.Fatalf("a doubling in two days: %v %q", days, why)
	}
	if got := warnText("Mammut", "", pk, "low", account(10_000), days, why, ""); !strings.Contains(got, "which lasts about 6 more days at your use this week, counting the higher prices from 1 February 2027.") {
		t.Fatalf("the warning: %s", got)
	}
	// a balance that is used up before the change: no reason to name
	if days, why := warnDays(l, account(1_500), now, day); days != 1.5 || why != "" {
		t.Fatalf("used up before the change: %v %q", days, why)
	}
	// prices fall
	l.NextMarkup = l.Base.Markup / 2
	if days, why := warnDays(l, account(10_000), now, day); days != 18 || why != ", counting the lower prices from 1 February 2027" {
		t.Fatalf("prices halve in two days: %v %q", days, why)
	}
	// once it came nothing is ahead to name
	now = now.Add(72 * time.Hour)
	if _, why := warnDays(l, account(10_000), now, day); why != "" {
		t.Fatalf("after the change: %q", why)
	}
}
