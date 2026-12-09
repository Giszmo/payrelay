package web

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/estimate"
)

func estSite(t *testing.T, lookup func(context.Context, nostr.PubKey) (estimate.Result, error)) (string, *Estimator) {
	_, _, _, s := newSite(t)
	e := &Estimator{Lookup: lookup}
	s.Estimates = e
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL, e
}

func getJSON(t *testing.T, url string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	return do(t, req)
}

func TestEstimatePricesWhatWasFound(t *testing.T) {
	pk := nostr.GetPublicKey(nostr.Generate())
	var asked atomic.Int32
	url, _ := estSite(t, func(_ context.Context, k nostr.PubKey) (estimate.Result, error) {
		asked.Add(1)
		if k != pk {
			t.Errorf("looked up %s", k.Hex()[:8])
		}
		// a median member, as measured: 2.8 MB published, 28.67 MB a month reaching it
		return estimate.Result{Days: 90, Events: 5000, Published: 2_800_000, Follows: 401, Sampled: 25,
			FeedMonth: 27_000_000, MentionsMonth: 1_666_667, MentionsMore: true, Relay: "wss://relay.example/"}, nil
	})
	code, e := getJSON(t, url+"/api/estimate/"+nip19.EncodeNpub(pk))
	if code != 200 {
		t.Fatalf("%d %v", code, e)
	}
	// the median example of the price sheet, by the same arithmetic
	_, sheet := getJSON(t, url+"/api/prices")
	median := sheet["examples"].([]any)[0].(map[string]any)["month_usd"].(float64)
	if got := e["month_usd"].(float64); median <= 0 || math.Abs(got-median) > 0.0002 {
		t.Errorf("month $%v, the median example is $%v", got, median)
	}
	if e["stored_mb"] != 2.8 || e["download_mb_month"] != 86.0 || e["refetch"] != 3.0 || e["relay"] != "relay.example" || e["mentions_more"] != true || e["pubkey"] != pk.Hex() {
		t.Errorf("found: %v", e)
	}
	// everything is in dollars, and the parts add up
	for _, f := range []string{"storage", "download", "work", "month"} {
		if usd := e[f+"_usd"].(float64); usd <= 0 {
			t.Errorf("%s: $%v", f, usd)
		}
	}
	for k := range e {
		if strings.Contains(k, "sats") || strings.Contains(k, "btc") {
			t.Errorf("the estimate has a field %q", k)
		}
	}
	if sum := e["storage_usd"].(float64) + e["download_usd"].(float64) + e["work_usd"].(float64); math.Abs(sum-e["month_usd"].(float64)) > 2e-6 {
		t.Errorf("dollar parts %v do not add up to %v", sum, e["month_usd"])
	}
	// three months of publishing cost storage_usd a month, so one more month adds a third
	if g := e["growth_usd_month"].(float64); math.Abs(g-e["storage_usd"].(float64)/3) > 1e-6 {
		t.Errorf("growth $%v with storage $%v", g, e["storage_usd"])
	}
	if sheet["estimate"] != true {
		t.Error("the price sheet does not offer the estimate")
	}
	// the answer is kept: asked again, by hex this time, nobody is looked up
	if code, again := getJSON(t, url+"/api/estimate/"+pk.Hex()); code != 200 || again["month_usd"] != e["month_usd"] || asked.Load() != 1 {
		t.Errorf("second ask: %d, %d lookups", code, asked.Load())
	}
	if code, _ := getJSON(t, url+"/api/estimate/nsec1notakey"); code != 400 {
		t.Errorf("a bad key: %d", code)
	}
}

func TestEstimateLookupsAreLimited(t *testing.T) {
	var asked atomic.Int32
	release := make(chan struct{})
	url, e := estSite(t, func(ctx context.Context, _ nostr.PubKey) (estimate.Result, error) {
		asked.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return estimate.Result{Days: 90, Relay: "wss://r"}, nil
	})
	e.PerMinute, e.PerIP, e.AtOnce = 4, 3, 2
	ip := "203.0.113.1"
	e.ClientIP = func(*http.Request) string { return ip }
	key := func() string { return nostr.GetPublicKey(nostr.Generate()).Hex() }

	// the same key asked for by many at once is looked up once
	same := key()
	var wg sync.WaitGroup
	codes := make([]int, 5)
	for i := range codes {
		wg.Add(1)
		go func() { defer wg.Done(); codes[i], _ = getJSON(t, url+"/api/estimate/"+same) }()
	}
	waitUntil(t, func() bool { return asked.Load() == 1 })
	// a second lookup may run next to it, a third must wait its turn
	other := make(chan int)
	go func() { c, _ := getJSON(t, url+"/api/estimate/"+key()); other <- c }()
	waitUntil(t, func() bool { return asked.Load() == 2 })
	if code, m := getJSON(t, url+"/api/estimate/"+key()); code != http.StatusTooManyRequests {
		t.Fatalf("a third lookup at once: %d %v", code, m)
	}
	close(release)
	wg.Wait()
	for _, c := range codes {
		if c != 200 {
			t.Fatalf("the shared lookup: %v", codes)
		}
	}
	if c := <-other; c != 200 || asked.Load() != 2 {
		t.Fatalf("other %d, %d lookups", c, asked.Load())
	}
	// one address has three a minute; the refused third at once did not count
	if code, _ := getJSON(t, url+"/api/estimate/"+key()); code != 200 {
		t.Fatalf("the third of one address: %d", code)
	}
	if code, _ := getJSON(t, url+"/api/estimate/"+key()); code != http.StatusTooManyRequests {
		t.Fatalf("the fourth of one address: %d", code)
	}
	// what is kept is still served to it
	if code, _ := getJSON(t, url+"/api/estimate/"+same); code != 200 {
		t.Fatalf("a kept answer past the limit: %d", code)
	}
	// another address gets the fourth of the minute, and then everybody is out
	ip = "203.0.113.2"
	if code, _ := getJSON(t, url+"/api/estimate/"+key()); code != 200 {
		t.Fatalf("another address: %d", code)
	}
	if code, _ := getJSON(t, url+"/api/estimate/"+key()); code != http.StatusTooManyRequests {
		t.Fatalf("the fifth of the minute: %d", code)
	}
	if asked.Load() != 4 {
		t.Fatalf("%d lookups with 4 a minute", asked.Load())
	}
}

func TestEstimateFailureIsNotKept(t *testing.T) {
	fail := true
	url, _ := estSite(t, func(context.Context, nostr.PubKey) (estimate.Result, error) {
		if fail {
			return estimate.Result{}, estimate.ErrNoRelay
		}
		return estimate.Result{Days: 90, Relay: "wss://r"}, nil
	})
	k := nostr.GetPublicKey(nostr.Generate()).Hex()
	if code, m := getJSON(t, url+"/api/estimate/"+k); code != http.StatusBadGateway || m["error"] == "" {
		t.Fatalf("no relay: %d %v", code, m)
	}
	fail = false
	// a key nobody knows is an answer of zeros, not an error
	if code, m := getJSON(t, url+"/api/estimate/"+k); code != 200 || m["month_usd"] != 0.0 || m["events"] != 0.0 {
		t.Fatalf("after the relays came back: %d %v", code, m)
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("timed out")
}

// a lookup that blows up gives its key and its place back
func TestEstimateSurvivesALookupThatPanics(t *testing.T) {
	boom := true
	url, e := estSite(t, func(context.Context, nostr.PubKey) (estimate.Result, error) {
		if boom {
			panic("boom")
		}
		return estimate.Result{Days: 90, Relay: "wss://r"}, nil
	})
	e.AtOnce = 1
	k := nostr.GetPublicKey(nostr.Generate()).Hex()
	if resp, err := http.Get(url + "/api/estimate/" + k); err == nil {
		resp.Body.Close()
		if resp.StatusCode == 200 {
			t.Fatal("a panic answered 200")
		}
	}
	boom = false
	if code, m := getJSON(t, url+"/api/estimate/"+k); code != 200 {
		t.Fatalf("the same key after a panic: %d %v", code, m)
	}
}

// An estimate is priced at the prices of now: after an announced change
// came, a month costs what the price sheet's example of the same use costs.
func TestEstimateFollowsAChangeOfPrices(t *testing.T) {
	pk := nostr.GetPublicKey(nostr.Generate())
	_, l, _, s := newSite(t)
	s.Estimates = &Estimator{Lookup: func(context.Context, nostr.PubKey) (estimate.Result, error) {
		return estimate.Result{Days: 90, Events: 5000, Published: 2_800_000, Follows: 401, Sampled: 25,
			FeedMonth: 27_000_000, MentionsMonth: 1_666_667, Relay: "wss://relay.example/"}, nil
	}}
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	before := billing.DefaultPrices().MonthUSD(billing.Profiles()[0])
	l.NextMarkup, l.NextFrom = 2*l.Base.Markup, time.Now().Add(-time.Hour)
	code, e := getJSON(t, srv.URL+"/api/estimate/"+nip19.EncodeNpub(pk))
	if code != 200 {
		t.Fatalf("%d %v", code, e)
	}
	_, sheet := getJSON(t, srv.URL+"/api/prices")
	median := sheet["examples"].([]any)[0].(map[string]any)["month_usd"].(float64)
	if got := e["month_usd"].(float64); math.Abs(got-2*before) > 0.0002 || math.Abs(got-median) > 0.0002 {
		t.Errorf("month $%v after prices doubled; it was $%v, and the median example is $%v", got, before, median)
	}
}
