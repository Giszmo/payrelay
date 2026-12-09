// Package web serves the relay's pages and their JSON API next to the relay:
// the home page, the member page, prices, invoices for any key (anyone may top
// up anyone), and, with NIP-98, a member's own account and how it wants to
// be notified.
package web

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
	"rsc.io/qr"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/notify"
	"github.com/Giszmo/payrelay/internal/pay"
	"github.com/Giszmo/payrelay/internal/trust"
)

type Server struct {
	Book     *pay.Book
	Ledger   *billing.Ledger
	Notifier *notify.Notifier
	BTCUSD   func() float64
	Name     string
	Default  int64 // the invoice of a pay invitation, sats
	// DefaultUSD is the top-up the pages suggest, in dollars; 0: one dollar.
	DefaultUSD float64
	Fake       *pay.Fake // set only with the fake backend: enables /api/fake/settle
	Email      bool      // email notifications are offered
	// PublicURL, when set, limits the hosts NIP-98 tokens may name to its
	// own and that of Site.RelayURL, so a token made for another service
	// cannot be replayed here.
	PublicURL string
	Site      Site
	// Tiers, when set, feeds the /tiers page.
	Tiers *Tiers
	// Pools, when set, gives what the trust job found for a payer's sponsor
	// pool and when it last looked; ok is false for a key it did not cover.
	Pools func(pk nostr.PubKey) (p trust.Pool, checked time.Time, ok bool)
	// Public, when set, holds the members' public-read settings.
	Public *gate.Public
	// Estimates, when set, answers what a key's public activity would cost.
	Estimates *Estimator
	// Lists, when set, tells whether a key's relay list names this relay.
	Lists *Lists
	// ClientIP names the address a request comes from; nil: the peer's.
	ClientIP func(r *http.Request) string
	// Funnel counts page views and what visitors did on the pages.
	Funnel Funnel

	mu     sync.Mutex
	polled map[string]time.Time   // hash -> the last lookup a page caused
	used   map[nostr.ID]time.Time // NIP-98 events already accepted
}

// auth checks a NIP-98 header and accepts each signed event once.
func (s *Server) auth(r *http.Request, body []byte) (nostr.PubKey, error) {
	// the member page is also served on the relay's own host, where the browser
	// signs for that host
	pk, id, err := nip98(r, body, s.PublicURL, s.Site.RelayURL)
	if err != nil {
		return pk, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.used == nil {
		s.used = map[nostr.ID]time.Time{}
	}
	if len(s.used) > 1000 {
		for k, t := range s.used {
			if now.Sub(t) > 2*time.Minute {
				delete(s.used, k)
			}
		}
	}
	if _, ok := s.used[id]; ok {
		return pk, errors.New("NIP-98 event already used")
	}
	s.used[id] = now
	return pk, nil
}

// mayLookup spaces the node lookups pages cause to one per hash per 2 s.
func (s *Server) mayLookup(hash string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.polled == nil || len(s.polled) > 10_000 {
		s.polled = map[string]time.Time{}
	}
	if t, ok := s.polled[hash]; ok && now.Sub(t) < 2*time.Second {
		return false
	}
	s.polled[hash] = now
	return true
}

// FullText is what someone is told who asks for an invoice the lightning
// node could not receive right now.
const FullText = "Slow down there, we are increasing our capacity. Please come back later."

func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", s.home)
	mux.HandleFunc("GET /member", s.page)
	mux.HandleFunc("GET /pay", s.oldPage)
	mux.HandleFunc("GET /terms", s.terms)
	if s.Tiers != nil {
		mux.HandleFunc("GET /tiers", s.tiers)
		// a browser at a per-tier relay address gets the page about them
		for _, n := range []string{"1", "2"} {
			mux.HandleFunc("GET /tier"+n, func(w http.ResponseWriter, r *http.Request) {
				if !s.Site.Strangers {
					http.NotFound(w, r)
					return
				}
				http.Redirect(w, r, "/tiers#t"+n, http.StatusFound)
			})
		}
	}
	mux.HandleFunc("GET /robots.txt", s.robots)
	mux.HandleFunc("GET /sitemap.xml", s.sitemap)
	mux.HandleFunc("GET /assets/alfa-slab-one.woff2", s.font)
	mux.HandleFunc("GET /assets/signer.js", s.signer)
	mux.HandleFunc("GET /api/prices", s.prices)
	mux.HandleFunc("POST /api/invoice", s.invoice)
	mux.HandleFunc("GET /api/invoice/{hash}", s.status)
	mux.HandleFunc("GET /api/invoice/{hash}/qr.png", s.qr)
	mux.HandleFunc("GET /api/account", s.account)
	mux.HandleFunc("PUT /api/notify", s.setNotify)
	if s.Public != nil {
		mux.HandleFunc("PUT /api/public-reads", s.setPublic)
	}
	if s.Estimates != nil {
		mux.HandleFunc("GET /api/estimate/{key}", s.estimate)
	}
	if s.Lists != nil {
		mux.HandleFunc("GET /api/relay-list/{key}", s.relayList)
		mux.HandleFunc("POST /api/relay-list", s.addRelay)
	}
	mux.HandleFunc("POST /api/did/{what}", s.did)
	if s.Fake != nil {
		mux.HandleFunc("POST /api/fake/settle/{hash}", func(w http.ResponseWriter, r *http.Request) {
			if !s.Fake.Settle(r.PathValue("hash")) {
				fail(w, http.StatusNotFound, pay.ErrUnknown)
				return
			}
			writeJSON(w, map[string]bool{"ok": true})
		})
		// ?why=text makes the fake node refuse payments, like one without
		// capacity; without why it takes them again
		mux.HandleFunc("POST /api/fake/capacity", func(w http.ResponseWriter, r *http.Request) {
			s.Fake.Refuse(r.URL.Query().Get("why"))
			writeJSON(w, map[string]bool{"ok": true})
		})
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func parseKey(s string) (nostr.PubKey, error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "nostr:")
	if strings.HasPrefix(s, "npub1") {
		prefix, v, err := nip19.Decode(s)
		if pk, ok := v.(nostr.PubKey); err == nil && prefix == "npub" && ok {
			return pk, nil
		}
		return nostr.PubKey{}, errors.New("bad npub")
	}
	return nostr.PubKeyFromHex(s)
}

func round(v float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.Round(v*p) / p
}

func (s *Server) prices(w http.ResponseWriter, _ *http.Request) { writeJSON(w, s.sheet()) }

func (s *Server) invoice(w http.ResponseWriter, r *http.Request) {
	// usd: an amount in dollars, which the invoice is made for at the BTC
	// price of now. The member page asks that way, as prices are in dollars.
	var req struct {
		Pubkey string   `json:"pubkey"`
		Sats   int64    `json:"sats"`
		USD    *float64 `json:"usd"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || (req.USD != nil && math.IsNaN(*req.USD)) {
		fail(w, http.StatusBadRequest, errors.New("expected {pubkey, usd} or {pubkey, sats}"))
		return
	}
	btc := s.BTCUSD()
	if req.Sats == 0 && req.USD != nil {
		if btc <= 0 {
			fail(w, http.StatusServiceUnavailable, errors.New("the relay does not know the Bitcoin price right now, so it cannot make an invoice for a dollar amount; try again in a minute"))
			return
		}
		// The limits are in sats, and said in whole cents: an amount is
		// in range when the sats it is worth are, so that a page made at
		// a slightly different BTC price does not offer what is refused.
		sats := math.Round(*req.USD / btc * 1e8)
		if lo, hi := float64(s.Book.MinSats), float64(s.Book.MaxSats); !(sats >= lo) || (hi > 0 && sats > hi) {
			sh := s.sheet()
			msg := "a top-up is from " + dollars(sh.MinUSD)
			if sh.MaxUSD > 0 {
				msg += " to " + dollars(sh.MaxUSD)
			}
			fail(w, http.StatusBadRequest, errors.New(msg))
			return
		}
		req.Sats = int64(sats)
	}
	pk, err := parseKey(req.Pubkey)
	if err != nil {
		fail(w, http.StatusBadRequest, errors.New("pubkey must be an npub or hex key"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	inv, err := s.Book.Invoice(ctx, pk, req.Sats)
	switch {
	case errors.Is(err, pay.ErrAmount):
		fail(w, http.StatusBadRequest, err)
	case errors.Is(err, pay.ErrClosed):
		fail(w, http.StatusConflict, err)
	case errors.Is(err, pay.ErrBusy):
		fail(w, http.StatusTooManyRequests, err)
	case errors.Is(err, pay.ErrCapacity):
		// the operator was told why; the page shows this as a notice
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "900")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": FullText, "code": "capacity"})
	case err != nil:
		fail(w, http.StatusBadGateway, errors.New("the lightning node did not answer"))
	default:
		writeJSON(w, struct {
			pay.Invoice
			QR string `json:"qr"`
			// what the invoice is worth at the BTC price it was made at; 0: unknown
			USD float64 `json:"usd"`
		}{inv, "/api/invoice/" + inv.Hash + "/qr.png?k=" + qrKey(inv.Bolt11), round(float64(inv.Sats)/1e8*max(btc, 0), 6)})
	}
}

// qrKey is what an invoice's QR image is asked for with, besides its hash.
// Every node a payment passes sees the payment hash, and the invoice text
// names who it credits, so the hash alone must not fetch the invoice. The
// key is derived from the invoice, which only whoever asked for it holds.
func qrKey(bolt11 string) string {
	h := sha256.Sum256([]byte("qr:" + bolt11))
	return hex.EncodeToString(h[:16])
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	inv, paid, err := s.Book.Status(hash)
	if err != nil {
		fail(w, http.StatusNotFound, err)
		return
	}
	if !paid && time.Now().Before(inv.Expires.Add(time.Minute)) && s.mayLookup(hash) {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		paid, _ = s.Book.Settle(ctx, hash) // a page polling is the quickest path to a credit
		cancel()
	}
	out := map[string]any{"paid": paid, "expires": inv.Expires}
	if paid {
		if pk, at, ok := s.Book.Credit(hash); ok {
			if p := s.pool(pk, at); p != nil {
				out["pool"] = p
			}
		}
	}
	writeJSON(w, out)
}

// poolInfo is what the page says about whom a sponsor pool is open to.
type poolInfo struct {
	// Checked: the trust job has looked at the key's follow list since. The
	// rest means nothing before that.
	Checked   bool `json:"checked"`
	List      bool `json:"list"`      // it found a follow list
	Sponsored int  `json:"sponsored"` // keys the pool is open to
	Invalid   int  `json:"invalid"`   // entries of the list that are no public key
	// Ago is how many seconds ago the job looked: a list changed since
	// then is not in the counts yet.
	Ago int64 `json:"checked_ago_s"`
}

// pool describes pk's sponsor pool as the trust job last saw it, for a
// payment credited at since (zero: whatever it knows). nil when there is
// nothing to say: no sponsoring, or a key without a pool.
func (s *Server) pool(pk nostr.PubKey, since time.Time) *poolInfo {
	if s.Pools == nil || s.Ledger.Share <= 0 {
		return nil
	}
	if a, _ := s.Ledger.Account(pk); a.PoolLeft(s.Ledger.Now()) <= 0 {
		return nil // nothing in it: the job does not read this key's list
	}
	p, checked, ok := s.Pools(pk)
	if !ok || checked.Before(since) {
		return &poolInfo{}
	}
	return &poolInfo{Checked: true, List: p.List, Sponsored: p.Sponsored, Invalid: p.Invalid,
		Ago: max(int64(time.Since(checked).Seconds()), 0)}
}

func (s *Server) qr(w http.ResponseWriter, r *http.Request) {
	inv, _, err := s.Book.Status(r.PathValue("hash"))
	if err == nil && subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("k")), []byte(qrKey(inv.Bolt11))) != 1 {
		err = pay.ErrUnknown
	}
	if err != nil {
		fail(w, http.StatusNotFound, err)
		return
	}
	code, err := qr.Encode(strings.ToUpper("lightning:"+inv.Bolt11), qr.M)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	code.Scale = 6
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "max-age=3600")
	w.Write(code.PNG()) // not Image(): that draws one pixel per module whatever the Scale
}

// poolPart is one payment's share of the sponsor pool that has an end.
type poolPart struct {
	Left float64 `json:"left_sats"`
	In   float64 `json:"in_sats"`
	Ends int64   `json:"ends"` // unix seconds: what is left then goes to the relay, or starts over
	// Renews: at its end what is left starts over for as long again, and
	// nothing goes to the relay.
	Renews bool `json:"renews,omitempty"`
}

// poolParts lists what of a's pool ends and when, in the order it was paid
// in. Each part has the end it got when it was paid. What of pool_sats is
// in none of them has no end.
func (s *Server) poolParts(a billing.Account) []poolPart {
	now := s.Ledger.Now()
	var out []poolPart
	for _, p := range a.Parts {
		if p.Left > 0 && (p.Live(now) || !p.ToRelay) {
			out = append(out, poolPart{float64(p.Left) / 1000, float64(p.In) / 1000, p.Ends, !p.ToRelay})
		}
	}
	return out
}

func (s *Server) account(w http.ResponseWriter, r *http.Request) {
	pk, err := s.auth(r, nil)
	if err != nil {
		fail(w, http.StatusUnauthorized, err)
		return
	}
	a, _ := s.Ledger.Account(pk)
	now := time.Now()
	days := a.DaysLeft(now)
	if math.IsInf(days, 1) {
		days = -1 // no spend this week
	}
	// the ledger counts in millisats; the page says dollars, at the BTC price
	// of now (0 while that is unknown)
	btc := max(s.BTCUSD(), 0)
	usd := func(msat int64) float64 { return round(float64(msat)/billing.MsatPerBTC*btc, 6) }
	out := map[string]any{
		"pubkey":        pk.Hex(),
		"tier":          s.Ledger.Tier(pk).String(),
		"btc_usd":       btc,
		"balance_sats":  float64(a.Balance) / 1000,
		"balance_usd":   usd(a.Balance),
		"pool_sats":     float64(a.PoolLeft(s.Ledger.Now())) / 1000,
		"pool_usd":      usd(a.PoolLeft(s.Ledger.Now())),
		"spent_30d":     float64(a.Used.Sum(now)) / 1000,
		"spent_30d_usd": usd(a.Used.Sum(now)),
		"stored_mb":     float64(a.StoredBytes) / 1e6,
		"days_left":     round(days, 1),
		"notify":        s.Notifier.Get(pk),
		"email_offered": s.Email,
	}
	if p := s.pool(pk, time.Time{}); p != nil {
		out["pool"] = p
	}
	if parts := s.poolParts(a); len(parts) > 0 {
		out["pool_parts"] = parts
	}
	if s.Public != nil {
		out["public_reads"] = s.publicInfo(pk)
	}
	writeJSON(w, out)
}

// publicInfo is a member's public-read setting and what it cost, in sats
// and in dollars at the BTC price of now (0 while that is unknown).
func (s *Server) publicInfo(pk nostr.PubKey) map[string]any {
	f := s.Public.Get(pk)
	btc := max(s.BTCUSD(), 0)
	usd := func(msat float64) float64 { return round(msat/billing.MsatPerBTC*btc, 6) }
	kinds := make([]int, len(f.Kinds))
	for i, k := range f.Kinds {
		kinds[i] = int(k)
	}
	return map[string]any{
		"kinds":           kinds,
		"day_sats":        float64(f.DayMsat) / 1000,
		"used_today_sats": round(f.Spent/1000, 3),
		"used_total_sats": round(f.Total/1000, 3),
		"address_share":   s.Public.Cfg.IPShare,
		"max_kinds":       s.Public.Cfg.MaxKinds,
		"max_day_sats":    s.Public.Cfg.MaxDayMsat / 1000,
		"btc_usd":         btc,
		"day_usd":         usd(float64(f.DayMsat)),
		"used_today_usd":  usd(f.Spent),
		"used_total_usd":  usd(f.Total),
		"max_day_usd":     usd(float64(s.Public.Cfg.MaxDayMsat)),
	}
}

// setPublic stores which kinds of the signer's events anyone may read at
// the signer's cost, and the most that may cost a day. No kinds or a budget
// of 0 turns it off.
func (s *Server) setPublic(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	pk, err := s.auth(r, body)
	if err != nil {
		fail(w, http.StatusUnauthorized, err)
		return
	}
	// day_usd: the budget in dollars, kept as the sats it is worth now
	var req struct {
		Kinds   []int    `json:"kinds"`
		DaySats float64  `json:"day_sats"`
		DayUSD  *float64 `json:"day_usd"`
	}
	if err := json.Unmarshal(body, &req); err != nil || math.IsNaN(req.DaySats) || (req.DayUSD != nil && math.IsNaN(*req.DayUSD)) {
		fail(w, http.StatusBadRequest, errors.New("expected {kinds, day_usd} or {kinds, day_sats}"))
		return
	}
	byUSD := req.DayUSD != nil
	if byUSD {
		btc := s.BTCUSD()
		if *req.DayUSD > 0 && btc <= 0 {
			fail(w, http.StatusServiceUnavailable, errors.New("the relay does not know the Bitcoin price right now, so it cannot take a budget in dollars; try again in a minute"))
			return
		}
		// a budget below nothing is refused like one in sats
		req.DaySats = min(*req.DayUSD, 0)
		if *req.DayUSD > 0 {
			req.DaySats = *req.DayUSD / btc * 1e8
		}
	}
	kinds := make([]nostr.Kind, len(req.Kinds))
	for i, k := range req.Kinds {
		if k < 0 || k > 65535 {
			fail(w, http.StatusBadRequest, errors.New("kinds are numbers from 0 to 65535"))
			return
		}
		kinds[i] = nostr.Kind(k)
	}
	on := len(kinds) > 0 && req.DaySats > 0
	if byUSD && (req.DaySats < 0 || req.DaySats*1000 > float64(s.Public.Cfg.MaxDayMsat)) {
		// in whole cents that are still allowed
		most := math.Floor(float64(s.Public.Cfg.MaxDayMsat)/billing.MsatPerBTC*s.BTCUSD()*100+1e-9) / 100
		fail(w, http.StatusBadRequest, errors.New("the daily budget is from $0.00 to "+dollars(most)))
		return
	}
	if on && req.DaySats < 1 {
		if byUSD {
			fail(w, http.StatusBadRequest, errors.New("the daily budget is at least "+money(1/1e8*s.BTCUSD())))
		} else {
			fail(w, http.StatusBadRequest, errors.New("the daily budget is at least 1 sat"))
		}
		return
	}
	// only a balance can pay for readers; turning it off is always possible
	if on && !s.Ledger.Funded(pk) {
		fail(w, http.StatusPaymentRequired, errors.New("public reads are paid from your balance: top up first"))
		return
	}
	if err := s.Public.Set(pk, kinds, int64(math.Round(min(req.DaySats, 1e12)*1000))); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, s.publicInfo(pk))
}

func (s *Server) setNotify(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	pk, err := s.auth(r, body)
	if err != nil {
		fail(w, http.StatusUnauthorized, err)
		return
	}
	var p notify.Pref
	if err := json.Unmarshal(body, &p); err != nil {
		fail(w, http.StatusBadRequest, errors.New("expected {method, email, relays}"))
		return
	}
	if err := s.Notifier.Set(pk, p); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, p)
}
