// Package gate is the pay-first admission layer for a khatru relay.
//
// Every connection gets a NIP-42 challenge on connect. A connection that
// authenticates as a member (a paying user or a follow they sponsor) gets
// full access. Everyone else is a stranger: read-only, inside a small global
// budget, and only while the relay is not strained. When strain starts, every
// stranger connection is closed and new stranger requests are dropped on the
// first message, which is the phase 0 gate.
package gate

import (
	"bufio"
	"context"
	"iter"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
)

type Config struct {
	// AuthWait closes a connection that has neither authenticated as a member
	// nor started reading as a stranger within this time.
	AuthWait time.Duration
	// StrangerConns caps connections reading as strangers, relay-wide.
	StrangerConns int
	// StrangerQueries caps stored-event queries running for strangers at once.
	StrangerQueries int
	// StrangerLimit caps the events one stranger filter returns.
	StrangerLimit int
	// StrangerSubs caps live subscriptions per stranger connection.
	StrangerSubs int
	// StrikesMax bans an IP from connecting after this many rejections in
	// one strike window (0 disables bans). Strikes are only counted for
	// traffic dropped under strain.
	StrikesMax int
	// JoinURL is quoted to non-members whose writes are refused.
	JoinURL string
	// TrustedProxies are peer IPs whose right-most X-Forwarded-For entry is
	// taken as the client IP. From anyone else the header is ignored: it is
	// client-controlled, and trusting it lets a client get any IP banned.
	TrustedProxies []string
}

func DefaultConfig() Config {
	return Config{
		AuthWait:        3 * time.Second,
		StrangerConns:   1000,
		StrangerQueries: 8,
		StrangerLimit:   100,
		StrangerSubs:    10,
		StrikesMax:      20,
	}
}

type conn struct {
	ws       *khatru.WebSocket
	net      net.Conn
	ip       string
	admitted atomic.Bool
	stranger atomic.Bool  // counted in strangerConns
	subs     atomic.Int32 // live listeners
	pending  atomic.Int32 // filters accepted by onRead whose listener is not added yet
	timer    *time.Timer
}

type Gate struct {
	cfg     Config
	members Members
	load    *Load

	conns    sync.Map // *khatru.WebSocket -> *conn
	hijacked sync.Map // *http.Request -> hijacked; taken by onConnect, swept by ResetStrikes
	proxies  map[string]bool

	strangerConns atomic.Int64
	strangerSem   chan struct{}

	strikeMu sync.Mutex
	strikes  map[string]int

	Stats Stats
}

type Stats struct {
	Banned, Timeout, Admitted, StrangerReads, StrangerFull, Shed, Dropped, WriteRefused atomic.Int64
}

func New(cfg Config, members Members, load *Load) *Gate {
	g := &Gate{
		cfg:         cfg,
		members:     members,
		load:        load,
		strangerSem: make(chan struct{}, max(cfg.StrangerQueries, 1)),
		strikes:     map[string]int{},
		proxies:     map[string]bool{},
	}
	for _, p := range cfg.TrustedProxies {
		g.proxies[p] = true
	}
	load.OnStrain = g.Shed
	return g
}

// Install sets the relay's admission hooks. Call after UseEventstore, since it
// wraps QueryStored.
func (g *Gate) Install(rl *khatru.Relay) {
	rl.RejectConnection = g.rejectConnection
	rl.OnConnect = g.onConnect
	rl.OnDisconnect = g.onDisconnect
	rl.OnAuth = g.onAuth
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
	if q := rl.QueryStored; q != nil {
		rl.QueryStored = g.wrapQuery(q)
	}
	// negentropy sessions hold a full event vector; never offer them to strangers
	rl.Negentropy = false
}

// Handler serves the relay, recording the raw connection khatru's upgrader
// hijacks so the gate can close it: khatru's WebSocket has no public Close.
func (g *Gate) Handler(rl *khatru.Relay) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

// Shed closes every connection that is not an admitted member.
func (g *Gate) Shed() {
	g.conns.Range(func(_, v any) bool {
		if c := v.(*conn); !c.admitted.Load() {
			g.Stats.Shed.Add(1)
			g.close(c)
		}
		return true
	})
}

func (g *Gate) StrangerConns() int64 { return g.strangerConns.Load() }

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
	c := &conn{ws: ws, ip: g.ipOf(ws.Request)}
	if h, ok := g.hijacked.LoadAndDelete(ws.Request); ok {
		c.net = h.(hijacked).conn
	}
	wait := g.cfg.AuthWait
	if g.load.Strained() {
		wait = min(wait, strainedAuthWait) // a silent flood holds memory for this long
	}
	c.timer = time.AfterFunc(wait, func() {
		if !c.admitted.Load() && !c.stranger.Load() {
			g.Stats.Timeout.Add(1)
			if g.load.Strained() {
				g.strike(c.ip)
			}
			g.close(c)
		}
	})
	g.conns.Store(ws, c)
	khatru.RequestAuth(ctx)
}

// askAuth refuses a non-member's message under strain without closing at
// once: a member's client may authenticate only after hearing auth-required,
// and closing first would swallow that reply. The connection gets at most
// strainedAuthWait more to do it, then the AuthWait timer closes it with a strike.
func (g *Gate) askAuth(c *conn) (bool, string) {
	c.timer.Reset(min(g.cfg.AuthWait, strainedAuthWait))
	return true, "auth-required: relay is busy, members only"
}

const strainedAuthWait = time.Second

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
	if g.members.IsMember(pk) {
		if !c.admitted.Swap(true) {
			g.Stats.Admitted.Add(1)
		}
		c.timer.Stop()
		if c.stranger.Swap(false) {
			g.strangerConns.Add(-1)
		}
		return
	}
	// a valid signature from a non-member is an ordinary stranger, unless
	// the relay is strained: then it is the throwaway-key flood
	if g.load.Strained() && !c.admitted.Load() {
		g.drop(c)
	}
}

func (g *Gate) onRead(ctx context.Context, f nostr.Filter) (bool, string) {
	c := g.get(ctx)
	if c == nil {
		return true, "error: unknown connection"
	}
	if c.admitted.Load() {
		return false, ""
	}
	if g.load.Strained() {
		return g.askAuth(c)
	}
	if f.Search != "" {
		return true, "restricted: search is for members"
	}
	// khatru handles each message in its own goroutine, so a client's opening
	// burst of REQs races here: only the CAS winner counts the connection
	if c.stranger.CompareAndSwap(false, true) {
		if g.strangerConns.Add(1) > int64(g.cfg.StrangerConns) {
			g.Stats.StrangerFull.Add(1)
			g.close(c) // onDisconnect gives the slot back
			return true, "rate-limited: relay is full for non-members"
		}
		c.timer.Stop()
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

// onCount serves members only: a count walks the whole index for its filter,
// outside the stranger query budget in wrapQuery.
func (g *Gate) onCount(ctx context.Context, _ nostr.Filter) (bool, string) {
	c := g.get(ctx)
	if c != nil && c.admitted.Load() {
		return false, ""
	}
	if c != nil && g.load.Strained() {
		return g.askAuth(c)
	}
	return true, "auth-required: COUNT is for members"
}

func (g *Gate) onEvent(ctx context.Context, _ nostr.Event) (bool, string) {
	c := g.get(ctx)
	if c == nil {
		return true, "error: unknown connection"
	}
	if c.admitted.Load() {
		return false, ""
	}
	g.Stats.WriteRefused.Add(1)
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
	msg := "restricted: only members can write here"
	if g.cfg.JoinURL != "" {
		msg += "; join at " + g.cfg.JoinURL
	}
	return true, msg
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
		if c.admitted.Load() {
			return q(ctx, f)
		}
		if f.Limit <= 0 || f.Limit > g.cfg.StrangerLimit {
			f.Limit = g.cfg.StrangerLimit
		}
		return func(yield func(nostr.Event) bool) {
			t := time.NewTimer(2 * time.Second)
			defer t.Stop()
			select {
			case g.strangerSem <- struct{}{}:
			case <-t.C:
				return // busy: the stranger gets EOSE with nothing
			case <-ctx.Done():
				return
			}
			defer func() { <-g.strangerSem }()
			for evt := range q(ctx, f) {
				if g.load.Strained() || !yield(evt) {
					return
				}
			}
		}
	}
}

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
