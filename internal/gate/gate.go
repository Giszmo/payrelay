// Package gate is the pay-first admission layer for a khatru relay.
//
// Every connection gets a NIP-42 challenge on connect. There are three tiers:
// paying users (T1) and the follows they sponsor (T2) get full access after
// AUTH, with T2 queued behind T1 for stored queries while the relay is
// strained. Everyone else is a stranger (T3): read-only, inside an allotment
// that Step re-sets from CPU load every tick, so under lasting strain
// strangers are shed a half at a time down to none. With a Lane, strangers
// may also post short replies to members. A non-member that finds
// no room hears auth-required and is closed shortly after, which is the
// phase 0 gate.
package gate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/nip11"
)

type Config struct {
	// AuthWait closes a connection that has neither authenticated as a member
	// nor started reading as a stranger within this time.
	AuthWait time.Duration
	// StrangerConns is the starting stranger allotment: connections reading
	// as strangers, relay-wide. Step moves it between 0 and StrangerMax.
	StrangerConns int
	StrangerMax   int
	// StrangerQueries caps stored-event queries running for strangers at
	// once, per StrangerConns of allotment; it scales with the allotment.
	StrangerQueries int
	// T2Queries caps stored-event queries running for T2 at once while the
	// relay is strained, so T2 waits behind T1. Unlimited when calm.
	T2Queries int
	// StrangerLimit caps the events one stranger filter returns.
	StrangerLimit int
	// PageSize is the store's own cap per query. A member filter with a
	// larger limit, or limit -1 for no limit, is run in pages of this size
	// (members pay for what they pull); 0 leaves the store's cap in place.
	PageSize int
	// StrangerSubs caps live subscriptions per stranger connection.
	StrangerSubs int
	// StrikesMax bans an IP from connecting after this many rejections in
	// one strike window (0 disables bans). Strikes are only counted for
	// traffic dropped under strain.
	StrikesMax int
	// T1MessageSize is the largest message a T1 connection may send once it
	// has AUTHed; everyone else keeps the relay's MaxMessageSize. go-nostr
	// clients read at most 33 MB, so a larger event is unreadable to them.
	T1MessageSize int64
	// MemberBacklog is how many messages of one member key may be in the
	// works at once, over all its connections. Past it, or past
	// backlogBytes of them, the key's connections are not read from until
	// some are done: a member that sends faster than the store takes is
	// held to the store's pace instead of piling up in memory. Nothing is
	// refused. 0 means no bound.
	MemberBacklog int
	// ReadAge is how old a stored event must be before members' reads of it
	// are counted toward making it free for its payer (0 counts none). New
	// events are read a lot anyway, and old ones carry the storage bill.
	ReadAge time.Duration
	// JoinURL is quoted to non-members whose writes are refused.
	JoinURL string
	// Views serves the read-only per-tier addresses /tier1 and /tier2
	// (views.go).
	Views bool
	// TrustedProxies are peer IPs whose right-most X-Forwarded-For entry is
	// taken as the client IP. From anyone else the header is ignored: it is
	// client-controlled, and trusting it lets a client get any IP banned.
	TrustedProxies []string
}

func DefaultConfig() Config {
	return Config{
		AuthWait:        3 * time.Second,
		StrangerConns:   1000,
		StrangerMax:     20000,
		StrangerQueries: 8,
		T2Queries:       runtime.GOMAXPROCS(0),
		StrangerLimit:   100,
		PageSize:        500,
		StrangerSubs:    10,
		StrikesMax:      20,
		T1MessageSize:   32_000_000,
		MemberBacklog:   256,
		ReadAge:         30 * 24 * time.Hour,
		Views:           true,
	}
}

// backlogBytes bounds the size of one member key's messages in the works; a
// single larger message still passes.
const backlogBytes = 16 << 20

type conn struct {
	ws       *khatru.WebSocket
	pk       atomic.Pointer[nostr.PubKey] // the admitted member, billed for its use
	authTier atomic.Pointer[keyTier]      // what rejectAuth decided for the last AUTH, for onAuth
	refused  atomic.Bool                  // its AUTH was refused: a non-member key
	net      net.Conn
	ip       string
	view     *Tier // set on a per-tier address: only events by keys of this tier, read-only
	admitted atomic.Bool
	tier     atomic.Int32 // the admitted member's Tier
	stranger atomic.Bool  // counted in strangerConns
	since    atomic.Int64 // order the stranger slot was taken in; the newest are shed first
	graced   atomic.Bool  // refused and given its one short wait to AUTH
	closed   atomic.Bool  // closed by the gate; khatru's cleanup may lag
	admit    sync.Mutex   // serializes taking a stranger slot across a REQ burst
	subs     atomic.Int32 // live listeners
	pending  atomic.Int32 // filters accepted by onRead whose listener is not added yet
	timer    *time.Timer
	at       time.Time // connected

	provedMu sync.Mutex
	proved   []nostr.PubKey // keys that signed a valid AUTH here, members or not
}

type keyTier struct {
	pk   nostr.PubKey
	tier Tier
}

type Gate struct {
	cfg     Config
	members Members
	load    *Load

	conns    sync.Map // *khatru.WebSocket -> *conn
	hijacked sync.Map // *http.Request -> hijacked; taken by onConnect, swept by ResetStrikes
	proxies  map[string]bool

	strangerConns atomic.Int64
	strangerLimit atomic.Int64 // the allotment
	strangerSeq   atomic.Int64
	strangerQ     *slots
	t2Q           *slots
	stepMu        sync.Mutex

	strikeMu sync.Mutex
	strikes  map[string]int

	// Meter, when set, is told what each admitted member uses.
	Meter Meter
	// Store, when set, replaces replaceable events itself so the meter
	// learns the size of the versions it drops.
	Store Replacer
	// Payers, when set, remembers who pays for each stored event, so the
	// same key is relieved when it goes.
	Payers Payers
	// Lane, when set, lets strangers post short replies to members.
	Lane *Lane
	// Invite, when set, gives the NOTIFY text sent after a non-member's
	// AUTH is refused ("" sends none).
	Invite func(pk nostr.PubKey) string

	Stats Stats

	tierKeys atomic.Pointer[tierKeys] // TierKeys' answer, kept for a few seconds

	// what connections write waits here for its key's turn: one line per
	// store, since each takes one write at a time
	writes  line // the event store
	paying  line // Payers
	backlog backlog

	baseLimit int64 // the relay's MaxMessageSize
	// stored is the store's own query, unmetered and outside the stranger
	// budget, for the gate's lookups
	stored func(context.Context, nostr.Filter) iter.Seq[nostr.Event]
}

// Replacer is the eventstore's replace, which returns what it dropped, and
// its query, to tell whether the new version was kept.
type Replacer interface {
	ReplaceEvent(nostr.Event) ([]nostr.Event, error)
	QueryEvents(f nostr.Filter, maxLimit int) iter.Seq[nostr.Event]
}

// Payers maps stored events to the key billed for them.
type Payers interface {
	Set(id nostr.ID, pk nostr.PubKey) error
	Take(id nostr.ID) (nostr.PubKey, bool)
	Read(id nostr.ID, size int) // a member was sent id, an event of size bytes
}

// Meter records members' use for billing.
type Meter interface {
	Stored(pk nostr.PubKey, bytes int)   // its upload was stored
	Unstored(pk nostr.PubKey, bytes int) // a stored event it pays for was deleted or replaced
	Served(pk nostr.PubKey, bytes int)
	Queried(pk nostr.PubKey, work time.Duration) // one filter, and the time the store spent on it
	Connected(pk nostr.PubKey)                   // a connection was admitted
}

// EventSize approximates an event's JSON size without encoding it: the hex
// id, pubkey and sig plus field names come to about 330 bytes.
func EventSize(e nostr.Event) int {
	n := 330 + len(e.Content)
	for _, t := range e.Tags {
		for _, v := range t {
			n += len(v) + 3
		}
		n += 2
	}
	return n
}

type Stats struct {
	Banned, Timeout, Admitted, StrangerReads, StrangerFull, Shed, Dropped, WriteRefused, AuthRefused, Notified atomic.Int64
}

func New(cfg Config, members Members, load *Load) *Gate {
	g := &Gate{
		cfg:     cfg,
		members: members,
		load:    load,
		t2Q:     newSlots(max(cfg.T2Queries, 1)),
		strikes: map[string]int{},
		proxies: map[string]bool{},
	}
	g.strangerQ = newSlots(0)
	g.setLimit(cfg.StrangerConns)
	for _, p := range cfg.TrustedProxies {
		g.proxies[p] = true
	}
	return g
}

// Install sets the relay's admission hooks. Call after UseEventstore, since it
// wraps QueryStored.
func (g *Gate) Install(rl *khatru.Relay) {
	g.meterDeletes(rl)
	g.baseLimit = rl.MaxMessageSize
	rl.RejectConnection = g.rejectConnection
	rl.OnConnect = g.onConnect
	rl.OnDisconnect = g.onDisconnect
	rl.OnAuth = g.onAuth
	rl.RejectAuth = g.rejectAuth
	rl.OnAuthRejected = g.onAuthRejected
	g.lineUp(rl)
	if g.cfg.MemberBacklog > 0 {
		g.backlog.max, g.backlog.maxBytes = g.cfg.MemberBacklog, backlogBytes
		rl.OnMessage = g.onMessage
	}
	rl.PreventBroadcast = func(ws *khatru.WebSocket, _ nostr.Filter, e nostr.Event) bool {
		c := g.byWS(ws)
		if !g.shows(c, e) {
			return true
		}
		if g.Meter != nil {
			if c != nil && c.admitted.Load() {
				if pk := c.pk.Load(); pk != nil {
					g.Meter.Served(*pk, EventSize(e))
				}
			}
		}
		return false
	}
	if g.cfg.T1MessageSize > rl.MaxMessageSize {
		// a client sends its EVENT before AUTH, so a T1's big event first
		// arrives over the base limit: refuse it with auth-required instead
		// of closing, and the client AUTHs and sends it again
		rl.MaxMessageDrain = g.cfg.T1MessageSize
		rl.OnMessageTooLarge = g.onTooLarge
	}
	rl.OnRequest = g.onRead
	rl.OnCount = g.onCount
	rl.OnEvent = g.onEvent
	rl.OnListenerAdded = func(ws *khatru.WebSocket, _ int, _ string, _ nostr.Filter) {
		if c := g.byWS(ws); c != nil {
			c.subs.Add(1)
			if !c.admitted.Load() && c.pending.Load() > 0 {
				c.pending.Add(-1)
			}
		}
	}
	rl.OnListenerRemoved = func(ws *khatru.WebSocket, _ int, _ string, _ nostr.Filter) {
		if c := g.byWS(ws); c != nil {
			c.subs.Add(-1)
		}
	}
	rl.AllowDeleting = allowDeleting
	if g.cfg.Views {
		prev := rl.OverwriteRelayInformation
		rl.OverwriteRelayInformation = func(ctx context.Context, r *http.Request, info nip11.RelayInformationDocument) nip11.RelayInformationDocument {
			if prev != nil {
				info = prev(ctx, r, info)
			}
			return viewInfo(r, info)
		}
	}
	if q := rl.QueryStored; q != nil {
		g.stored = q
		rl.QueryStored = g.wrapQuery(q)
	}
	// negentropy sessions hold a full event vector; never offer them to strangers
	rl.Negentropy = false
}

// Handler serves the relay, recording the raw connection khatru's upgrader
// hijacks so the gate can close it: khatru's WebSocket has no public Close.
func (g *Gate) Handler(rl *khatru.Relay) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.cfg.Views {
			r = viewRequest(r)
		}
		rl.ServeHTTP(hijackRecorder{w, r, &g.hijacked}, r)
	})
}

// ResetStrikes starts a new strike window; call it every minute. It also
// drops hijack records no onConnect took, left by failed upgrades.
func (g *Gate) ResetStrikes() {
	g.strikeMu.Lock()
	g.strikes = map[string]int{}
	g.strikeMu.Unlock()
	g.hijacked.Range(func(k, v any) bool {
		if time.Since(v.(hijacked).at) > time.Minute {
			g.hijacked.Delete(k)
		}
		return true
	})
}

// Step applies one tick of the allotment rule, given the CPU share since the
// last tick, and closes the newest strangers above the new limit.
func (g *Gate) Step(cpu float64) {
	g.stepMu.Lock()
	defer g.stepMu.Unlock()
	a := Allotment{CPUOn: g.load.CPUOn, Max: g.cfg.StrangerMax}
	if a.CPUOn <= 0 {
		a.CPUOn = 0.8
	}
	limit := a.Next(int(g.strangerLimit.Load()), int(g.strangerConns.Load()), cpu)
	g.setLimit(limit)
	var strangers []*conn
	g.conns.Range(func(_, v any) bool {
		if c := v.(*conn); c.stranger.Load() && !c.admitted.Load() && !c.closed.Load() {
			strangers = append(strangers, c)
		}
		return true
	})
	if len(strangers) <= limit {
		return
	}
	slices.SortFunc(strangers, func(a, b *conn) int { return int(b.since.Load() - a.since.Load()) })
	for _, c := range strangers[:len(strangers)-limit] {
		g.Stats.Shed.Add(1)
		g.close(c)
	}
}

func (g *Gate) setLimit(n int) {
	g.strangerLimit.Store(int64(n))
	q := 0
	if n > 0 {
		per := max(g.cfg.StrangerConns, 1)
		q = max(1, (n*g.cfg.StrangerQueries+per-1)/per)
	}
	g.strangerQ.setCap(q)
}

func (g *Gate) StrangerConns() int64 { return g.strangerConns.Load() }

// MemberConns counts open connections admitted as T1 and as T2.
func (g *Gate) MemberConns() (t1, t2 int) {
	g.conns.Range(func(_, v any) bool {
		if c := v.(*conn); c.admitted.Load() && !c.closed.Load() {
			if Tier(c.tier.Load()) == T2 {
				t2++
			} else {
				t1++
			}
		}
		return true
	})
	return t1, t2
}
func (g *Gate) StrangerLimit() int64 { return g.strangerLimit.Load() }

// Unfunded closes the connections of a member nobody pays for any more: its
// balance, or its room in its sponsors' pools, ran out while it was
// connected. The tier is decided at AUTH, so an admitted connection would
// otherwise go on unpaid for as long as it stays open. The client's next
// AUTH gets the tier the key has now. unpaid holds the keys with use nobody
// paid; one that was funded again since (a top-up, another sponsor) keeps
// its connections.
func (g *Gate) Unfunded(unpaid map[nostr.PubKey]bool) int {
	if len(unpaid) == 0 {
		return 0
	}
	n := 0
	g.conns.Range(func(_, v any) bool {
		c := v.(*conn)
		if p := c.pk.Load(); p != nil && unpaid[*p] && c.admitted.Load() && !c.closed.Load() && g.members.Tier(*p) == T3 {
			g.close(c)
			n++
		}
		return true
	})
	return n
}

// Readmit closes the connections whose AUTH was refused for a key that is a
// member by now: it paid, or a payer began to follow it, while it was
// connected. The refusal stands for the life of a connection, since a client
// told restricted does not AUTH again, so without this a key that just paid
// would stay shut out until its client happened to reconnect. The client's
// reconnect gets a fresh challenge and its AUTH is accepted. Call it after a
// payment and after the member lists reload.
func (g *Gate) Readmit() int {
	n := 0
	g.conns.Range(func(_, v any) bool {
		c := v.(*conn)
		if !c.refused.Load() || c.admitted.Load() || c.closed.Load() {
			return true
		}
		for _, pk := range c.provedKeys() {
			if g.members.Tier(pk) != T3 {
				g.close(c)
				n++
				break
			}
		}
		return true
	})
	return n
}

func (g *Gate) rejectConnection(r *http.Request) bool {
	if g.cfg.StrikesMax == 0 {
		return false
	}
	ip := g.ipOf(r)
	g.strikeMu.Lock()
	n := g.strikes[ip]
	g.strikeMu.Unlock()
	if n >= g.cfg.StrikesMax {
		g.Stats.Banned.Add(1)
		return true
	}
	return false
}

// ipOf is the peer address, or the right-most X-Forwarded-For entry when the
// peer is a trusted proxy (the entry that proxy appended).
func (g *Gate) ipOf(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	if g.proxies[ip] {
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			parts := strings.Split(xff[len(xff)-1], ",")
			if last := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(last) != nil {
				return last
			}
		}
	}
	return ip
}

func (g *Gate) strike(ip string) {
	if g.cfg.StrikesMax == 0 {
		return
	}
	g.strikeMu.Lock()
	g.strikes[ip]++
	g.strikeMu.Unlock()
}

func (g *Gate) byWS(ws *khatru.WebSocket) *conn {
	if v, ok := g.conns.Load(ws); ok {
		return v.(*conn)
	}
	return nil
}

func (g *Gate) get(ctx context.Context) *conn {
	if ws := khatru.GetConnection(ctx); ws != nil {
		return g.byWS(ws)
	}
	return nil
}

func (g *Gate) close(c *conn) {
	c.closed.Store(true)
	if c.net != nil {
		c.net.Close() // khatru's read loop fails and runs its own cleanup
	}
}

// drop closes the connection and strikes its IP.
func (g *Gate) drop(c *conn) {
	g.Stats.Dropped.Add(1)
	g.strike(c.ip)
	g.close(c)
}

func (g *Gate) onConnect(ctx context.Context) {
	ws := khatru.GetConnection(ctx)
	c := &conn{ws: ws, ip: g.ipOf(ws.Request), at: time.Now(), view: viewOf(ws.Request)}
	if h, ok := g.hijacked.LoadAndDelete(ws.Request); ok {
		c.net = h.(hijacked).conn
	}
	wait := g.cfg.AuthWait
	if g.load.Strained() {
		wait = min(wait, strainedAuthWait) // a silent flood holds memory for this long
	}
	c.timer = time.AfterFunc(wait, func() {
		if ws.Receiving() && time.Since(c.at) < maxReceiveWait {
			c.timer.Reset(wait) // a message still arriving, such as a big event before AUTH
			return
		}
		if !c.admitted.Load() && !c.stranger.Load() {
			g.Stats.Timeout.Add(1)
			if g.load.Strained() {
				g.strike(c.ip)
			}
			g.close(c)
		}
	})
	g.conns.Store(ws, c)
	if c.view == nil {
		khatru.RequestAuth(ctx)
	}
}

// askAuth refuses a non-member's message under strain without closing at
// once: a member's client may authenticate only after hearing auth-required,
// and closing first would swallow that reply. The connection gets at most
// strainedAuthWait more to do it, then the AuthWait timer closes it with a strike.
func (g *Gate) askAuth(c *conn) (bool, string) {
	g.grace(c)
	return true, "auth-required: relay is busy, members only"
}

// grace gives a refused non-member one short wait to AUTH. Only the first
// refusal sets it: resetting on every refusal would let a client that keeps
// sending hold its connection forever.
func (g *Gate) grace(c *conn) {
	if c.graced.CompareAndSwap(false, true) {
		c.timer.Reset(min(g.cfg.AuthWait, strainedAuthWait))
	}
}

const strainedAuthWait = time.Second

// maxReceiveWait bounds how long a message still arriving holds off the
// AUTH timer, so trickling one cannot keep a connection open forever.
const maxReceiveWait = time.Minute

func (g *Gate) onDisconnect(ctx context.Context) {
	ws := khatru.GetConnection(ctx)
	if v, ok := g.conns.LoadAndDelete(ws); ok {
		c := v.(*conn)
		c.timer.Stop()
		if c.stranger.Swap(false) {
			g.strangerConns.Add(-1)
		}
	}
}

func (g *Gate) onAuth(ctx context.Context, pk nostr.PubKey) {
	c := g.get(ctx)
	if c == nil {
		return
	}
	// the tier rejectAuth decided on: looking it up again could find T3 after
	// a flush in between, leaving an accepted AUTH never admitted
	t := T3
	if kt := c.authTier.Load(); kt != nil && kt.pk == pk {
		t = kt.tier
	} else {
		t = g.members.Tier(pk) // another AUTH on this connection overtook ours
	}
	if t != T3 {
		// a T1 pays for what it stores, so it may send big events; the
		// limit holds from its next message on
		if t == T1 && g.cfg.T1MessageSize > g.baseLimit {
			c.ws.SetReadLimit(g.cfg.T1MessageSize)
		} else {
			c.ws.SetReadLimit(g.baseLimit)
		}
		c.pk.Store(&pk)
		c.tier.Store(int32(t))
		if !c.admitted.Swap(true) {
			g.Stats.Admitted.Add(1)
			if g.Meter != nil {
				g.Meter.Connected(pk)
			}
		}
		c.timer.Stop()
		if c.stranger.Swap(false) {
			g.strangerConns.Add(-1)
		}
	}
}

// rejectAuth refuses a non-member's AUTH with OK false, the way paid relays
// do: clients such as Amethyst only show a relay's NOTIFY payment prompt
// right after their AUTH was refused. The connection carries on as a
// stranger. A member's AUTH is accepted and onAuth admits it.
func (g *Gate) rejectAuth(ctx context.Context, pk nostr.PubKey) (bool, string) {
	t := g.members.Tier(pk)
	if c := g.get(ctx); c != nil {
		c.authTier.Store(&keyTier{pk, t})
		c.prove(pk) // khatru checked the signature: the key is proved, member or not
	}
	if t != T3 {
		return false, ""
	}
	return true, "restricted: not a member of this relay"
}

// onAuthRejected follows a refused AUTH. A valid signature from a non-member
// is an ordinary stranger, unless the relay is strained and it holds no
// stranger slot: then it is the throwaway-key flood, and it is dropped.
// Otherwise the key gets its pay invitation, once per connection.
func (g *Gate) onAuthRejected(ctx context.Context, pk nostr.PubKey) {
	c := g.get(ctx)
	if c == nil {
		return
	}
	g.Stats.AuthRefused.Add(1)
	if c.admitted.Load() {
		return // an earlier AUTH on this connection was a member's
	}
	if g.load.Strained() && !c.stranger.Load() {
		g.drop(c)
		return
	}
	if c.refused.Swap(true) || g.Invite == nil {
		return
	}
	if msg := g.Invite(pk); msg != "" {
		g.Stats.Notified.Add(1)
		c.ws.WriteJSON([]string{"NOTIFY", msg})
	}
}

func (g *Gate) onRead(ctx context.Context, f nostr.Filter) (bool, string) {
	c := g.get(ctx)
	if c == nil {
		return true, "error: unknown connection"
	}
	if c.admitted.Load() {
		if msg := refuseWraps(c, f); msg != "" {
			return true, msg
		}
		if c.view != nil {
			if msg := g.refuseView(*c.view, f); msg != "" {
				return true, msg
			}
		}
		return false, ""
	}
	if f.Search != "" {
		return true, "restricted: search is for members"
	}
	if !c.stranger.Load() {
		if ok, msg := g.takeSlot(c); !ok {
			return true, msg
		}
	}
	// after the slot is taken: a client that came for its messages and is
	// told to authenticate waits for its signer as a stranger, however long
	// that takes, and not against the AUTH timer
	if msg := refuseWraps(c, f); msg != "" {
		return true, msg
	}
	if c.view != nil {
		if msg := g.refuseView(*c.view, f); msg != "" {
			return true, msg
		}
	}
	if c.admitted.Load() {
		return false, "" // AUTH won the race: serve it as the member it is
	}
	// reserve the filter's listener slot now; OnListenerAdded fires only after
	// the stored query, so counting there alone lets a burst past the cap
	// (ids-only filters add no listener, so they reserve nothing)
	if f.IDs == nil {
		if c.pending.Add(1)+c.subs.Load() > int32(g.cfg.StrangerSubs) {
			c.pending.Add(-1)
			return true, "rate-limited: too many subscriptions for a non-member"
		}
	}
	g.Stats.StrangerReads.Add(1)
	return false, ""
}

// takeSlot counts c as a stranger if the allotment has room. khatru handles
// each message in its own goroutine, so a client's opening burst of REQs
// races here; the mutex makes the rest of the burst wait for the first
// REQ's answer instead of reading on a slot that answer may yet refuse.
func (g *Gate) takeSlot(c *conn) (bool, string) {
	c.admit.Lock()
	defer c.admit.Unlock()
	if c.stranger.Load() {
		return true, ""
	}
	if g.strangerConns.Add(1) > g.strangerLimit.Load() {
		g.strangerConns.Add(-1)
		g.Stats.StrangerFull.Add(1)
		// auth-required, not a flat refusal: a member's client may
		// authenticate only on hearing it
		g.grace(c)
		return false, "auth-required: relay is full for non-members"
	}
	c.since.Store(g.strangerSeq.Add(1))
	c.stranger.Store(true)
	c.timer.Stop()
	// an AUTH that admitted c meanwhile found no slot to give back
	if c.admitted.Load() && c.stranger.Swap(false) {
		g.strangerConns.Add(-1)
	}
	return true, ""
}

// onCount serves members only: a count walks the whole index for its filter,
// outside the stranger query budget in wrapQuery.
func (g *Gate) onCount(ctx context.Context, f nostr.Filter) (bool, string) {
	c := g.get(ctx)
	if c != nil && c.view != nil {
		return true, viewCountMsg // the store counts without showing whose events they are
	}
	if c != nil && c.admitted.Load() {
		if msg := refuseWrapCount(c, f); msg != "" {
			return true, msg
		}
		return false, ""
	}
	if c != nil && g.load.Strained() {
		return g.askAuth(c)
	}
	return true, "auth-required: COUNT is for members"
}

// payer is the member c is admitted as, who is billed for what c stores, or
// nil.
func (c *conn) payer() *nostr.PubKey {
	if !c.admitted.Load() {
		return nil
	}
	return c.pk.Load()
}

// bill charges pk, if not nil, for storing e.
func (g *Gate) bill(pk *nostr.PubKey, e nostr.Event) {
	if g.Meter == nil || pk == nil {
		return
	}
	if g.Payers != nil {
		if err := g.paying.Do(*pk, func() error { return g.Payers.Set(e.ID, *pk) }); err != nil {
			return // not recorded, so not billed: it could never be relieved
		}
	}
	g.Meter.Stored(*pk, EventSize(e))
}

// turn is whose turn a write on ctx's connection waits for: the member that
// pays for it, or the one turn all strangers share. queued is false for the
// relay's own writes, which do not queue: they are few and come one at a
// time.
func (g *Gate) turn(ctx context.Context) (key nostr.PubKey, c *conn, queued bool) {
	ws := khatru.GetConnection(ctx)
	if ws == nil {
		return key, nil, false
	}
	if c = g.byWS(ws); c != nil {
		if pk := c.payer(); pk != nil {
			return *pk, c, true
		}
	}
	return laneTurn, c, true
}

var errGone = errors.New("error: the connection closed before the event was stored")

// lineUp makes what connections write to the store wait for their key's
// turn (see line), and bills an event to the member its connection was
// admitted as when the event arrived. What waits when its connection ends
// is stored and billed all the same, as its sender asked.
func (g *Gate) lineUp(rl *khatru.Relay) {
	save := func(store func(context.Context, nostr.Event) error) func(context.Context, nostr.Event) error {
		if store == nil {
			return nil
		}
		return func(ctx context.Context, e nostr.Event) error {
			key, c, queued := g.turn(ctx)
			if !queued {
				return store(ctx, e)
			}
			if c == nil {
				return errGone
			}
			// the member is taken now, not after the save: by then the
			// connection may be gone, and the event would be stored for free
			payer := c.payer()
			if err := g.writes.Do(key, func() error { return store(ctx, e) }); err != nil {
				return err
			}
			// by id, not by the connection's state: a member AUTH landing
			// between the lane check and the save would bill it the note
			if g.Lane != nil && g.Lane.Saved(e.ID) {
				return nil // a stranger's note, paid for by the relay
			}
			g.bill(payer, e)
			return nil
		}
	}
	rl.StoreEvent, rl.ReplaceEvent = save(rl.StoreEvent), save(rl.ReplaceEvent)
	if del := rl.DeleteEvent; del != nil {
		rl.DeleteEvent = func(ctx context.Context, id nostr.ID) error {
			key, _, queued := g.turn(ctx)
			if !queued {
				return del(ctx, id)
			}
			return g.writes.Do(key, func() error { return del(ctx, id) })
		}
	}
}

// WriteLine tells how members' writes are doing: how many wait for the event
// store and of how many keys, and the longest a write waited for the other
// keys' turns, at either store, since WriteLine was last asked (see
// line.Peak).
func (g *Gate) WriteLine() (waiting, keys int, peak time.Duration) {
	waiting, keys = g.writes.Waiting()
	return waiting, keys, max(g.writes.Peak(), g.paying.Peak())
}

// onMessage holds a member's connection back while enough of the member's
// messages are in the works (see backlog).
func (g *Gate) onMessage(ctx context.Context, size int) func() {
	c := g.get(ctx)
	if c == nil {
		return nil
	}
	pk := c.payer()
	if pk == nil {
		return nil // strangers store nothing but lane notes, which have caps
	}
	return g.backlog.enter(ctx, *pk, size)
}

func (g *Gate) onEvent(ctx context.Context, e nostr.Event) (bool, string) {
	c := g.get(ctx)
	if c == nil {
		return true, "error: unknown connection"
	}
	if c.view != nil {
		g.Stats.WriteRefused.Add(1)
		return true, viewWriteMsg
	}
	if c.admitted.Load() {
		if deleted(ctx, g.stored, e) {
			return true, deletedMsg
		}
		// a member republishing a stranger's note keeps it: the store has it
		// already, so the save is a duplicate and bills nobody; bill it here
		if g.Lane != nil && g.Lane.Claim(e.ID) {
			g.bill(c.payer(), e)
		}
		return false, ""
	}
	// a stranger's note goes to the lane, whoever delivers it: the signature
	// proves its author, and clients send an EVENT before any AUTH and retry
	// only after an accepted one. A member's note still hears auth-required
	// below, so it is billed to the member.
	if b, ok := g.members.(interface{ Banned(nostr.PubKey) bool }); ok && b.Banned(e.PubKey) {
		g.Stats.WriteRefused.Add(1)
		return true, "blocked: this key may not write here"
	}
	if g.Lane != nil && g.members.Tier(e.PubKey) == T3 {
		if g.load.Strained() || g.strangerLimit.Load() == 0 {
			g.Lane.Stats.Strained.Add(1) // the lane is the first to close
		} else if deleted(ctx, g.stored, e) {
			// looked up only for writes that would be stored, so a stranger's
			// refused flood costs no store reads
			return true, deletedMsg
		} else if ok, msg := g.Lane.Take(e, c.ip, g.members.Tier, time.Now()); ok {
			return false, ""
		} else {
			g.Stats.WriteRefused.Add(1)
			if g.cfg.JoinURL != "" {
				msg += "; join at " + g.cfg.JoinURL
			}
			return true, msg
		}
	}
	g.Stats.WriteRefused.Add(1)
	if c.refused.Load() {
		// its key was refused already: auth-required would only make the
		// client AUTH with it again, in a loop
		return true, g.restrictedMsg()
	}
	if g.load.Strained() {
		return g.askAuth(c)
	}
	// clients authenticate only when told auth-required, so a member whose
	// client writes before AUTH must hear that, not a flat refusal
	if _, authed := khatru.GetAuthed(ctx); !authed {
		return true, "auth-required: members must authenticate to write"
	}
	// no strike: outbox-model clients deliver strangers' replies to our users
	// here as a matter of course
	return true, g.restrictedMsg()
}

func (g *Gate) onTooLarge(ctx context.Context) string {
	g.Stats.WriteRefused.Add(1)
	if c := g.get(ctx); c != nil && !c.admitted.Load() && !c.refused.Load() {
		if _, authed := khatru.GetAuthed(ctx); !authed {
			if !c.stranger.Load() {
				c.timer.Reset(g.cfg.AuthWait) // its time to AUTH starts now
			}
			return fmt.Sprintf("auth-required: messages over %d kB are for paying members", g.baseLimit/1000)
		}
	}
	return fmt.Sprintf("restricted: messages over %d kB are for paying members", g.baseLimit/1000)
}

func (g *Gate) restrictedMsg() string {
	msg := "restricted: only members can write here"
	if g.cfg.JoinURL != "" {
		msg += "; join at " + g.cfg.JoinURL
	}
	return msg
}

// wrapQuery bounds what strangers cost in stored-event queries: few at a time,
// a small limit each, and cut short when strain starts.
func (g *Gate) wrapQuery(q func(context.Context, nostr.Filter) iter.Seq[nostr.Event]) func(context.Context, nostr.Filter) iter.Seq[nostr.Event] {
	return func(ctx context.Context, f nostr.Filter) iter.Seq[nostr.Event] {
		c := g.get(ctx)
		if c == nil {
			if khatru.GetConnection(ctx) == nil {
				return q(ctx, f) // internal or NIP-86 call, not a client
			}
			return func(func(nostr.Event) bool) {} // already disconnected
		}
		// what c may not be sent is left out, except when khatru looks up
		// what a deletion request names: allowDeleting decides that, and it
		// must see a gift wrap its author deletes over a member's connection
		internal := khatru.IsInternalCall(ctx)
		keep := func(e nostr.Event) bool { return g.shows(c, e) }
		shown := func(src iter.Seq[nostr.Event]) iter.Seq[nostr.Event] {
			if internal {
				return src
			}
			return only(src, keep)
		}
		refill := false
		if !internal {
			f, refill = forStore(c, f)
			if c.view != nil {
				var some, sift bool
				if f, some, sift = g.forView(*c.view, f); !some {
					return func(func(nostr.Event) bool) {} // no author it could match is of this tier
				}
				// where the store could not be asked for the tier's authors,
				// what it returns is sifted, and refilled up to the limit
				refill = refill || sift
			}
		}
		if c.admitted.Load() {
			pk := c.pk.Load()
			t2wait := Tier(c.tier.Load()) == T2 && g.load.Strained()
			paged := g.cfg.PageSize > 0 && f.IDs == nil && (f.Limit < 0 || f.Limit > g.cfg.PageSize)
			if g.Meter == nil && !t2wait && !paged && !refill {
				return shown(q(ctx, f))
			}
			return func(yield func(nostr.Event) bool) {
				if t2wait {
					if !g.t2Q.acquire(ctx, 30*time.Second) {
						return
					}
					defer g.t2Q.release()
				}
				// the store's time without the time spent handing events to
				// the client, which waits on the network
				start, handed, served := time.Now(), time.Duration(0), 0
				var old nostr.Timestamp // reads of events before this count
				if g.cfg.ReadAge > 0 {
					old = nostr.Timestamp(start.Add(-g.cfg.ReadAge).Unix())
				}
				defer func() {
					if g.Meter != nil && pk != nil {
						g.Meter.Queried(*pk, time.Since(start)-handed)
						if served > 0 {
							g.Meter.Served(*pk, served)
						}
					}
				}()
				src := q(ctx, f)
				switch {
				case refill:
					// a member pays for the store's time, so its refill has no bound
					size := g.cfg.PageSize
					if size <= 0 {
						size = defaultPage
					}
					if f.Limit == 0 {
						f.Limit = size // what the store gives a filter without a limit
					}
					src = pages(q, ctx, f, size, keep, 0)
				case paged:
					src = pages(q, ctx, f, g.cfg.PageSize, nil, 0)
				}
				for evt := range shown(src) {
					t := time.Now()
					ok := yield(evt)
					handed += time.Since(t)
					if !ok {
						return
					}
					size := EventSize(evt)
					served += size
					if old > 0 && evt.CreatedAt < old && g.Payers != nil {
						g.Payers.Read(evt.ID, size)
					}
				}
			}
		}
		if f.Limit <= 0 || f.Limit > g.cfg.StrangerLimit {
			f.Limit = g.cfg.StrangerLimit
		}
		return func(yield func(nostr.Event) bool) {
			if !g.strangerQ.acquire(ctx, 2*time.Second) {
				return // busy: the stranger gets EOSE with nothing
			}
			defer g.strangerQ.release()
			src := q(ctx, f)
			if n := g.cfg.StrangerLimit; refill && n > 0 {
				src = pages(q, ctx, f, n, keep, strangerRefill*n)
			}
			for evt := range shown(src) {
				if c.closed.Load() || !yield(evt) {
					return // shed mid-query
				}
			}
		}
	}
}

// defaultPage is the refill page for a relay run without a PageSize.
const defaultPage = 500

// strangerRefill bounds what a stranger's filter may make the store read
// past hidden events, in multiples of StrangerLimit. A stranger does not
// pay for the store's time.
const strangerRefill = 20

type hijacked struct {
	conn net.Conn
	at   time.Time
}

type hijackRecorder struct {
	http.ResponseWriter
	r *http.Request
	m *sync.Map
}

func (h hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	nc, rw, err := h.ResponseWriter.(http.Hijacker).Hijack()
	if err == nil {
		h.m.Store(h.r, hijacked{nc, time.Now()})
	}
	return nc, rw, err
}

// Pages runs f against q in pages of size, newest first, for callers
// outside the gate that read more than the store gives in one query; see
// pages.
func Pages(q func(context.Context, nostr.Filter) iter.Seq[nostr.Event], ctx context.Context, f nostr.Filter, size, maxScan int) iter.Seq[nostr.Event] {
	return pages(q, ctx, f, size, nil, maxScan)
}

// pages runs f in pages of size against q, newest first, until f's limit or
// the store runs out (f.Limit < 0: no limit). Each page ends where the last
// one stopped: until is inclusive and the events already sent at that second
// are skipped. A page that brings nothing new ends the query, which loses
// the rest of a second holding more than size events.
//
// With keep, events it refuses are dropped and do not count toward the
// limit: the query goes on until the limit is met with kept events, so what
// was dropped does not show as a shortfall. Once something was dropped the
// pages are full ones. maxScan, when positive, ends the query after that
// many events were read from the store.
func pages(q func(context.Context, nostr.Filter) iter.Seq[nostr.Event], ctx context.Context, f nostr.Filter, size int, keep func(nostr.Event) bool, maxScan int) iter.Seq[nostr.Event] {
	return func(yield func(nostr.Event) bool) {
		want := f.Limit
		sent, scanned := 0, 0
		dropped := false
		var edge nostr.Timestamp    // the oldest second read so far
		paging := false             // edge is set (it may be 0)
		seen := map[nostr.ID]bool{} // ids read at the edge second
		for {
			p := f
			p.Limit = size
			if want > 0 && !dropped {
				p.Limit = min(size, want-sent+len(seen))
			}
			if paging {
				if edge == 0 {
					return // until 0 means no bound to the store: nothing older than 0 is left anyway
				}
				p.Until = edge
			}
			got, fresh := 0, 0
			for evt := range q(ctx, p) {
				got++
				if seen[evt.ID] {
					continue
				}
				if !paging || evt.CreatedAt != edge {
					edge, paging = evt.CreatedAt, true
					clear(seen)
				}
				seen[evt.ID] = true
				fresh++
				if keep != nil && !keep(evt) {
					dropped = true
					continue
				}
				sent++
				if !yield(evt) || (want > 0 && sent >= want) {
					return
				}
			}
			scanned += got
			if got < p.Limit || fresh == 0 || ctx.Err() != nil || (maxScan > 0 && scanned >= maxScan) {
				return
			}
		}
	}
}

// meterDeletes tells the meter when stored events stop costing their payer:
// replaced by a newer version, deleted with kind 5, or expired. The payer is
// the key billed when the event was stored, whoever removes it.
func (g *Gate) meterDeletes(rl *khatru.Relay) {
	relieve := func(ctx context.Context, e nostr.Event) {
		if g.Meter == nil || g.Payers == nil {
			return
		}
		var pk nostr.PubKey
		var ok bool
		take := func() error { pk, ok = g.Payers.Take(e.ID); return nil }
		if key, _, queued := g.turn(ctx); queued {
			g.paying.Do(key, take)
		} else {
			take()
		}
		if ok {
			g.Meter.Unstored(pk, EventSize(e))
		}
	}
	if g.Store != nil {
		has := func(id nostr.ID) bool {
			for range g.Store.QueryEvents(nostr.Filter{IDs: []nostr.ID{id}}, 1) {
				return true
			}
			return false
		}
		rl.ReplaceEvent = func(ctx context.Context, e nostr.Event) error {
			// the store keeps quiet when it already has the event or holds a
			// newer version, and khatru would then bill it as stored
			if has(e.ID) {
				return eventstore.ErrDupEvent
			}
			old, err := g.Store.ReplaceEvent(e)
			if err != nil {
				return err
			}
			for _, o := range old {
				relieve(ctx, o)
			}
			if !has(e.ID) {
				return eventstore.ErrDupEvent // older than the version kept
			}
			return nil
		}
	}
	prev := rl.OnEventDeleted
	rl.OnEventDeleted = func(ctx context.Context, e nostr.Event) {
		relieve(ctx, e)
		if prev != nil {
			prev(ctx, e)
		}
	}
}
