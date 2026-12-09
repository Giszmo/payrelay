// Package trust is the phase 2 job: from the ledger of paying users and their
// follow lists it decides every key's tier and who sponsors whom.
//
// Half of what a payer pays goes to its sponsor pool (billing does that), and
// every key the payer follows may draw on it: that key is T2. The ledger caps
// each follow at a tenth of what the payer put in and all of them at the
// pool, so one payer following 10k throwaway keys spends its pool at most,
// which it paid for. Distance 1 only.
package trust

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/gate"
)

// Payer is one key's ledger entry, in nano-dollars, as the relay's billing
// saves it: Balance is its own money, Pool what is left for its follows
// without end, Parts what is left for them of the payments whose pool share
// ends, as far as it had not ended when the file was written.
type Payer struct {
	Balance int64 `json:"balance_nusd"`
	Pool    int64 `json:"pool_nusd"`
	Parts   int64 `json:"pool_parts_left_nusd"`
}

type Ledger map[nostr.PubKey]Payer

// Sponsors lists the keys with something left in their pool, sorted: the
// ones whose follow lists matter. A pool outlasts its payer's own balance.
func (l Ledger) Sponsors() []nostr.PubKey {
	var out []nostr.PubKey
	for pk, e := range l {
		if e.Pool > 0 || e.Parts > 0 {
			out = append(out, pk)
		}
	}
	slices.SortFunc(out, comparePK)
	return out
}

type Params struct {
	// Banned keys (the relay's blacklist) neither sponsor nor get sponsored.
	// nil bans nobody.
	Banned func(nostr.PubKey) bool
}

func (p Params) banned(pk nostr.PubKey) bool { return p.Banned != nil && p.Banned(pk) }

// Result is what the gate and the metering read.
type Result struct {
	Tiers map[nostr.PubKey]gate.Tier `json:"-"`
	// Sponsors gives, for each followed key, the payers whose pools it may
	// draw on, sorted. A key with its own balance is listed too: it falls
	// back on them when the balance runs out.
	Sponsors map[nostr.PubKey][]nostr.PubKey `json:"sponsors"`
	// Sponsored counts, for each payer with a pool, the keys its pool is
	// open to: what Sponsors says, seen from the payer.
	Sponsored map[nostr.PubKey]int `json:"-"`
}

// Compute decides the tiers. follows holds each payer's newest follow list;
// keys missing from it sponsor nobody.
func Compute(l Ledger, follows map[nostr.PubKey][]nostr.PubKey, p Params) Result {
	r := Result{Tiers: map[nostr.PubKey]gate.Tier{}, Sponsors: map[nostr.PubKey][]nostr.PubKey{}, Sponsored: map[nostr.PubKey]int{}}
	for pk, e := range l {
		if e.Balance > 0 && !p.banned(pk) {
			r.Tiers[pk] = gate.T1
		}
	}
	for _, payer := range l.Sponsors() { // sorted, so the output does not depend on map order
		r.Sponsored[payer] = 0
		if p.banned(payer) {
			continue
		}
		for _, f := range slices.DeleteFunc(distinct(follows[payer], payer), p.banned) {
			r.Sponsored[payer]++
			r.Sponsors[f] = append(r.Sponsors[f], payer)
			if r.Tiers[f] != gate.T1 {
				r.Tiers[f] = gate.T2
			}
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

// SponsorsJSON renders Sponsors with hex keys: {followed: [sponsor, ...]}.
func (r Result) SponsorsJSON() ([]byte, error) {
	m := make(map[string][]string, len(r.Sponsors))
	for f, sps := range r.Sponsors {
		hs := make([]string, len(sps))
		for i, sp := range sps {
			hs[i] = sp.Hex()
		}
		m[f.Hex()] = hs
	}
	return json.MarshalIndent(m, "", " ")
}

// LoadLedger reads the relay's ledger, {hex pubkey: {"balance_nusd": n, "pool_nusd": n, "pool_parts_left_nusd": n, ...}}.
// One that counts in millisats (from before the ledger counted in dollars)
// is refused: read as it is, nobody in it would sponsor anybody.
func LoadLedger(path string) (Ledger, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if bytes.Contains(b, []byte(`"balance_msat"`)) {
		return nil, fmt.Errorf("%s counts in millisats: turn it into dollars with cmd/todollars first", path)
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
