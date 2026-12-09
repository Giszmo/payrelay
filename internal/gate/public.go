package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"fiatjaf.com/nostr"
)

// Paid public reads. A paying member names kinds of its own events and a
// daily budget; anyone may then read those events without being a member,
// ahead of other visitors and behind members, and the member's balance pays
// for it as if the member had read them itself.
//
// Money that strangers spend for someone invites whoever asks in a loop
// until it is gone. Four bounds keep that small:
//
//   - The budget is per UTC day. Once it is used up, readers are visitors
//     again until the next day: served like any stranger, never refused for
//     it. An attacker burns one day's budget at most.
//   - One address may use a share of a day's budget (IPShare), after which
//     that address is a visitor. Draining a budget takes many addresses.
//     An IPv6 address counts as its /48.
//   - Only filters that name publishers as authors and kinds each of them
//     listed are paid for, up to Limit events. A filter's fixed cost and
//     each event are taken from the budget beforehand, and where there is
//     not enough left the query is a visitor's. Only the store's time is
//     charged afterwards, so a budget is overdrawn by the work of the
//     queries running at that moment at most, and those are few.
//   - Public queries run on a few slots of their own (Queries), and the
//     connections that only read this way are bounded (Conns, ConnsPerIP),
//     so no amount of them takes the store from members.
//
// Budgets and what is spent on them are in nano-dollars (a billionth of a US
// dollar), the unit the ledger counts in. The budget is counted here as the
// use happens; the ledger debits the same use at its next flush. A publisher must have a balance of its
// own: use metered just before a balance ran out could otherwise be drawn
// from the publisher's sponsors, and is, for one flush interval at most.
type PublicConfig struct {
	// IPShare is the most one address may use of a publisher's daily
	// budget, as a share of it. An IPv6 address counts as its /48: that is
	// what a tunnel broker hands anyone for free, and 65,536 /64s of one
	// person would be as many shares.
	IPShare float64
	// MaxKinds is how many kinds a publisher may list.
	MaxKinds int
	// MaxDay is the largest daily budget a publisher may set.
	MaxDay int64
	// Limit caps the events one paid filter returns (0: 500).
	Limit int
	// Queries caps paid queries running at once.
	Queries int
	// Conns caps the connections that read on publishers' budgets without
	// holding a stranger slot, relay-wide, and ConnsPerIP those from one
	// address. Past either, a reader needs a stranger slot like any visitor.
	Conns      int
	ConnsPerIP int
	// Idle is how long such a connection keeps its place without a paid
	// read. After it, the connection is a visitor: it takes a stranger
	// slot or, when there is none, is closed.
	Idle time.Duration
}

func DefaultPublicConfig() PublicConfig {
	return PublicConfig{IPShare: 0.05, MaxKinds: 20, MaxDay: 50_000_000_000, Limit: 500,
		Queries: max(runtime.GOMAXPROCS(0)/4, 1), Conns: 2000, ConnsPerIP: 20, Idle: 10 * time.Minute}
}

// maxPublicIPs bounds the addresses remembered per publisher and day. An
// address past it is a visitor.
const maxPublicIPs = 20000

// PublicFund is one publisher's setting and what was spent on it.
type PublicFund struct {
	Kinds  []nostr.Kind `json:"kinds"`
	Budget int64        `json:"day_nusd"`             // the daily budget
	Day    int64        `json:"day,omitempty"`        // the UTC day Spent counts
	Spent  float64      `json:"spent_nusd,omitempty"` // that day
	Total  float64      `json:"total_nusd,omitempty"` // ever

	ips map[string]float64 // spent per address, that day
}

// PublicStats counts what the paid readers did.
type PublicStats struct {
	Conns, Queries, Events, Live, NoBudget, NoShare, Full, Idle atomic.Int64
}

// Public holds the publishers' settings and budgets. Path keeps them across
// restarts ("" keeps them in memory only), so that a restart is not a new
// day; what each address used is forgotten by one.
type Public struct {
	Cfg  PublicConfig
	Path string
	// Price is what use costs in nano-dollars. While it gives 0, nothing is
	// served on a budget: it could not be bounded.
	Price func(served, queries int64, work time.Duration, conns int64) float64
	// Funded reports whether pk can pay: a balance of its own, not banned.
	Funded func(pk nostr.PubKey) bool
	Now    func() time.Time

	saveMu sync.Mutex // one Save at a time: a later one must not land before an earlier one
	mu     sync.Mutex
	funds  map[nostr.PubKey]*PublicFund
	dirty  bool

	Stats PublicStats
}

func (p *Public) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Public) Load() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.funds = map[nostr.PubKey]*PublicFund{}
	if p.Path == "" {
		return nil
	}
	b, err := os.ReadFile(p.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if bytes.Contains(b, []byte(`"day_msat"`)) {
		return fmt.Errorf("%s counts in millisats: turn it into dollars with cmd/todollars first", p.Path)
	}
	var m map[string]*PublicFund
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	for h, f := range m {
		pk, err := nostr.PubKeyFromHex(h)
		if err != nil || f == nil {
			return fmt.Errorf("public reads: key %q", h)
		}
		p.funds[pk] = f
	}
	return nil
}

// Save writes the settings and budgets if they changed.
func (p *Public) Save() error {
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	p.mu.Lock()
	if !p.dirty || p.Path == "" {
		p.dirty = false
		p.mu.Unlock()
		return nil
	}
	m := make(map[string]PublicFund, len(p.funds))
	for pk, f := range p.funds {
		c := *f
		c.Kinds = slices.Clone(f.Kinds)
		m[pk.Hex()] = c
	}
	p.dirty = false
	p.mu.Unlock()
	b, err := json.MarshalIndent(m, "", " ")
	if err == nil {
		err = writeFileAtomic(p.Path, b)
	}
	if err != nil {
		p.mu.Lock()
		p.dirty = true
		p.mu.Unlock()
	}
	return err
}

func writeFileAtomic(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Set stores pk's setting: the kinds of its events anyone may read at its
// cost, and the most that may cost a day. No kinds or no budget turns it
// off. What was spent today stays counted, so setting it again is not a new
// budget.
func (p *Public) Set(pk nostr.PubKey, kinds []nostr.Kind, budget int64) error {
	kinds = slices.Clone(kinds)
	slices.Sort(kinds)
	kinds = slices.Compact(kinds)
	if len(kinds) > p.Cfg.MaxKinds {
		return fmt.Errorf("at most %d kinds", p.Cfg.MaxKinds)
	}
	if slices.Contains(kinds, nostr.KindGiftWrap) {
		return errors.New("gift wraps (kind 1059) are only served to their recipient")
	}
	if budget < 0 || budget > p.Cfg.MaxDay {
		return fmt.Errorf("the daily budget is from $0.00 to $%.2f", float64(p.Cfg.MaxDay)/1e9)
	}
	if len(kinds) == 0 || budget == 0 {
		kinds, budget = nil, 0
	}
	p.mu.Lock()
	if p.funds == nil {
		p.funds = map[nostr.PubKey]*PublicFund{}
	}
	f := p.funds[pk]
	if f == nil {
		f = &PublicFund{}
		p.funds[pk] = f
	}
	f.Kinds, f.Budget = kinds, budget
	p.dirty = true
	p.mu.Unlock()
	return p.Save()
}

// Get returns pk's setting and what was spent on it; today's spend is 0 on
// a new day.
func (p *Public) Get(pk nostr.PubKey) PublicFund {
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.funds[pk]
	if f == nil {
		return PublicFund{}
	}
	p.roll(f)
	c := *f
	c.Kinds, c.ips = slices.Clone(f.Kinds), nil
	return c
}

// roll starts f's new day when one began.
func (p *Public) roll(f *PublicFund) {
	if d := p.now().Unix() / 86400; d != f.Day {
		if f.Spent != 0 {
			p.dirty = true
		}
		f.Day, f.Spent, f.ips = d, 0, nil
	}
}

// payers returns the publishers a filter is paid by: its authors, when each
// of them lists every kind it names. nil means nobody pays for it: no
// author or no kind named, a search, or an author that does not offer one
// of the kinds. Budgets are not looked at. The keys come sorted, each once.
func (p *Public) payers(f nostr.Filter) []nostr.PubKey {
	if p == nil || len(f.Authors) == 0 || len(f.Kinds) == 0 || f.Search != "" {
		return nil
	}
	if len(f.Authors) > maxPublicAuthors || len(f.Kinds) > p.Cfg.MaxKinds {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range f.Authors {
		fund := p.funds[a]
		if fund == nil || fund.Budget <= 0 {
			return nil
		}
		for _, k := range f.Kinds {
			if !slices.Contains(fund.Kinds, k) {
				return nil
			}
		}
	}
	pks := slices.Clone(f.Authors)
	slices.SortFunc(pks, func(a, b nostr.PubKey) int { return slices.Compare(a[:], b[:]) })
	return slices.Compact(pks)
}

// maxPublicAuthors bounds the authors of a paid filter. Each of them is
// charged the filter's fixed cost, whatever is left of its budget.
const maxPublicAuthors = 20

// AddrKey is what an address is counted as wherever one address gets a
// share of something: itself, or its /48 for IPv6.
func AddrKey(ip string) string { return ipKey(ip) }

// ipKey is what an address is counted as: itself, or its /48 for IPv6.
func ipKey(ip string) string {
	if a, err := netip.ParseAddr(ip); err == nil && a.Is6() && !a.Is4In6() {
		if pf, err := a.Prefix(48); err == nil {
			return pf.Masked().String()
		}
	}
	return ip
}

// left is how many nano-dollars a read from ip may still take from f today:
// what is left of the budget and of ip's share of it, whichever is less.
// short is the count of whichever that was, for when it is not enough.
// Callers hold the lock.
func (p *Public) left(f *PublicFund, ip string) (amt float64, short *atomic.Int64) {
	p.roll(f)
	budget := float64(f.Budget) - f.Spent
	used, known := f.ips[ip]
	share := p.Cfg.IPShare*float64(f.Budget) - used
	if !known && len(f.ips) >= maxPublicIPs {
		share = 0
	}
	if share < budget {
		return share, &p.Stats.NoShare
	}
	return budget, &p.Stats.NoBudget
}

func (p *Public) add(f *PublicFund, ip string, amt float64) {
	if amt <= 0 {
		return
	}
	if f.ips == nil {
		f.ips = map[string]float64{}
	}
	f.Spent += amt
	f.Total += amt
	f.ips[ip] += amt
	p.dirty = true
}

// open reports whether every one of pks can pay for a filter from ip now:
// it has a balance, and its budget and ip's share of it have a filter's
// fixed cost left. A filter is paid by all its authors or by none.
func (p *Public) open(pks []nostr.PubKey, ip string) bool {
	fee := p.price(0, 1, 0, 0)
	if len(pks) == 0 || fee <= 0 {
		return false
	}
	for _, pk := range pks {
		if p.Funded != nil && !p.Funded(pk) {
			return false
		}
	}
	ip = ipKey(ip)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pk := range pks {
		f := p.funds[pk]
		if f == nil || f.Budget <= 0 {
			return false
		}
		if left, short := p.left(f, ip); left < fee {
			short.Add(1)
			return false
		}
	}
	return true
}

// spend takes amt from pk's budget for a read from ip, if the budget and
// ip's share have that much left and pk can still pay. It is asked before
// an event is sent, so a budget is never overdrawn by more than a query's
// own work.
func (p *Public) spend(pk nostr.PubKey, ip string, amt float64) bool {
	if amt <= 0 || (p.Funded != nil && !p.Funded(pk)) {
		return false
	}
	ip = ipKey(ip)
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.funds[pk]
	if f == nil || f.Budget <= 0 {
		return false
	}
	if left, short := p.left(f, ip); left < amt {
		short.Add(1)
		return false
	}
	p.add(f, ip, amt)
	return true
}

// reserve takes amt from the budget of each of pks for a read from ip, from
// all of them or from none.
func (p *Public) reserve(pks []nostr.PubKey, ip string, amt float64) bool {
	if amt <= 0 {
		return false
	}
	for _, pk := range pks {
		if p.Funded != nil && !p.Funded(pk) {
			return false
		}
	}
	ip = ipKey(ip)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pk := range pks {
		f := p.funds[pk]
		if f == nil || f.Budget <= 0 {
			return false
		}
		if left, short := p.left(f, ip); left < amt {
			short.Add(1)
			return false
		}
	}
	for _, pk := range pks {
		p.add(p.funds[pk], ip, amt)
	}
	return true
}

// charge counts amt that was used already, whatever is left.
func (p *Public) charge(pk nostr.PubKey, ip string, amt float64) {
	ip = ipKey(ip)
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := p.funds[pk]; f != nil {
		p.roll(f)
		p.add(f, ip, amt)
	}
}

// price is Price, or 0 without one.
func (p *Public) price(served, queries int64, work time.Duration, conns int64) float64 {
	if p.Price == nil {
		return 0
	}
	return p.Price(served, queries, work, conns)
}

// takePublic gives c a place among the connections that read on
// publishers' budgets without a stranger slot, if there is one left for its
// address. Such a connection is not shed with the strangers and not closed
// for not authenticating. first, the first publisher it reads from, pays
// for the connection like a member pays for its own.
func (g *Gate) takePublic(c *conn, first nostr.PubKey) bool {
	c.admit.Lock()
	defer c.admit.Unlock()
	if c.public.Load() || c.admitted.Load() { // a member by now needs no place
		return true
	}
	ip := ipKey(c.ip)
	g.publicMu.Lock()
	if g.publicConns >= g.Public.Cfg.Conns || g.publicIPs[ip] >= g.Public.Cfg.ConnsPerIP {
		g.publicMu.Unlock()
		g.Public.Stats.Full.Add(1)
		return false
	}
	g.publicConns++
	g.publicIPs[ip]++
	g.publicMu.Unlock()
	c.paidAt.Store(time.Now().Unix())
	c.public.Store(true)
	c.timer.Stop()
	if _, ok := g.conns.Load(c.ws); !ok {
		g.dropPublic(c) // it disconnected meanwhile, and nothing else would give the place back
		return false
	}
	if c.admitted.Load() {
		g.dropPublic(c) // its AUTH got through meanwhile
		return true
	}
	g.Public.Stats.Conns.Add(1)
	g.Public.charge(first, c.ip, g.Public.price(0, 0, 0, 1))
	if g.Meter != nil {
		g.Meter.Connected(first)
	}
	return true
}

// dropPublic gives c's place back, if it has one.
func (g *Gate) dropPublic(c *conn) {
	if !c.public.Swap(false) {
		return
	}
	ip := ipKey(c.ip)
	g.publicMu.Lock()
	g.publicConns--
	if g.publicIPs[ip]--; g.publicIPs[ip] <= 0 {
		delete(g.publicIPs, ip)
	}
	g.publicMu.Unlock()
}

// PublicConns counts the connections holding a place.
func (g *Gate) PublicConns() int {
	g.publicMu.Lock()
	defer g.publicMu.Unlock()
	return g.publicConns
}

// sweepPublic takes the place of every connection that had no paid read
// for Idle: it becomes a visitor on a stranger slot, or is closed when
// there is none. Otherwise a connection opened with one cheap paid filter
// would keep its place for good.
func (g *Gate) sweepPublic(now time.Time) {
	if g.Public == nil || g.Public.Cfg.Idle <= 0 {
		return
	}
	before := now.Add(-g.Public.Cfg.Idle).Unix()
	g.conns.Range(func(_, v any) bool {
		c := v.(*conn)
		if c.public.Load() && !c.closed.Load() && c.paidAt.Load() < before {
			g.Public.Stats.Idle.Add(1)
			g.asVisitor(c)
		}
		return true
	})
}

// asVisitor takes c's place among the public connections: it goes on as a
// visitor on a stranger slot, or is closed when there is none, as a
// stranger above the allotment is.
func (g *Gate) asVisitor(c *conn) {
	if !g.visitorSlot(c) {
		g.dropPublic(c)
		g.close(c)
	}
}

// visitorSlot reports whether c may be served as a visitor: it holds a
// stranger slot, or takes one now and gives its public place back. A member
// needs neither.
func (g *Gate) visitorSlot(c *conn) bool {
	if !c.admitted.Load() && !c.stranger.Load() {
		if c.closed.Load() {
			return false
		}
		if ok, _ := g.takeSlot(c); !ok {
			return false
		}
		if _, ok := g.conns.Load(c.ws); !ok {
			// it disconnected meanwhile, and nothing else would give the slot back
			if c.stranger.Swap(false) {
				g.strangerConns.Add(-1)
			}
			return false
		}
	}
	g.dropPublic(c)
	return true
}

// publicQuery runs f, which pks pay for, for the stranger c. It waits its
// turn among the paid queries, so they never take more of the store than
// their slots. The filter's fixed cost is taken from every payer's budget
// once the query has its turn, and each event from its author's before it
// is sent. Where a budget, or the asker's share of it, does not reach, the
// query is a visitor's from there on: it needs a visitor's slot if it has
// sent nothing yet, and ends at a visitor's limit.
func (g *Gate) publicQuery(ctx context.Context, c *conn, q func(context.Context, nostr.Filter) iter.Seq[nostr.Event], f nostr.Filter, pks []nostr.PubKey, shown func(iter.Seq[nostr.Event]) iter.Seq[nostr.Event]) iter.Seq[nostr.Event] {
	limit := g.Public.Cfg.Limit
	if limit <= 0 {
		limit = defaultPage
	}
	if f.Limit <= 0 || f.Limit > limit {
		f.Limit = limit
	}
	return func(yield func(nostr.Event) bool) {
		if !g.pubQ.acquire(ctx, 10*time.Second) {
			return // busy: EOSE with nothing, as a stranger gets
		}
		// only now: of a burst of filters let in while a little was left,
		// those that find nothing left when their turn comes are not charged
		if !g.Public.reserve(pks, c.ip, g.Public.price(0, 1, 0, 0)) {
			g.pubQ.release()
			if !g.visitorSlot(c) || !g.strangerQ.acquire(ctx, 2*time.Second) {
				return
			}
			defer g.strangerQ.release()
			f.Limit = min(f.Limit, max(g.cfg.StrangerLimit, 1))
			for evt := range shown(q(ctx, f)) {
				if c.closed.Load() || !yield(evt) {
					return
				}
			}
			return
		}
		defer g.pubQ.release()
		g.Public.Stats.Queries.Add(1)
		c.paidAt.Store(time.Now().Unix())
		start, handed, sent, paying := time.Now(), time.Duration(0), 0, true
		var old nostr.Timestamp // reads of events before this count toward making them free
		if g.cfg.ReadAge > 0 {
			old = nostr.Timestamp(start.Add(-g.cfg.ReadAge).Unix())
		}
		defer func() {
			// the store's time, shared by the payers; the meter adds the
			// fixed cost that was reserved above
			work := (time.Since(start) - handed) / time.Duration(len(pks))
			for _, pk := range pks {
				g.Public.charge(pk, c.ip, g.Public.price(0, 0, work, 0))
				if g.Meter != nil {
					g.Meter.Queried(pk, work)
				}
			}
		}()
		for evt := range shown(q(ctx, f)) {
			if c.closed.Load() {
				return
			}
			size := EventSize(evt)
			if paying && !g.Public.spend(evt.PubKey, c.ip, g.Public.price(int64(size), 0, 0, 0)) {
				paying = false
			}
			if !paying && sent >= g.cfg.StrangerLimit {
				return
			}
			t := time.Now()
			ok := yield(evt)
			handed += time.Since(t)
			if !ok {
				return
			}
			sent++
			if !paying {
				continue
			}
			g.Public.Stats.Events.Add(1)
			if g.Meter != nil {
				g.Meter.Served(evt.PubKey, size)
			}
			// a read its payer paid for counts like a member's
			if old > 0 && evt.CreatedAt < old && g.Payers != nil {
				g.Payers.Read(evt.ID, size)
			}
		}
	}
}

// publicLive decides whether e, which matched c's subscription f, is sent
// to the stranger c. If f is paid for and e's author has budget left for
// c's address, the author pays. Otherwise it is a visitor's event, for
// which c needs a stranger slot: it takes one now if it reads on a public
// place, and gets nothing when there is none.
func (g *Gate) publicLive(c *conn, f nostr.Filter, e nostr.Event) bool {
	if g.Public.payers(f) != nil {
		size := EventSize(e)
		if g.Public.spend(e.PubKey, c.ip, g.Public.price(int64(size), 0, 0, 0)) {
			c.paidAt.Store(time.Now().Unix())
			g.Public.Stats.Live.Add(1)
			if g.Meter != nil {
				g.Meter.Served(e.PubKey, size)
			}
			return true
		}
	}
	return g.visitorSlot(c)
}
