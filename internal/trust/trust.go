// Package trust is the phase 2 job: from the ledger of paying users and their
// follow lists it decides every key's tier and the allowance each sponsored
// follow (T2) draws from its sponsors.
//
// Each payer funds a sponsor pool worth Share of what they paid in the
// period, split evenly across the keys they follow. A key followed by several
// payers collects from every pool. A follow becomes T2 when its allowance
// reaches MinAllowance, so one payer following 10k throwaway keys splits the
// same pool 10k ways and sponsors nobody. Distance 1 only.
package trust

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
)

// Payer is one key's ledger entry, in millisats, as the relay's billing
// saves it: Balance is what is left, Paid what came in during the trailing
// period the pools are sized on.
type Payer struct {
	Balance int64 `json:"balance_msat"`
	Paid    int64 `json:"paid_msat"`
}

type Ledger map[nostr.PubKey]Payer

type Params struct {
	Share        float64 // of Paid that goes to the payer's sponsor pool
	MinAllowance float64 // sats per period a follow needs to be T2
	// Banned keys (the relay's blacklist) neither sponsor nor get sponsored;
	// a payer's pool is split among its other follows. nil bans nobody.
	Banned func(nostr.PubKey) bool
}

func (p Params) banned(pk nostr.PubKey) bool { return p.Banned != nil && p.Banned(pk) }

func DefaultParams() Params { return Params{Share: 0.2, MinAllowance: 10} }

// Result is what the gate and the metering read.
type Result struct {
	Tiers map[nostr.PubKey]gate.Tier `json:"-"`
	// Sponsors gives, for each T2 key, the sats per period each sponsor
	// funds; metering debits a T2 key's use from these balances pro rata.
	Sponsors map[nostr.PubKey]map[nostr.PubKey]float64 `json:"sponsors"`
}

// Allowance is the total a T2 key may draw per period.
func (r Result) Allowance(pk nostr.PubKey) float64 {
	var sum float64
	for _, v := range r.Sponsors[pk] {
		sum += v
	}
	return sum
}

// Compute decides the tiers. follows holds each payer's newest follow list;
// keys missing from it sponsor nobody.
func Compute(l Ledger, follows map[nostr.PubKey][]nostr.PubKey, p Params) Result {
	r := Result{Tiers: map[nostr.PubKey]gate.Tier{}, Sponsors: map[nostr.PubKey]map[nostr.PubKey]float64{}}
	for pk, e := range l {
		if e.Balance > 0 && !p.banned(pk) {
			r.Tiers[pk] = gate.T1
		}
	}
	shares := map[nostr.PubKey]map[nostr.PubKey]float64{}
	// sorted so float sums, and so the output, do not depend on map order
	for _, payer := range slices.SortedFunc(maps.Keys(r.Tiers), comparePK) {
		pool := p.Share * float64(max(l[payer].Paid, 0)) / 1000 // sats
		fs := slices.DeleteFunc(distinct(follows[payer], payer), p.banned)
		if pool <= 0 || len(fs) == 0 {
			continue
		}
		each := pool / float64(len(fs))
		for _, f := range fs {
			if r.Tiers[f] == gate.T1 {
				continue // pays for itself; its share of the pool is not handed on
			}
			if shares[f] == nil {
				shares[f] = map[nostr.PubKey]float64{}
			}
			shares[f][payer] = each
		}
	}
	for f, s := range shares {
		var sum float64
		for _, v := range s {
			sum += v
		}
		if sum >= p.MinAllowance {
			r.Tiers[f] = gate.T2
			r.Sponsors[f] = s
		}
	}
	return r
}

// distinct drops duplicates and the payer itself.
func distinct(pks []nostr.PubKey, self nostr.PubKey) []nostr.PubKey {
	seen := make(map[nostr.PubKey]struct{}, len(pks))
	out := make([]nostr.PubKey, 0, len(pks))
	for _, pk := range pks {
		if _, ok := seen[pk]; ok || pk == self {
			continue
		}
		seen[pk] = struct{}{}
		out = append(out, pk)
	}
	return out
}

func comparePK(a, b nostr.PubKey) int {
	for i := range a {
		if a[i] != b[i] {
			return int(a[i]) - int(b[i])
		}
	}
	return 0
}

// AllowFile renders the tiers in the gate's member file format, sorted.
func (r Result) AllowFile() []byte {
	var b []byte
	for _, pk := range slices.SortedFunc(maps.Keys(r.Tiers), comparePK) {
		b = append(b, pk.Hex()...)
		b = append(b, ' ')
		b = append(b, r.Tiers[pk].String()...)
		b = append(b, '\n')
	}
	return b
}

// SponsorsJSON renders Sponsors with hex keys: {t2: {sponsor: sats}}.
func (r Result) SponsorsJSON() ([]byte, error) {
	m := make(map[string]map[string]float64, len(r.Sponsors))
	for f, s := range r.Sponsors {
		ms := make(map[string]float64, len(s))
		for p, v := range s {
			ms[p.Hex()] = v
		}
		m[f.Hex()] = ms
	}
	return json.MarshalIndent(m, "", " ")
}

// LoadLedger reads the relay's ledger, {hex pubkey: {"balance_msat": n, "paid_msat": n, ...}}.
func LoadLedger(path string) (Ledger, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m map[string]Payer
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	l := make(Ledger, len(m))
	for h, p := range m {
		pk, err := nostr.PubKeyFromHex(h)
		if err != nil {
			return nil, fmt.Errorf("ledger key %q: %w", h, err)
		}
		l[pk] = p
	}
	return l, nil
}
