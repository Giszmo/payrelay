package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"sync/atomic"
	"time"
)

// Rate is the BTC price in USD: a fixed one, or one fetched from a feed
// that answers {"USD": price} (mempool.space/api/v1/prices). Until the first
// fetch succeeds it is 0, and billing waits.
type Rate struct {
	Fixed float64
	URL   string
	bits  atomic.Uint64
	at    atomic.Int64 // unix time of the last good fetch
}

func (r *Rate) USD() float64 {
	if r.Fixed > 0 {
		return r.Fixed
	}
	return math.Float64frombits(r.bits.Load())
}

// Run refreshes the price every period. A failed fetch keeps the last price;
// one older than stale is dropped (0), so nothing is billed at a price that
// may be far off.
func (r *Rate) Run(ctx context.Context, every, stale time.Duration) {
	if r.Fixed > 0 {
		return
	}
	for {
		if p, err := r.fetch(ctx); err != nil {
			log.Printf("btc price: %v", err)
			if at := r.at.Load(); at > 0 && time.Since(time.Unix(at, 0)) > stale {
				r.bits.Store(0)
			}
		} else {
			r.bits.Store(math.Float64bits(p))
			r.at.Store(time.Now().Unix())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

func (r *Rate) fetch(ctx context.Context) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var out struct {
		USD float64 `json:"USD"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	if out.USD < 1000 || out.USD > 10_000_000 {
		return 0, fmt.Errorf("implausible price %v from %s", out.USD, r.URL)
	}
	return out.USD, nil
}
