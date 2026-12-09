package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

// Rate is the BTC price in USD: a fixed one, or one fetched from a feed
// that answers {"USD": price} (mempool.space/api/v1/prices). Until there is
// one it is 0, and no invoice is made.
type Rate struct {
	Fixed float64
	URL   string
	// Path, when set, is a file that keeps the last fetched price and when
	// it was fetched. Load takes the price from it, so that a relay started
	// while the feed does not answer goes on with the price it had, for as
	// long as it would have kept it without the restart.
	Path  string
	bits  atomic.Uint64
	at    atomic.Int64 // unix time of the last good fetch
	stale atomic.Int64 // the age, in ns, past which the price is not used; set by Load and Run
}

// USD is 0 while there is no price or the last one is older than stale: the
// age is looked at here too, as Run only looks when a fetch has failed, which
// may be a whole period after the price got too old.
func (r *Rate) USD() float64 {
	if r.Fixed > 0 {
		return r.Fixed
	}
	if at, stale := r.at.Load(), time.Duration(r.stale.Load()); at > 0 && stale > 0 && time.Since(time.Unix(at, 0)) > stale {
		return 0
	}
	return math.Float64frombits(r.bits.Load())
}

// plausible bounds what is taken for a BTC price, from the feed or the file.
func plausible(usd float64) bool { return usd >= 1000 && usd <= 10_000_000 }

// savedRate is the content of Rate.Path.
type savedRate struct {
	USD float64 `json:"usd"`
	At  int64   `json:"fetched"` // unix time
}

// Load takes the price that an earlier run fetched and kept in Path, unless
// it is older than stale. Its age goes on counting from when it was fetched.
// A file that is missing, unreadable, from the future or holds no plausible
// price is passed over: the relay starts without a price, as it does without
// the file, and the error only says why.
func (r *Rate) Load(stale time.Duration) error {
	if r.Fixed > 0 || r.Path == "" {
		return nil
	}
	r.stale.Store(int64(stale))
	b, err := os.ReadFile(r.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var s savedRate
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("%s: %w", r.Path, err)
	}
	if !plausible(s.USD) {
		return fmt.Errorf("%s: implausible price %v", r.Path, s.USD)
	}
	age := time.Since(time.Unix(s.At, 0))
	if s.At <= 0 || age < -time.Minute {
		return fmt.Errorf("%s: fetched at %d, which is not in the past", r.Path, s.At)
	}
	if age > stale {
		return fmt.Errorf("%s: the price is %v old, too old to use", r.Path, age.Round(time.Second))
	}
	r.bits.Store(math.Float64bits(s.USD))
	r.at.Store(s.At)
	return nil
}

// save keeps the price just fetched in Path. The file is replaced in one
// step, so a crash leaves the old one or the new one.
func (r *Rate) save(usd float64, at int64) error {
	b, err := json.Marshal(savedRate{USD: usd, At: at})
	if err != nil {
		return err
	}
	tmp := r.Path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.Path)
}

// Run refreshes the price every period. A failed fetch keeps the last price,
// fetched by this run or taken by Load; one older than stale is dropped (0),
// so no invoice is made at a price that may be far off.
func (r *Rate) Run(ctx context.Context, every, stale time.Duration) {
	if r.Fixed > 0 {
		return
	}
	r.stale.Store(int64(stale))
	for {
		if p, err := r.fetch(ctx); err != nil {
			log.Printf("btc price: %v", err)
			if at := r.at.Load(); at > 0 && time.Since(time.Unix(at, 0)) > stale {
				r.bits.Store(0)
			}
		} else {
			at := time.Now().Unix()
			r.bits.Store(math.Float64bits(p))
			r.at.Store(at)
			if r.Path != "" {
				if err := r.save(p, at); err != nil {
					log.Printf("btc price: not kept for a restart: %v", err)
				}
			}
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
	if !plausible(out.USD) {
		return 0, fmt.Errorf("implausible price %v from %s", out.USD, r.URL)
	}
	return out.USD, nil
}
