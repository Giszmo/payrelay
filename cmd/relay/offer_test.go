package main

import (
	"strings"
	"testing"
	"time"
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
