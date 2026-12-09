package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/estimate"
)

// Estimator answers GET /api/estimate/<key>: what a key's public activity
// of the last months would cost here. Looking a key up means dozens of
// queries to public relays, on anybody's request, so answers are kept, a
// key being looked up is not looked up twice at once, and fresh lookups are
// limited per minute, for everybody and for one address.
type Estimator struct {
	// Lookup measures a key (estimate.Source.Estimate).
	Lookup func(ctx context.Context, pk nostr.PubKey) (estimate.Result, error)
	// ClientIP names the address a request comes from; nil: the peer's.
	ClientIP  func(r *http.Request) string
	PerMinute int           // fresh lookups a minute (0: 10)
	PerIP     int           // of them, for one address (0: 3)
	AtOnce    int           // lookups running at once (0: 3)
	Keep      time.Duration // how long an answer is kept (0: 6 h)
	Timeout   time.Duration // per lookup (0: 25 s)

	mu      sync.Mutex
	cache   map[nostr.PubKey]estimated
	flying  map[nostr.PubKey]chan struct{}
	window  time.Time
	issued  int
	perIP   map[string]int
	running int
}

type estimated struct {
	res estimate.Result
	at  time.Time
}

var errEstimateBusy = errors.New("too many estimates right now; try again in a minute")

func (e *Estimator) or(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// get returns the kept answer for pk or looks it up.
func (e *Estimator) get(r *http.Request, pk nostr.PubKey) (estimate.Result, error) {
	keep := e.Keep
	if keep <= 0 {
		keep = 6 * time.Hour
	}
	for {
		now := time.Now()
		e.mu.Lock()
		if c, ok := e.cache[pk]; ok && now.Sub(c.at) < keep {
			e.mu.Unlock()
			return c.res, nil
		}
		if wait, ok := e.flying[pk]; ok { // somebody is asking the same: take their answer
			e.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-r.Context().Done():
				return estimate.Result{}, r.Context().Err()
			}
		}
		if now.Sub(e.window) >= time.Minute {
			e.window, e.issued, e.perIP = now, 0, map[string]int{}
		}
		ip := r.RemoteAddr
		if e.ClientIP != nil {
			ip = e.ClientIP(r)
		}
		if e.issued >= e.or(e.PerMinute, 10) || e.perIP[ip] >= e.or(e.PerIP, 3) || e.running >= e.or(e.AtOnce, 3) {
			e.mu.Unlock()
			return estimate.Result{}, errEstimateBusy
		}
		e.issued++
		e.perIP[ip]++
		e.running++
		done := make(chan struct{})
		if e.flying == nil {
			e.flying, e.cache = map[nostr.PubKey]chan struct{}{}, map[nostr.PubKey]estimated{}
		}
		e.flying[pk] = done
		e.mu.Unlock()

		timeout := e.Timeout
		if timeout <= 0 {
			timeout = 25 * time.Second
		}
		return e.lookup(pk, done, timeout)
	}
}

// lookup runs one lookup and keeps its answer. Whatever happens in it, the
// key and its place are given back, or nobody could ask for that key again.
func (e *Estimator) lookup(pk nostr.PubKey, done chan struct{}, timeout time.Duration) (res estimate.Result, err error) {
	ok := false
	defer func() {
		e.mu.Lock()
		e.running--
		delete(e.flying, pk)
		if ok && err == nil {
			if len(e.cache) >= 2000 { // a full table starts over rather than grow
				e.cache = map[nostr.PubKey]estimated{}
			}
			e.cache[pk] = estimated{res, time.Now()}
		}
		e.mu.Unlock()
		close(done)
	}()
	// not the request's context: whoever asked may leave, and the answer
	// is still worth keeping for the next one
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	res, err = e.Lookup(ctx, pk)
	ok = true
	return res, err
}

// estimateInfo is the answer: what was found, in MB, and what it comes to
// at today's prices.
type estimateInfo struct {
	Pubkey          string  `json:"pubkey"`
	Days            int     `json:"days"`
	Events          int     `json:"events"`
	PublishedMB     float64 `json:"published_mb"` // the key's own events in those days
	PublishedScaled bool    `json:"published_scaled"`
	Follows         int     `json:"follows"`
	Sampled         int     `json:"sampled"`
	FeedMB          float64 `json:"feed_mb_month"`     // what its follows publish in a month
	MentionsMB      float64 `json:"mentions_mb_month"` // notes, reactions, zaps and messages that tag it
	MentionsMore    bool    `json:"mentions_more"`
	Refetch         int     `json:"refetch"`           // downloads are assumed to be this many times feed and mentions
	DownloadMB      float64 `json:"download_mb_month"` // that
	StoredMB        float64 `json:"stored_mb"`         // the published events, kept here
	StorageSats     float64 `json:"storage_sats"`      // per month
	DownloadSats    float64 `json:"download_sats"`
	WorkSats        float64 `json:"work_sats"` // queries and connections that come with that much downloading
	MonthSats       float64 `json:"month_sats"`
	// GrowthSats is what a month's storage bill grows by with every further
	// month of publishing at this rate.
	GrowthSats float64 `json:"growth_sats_month"`
	// The same in dollars, which is what the pages say: prices are set in
	// dollars, so a month to come has a dollar price, and its price in sats
	// is only known at today's BTCUSD.
	StorageUSD  float64 `json:"storage_usd"`
	DownloadUSD float64 `json:"download_usd"`
	WorkUSD     float64 `json:"work_usd"`
	MonthUSD    float64 `json:"month_usd"`
	GrowthUSD   float64 `json:"growth_usd_month"`
	BTCUSD      float64 `json:"btc_usd"` // the sats above are at this price
	Relay       string  `json:"relay"`   // the public relay that was asked, by host
}

func (s *Server) estimate(w http.ResponseWriter, r *http.Request) {
	pk, err := parseKey(r.PathValue("key"))
	if err != nil {
		fail(w, http.StatusBadRequest, errors.New("that is not an npub or a hex public key"))
		return
	}
	btc := s.BTCUSD()
	if btc <= 0 {
		fail(w, http.StatusServiceUnavailable, errors.New("prices are unavailable until the relay knows the BTC price"))
		return
	}
	res, err := s.Estimates.get(r, pk)
	switch {
	case errors.Is(err, errEstimateBusy):
		w.Header().Set("Retry-After", "60")
		fail(w, http.StatusTooManyRequests, err)
		return
	case err != nil:
		fail(w, http.StatusBadGateway, errors.New("the public relays did not answer; try again later"))
		return
	}
	p := s.Ledger.Prices
	g := billing.Guess(res.Published, res.FeedMonth+res.MentionsMonth)
	sats := func(pr billing.Profile) float64 { return p.MonthSats(pr, btc) }
	storage := sats(billing.Profile{StoredBytes: g.StoredBytes})
	download := sats(billing.Profile{Usage: billing.Usage{Served: g.Usage.Served}})
	total := sats(g)
	storageUSD := p.MonthUSD(billing.Profile{StoredBytes: g.StoredBytes})
	downloadUSD := p.MonthUSD(billing.Profile{Usage: billing.Usage{Served: g.Usage.Served}})
	totalUSD := p.MonthUSD(g)
	grow := float64(billing.Period) / (float64(res.Days) * 24 * float64(time.Hour))
	host := res.Relay
	if u, err := url.Parse(res.Relay); err == nil && u.Host != "" {
		host = u.Host
	}
	w.Header().Set("Cache-Control", "private, max-age=600")
	writeJSON(w, estimateInfo{
		Pubkey: pk.Hex(), Days: res.Days, Events: res.Events,
		PublishedMB: mb(res.Published), PublishedScaled: res.OwnScaled,
		Follows: res.Follows, Sampled: res.Sampled, FeedMB: mb(res.FeedMonth),
		MentionsMB: mb(res.MentionsMonth), MentionsMore: res.MentionsMore,
		Refetch: billing.Refetch, DownloadMB: mb(g.Usage.Served), StoredMB: mb(g.StoredBytes),
		StorageSats: round(storage, 2), DownloadSats: round(download, 2), WorkSats: round(max(total-storage-download, 0), 2),
		MonthSats:  round(total, 2),
		GrowthSats: round(storage*grow, 2),
		StorageUSD: round(storageUSD, 6), DownloadUSD: round(downloadUSD, 6), WorkUSD: round(max(totalUSD-storageUSD-downloadUSD, 0), 6),
		MonthUSD: round(totalUSD, 6), GrowthUSD: round(storageUSD*grow, 6), BTCUSD: btc,
		Relay: host,
	})
}

func mb(bytes int64) float64 { return round(float64(bytes)/1e6, 3) }
