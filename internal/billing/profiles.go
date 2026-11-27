package billing

import "time"

// Profile is a month of one member's use, for price sheets and calibration.
type Profile struct {
	Name        string
	StoredBytes int64 // kept stored all month
	Usage       Usage
}

// Profiles are measured active nostr.wine members (cmd/usage, 2026-11-27,
// PRICING.md): stored bytes are their public events on nostr.wine; served
// is three times the unique bytes their follows published plus the events
// that mention them (several devices, clients that refetch). Queries,
// connections and store time per query are assumptions.
func Profiles() []Profile {
	return []Profile{
		{"median member", 2_800_000, Usage{Served: 86_000_000, Queries: 5_000, Work: 5 * time.Second, Conns: 600}},
		{"90th percentile", 16_000_000, Usage{Served: 513_000_000, Queries: 20_000, Work: 20 * time.Second, Conns: 1_500}},
		{"99th percentile", 33_000_000, Usage{Served: 800_000_000, Queries: 60_000, Work: 60 * time.Second, Conns: 3_000}},
	}
}

// MonthSats is what p costs over Period at btcUSD.
func (p Prices) MonthSats(pr Profile, btcUSD float64) float64 {
	return p.Msat(pr.Usage, pr.StoredBytes, Period, btcUSD) / 1000
}
