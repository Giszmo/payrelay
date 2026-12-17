package billing

import (
	"slices"
	"time"

	"fiatjaf.com/nostr"
)

// Payer is a key with a balance of its own, and when it last paid.
type Payer struct {
	Key nostr.PubKey
	// LastPaid is the end of the UTC day of the key's last payment. The
	// ledger keeps payments by the day and for Period only, so it is zero
	// for a key whose last payment is older than that.
	LastPaid time.Time
}

// FundedKeys are the keys that have a balance of their own right now, in
// the order of their keys. A balance only ever comes from a payment or a
// credit, so these are the paying members; a key that only draws on its
// sponsors is not among them, nor is one whose balance ran out.
func (l *Ledger) FundedKeys() []Payer {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Payer, 0, len(l.accounts))
	for pk, a := range l.accounts {
		if a.Balance <= 0 {
			continue
		}
		p := Payer{Key: pk}
		var last int64 = -1
		for d, amt := range a.Payments {
			if amt > 0 && d > last {
				last = d
			}
		}
		if last >= 0 {
			p.LastPaid = time.Unix((last+1)*86400, 0)
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Payer) int { return comparePK(a.Key, b.Key) })
	return out
}
