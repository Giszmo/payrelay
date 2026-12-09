package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Giszmo/payrelay/internal/billing"
)

// The pages are rendered on the server with the live prices in them, so a
// search engine, a link preview and a browser without JavaScript all see
// what the relay costs.

//go:embed base.html home.html pay.html terms.html tiers.html
var pages embed.FS

// Alfa Slab One, SIL Open Font License 1.1 (alfa-slab-one.OFL.txt): the
// latin subset as Google Fonts serves it, unmodified.
//
//go:embed alfa-slab-one.woff2
var displayFont []byte

// The pay page's remote signer (NIP-46), loaded only when a visitor asks to
// connect one: nostr-tools and a QR code generator, bundled by
// contrib/signer/build.sh; their licences are in signer.LICENSES.txt.
//
//go:embed signer.js
var signerJS []byte

// signerPath names the bundle by its content, so that browsers may keep it
// for good and still get a new one after it changed.
var signerPath = func() string {
	sum := sha256.Sum256(signerJS)
	return "/assets/signer.js?v=" + hex.EncodeToString(sum[:6])
}()

var tmpl = template.Must(template.New("").Funcs(template.FuncMap{"num": num, "size": size, "pct": pct, "money": money}).ParseFS(pages, "*.html"))

// Source is where the relay software lives; the pages link it.
const Source = "https://github.com/Giszmo/payrelay"

// Site is what the home page says about the relay besides its prices. It
// is filled from the relay's own configuration, so the page cannot promise
// what the gate does not do.
type Site struct {
	// RelayURL is the wss URL clients connect to. Empty: each request's
	// host, which is right when the relay and its pages share one host.
	RelayURL  string
	Icon      string // URL of the relay's icon
	Image     string // URL of a 1200x630 image for link previews; empty: the icon
	T1Bytes   int64  // largest message from a paying member
	MaxBytes  int64  // largest message from anyone else
	Strangers bool   // non-members may read
	Views     bool   // the read-only per-tier addresses /tier1 and /tier2 are served
	// The stranger reply lane. LaneChars 0: strangers are read-only.
	LaneChars int
	LaneKeep  time.Duration
	FreeAge   time.Duration // events older than this can become free for their payer; 0: never
	NIPs      func() []int  // what NIP-11 lists
	// PublicReads: members can let anyone read kinds of their events at
	// their cost. PublicShare is the share of a member's daily budget one
	// address may use.
	PublicReads bool
	PublicShare float64
	// Contact is how to reach the operator, for the terms page: an email
	// address, an https URL or any other text. Empty: no contact section.
	Contact string
	// SignerRelays are public relays that carry remote signer messages
	// (NIP-46, kind 24133) for anybody: the pay page names them in the
	// nostrconnect:// link it makes for a signer app. None: the page offers
	// no such link, and a signer's bunker:// address still works, since it
	// names its own relays.
	SignerRelays []string
}

// TermsDate is when terms.html last changed.
const TermsDate = "8 December 2026"

type example struct {
	Name      string  `json:"name"`
	StoredMB  float64 `json:"stored_mb"`
	ServedMB  float64 `json:"served_mb"`
	Queries   int64   `json:"queries"`
	MonthSats float64 `json:"month_sats"`
	MonthUSD  float64 `json:"month_usd"`
}

// sheet is the price sheet: /api/prices as JSON, and the same numbers in
// the pages. Prices are in sats at the current BTC price.
type sheet struct {
	Relay   string    `json:"relay"`
	BTCUSD  float64   `json:"btc_usd"`
	MBMonth float64   `json:"sats_per_mb_month"`
	GB      float64   `json:"sats_per_gb_served"`
	CPUSec  float64   `json:"sats_per_cpu_sec"`
	QueryMS float64   `json:"query_cpu_ms"`
	ConnMS  float64   `json:"connection_cpu_ms"`
	Default int64     `json:"default_topup_sats"`
	Min     int64     `json:"min_sats"`
	Max     int64     `json:"max_sats"`
	Ex      []example `json:"examples"`
	Email   bool      `json:"email"`
	// Share of every payment goes to the payer's sponsor pool, not its
	// balance; MaxDraw of the pool is the most one follow may draw.
	Share   float64 `json:"sponsor_share"`
	MaxDraw float64 `json:"sponsor_max_draw"`
	// PoolLife is how long the pool share of a payment made now can be
	// drawn on; 0: without end. PoolLifeS is the same in seconds.
	PoolLife  time.Duration `json:"-"`
	PoolLifeS int64         `json:"sponsor_pool_life_s,omitempty"`
	// PoolRenews: what is left of the pool share of a payment made now
	// starts over at its end instead of going to the relay. EvenSplit: a
	// member that follows fewer than 1/MaxDraw keys lets each of them draw
	// an even share.
	PoolRenews bool `json:"sponsor_pool_renews,omitempty"`
	EvenSplit  bool `json:"sponsor_even_split,omitempty"`
	// Estimate: /api/estimate/<key> answers what a key's public activity
	// would cost.
	Estimate bool `json:"estimate"`
}

func (s *Server) sheet() sheet {
	btc := s.BTCUSD()
	p := s.Ledger.Prices
	sats := func(usd float64) float64 {
		if btc <= 0 {
			return 0
		}
		return usd * p.Markup / btc * 1e8
	}
	var ex []example
	for _, pr := range billing.Profiles() {
		ex = append(ex, example{pr.Name, float64(pr.StoredBytes) / 1e6, float64(pr.Usage.Served) / 1e6, pr.Usage.Queries, round(p.MonthSats(pr, btc), 1), round(p.MonthUSD(pr), 6)})
	}
	return sheet{
		Relay:    s.Name,
		BTCUSD:   btc,
		MBMonth:  round(sats(p.StoredMBMonth), 4),
		GB:       round(sats(p.ServedGB), 4),
		CPUSec:   round(sats(p.CoreHour/3600), 6),
		QueryMS:  float64(p.QueryCPU) / float64(time.Millisecond),
		ConnMS:   float64(p.ConnCPU) / float64(time.Millisecond),
		Default:  s.Default,
		Min:      s.Book.MinSats,
		Max:      s.Book.MaxSats,
		Ex:       ex,
		Email:    s.Email,
		Share:    s.Ledger.Share,
		MaxDraw:  s.Ledger.MaxDraw,
		PoolLife: s.Ledger.PoolLife, PoolLifeS: int64(s.Ledger.PoolLife / time.Second),
		PoolRenews: s.Ledger.PoolLife > 0 && s.Ledger.PoolRenews, EvenSplit: s.Ledger.EvenSplit,
		Estimate: s.Estimates != nil,
	}
}

// money words a dollar amount the way an estimate is read: in cents below a
// dollar, with enough digits that a small bill does not read as nothing.
// The pages' script has the same function for what it works out itself.
func money(usd float64) string {
	amount, unit := moneyParts(usd)
	if unit == "" {
		return amount
	}
	return amount + " " + unit
}

// moneyParts is money as number and unit; dollars have no unit. It counts
// in whole millionths of a dollar, as the script does, so that both round
// an amount the same way and 99.5 cents are a dollar.
func moneyParts(usd float64) (amount, unit string) {
	if !(usd > 0) {
		return "0", "cents"
	}
	u := int64(math.Round(usd * 1e6))
	half := func(step int64) int64 { return (u + step/2) / step }
	switch {
	case u >= 995000:
		c := half(10000)
		return fmt.Sprintf("$%d.%02d", c/100, c%100), ""
	case u >= 99500:
		amount = num(half(10000), 0)
	case u >= 9950:
		amount = num(float64(half(1000))/10, 1)
	case u >= 50:
		amount = num(float64(half(100))/100, 2)
	default:
		return "less than 0.01", "cents"
	}
	if amount == "1" {
		return amount, "cent"
	}
	return amount, "cents"
}

// pct prints a share as a percentage.
func pct(v float64) string { return num(v*100, 1) + "%" }

// num prints v with thousands separators and at most digits decimals.
func num(v any, digits int) string {
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case int64:
		f = float64(n)
	case int:
		f = float64(n)
	}
	s := strconv.FormatFloat(f, 'f', digits, 64)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	whole, frac, _ := strings.Cut(s, ".")
	neg := strings.HasPrefix(whole, "-")
	whole = strings.TrimPrefix(whole, "-")
	var b strings.Builder
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	s = b.String()
	if frac != "" {
		s += "." + frac
	}
	if neg && s != "0" {
		s = "-" + s
	}
	return s
}

// size prints a byte count the way the limits are usually quoted.
func size(b int64) string {
	if b >= 1_000_000 {
		return num(float64(b)/1e6, 1) + " MB"
	}
	return num(float64(b)/1e3, 0) + " kB"
}

// Span prints d in the largest unit that fits, like "1 day" or "36 hours".
func Span(d time.Duration) string { return span(d.Hours() / 24) }

// span prints a duration given in days in the largest unit that fits.
func span(days float64) string {
	unit := func(v float64, one, many string) string {
		if n := num(v, 0); n == "1" {
			return "1 " + one
		} else {
			return n + " " + many
		}
	}
	switch {
	case days >= 730:
		return unit(days/365, "year", "years")
	case days >= 60:
		return unit(days/30, "month", "months")
	case days >= 2:
		return unit(days, "day", "days")
	case days*24 >= 1:
		return unit(days*24, "hour", "hours")
	}
	return unit(days*24*60, "minute", "minutes")
}

type qa struct{ Q, A string }

// favours is the terms' sentence on what the relay gives without being
// paid by whoever gets it: nobody has a claim to it.
func favours(sponsoring, lane bool) string {
	switch {
	case sponsoring && lane:
		return "Access that a member sponsors, free reading and visitors' replies are favours. Nobody has a claim to them, and what was published that way can be deleted at any time."
	case sponsoring:
		return "Access that a member sponsors and free reading are favours. Nobody has a claim to them, and what was published that way can be deleted at any time."
	case lane:
		return "Free reading and visitors' replies are favours. Nobody has a claim to them, and what was published that way can be deleted at any time."
	}
	return "Free reading is a favour. Nobody has a claim to it."
}

// few is the number of follows below which they share a pool evenly
// instead of drawing MaxDraw each; 0 when that is off or never the case.
func few(sh sheet) int {
	if !sh.EvenSplit || sh.MaxDraw <= 0 || sh.MaxDraw >= 1 {
		return 0
	}
	return int(math.Ceil(1/sh.MaxDraw - 1e-9))
}

// poolRule says how much one follow can draw, and poolEnd how long a pool
// lasts: both depend on whether the pool share of a top-up has a life.
func poolRule(v view, def float64) string {
	even, many := "", ""
	if v.Few > 1 {
		even = ", or an even share of it if you follow fewer than " + num(float64(v.Few), 0) + " people"
		many = " if you follow " + num(float64(v.Few), 0) + " or more"
	}
	if v.PoolFor != "" && v.Sheet.PoolRenews {
		return "One person can draw at most " + pct(v.Sheet.MaxDraw) + " of the pool in " + v.PoolFor + even + ". After a first " + num(def, 0) + " sat top-up, " + num(v.Pool, 0) + " sats sponsor the people you follow and in the first " + v.PoolFor + " nobody can take more than " + num(v.Sheet.MaxDraw*v.Pool, 0) + " of them" + many + "."
	}
	if v.PoolFor != "" {
		return "One person can draw at most " + pct(v.Sheet.MaxDraw) + " of the pool share of each top-up" + even + ". After a " + num(def, 0) + " sat top-up, " + num(v.Pool, 0) + " sats sponsor the people you follow and nobody can take more than " + num(v.Sheet.MaxDraw*v.Pool, 0) + " of them" + many + "."
	}
	return "One person can draw at most " + pct(v.Sheet.MaxDraw) + " of everything you have put into the pool" + even + ". After a single " + num(def, 0) + " sat top-up, " + num(v.Pool, 0) + " sats sponsor the people you follow and nobody can take more than " + num(v.Sheet.MaxDraw*v.Pool, 0) + many + "; further top-ups raise that limit."
}

func poolEnd(v view) string {
	if v.PoolFor != "" && v.Sheet.PoolRenews {
		return "Every " + v.PoolFor + " the pool starts over: each of the people you follow can then draw their share of what is in it again, whatever they drew before, also when your own balance is empty. A top-up starts it over at once, with the " + v.PoolFor + " counted from there, unless its pool share is smaller than what one person can draw of the pool; such a top-up is added to the pool as it is. As an introductory offer nothing of a pool goes to the relay. For later top-ups we may keep what is left after " + v.PoolFor + "."
	}
	if v.PoolFor != "" {
		return "The pool share of a top-up can be drawn on for " + v.PoolFor + " after the payment, also when your own balance is empty. What the people you follow have not used by then stays with the relay. Pools from top-ups made before this limit have no end."
	}
	return "As an introductory offer the pool has no time limit, and it keeps working when your own balance is empty. What the people you follow never use stays with the relay. For later top-ups we may limit how long a pool can be drawn on."
}

type view struct {
	Site
	Name      string
	RelayURL  string // wss://…
	HomeURL   string // https://… of the relay's host, no trailing slash
	PayURL    string
	TermsURL  string
	Canonical string
	Title     string
	Desc      string
	Card      string // twitter card type
	Source    string
	Sheet     sheet
	Median    float64 // sats a month the median example member uses, at the current BTC price
	MedianUSD float64 // the same in dollars, as the pages say it: prices are set in dollars
	// MedianAmount and MedianUnit are MedianUSD as the estimator's headline.
	MedianAmount, MedianUnit string
	Own                      float64 // sats of the suggested top-up that reach the balance
	OwnUSD                   float64 // what they are worth at the current BTC price
	Pool                     float64 // sats of it that go to the sponsor pool
	Lasts                    string  // how long the suggested top-up's balance lasts that member
	LaneFor                  string  // how long a stranger's reply is kept
	PoolFor                  string  // how long the pool share of a top-up can be drawn on; "": without end
	Few                      int     // fewer follows than this share a pool evenly; 0: never
	Favours                  string  // the terms' sentence on what nobody pays for
	Own1                     float64 // the share of a top-up that reaches the balance
	TermsDate                string
	// ContactURL is Contact as a link, when it is an email address or a URL.
	ContactURL string
	FAQ        []qa
	LD         any // JSON-LD
	// the tiers page
	Board   *board
	NoIndex bool // search engines are asked to leave the page out
	// ListCheck: the pay page can look a key's relay list up.
	ListCheck bool
	// SignerJS is where the pay page loads its remote signer from. Set on
	// that page only: it also lets the page connect to relays elsewhere.
	SignerJS string
}

func (s *Server) view(r *http.Request) view {
	home := ""
	if u := strings.TrimSuffix(s.Site.RelayURL, "/"); u != "" {
		home = "http" + strings.TrimPrefix(u, "ws") // wss -> https, ws -> http
	} else {
		scheme := "https"
		if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
			scheme = "http"
		}
		home = scheme + "://" + r.Host
	}
	v := view{
		Site:     s.Site,
		Name:     s.Name,
		RelayURL: "ws" + strings.TrimPrefix(home, "http"),
		HomeURL:  home,
		PayURL:   home + "/pay",
		TermsURL: home + "/terms",
		Card:     "summary",
		Source:   Source,
		Sheet:    s.sheet(),
		LaneFor:  span(s.Site.LaneKeep.Hours() / 24),

		ListCheck: s.Lists != nil,
	}
	if s.PublicURL != "" {
		v.PayURL = strings.TrimSuffix(s.PublicURL, "/") + "/pay"
	}
	if v.Image != "" {
		v.Card = "summary_large_image"
	} else {
		v.Image = v.Icon
	}
	v.Own1 = 1 - v.Sheet.Share
	if v.Sheet.PoolLife > 0 {
		v.PoolFor = Span(v.Sheet.PoolLife)
	}
	v.Few = few(v.Sheet)
	v.Favours = favours(v.Sheet.Share > 0, v.Strangers && v.LaneChars > 0)
	v.TermsDate = TermsDate
	if c := v.Contact; strings.HasPrefix(c, "https://") {
		v.ContactURL = c
	} else if _, err := mail.ParseAddress(c); err == nil && !strings.ContainsAny(c, " <") {
		v.ContactURL = "mailto:" + c
	}
	v.Pool = float64(int64(v.Sheet.Share * float64(v.Sheet.Default)))
	v.Own = float64(v.Sheet.Default) - v.Pool
	if len(v.Sheet.Ex) > 0 {
		v.Median, v.MedianUSD = v.Sheet.Ex[0].MonthSats, v.Sheet.Ex[0].MonthUSD
		v.OwnUSD = v.Own / 1e8 * v.Sheet.BTCUSD
		amount, unit := moneyParts(v.MedianUSD)
		v.MedianAmount, v.MedianUnit = amount, strings.TrimSpace(unit+" a month")
		if v.Median > 0 {
			v.Lasts = span(v.OwnUSD / v.MedianUSD * 30)
		}
	}
	return v
}

// faq is the home page's questions; the same text goes into its FAQPage
// markup, so they are plain text.
func (v view) faq() []qa {
	n := v.Name
	who := []string{"a paying member"}
	if v.Sheet.Share > 0 {
		who = append(who, "someone members sponsor by following them")
	}
	if v.LaneChars > 0 {
		who = append(who, "a visitor sending a short reply to a member")
	}
	writers := who[0]
	if n := len(who); n == 2 {
		writers += " or " + who[1]
	} else if n > 2 {
		writers = strings.Join(who[:n-1], ", ") + ", or " + who[n-1]
	}
	amount := "any amount from " + num(v.Sheet.Min, 0) + " sats"
	if v.Sheet.Max > 0 {
		amount = "any amount from " + num(v.Sheet.Min, 0) + " to " + num(v.Sheet.Max, 0) + " sats"
	}
	left := "you can't publish or delete"
	if v.Strangers {
		left = "you can still read, but you can't publish or delete"
	}
	if v.Sheet.Share > 0 {
		left += " until you top up, unless a member who follows you has room for you in their sponsor pool"
	} else {
		left += " until you top up"
	}
	out := []qa{
		{"Why pay for a Nostr relay?", "A free relay pays for its storage and traffic out of someone's pocket and keeps spam out with filters. On " + n + " everyone who writes is " + writers + ". Spam has no cheap way in, and the relay's income grows with its load."},
		{"Is it a subscription?", "No. You prepay a balance in sats, and what you use is charged to it as you go. Top up whenever you like, with " + amount + "."},
		{"What happens when my balance runs out?", "The next time you connect you are a visitor again: " + left + ". If you picked a notification on the pay page, the relay messages you when your balance is running low and again when it is empty."},
		{"Can I pay for someone else?", "Yes. The pay page takes any npub, so you can top up a friend as easily as yourself. The payment is the friend's then, split like any other."},
		{"Why do the prices in sats change?", "The server is paid for in dollars, so prices are set in dollars and converted at the current Bitcoin price each time use is charged. When Bitcoin rises, the price in sats falls."},
	}
	if sh := v.Sheet.Share; sh > 0 {
		def := float64(v.Sheet.Default)
		out = slices.Insert(out, 4, qa{"How do the people I follow get access?", "Of every top-up, " + pct(1-sh) + " is your own balance and " + pct(sh) + " goes into your sponsor pool. The people you follow can publish here without paying: what they use is charged to your pool, unless they have a balance of their own. " + poolRule(v, def) + " Follow lists are read again every few minutes, so a first top-up or a new follow takes that long to count. " + poolEnd(v)})
	}
	if v.FreeAge > 0 {
		out = append(out, qa{"Do I pay forever for a note that many people read?", "No. Once an event is older than " + span(v.FreeAge.Hours()/24) + " and members still read it often, the download fees of its readers cover it and it costs you nothing to keep."})
	}
	if v.PublicReads {
		a := "Yes. On the pay page you can list kinds of your events for public reading and set the most this may cost you a day. Anyone can then read those events here without being a member, ahead of other visitors and also when the relay is too busy for them, and your balance is charged for it as if you had read them yourself."
		if v.PublicShare > 0 && v.PublicShare < 1 {
			a += " One address can use at most " + pct(v.PublicShare) + " of a day's budget, so a single reader cannot use it up."
		}
		a += " When the budget is spent, readers are ordinary visitors again until the next day (UTC)."
		out = append(out, qa{"Can I pay so that everyone can read my events?", a})
	}
	if v.Views && v.Strangers {
		out = append(out, qa{"Can I read only what members write?", "Yes. Two read-only addresses each serve one group of authors: " + v.RelayURL + "/tier1 the paying members and " + v.RelayURL + "/tier2 the people they sponsor. Add one to your client like any other relay. " + v.HomeURL + "/tiers shows the newest notes of each group, and of everyone else."})
	}
	out = append(out, qa{"Can the relay delete my events?", "Yes. We may delete or refuse any event and block any key at any time, as the terms of service say (" + v.TermsURL + "). Publish to other relays as well, and do not keep your only copy of anything here."})
	out = append(out, qa{"Does deleting work?", "Yes, while you can write here. Deletion requests (NIP-09) and expiration times (NIP-40) are honoured, a deleted event stops costing you at once, and the relay does not take it back. A deletion request is a write like any other, so send it before your balance runs out."})
	out = append(out, qa{"Who can see my private messages?", "Their content is encrypted by your client, so the relay cannot read it. Gift-wrapped messages (NIP-17) are handed only to the key they are addressed to, after it has signed in with NIP-42, so other people cannot see who gets messages here, when or how many. Old-style direct messages (NIP-04) show the sender and the recipient to anyone, here as on every relay."})
	if v.NIPs != nil && len(v.NIPs()) > 0 {
		var nips []string
		for _, n := range v.NIPs() {
			nips = append(nips, fmt.Sprintf("%02d", n))
		}
		out = append(out, qa{"Which NIPs does " + n + " support?", "NIP-" + strings.Join(nips, ", ") + ". Members sign in with NIP-42 when the relay asks for it."})
	}
	out = append(out, qa{"Is the software open source?", n + " runs payrelay, which is free software under the MIT licence. You can read the code, check how use is metered, or run your own relay with it: " + Source})
	return out
}

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	s.Funnel.saw(&s.Funnel.Home, s.addr(r))
	v := s.view(r)
	v.Canonical = v.HomeURL + "/"
	v.Title = v.Name + ": a paid Nostr relay, billed by use in sats"
	v.Desc = v.Name + " is a paid Nostr relay without a subscription. Top up over Lightning, and your balance is charged only for what you store, download and query."
	if v.Median > 0 {
		v.Desc += fmt.Sprintf(" We estimate a typical member's use at about %s a month.", money(v.MedianUSD))
	}
	v.FAQ = v.faq()
	var qs []any
	for _, q := range v.FAQ {
		qs = append(qs, map[string]any{"@type": "Question", "name": q.Q, "acceptedAnswer": map[string]any{"@type": "Answer", "text": q.A}})
	}
	org := map[string]any{"@type": "Organization", "@id": v.HomeURL + "/#relay", "name": v.Name, "url": v.Canonical}
	if v.Icon != "" {
		org["logo"] = v.Icon
	}
	v.LD = map[string]any{"@context": "https://schema.org", "@graph": []any{
		map[string]any{"@type": "WebSite", "name": v.Name, "url": v.Canonical, "description": v.Desc, "publisher": map[string]any{"@id": v.HomeURL + "/#relay"}},
		org,
		map[string]any{"@type": "FAQPage", "mainEntity": qs},
	}}
	// the same URL answers NIP-11 and the websocket upgrade
	w.Header().Add("Vary", "Accept, Upgrade")
	s.render(w, "home.html", v)
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	s.Funnel.saw(&s.Funnel.Pay, s.addr(r))
	if r.URL.Query().Get("npub") != "" { // the links in pay invitations and balance warnings carry the key
		s.Funnel.PayInvited.Add(1)
	}
	v := s.view(r)
	v.Canonical = v.PayURL
	v.Title = "Top up your " + v.Name + " balance: prices in sats"
	v.Desc = "Pay a Lightning invoice to join " + v.Name + " or to top up your balance. Current prices in sats for storage, downloads and queries on this Nostr relay."
	v.SignerJS = signerPath
	s.render(w, "pay.html", v)
}

func (s *Server) terms(w http.ResponseWriter, r *http.Request) {
	s.Funnel.saw(&s.Funnel.Terms, s.addr(r))
	v := s.view(r)
	v.Canonical = v.TermsURL
	v.Title = v.Name + " terms of service"
	v.Desc = "The terms for using " + v.Name + ", a prepaid Nostr relay: what a top-up buys, and that the relay may delete or refuse any event at any time."
	s.render(w, "terms.html", v)
}

func (s *Server) render(w http.ResponseWriter, name string, v view) {
	s.renderFor(w, name, v, "public, max-age=300") // prices move with the BTC price, every 10 minutes at most
}

// renderFor renders a page that browsers and proxies may keep as cache says.
func (s *Server) renderFor(w http.ResponseWriter, name string, v view, cache string) {
	var b bytes.Buffer
	if err := tmpl.ExecuteTemplate(&b, name, v); err != nil {
		http.Error(w, "the page could not be rendered", http.StatusInternalServerError)
		return
	}
	img := "'self'"
	for _, u := range []string{v.Icon, v.Image} {
		if p, err := url.Parse(u); err == nil && p.Host != "" && !strings.Contains(img, p.Scheme+"://"+p.Host) {
			img += " " + p.Scheme + "://" + p.Host
		}
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// a remote signer is reached through relays its owner chose, wherever
	// they are, and a Nostr address (NIP-05) is looked up on its own server:
	// the one page that does both may connect to any relay and any server
	connect := ""
	if v.SignerJS != "" {
		connect = "; connect-src 'self' https: wss:"
		if slices.ContainsFunc(v.SignerRelays, func(u string) bool { return strings.HasPrefix(u, "ws://") }) {
			connect += " ws:" // a test setup without TLS
		}
	}
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'unsafe-inline'; img-src "+img+connect+"; base-uri 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("Cache-Control", cache)
	w.Write(b.Bytes())
}

func (s *Server) signer(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Write(signerJS)
}

func (s *Server) font(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "font/woff2")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Write(displayFont)
}

// robots keeps crawlers out of the API. It names the sitemap, which also
// lets the sitemap list the pay page when that lives on a second host.
func (s *Server) robots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	fmt.Fprintf(w, "User-agent: *\nAllow: /\nDisallow: /api/\n\nSitemap: %s/sitemap.xml\n", s.view(r).HomeURL)
}

func (s *Server) sitemap(w http.ResponseWriter, r *http.Request) {
	v := s.view(r)
	type loc struct {
		Loc string `xml:"loc"`
	}
	set := struct {
		XMLName xml.Name `xml:"urlset"`
		NS      string   `xml:"xmlns,attr"`
		URLs    []loc    `xml:"url"`
	}{NS: "http://www.sitemaps.org/schemas/sitemap/0.9", URLs: []loc{{v.HomeURL + "/"}, {v.PayURL}, {v.TermsURL}}}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Write([]byte(xml.Header))
	xml.NewEncoder(w).Encode(set)
}
