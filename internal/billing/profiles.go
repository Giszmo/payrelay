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

// Refetch is how many times over a member is assumed to download what
// reaches it: several devices, and clients that fetch the same events again.
const Refetch = 3

// Guess is a month of use for a key that keeps stored bytes here and whose
// follows and mentions come to inflow bytes a month: it downloads Refetch
// times the inflow, and its queries, their store time and its connections
// follow the downloads along the measured Profiles, as nobody knows those
// about their own use.
func Guess(stored, inflow int64) Profile {
	served := inflow * Refetch
	pts := append([]Profile{{}}, Profiles()...)
	i := 1
	for i < len(pts)-1 && served > pts[i].Usage.Served {
		i++
	}
	lo, hi := pts[i-1].Usage, pts[i].Usage
	at := float64(served-lo.Served) / float64(hi.Served-lo.Served) // past the last profile: along its slope
	mix := func(a, b int64) int64 { return max(int64(float64(a)+at*float64(b-a)), 0) }
	return Profile{Name: "estimate", StoredBytes: stored, Usage: Usage{
		Served: served, Queries: mix(lo.Queries, hi.Queries), Work: time.Duration(mix(int64(lo.Work), int64(hi.Work))), Conns: mix(lo.Conns, hi.Conns)}}
}

// MonthUSD is what pr costs over Period in dollars, the currency prices are
// set in: what an estimate of months to come can say without guessing the
// BTC price of those months.
func (p Prices) MonthUSD(pr Profile) float64 {
	return p.USD(pr.Usage, pr.StoredBytes, Period) * p.Markup
}

// MonthSats is what p costs over Period at btcUSD.
func (p Prices) MonthSats(pr Profile, btcUSD float64) float64 {
	return p.Msat(pr.Usage, pr.StoredBytes, Period, btcUSD) / 1000
}
