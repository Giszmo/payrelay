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

//go:embed base.html home.html member.html terms.html tiers.html
var pages embed.FS

// Alfa Slab One, SIL Open Font License 1.1 (alfa-slab-one.OFL.txt): the
// latin subset as Google Fonts serves it, unmodified.
//
//go:embed alfa-slab-one.woff2
var displayFont []byte

// The member page's remote signer (NIP-46), loaded only when a visitor asks to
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

var tmpl = template.Must(template.New("").Funcs(template.FuncMap{"num": num, "size": size, "pct": pct, "money": money, "dollars": dollars}).ParseFS(pages, "*.html"))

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
	// UnpaidKeep is how long the events stay that a key paid for whose
	// balance is used up and that no sponsor pays for; after that, those
	// nobody asked for in that time are removed. UnpaidKeepSponsored is the
	// same for a key that never paid and stored on a sponsor's pool. 0:
	// such events are not removed by a rule.
	UnpaidKeep, UnpaidKeepSponsored time.Duration
	FreeAge                         time.Duration // events older than this can become free for their payer; 0: never
	NIPs                            func() []int  // what NIP-11 lists
	// PublicReads: members can let anyone read kinds of their events at
	// their cost. PublicShare is the share of a member's daily budget one
	// address may use.
	PublicReads bool
	PublicShare float64
	// Contact is how to reach the operator, for the terms page: an email
	// address, an https URL or any other text. Empty: no contact section.
	Contact string
	// SignerRelays are public relays that carry remote signer messages
	// (NIP-46, kind 24133) for anybody: the member page names them in the
	// nostrconnect:// link it makes for a signer app. None: the page offers
	// no such link, and a signer's bunker:// address still works, since it
	// names its own relays.
	SignerRelays []string
	// ProfileRelays are public relays that keep profiles (kind 0): the
	// member page asks them for the names of the keys a member follows,
	// when the member chooses whom its pool sponsors. None: the page shows
	// those keys without names.
	ProfileRelays []string
	// OfferDay is the day the introductory offer on sponsor pools ends, as
	// the pages name it: the relay keeps nothing of the pool share of a
	// top-up paid before it. The ledger's RenewsUntil is what ends it.
	// Zero: the offer has no end yet.
	OfferDay time.Time
	// PriceDay is the day an announced change of all prices comes, as the
	// pages name it. The ledger's NextFrom is what makes the change.
	PriceDay time.Time
}

// TermsDate is when terms.html last changed.
const TermsDate = "18 December 2026"

// nextPrices is an announced change of all prices that is still ahead: the
// prices from then on. From is the moment in unix seconds, Day the day as
// the pages name it, and Factor what every price is multiplied by.
type nextPrices struct {
	From    int64   `json:"from"`
	Day     string  `json:"day"`
	Factor  float64 `json:"factor"`
	USDMB   float64 `json:"usd_per_mb_month"`
	USDGB   float64 `json:"usd_per_gb_served"`
	USDHour float64 `json:"usd_per_cpu_hour"`
}

// Step words the change: "double", "rise by 76%", "fall by 20%".
func (n nextPrices) Step() string {
	switch {
	case n.Factor == 2:
		return "double"
	case n.Factor > 1:
		return "rise by " + pct(n.Factor-1)
	}
	return "fall by " + pct(1-n.Factor)
}

type example struct {
	Name     string  `json:"name"`
	StoredMB float64 `json:"stored_mb"`
	ServedMB float64 `json:"served_mb"`
	Queries  int64   `json:"queries"`
	MonthUSD float64 `json:"month_usd"`
}

// sheet is the price sheet: /api/prices as JSON, and the same numbers in
// the pages. Prices and balances are in dollars. The BTC price is there
// for what a top-up asks for in sats, and the limits of one are the
// lightning node's, in sats.
type sheet struct {
	Relay   string  `json:"relay"`
	BTCUSD  float64 `json:"btc_usd"`
	USDMB   float64 `json:"usd_per_mb_month"`
	USDGB   float64 `json:"usd_per_gb_served"`
	USDHour float64 `json:"usd_per_cpu_hour"`
	// MinUSD and MaxUSD are the smallest and largest top-up in dollars at
	// the current BTC price, rounded to whole cents towards what is allowed;
	// 0: unknown, or no limit.
	MinUSD float64 `json:"min_usd"`
	MaxUSD float64 `json:"max_usd"`
	// DefaultUSD is the top-up the pages suggest and reckon their examples
	// with, in dollars.
	DefaultUSD float64   `json:"default_topup_usd"`
	QueryMS    float64   `json:"query_cpu_ms"`
	ConnMS     float64   `json:"connection_cpu_ms"`
	Min        int64     `json:"min_sats"`
	Max        int64     `json:"max_sats"`
	Ex         []example `json:"examples"`
	Email      bool      `json:"email"`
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
	// Next is an announced change of all prices that is still ahead.
	Next *nextPrices `json:"next_prices,omitempty"`
}

func (s *Server) sheet() sheet {
	btc := s.BTCUSD()
	now := s.Ledger.Now()
	p := s.Ledger.PricesAt(now)
	var next *nextPrices
	if from, factor, ok := s.Ledger.Step(now); ok {
		q := s.Ledger.PricesAt(from)
		day := s.Site.PriceDay
		if day.IsZero() {
			day = from
		}
		next = &nextPrices{From: from.Unix(), Day: day.UTC().Format("2 January 2006"), Factor: round(factor, 9),
			USDMB: round(q.StoredMBMonth*q.Markup, 9), USDGB: round(q.ServedGB*q.Markup, 9), USDHour: round(q.CoreHour*q.Markup, 9)}
	}
	var ex []example
	for _, pr := range billing.Profiles() {
		ex = append(ex, example{pr.Name, float64(pr.StoredBytes) / 1e6, float64(pr.Usage.Served) / 1e6, pr.Usage.Queries, round(p.MonthUSD(pr), 6)})
	}
	var minUSD, maxUSD float64
	if btc > 0 {
		minUSD = math.Ceil(float64(s.Book.MinSats)/1e8*btc*100-1e-9) / 100
		maxUSD = math.Floor(float64(s.Book.MaxSats)/1e8*btc*100+1e-9) / 100 // 0: no maximum
	}
	topUSD := s.DefaultUSD
	if topUSD <= 0 {
		topUSD = 1
	}
	if btc > 0 {
		topUSD = max(topUSD, minUSD)
		if maxUSD > 0 {
			topUSD = min(topUSD, maxUSD)
		}
	}
	return sheet{
		Relay:      s.Name,
		BTCUSD:     btc,
		DefaultUSD: topUSD,
		USDMB:      round(p.StoredMBMonth*p.Markup, 9),
		USDGB:      round(p.ServedGB*p.Markup, 9),
		USDHour:    round(p.CoreHour*p.Markup, 9),
		MinUSD:     minUSD,
		MaxUSD:     maxUSD,
		QueryMS:    float64(p.QueryCPU) / float64(time.Millisecond),
		ConnMS:     float64(p.ConnCPU) / float64(time.Millisecond),
		Min:        s.Book.MinSats,
		Max:        s.Book.MaxSats,
		Ex:         ex,
		Email:      s.Email,
		Share:      s.Ledger.Share,
		MaxDraw:    s.Ledger.MaxDraw,
		PoolLife:   s.Ledger.PoolLife, PoolLifeS: int64(s.Ledger.PoolLife / time.Second),
		PoolRenews: s.Ledger.PoolLife > 0 && s.Ledger.Renews(s.Ledger.Now()), EvenSplit: s.Ledger.EvenSplit,
		Estimate: s.Estimates != nil,
		Next:     next,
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

// Money is money for what the relay writes elsewhere, like a message about
// a balance.
func Money(usd float64) string { return money(usd) }

// Dollars is dollars for what the relay writes elsewhere, like a receipt.
func Dollars(usd float64) string { return dollars(usd) }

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

// dollars words an amount somebody holds or pays, like a balance or a
// top-up: always in dollars and whole cents. The pages' script has the same
// function.
func dollars(usd float64) string {
	if !(usd > 0) {
		return "$0.00"
	}
	c := int64(math.Round(usd * 100))
	if c == 0 {
		return "less than $0.01"
	}
	return "$" + num(c/100, 0) + fmt.Sprintf(".%02d", c%100)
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

// The home page, the member page and the questions say the rules of a sponsor
// pool in the same words, so they are worded here once. All three depend on
// whether the pool share of a top-up has a life, and on what happens to
// what is left of it then.

// poolMost is how much of a pool one sponsored key can use, as the end of a
// sentence. you: it is said to the member; otherwise about "the member".
func poolMost(v view, you bool) string {
	of, put := "a pool", "the member"
	if you {
		of, put = "the pool", "you"
	}
	s := "at most " + pct(v.Sheet.MaxDraw) + " of "
	switch {
	case v.PoolFor != "" && v.Sheet.PoolRenews:
		s += of + " in " + v.PoolFor
	case v.PoolFor != "":
		s += "the pool share of each top-up, for " + v.PoolFor + " after the payment"
	default:
		s += "what " + put + " put into the pool"
	}
	return s
}

// poolLimit is the sentence on how much of a pool one follow can use. you:
// it is said to the member; otherwise about "the member".
func poolLimit(v view, you bool) string {
	follows, made := "the member follows", "the member made"
	if you {
		follows, made = "you follow", "you made"
	}
	s := "One person can use " + poolMost(v, you) + "."
	if v.Few > 1 {
		// an even share is more than MaxDraw, so it is not said as one more
		// limit on the same sentence
		s += " If " + follows + " fewer than " + num(float64(v.Few), 0) + " people, each of them can use an even share instead."
		if v.OwnLists {
			// which the keys of a member's own list do not get
			s += " On a list " + made + " instead, it stays at " + pct(v.Sheet.MaxDraw) + " for each, however short the list."
		}
	}
	return s
}

// ownMost is that limit for the keys a member is about to tick.
func ownMost(v view) string {
	s := "Each of them can use " + poolMost(v, true)
	if v.Few > 1 {
		s += ", however few you tick"
	}
	return s + "."
}

// poolExample is that limit in dollars after the suggested top-up.
func poolExample(v view) string {
	many := ""
	if v.Few > 1 {
		many = " if you follow " + num(float64(v.Few), 0) + " or more"
	}
	top, pool, most := dollars(v.TopUSD), dollars(v.PoolUSD), dollars(v.Sheet.MaxDraw*v.PoolUSD)
	if v.PoolFor != "" && v.Sheet.PoolRenews {
		return "After a first " + top + " top-up the pool holds " + pool + ", and in the first " + v.PoolFor + " nobody can use more than " + most + " of it" + many + "."
	}
	if v.PoolFor != "" {
		return "After a " + top + " top-up, " + pool + " sponsors the people you follow and nobody can use more than " + most + " of it" + many + "."
	}
	return "After a single " + top + " top-up, " + pool + " sponsors the people you follow and nobody can use more than " + most + many + "; further top-ups raise that limit."
}

// poolLasts answers how long a sponsor pool lasts. It says what happens to
// the money, not what the ledger does with its counters: "the pool starts
// over" was read as "the pool is emptied".
func poolLasts(v view) string {
	if v.PoolFor != "" && v.Sheet.PoolRenews {
		offer := "That nothing leaves the pool is an introductory offer. Once it ends, we may keep what is left of a new top-up's pool share after " + v.PoolFor + ", as the terms say (" + v.TermsURL + ")."
		if v.OfferEnds != "" {
			offer = "That nothing leaves the pool is an introductory offer for every top-up paid before " + v.OfferEnds + ". Of a top-up paid from that day on, we keep what is left of its pool share after " + v.PoolFor + ", as the terms say (" + v.TermsURL + ")."
		}
		return "Until the people you follow have used it up, also when your own balance is empty. What they have not used after " + v.PoolFor + " stays in the pool. Then each person's limit counts from zero again, measured on what the pool holds at that time. A top-up begins a new " + v.PoolFor + " at once, unless it is small: a pool share below one person's share of what the pool still holds is just added to the pool. " + offer + " Your balance is never part of that."
	}
	if v.PoolFor != "" {
		before := "Pools from top-ups made before this limit have no end."
		if v.OfferEnded != "" {
			before = "What was paid into a pool before " + v.OfferEnded + " stays in it until it is used."
		}
		return "The pool share of a top-up can be used for " + v.PoolFor + " after the payment, also when your own balance is empty. What the people you follow have not used by then stays with the relay. " + before + " Your balance is not part of this: it does not expire."
	}
	return "It has no time limit, and it keeps working when your own balance is empty. That is an introductory offer. Once it ends, we may limit how long the pool share of a new top-up can be used, as the terms say (" + v.TermsURL + "). What the people you follow never use stays with the relay."
}

type view struct {
	Site
	Name      string
	RelayURL  string // wss://…
	HomeURL   string // https://… of the relay's host, no trailing slash
	MemberURL string // the member page: sign in, top up, account
	TermsURL  string
	Canonical string
	Title     string
	Desc      string
	Card      string // twitter card type
	Source    string
	Sheet     sheet
	MedianUSD float64 // dollars a month the median example member uses
	// MedianAmount and MedianUnit are MedianUSD as the estimator's headline.
	MedianAmount, MedianUnit string
	TopUSD                   float64 // the suggested top-up, in dollars
	OwnUSD                   float64 // what of it reaches the balance
	PoolUSD                  float64 // what of it goes to the sponsor pool
	Lasts                    string  // how long the suggested top-up's balance lasts that member
	// LastsWhy follows Lasts when an announced change of prices shortens
	// or stretches it: without the reason the balance divided by the month
	// reads as a mistake.
	LastsWhy string
	LaneFor  string // how long a stranger's reply is kept
	// UnpaidFor is how long the events of a member whose balance ran out
	// stay before those nobody asks for are removed, and UnpaidForSponsored
	// the same for a key that only ever was sponsored; "": no such rule.
	UnpaidFor, UnpaidForSponsored string
	// UnpaidSame: both times are set and the same, so the pages name one
	// time for every key.
	UnpaidSame bool
	PoolFor    string // how long the pool share of a top-up can be drawn on; "": without end
	// OfferEnds is the day the introductory offer ends, while it runs and
	// has an end; OfferEnded the same day once the offer is over.
	OfferEnds, OfferEnded string
	Few                   int // fewer follows than this share a pool evenly; 0: never
	// PoolLimit is how much of a pool one follow can use, said about "the
	// member"; PoolLimitYou the same said to the member.
	PoolLimit, PoolLimitYou string
	// OwnMost says how much each key a member ticks for its pool can use.
	OwnMost   string
	Favours   string  // the terms' sentence on what nobody pays for
	Own1      float64 // the share of a top-up that reaches the balance
	TermsDate string
	// ContactURL is Contact as a link, when it is an email address or a URL.
	ContactURL string
	FAQ        []qa
	LD         any // JSON-LD
	// the tiers page
	Board   *board
	NoIndex bool // search engines are asked to leave the page out
	// ListCheck: the member page can look a key's relay list up.
	ListCheck bool
	// OwnLists: a member can name the keys its sponsor pool is open to,
	// in place of the keys it follows.
	OwnLists bool
	// Stored: the member page lists what a member pays for.
	Stored bool
	// QueriesPerCent is how many queries a cent pays for at most: what a
	// CPU hour's price means for the smallest thing it is charged for. 0:
	// unknown.
	QueriesPerCent float64
	// SignerJS is where the member page loads its remote signer from. Set on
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
		Site:      s.Site,
		Name:      s.Name,
		RelayURL:  "ws" + strings.TrimPrefix(home, "http"),
		HomeURL:   home,
		MemberURL: home + "/member",
		TermsURL:  home + "/terms",
		Card:      "summary",
		Source:    Source,
		Sheet:     s.sheet(),
		LaneFor:   span(s.Site.LaneKeep.Hours() / 24),

		ListCheck: s.Lists != nil,
		OwnLists:  s.Own != nil && s.Ledger.Share > 0,
		Stored:    s.Stored != nil,
	}
	if s.PublicURL != "" {
		v.MemberURL = strings.TrimSuffix(s.PublicURL, "/") + "/member"
	}
	if v.Image != "" {
		v.Card = "summary_large_image"
	} else {
		v.Image = v.Icon
	}
	v.Own1 = 1 - v.Sheet.Share
	if d := s.Site.UnpaidKeep; d > 0 {
		v.UnpaidFor = Span(d)
	}
	if d := s.Site.UnpaidKeepSponsored; d > 0 && v.Sheet.Share > 0 {
		v.UnpaidForSponsored = Span(d)
		v.UnpaidSame = d == s.Site.UnpaidKeep
	}
	if v.Sheet.PoolLife > 0 {
		v.PoolFor = Span(v.Sheet.PoolLife)
	}
	// the day is only named where there is an offer to end: pools with a
	// life whose remainder stays in them by setting. Then the sheet says
	// whether a top-up made now still gets it.
	if day := s.Site.OfferDay; !day.IsZero() && v.PoolFor != "" && s.Ledger.PoolRenews {
		if v.Sheet.PoolRenews {
			v.OfferEnds = day.Format("2 January 2006")
		} else {
			v.OfferEnded = day.Format("2 January 2006")
		}
	}
	v.Few = few(v.Sheet)
	v.PoolLimit, v.PoolLimitYou, v.OwnMost = poolLimit(v, false), poolLimit(v, true), ownMost(v)
	v.Favours = favours(v.Sheet.Share > 0, v.Strangers && v.LaneChars > 0)
	v.TermsDate = TermsDate
	if c := v.Contact; strings.HasPrefix(c, "https://") {
		v.ContactURL = c
	} else if _, err := mail.ParseAddress(c); err == nil && !strings.ContainsAny(c, " <") {
		v.ContactURL = "mailto:" + c
	}
	v.TopUSD = v.Sheet.DefaultUSD
	v.PoolUSD = v.Sheet.Share * v.TopUSD
	v.OwnUSD = v.TopUSD - v.PoolUSD
	if len(v.Sheet.Ex) > 0 {
		v.MedianUSD = v.Sheet.Ex[0].MonthUSD
		amount, unit := moneyParts(v.MedianUSD)
		v.MedianAmount, v.MedianUnit = amount, strings.TrimSpace(unit+" a month")
		if v.MedianUSD > 0 {
			days := v.OwnUSD / v.MedianUSD * 30
			if n := v.Sheet.Next; n != nil {
				until := time.Unix(n.From, 0).Sub(s.Ledger.Now()).Hours() / 24
				if stretched := billing.Stretch(days, until, n.Factor); stretched != days {
					days, v.LastsWhy = stretched, stepWhy(*n)
				}
			}
			v.Lasts = span(days)
		}
	}
	return v
}

// stepWhy follows "lasts about N months" when the announced change of prices
// falls into those months. The pages' script has the same function.
func stepWhy(n nextPrices) string {
	if n.Factor > 1 {
		return ", counting the higher prices from " + n.Day
	}
	return ", counting the lower prices from " + n.Day
}

// faq is the home page's questions; the same text goes into its FAQPage
// markup, so they are plain text.
func (v view) faq() []qa {
	n := v.Name
	who := []string{"a paying member"}
	if v.Sheet.Share > 0 {
		if v.OwnLists {
			who = append(who, "someone members sponsor by following or naming them")
		} else {
			who = append(who, "someone members sponsor by following them")
		}
	}
	if v.Strangers && v.LaneChars > 0 {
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
	if v.Sheet.MinUSD > 0 { // in dollars, as everything is priced, once the BTC price is known
		amount = "any amount from " + dollars(v.Sheet.MinUSD)
	}
	left := "you can't publish or delete"
	if v.Strangers {
		left = "you can still read, but you can't publish or delete"
	}
	if v.Sheet.Share > 0 {
		left += " until you top up, unless a member who sponsors you has room for you in their sponsor pool"
	} else {
		left += " until you top up"
	}
	unpaid := ""
	if v.UnpaidFor != "" {
		unpaid = " What you stored stays for " + v.UnpaidFor + " after that. Then the relay removes the events that nobody asked it for in that time, and keeps removing those nobody asks for. A top-up before then keeps them all."
	}
	// what a member gets, not what the relay gains: the reader asks why they
	// should pay
	why := "A free relay pays for its storage and traffic out of someone's pocket. Here you pay for your own use, without a fixed fee"
	if v.MedianUSD > 0 {
		why += ": we estimate a typical member's use at about " + money(v.MedianUSD) + " a month"
	}
	why += ". As a member you can publish any kind of event up to " + size(v.T1Bytes) + " and ask for as many results as you want"
	if v.Strangers {
		why += ", and when the relay gets busy, members are served first"
	}
	why += ". Everyone who writes here is " + writers + ", so spam has no cheap way in."
	if v.Sheet.Share > 0 {
		why += " The people you follow can publish here too, paid for by your sponsor pool."
	}
	out := []qa{
		{"Why pay for a Nostr relay?", why},
		{"Is it a subscription?", "No. You prepay a balance over Lightning, and what you use is charged to it as you go. Top up whenever you like, with " + amount + "."},
		{"Does my balance expire?", "No. It stays until you have used it up. There is no fixed fee and no time limit: only use takes anything off the balance. Storing is use, so the events you keep here cost a little every month."},
		{"What happens when my balance runs out?", "The next time you connect you are a visitor again: " + left + ". If you picked a notification on the member page, the relay messages you when your balance is running low and again when it is empty." + unpaid},
		{"Can I pay for someone else?", "Yes. The member page takes any npub, so you can top up a friend as easily as yourself. The payment is the friend's then, split like any other."},
		{"I pay in sats. Why is my balance in dollars?", "The server is paid for in dollars, so prices are set in dollars and do not move with the Bitcoin price. A Lightning payment is in sats: the invoice asks for the sats your dollar amount costs at that moment, and the dollars go on your balance when it is paid. From then on the Bitcoin price does not change what your balance buys."},
	}
	if sh := v.Sheet.Share; sh > 0 {
		ownQA := ""
		if v.OwnLists {
			ownQA = " If you would rather pick whom you sponsor, choose them on the member page after signing in: your pool then pays for those and not for everyone you follow."
		}
		// one rule to an answer: all of them in one was 219 words
		out = slices.Insert(out, 5,
			qa{"How do the people I follow get access?", "Of every top-up, " + pct(1-sh) + " is your own balance and " + pct(sh) + " goes into your sponsor pool. The people you follow can publish here without paying: what they use is charged to your pool, unless they have a balance of their own. Follow lists are read again every few minutes, so a first top-up or a new follow takes that long to count." + ownQA},
			qa{"How much of my sponsor pool can one person use?", poolLimit(v, true) + " " + poolExample(v)},
			qa{"How long does my sponsor pool last?", poolLasts(v)})
	}
	if v.FreeAge > 0 {
		out = append(out, qa{"Do I pay forever for a note that many people read?", "No. Once an event is older than " + span(v.FreeAge.Hours()/24) + " and members still read it often, the download fees of its readers cover it and it costs you nothing to keep."})
	}
	if v.PublicReads {
		a := "Yes. On the member page you can list kinds of your events for public reading and set the most this may cost you a day. Anyone can then read those events here without being a member, ahead of other visitors and also when the relay is too busy for them, and your balance is charged for it as if you had read them yourself."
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
	v.Title = v.Name + ": the Nostr relay your sats pay for, so your data doesn't"
	v.Desc = v.Name + " is a paid Nostr relay without a subscription. Top up over Lightning, and your balance is charged only for what you store, download and query. It does not expire."
	if v.MedianUSD > 0 {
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
	v.Canonical = v.MemberURL
	v.Title = "Your " + v.Name + " account: top up, balance and prices"
	v.Desc = "Top up over Lightning to join " + v.Name + ", see your balance and set up your account. Prices in US dollars for storage, downloads and queries on this Nostr relay."
	v.SignerJS = signerPath
	if q := v.Sheet.QueryMS / 1000 / 3600 * v.Sheet.USDHour; q > 0 {
		n := 0.01 / q
		step := math.Pow(10, math.Floor(math.Log10(n))-1) // two digits say enough
		v.QueriesPerCent = math.Floor(n/step) * step
	}
	s.render(w, "member.html", v)
}

// oldPage is where the member page used to be: links in messages the relay
// sent, in notes and in clients still lead there. The key a link carries
// goes along; its #part does by itself.
func (s *Server) oldPage(w http.ResponseWriter, r *http.Request) {
	// Without a public URL the page is on the host that was asked: the
	// redirect names no host, so that a request's Host header cannot pick one.
	to := "/member"
	if s.PublicURL != "" {
		to = s.view(r).MemberURL
	}
	if q := r.URL.RawQuery; q != "" {
		to += "?" + q
	}
	// permanent, but not kept for good: browsers hold on to a 301 without
	// an end, also after the relay was put back to a version without /member
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.Redirect(w, r, to, http.StatusMovedPermanently)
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
	s.renderFor(w, name, v, "public, max-age=300") // what a top-up costs in sats moves with the BTC price, every 10 minutes at most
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
		if slices.ContainsFunc(slices.Concat(v.SignerRelays, v.ProfileRelays), func(u string) bool { return strings.HasPrefix(u, "ws://") }) {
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
// lets the sitemap list the member page when that lives on a second host.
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
	}{NS: "http://www.sitemaps.org/schemas/sitemap/0.9", URLs: []loc{{v.HomeURL + "/"}, {v.MemberURL}, {v.TermsURL}}}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Write([]byte(xml.Header))
	xml.NewEncoder(w).Encode(set)
}
