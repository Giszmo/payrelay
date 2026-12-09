package trust

import (
	"encoding/json"
	"os"
	"sync"
	"time"

	"fiatjaf.com/nostr"
)

// Pool is what the job found out about one payer's sponsor pool, for the
// member page to tell the payer: a follow list with secret keys in it, or none
// at all, sponsors nobody, and nothing else would say so.
type Pool struct {
	// Own: the payer made a list of its own, which counts instead of its
	// follow list. Entries are then the keys on it, and List says nothing.
	Own       bool `json:"own,omitempty"`
	List      bool `json:"list"`              // a follow list was found
	Entries   int  `json:"entries,omitempty"` // the p tags in it
	Invalid   int  `json:"invalid,omitempty"` // those of them that are no public key
	Sponsored int  `json:"sponsored"`         // the keys the pool is open to
}

// Pools is the job's report on every payer with a pool.
type Pools struct {
	// Checked is when the run read the ledger, in unix seconds: a payment
	// credited before it is covered.
	Checked int64           `json:"checked"`
	Payers  map[string]Pool `json:"payers"` // by hex key
}

// Count reads a kind 3 list like Follows, and counts its p tags and those
// that do not hold a public key: not 64 hex digits, or not a point on the
// curve, which is what half of all secret keys pasted there come to.
func Count(e nostr.Event) (entries, invalid int) {
	for t := range e.Tags.FindAll("p") {
		entries++
		if _, err := nostr.PubKeyFromHex(t[1]); err != nil {
			invalid++
		}
	}
	return entries, invalid
}

// Report puts together what the page says about each payer's pool. own
// are the payers' own lists as the run read them.
func Report(checked time.Time, payers []nostr.PubKey, lists map[nostr.PubKey]nostr.Event, own map[nostr.PubKey][]nostr.PubKey, r Result) Pools {
	out := Pools{Checked: checked.Unix(), Payers: make(map[string]Pool, len(payers))}
	for _, pk := range payers {
		p := Pool{Sponsored: r.Sponsored[pk]}
		if keys, ok := own[pk]; ok {
			p.Own, p.Entries = true, len(keys)
		} else if e, ok := lists[pk]; ok {
			p.List = true
			p.Entries, p.Invalid = Count(e)
		}
		out.Payers[pk.Hex()] = p
	}
	return out
}

func (p Pools) JSON() ([]byte, error) { return json.MarshalIndent(p, "", " ") }

// PoolsFile is the relay's view of the job's report: read again when the
// file changed, looked at once a second at most.
type PoolsFile struct {
	Path string

	mu     sync.Mutex
	looked time.Time
	mod    time.Time
	size   int64
	pools  Pools
}

// Get returns what the job found for pk and when it last checked. ok is
// false for a key the last run did not cover: no pool, or a payment the job
// has not seen yet.
func (f *PoolsFile) Get(pk nostr.PubKey) (p Pool, checked time.Time, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if now := time.Now(); now.Sub(f.looked) >= time.Second {
		f.looked = now
		if st, err := os.Stat(f.Path); err == nil && (!st.ModTime().Equal(f.mod) || st.Size() != f.size) {
			var fresh Pools
			if b, err := os.ReadFile(f.Path); err == nil && json.Unmarshal(b, &fresh) == nil {
				f.pools, f.mod, f.size = fresh, st.ModTime(), st.Size()
			}
		}
	}
	p, ok = f.pools.Payers[pk.Hex()]
	return p, time.Unix(f.pools.Checked, 0), ok
}

// LoadListed reads from the job's report at path which payers sponsor the
// keys on a list of their own, as of the run that wrote it. No file: none.
func LoadListed(path string) (map[nostr.PubKey]bool, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var p Pools
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	out := map[nostr.PubKey]bool{}
	for hex, pool := range p.Payers {
		if pk, err := nostr.PubKeyFromHex(hex); err == nil && pool.Own {
			out[pk] = true
		}
	}
	return out, nil
}
