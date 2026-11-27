// Package web serves the pay page and its JSON API next to the relay:
// prices, invoices for any key (anyone may top up anyone), and, with NIP-98,
// a member's own account and how it wants to be notified.
package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"image/png"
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
	"github.com/Giszmo/payrelay/internal/notify"
	"github.com/Giszmo/payrelay/internal/pay"
)

//go:embed pay.html
var page []byte

type Server struct {
	Book     *pay.Book
	Ledger   *billing.Ledger
	Notifier *notify.Notifier
	BTCUSD   func() float64
	Name     string
	Default  int64     // suggested top-up, sats
	Fake     *pay.Fake // set only with the fake backend: enables /api/fake/settle
	Email    bool      // email notifications are offered

	polled sync.Map // hash -> time of the last lookup a page caused
}

func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /pay", s.page)
	mux.HandleFunc("GET /api/prices", s.prices)
	mux.HandleFunc("POST /api/invoice", s.invoice)
	mux.HandleFunc("GET /api/invoice/{hash}", s.status)
	mux.HandleFunc("GET /api/invoice/{hash}/qr.png", s.qr)
	mux.HandleFunc("GET /api/account", s.account)
	mux.HandleFunc("PUT /api/notify", s.setNotify)
	if s.Fake != nil {
		mux.HandleFunc("POST /api/fake/settle/{hash}", func(w http.ResponseWriter, r *http.Request) {
			if !s.Fake.Settle(r.PathValue("hash")) {
				fail(w, http.StatusNotFound, pay.ErrUnknown)
				return
			}
			writeJSON(w, map[string]bool{"ok": true})
		})
	}
}

func (s *Server) page(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self'")
	w.Write(page)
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

// prices are in sats at the current BTC price.
func (s *Server) prices(w http.ResponseWriter, _ *http.Request) {
	btc := s.BTCUSD()
	p := s.Ledger.Prices
	sats := func(usd float64) float64 {
		if btc <= 0 {
			return 0
		}
		return usd * p.Markup / btc * 1e8
	}
	type example struct {
		Name      string  `json:"name"`
		StoredMB  float64 `json:"stored_mb"`
		ServedMB  float64 `json:"served_mb"`
		Queries   int64   `json:"queries"`
		MonthSats float64 `json:"month_sats"`
	}
	var ex []example
	for _, pr := range billing.Profiles() {
		ex = append(ex, example{pr.Name, float64(pr.StoredBytes) / 1e6, float64(pr.Usage.Served) / 1e6, pr.Usage.Queries, round(p.MonthSats(pr, btc), 1)})
	}
	writeJSON(w, map[string]any{
		"relay":              s.Name,
		"btc_usd":            btc,
		"sats_per_mb_month":  round(sats(p.StoredMBMonth), 4),
		"sats_per_gb_served": round(sats(p.ServedGB), 4),
		"sats_per_cpu_sec":   round(sats(p.CoreHour/3600), 6),
		"query_cpu_ms":       float64(p.QueryCPU) / float64(time.Millisecond),
		"connection_cpu_ms":  float64(p.ConnCPU) / float64(time.Millisecond),
		"default_topup_sats": s.Default,
		"min_sats":           s.Book.MinSats,
		"max_sats":           s.Book.MaxSats,
		"examples":           ex,
		"email":              s.Email,
	})
}

func (s *Server) invoice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Pubkey string `json:"pubkey"`
		Sats   int64  `json:"sats"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, errors.New("expected {pubkey, sats}"))
		return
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
	case err != nil:
		fail(w, http.StatusBadGateway, errors.New("the lightning node did not answer"))
	default:
		writeJSON(w, inv)
	}
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	inv, paid, err := s.Book.Status(hash)
	if err != nil {
		fail(w, http.StatusNotFound, err)
		return
	}
	last, _ := s.polled.Load(hash)
	if t, ok := last.(time.Time); !paid && (!ok || time.Since(t) > 2*time.Second) && time.Now().Before(inv.Expires.Add(time.Minute)) {
		s.polled.Store(hash, time.Now())
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		paid, _ = s.Book.Settle(ctx, hash) // a page polling is the quickest path to a credit
		cancel()
	}
	writeJSON(w, map[string]any{"paid": paid, "expires": inv.Expires})
}

func (s *Server) qr(w http.ResponseWriter, r *http.Request) {
	inv, _, err := s.Book.Status(r.PathValue("hash"))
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
	png.Encode(w, code.Image())
}

func (s *Server) account(w http.ResponseWriter, r *http.Request) {
	pk, err := nip98(r, nil)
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
	writeJSON(w, map[string]any{
		"pubkey":        pk.Hex(),
		"tier":          s.Ledger.Tier(pk).String(),
		"balance_sats":  float64(a.Balance) / 1000,
		"spent_30d":     float64(a.Used.Sum(now)) / 1000,
		"stored_mb":     float64(a.StoredBytes) / 1e6,
		"days_left":     round(days, 1),
		"notify":        s.Notifier.Get(pk),
		"email_offered": s.Email,
	})
}

func (s *Server) setNotify(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	pk, err := nip98(r, body)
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
