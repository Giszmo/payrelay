package web

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/trust"
)

func get(t *testing.T, u string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// The home page must carry what a crawler and a reader without JavaScript
// need: the relay's address, the prices in dollars, one canonical URL and FAQ
// markup that parses.
func TestHomePageSaysAddressAndPrices(t *testing.T) {
	srv, _, _, s := newSite(t)
	s.Site = Site{RelayURL: "wss://relay.example/", Icon: "https://cdn.example/icon.png", T1Bytes: 32_000_000, MaxBytes: 512_000,
		Strangers: true, LaneChars: 280, LaneKeep: 7 * 24 * time.Hour, FreeAge: 30 * 24 * time.Hour, NIPs: func() []int { return []int{1, 9, 42} }}
	s.PublicURL = "https://pay.example"
	resp, body := get(t, srv.URL+"/")
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("home: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if v := resp.Header.Get("Vary"); !strings.Contains(v, "Accept") {
		t.Errorf("the URL also answers NIP-11, so it must vary on Accept: %q", v)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "img-src 'self' https://cdn.example") {
		t.Errorf("the icon's host is not allowed: %s", csp)
	}
	for _, want := range []string{
		`<link rel="canonical" href="https://relay.example/">`,
		`<code id="relay">wss://relay.example</code>`,
		`href="https://pay.example/member"`,
		`<title>test: the Nostr relay your sats pay for`,
		`up to 32 MB`, `up to 512 kB`, `up to 280 characters`, `after 7 days`, `older than 30 days`, `Everyone can read`,
		// half of the suggested $1 is the member's, and the median month costs 3.6 cents
		`A top-up of $1.00 puts $0.50 on your balance. That lasts about 14 months.`,
		`<span>From $0.01. No subscription.</span>`, `for any amount from $0.01.`, `with any amount from $0.01.`,
		`I pay in sats. Why is my balance in dollars?`,
		`50% goes into the member's sponsor pool`, `One person can use at most 10% of what the member put into the pool.`,
		`After a single $1.00 top-up, $0.50 sponsors the people you follow and nobody can use more than $0.05; further top-ups raise that limit.`,
		`and query. Your balance does not expire.`,
		`<summary>Does my balance expire?</summary><p>No. It stays until you have used it up.`,
		// what a month costs is said in dollars, as prices are set
		`<output id="estCost">3.6</output><small id="estUnit">cents a month</small>`,
		`typical member's use at about 3.6 cents a month`,
		`<td>3.6 cents</td>`, // the median member's month
		`"sponsor_share":0.5`,
		// the price list is in dollars, which the BTC price does not move
		`<th scope="row">Storage, per MB a month</th><td>1 cent</td>`,
		`<th scope="row">Download, per GB</th><td>5.5 cents</td>`,
		`<th scope="row">Query and connection work, per CPU hour</th><td>$1.60</td>`,
		`NIP-01, 09, 42`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("home page lacks %q", want)
		}
	}
	m := regexp.MustCompile(`(?s)<script type="application/ld\+json">(.*?)</script>`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no JSON-LD")
	}
	var ld struct {
		Graph []map[string]any `json:"@graph"`
	}
	if err := json.Unmarshal([]byte(m[1]), &ld); err != nil {
		t.Fatalf("JSON-LD does not parse: %v", err)
	}
	var questions int
	for _, n := range ld.Graph {
		if n["@type"] == "FAQPage" {
			questions = len(n["mainEntity"].([]any))
		}
	}
	if questions == 0 || questions != strings.Count(body, "<details>") {
		t.Errorf("FAQ markup has %d questions, the page %d", questions, strings.Count(body, "<details>"))
	}
}

// Without -relay-url the address is the host the visitor used, and the page
// must not promise what is switched off: reading for strangers, the reply
// lane, free old events.
func TestHomePageDefaults(t *testing.T) {
	srv, l, _, s := newSite(t)
	s.Site = Site{T1Bytes: 500_000, MaxBytes: 64_000}
	_, body := get(t, srv.URL+"/")
	host := strings.TrimPrefix(srv.URL, "http://")
	if !strings.Contains(body, `<code id="relay">ws://`+host+`</code>`) || !strings.Contains(body, `href="http://`+host+`/member"`) {
		t.Error("address or pay link do not follow the request's host")
	}
	for _, no := range []string{"reply to a member", "Everyone can read", "Everyone else", "you can still read", "costs you nothing to keep", `\b0 MB`, `\b0 kB`} {
		if regexp.MustCompile(no).MatchString(body) {
			t.Errorf("says %q though that is off", no)
		}
	}
	if !strings.Contains(body, "sponsor") {
		t.Error("sponsoring is on by default and the page does not say so")
	}
	l.Share = 0
	_, plain := get(t, srv.URL+"/")
	if regexp.MustCompile(`(?i)sponsor[^_]|vouch`).MatchString(plain) || !strings.Contains(plain, "A top-up of $1.00 puts $1.00 on your balance. That lasts about 2 years.") {
		t.Error("with no sponsor share the page still talks of sponsoring, or the top-up is not all balance")
	}
	if _, pay := get(t, srv.URL+"/member"); strings.Contains(pay, `id="poolRules"`) || strings.Contains(pay, "goes into your sponsor pool") {
		t.Error("with no sponsor share the member page still splits the top-up")
	}
	if !strings.Contains(body, "up to 500 kB") || !strings.Contains(body, "up to 64 kB") {
		t.Error("limits under 1 MB are not shown in kB")
	}
	if resp, _ := get(t, srv.URL+"/nothing-here"); resp.StatusCode != 404 {
		t.Errorf("unknown path: %d", resp.StatusCode)
	}
}

func TestPagesWithoutBTCPrice(t *testing.T) {
	srv, _, _, s := newSite(t)
	s.BTCUSD = func() float64 { return 0 }
	for _, p := range []string{"/", "/member"} {
		resp, body := get(t, srv.URL+p)
		if resp.StatusCode != 200 || regexp.MustCompile(`\b0 sats`).MatchString(body) || !strings.Contains(body, "</html>") {
			t.Errorf("%s without a price: %d, or it shows zero prices", p, resp.StatusCode)
		}
	}
}

func TestMemberPageIsCanonicalOnThePublicHost(t *testing.T) {
	srv, _, _, s := newSite(t)
	s.PublicURL = "https://pay.example/"
	s.Site.RelayURL = "wss://relay.example"
	_, body := get(t, srv.URL+"/member")
	for _, want := range []string{
		`<link rel="canonical" href="https://pay.example/member">`,
		`<title>Your test account`,
		`href="https://relay.example/"`,
		`id="payBtn"`, `id="key"`, `id="signin"`, `id="amount"`,
		// prices in dollars, in units that give a number one can read
		`<th scope="row">Storage, per MB a month</th><td>1 cent</td>`,
		`<th scope="row">Download, per GB</th><td>5.5 cents</td>`,
		`<th scope="row">Query and connection work, per CPU hour</th><td>$1.60</td>`,
		`do not move with the Bitcoin price`,
		`A query is charged 0.2 ms of CPU plus the time the store works on it, a connection 0.6 ms. One cent pays for up to 110,000 queries.`,
		`<th scope="row">median member</th><td>2.8 MB</td><td>86 MB</td><td>3.6 cents</td>`,
		`"usd_per_mb_month":0.01`, `"usd_per_gb_served":0.055`, `"usd_per_cpu_hour":1.6`,
		// 10 to 1,000,000 sats at $60,000, in whole cents
		`"min_usd":0.01`, `"max_usd":600`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("member page lacks %q", want)
		}
	}
	// what a month to come costs is not said in sats on either page: the
	// script words it with money(), and no text of it ends on the unit
	for _, page := range []string{"/", "/member"} {
		_, body := get(t, srv.URL+page)
		for _, not := range []string{`sats a month`, `sats of balance`, "} sats (", `sats</td>`, `per CPU second`, `per bitcoin`} {
			if strings.Contains(body, not) {
				t.Errorf("%s still says %q", page, not)
			}
		}
		if !strings.Contains(body, `function money(usd, fmt)`) {
			t.Errorf("%s lacks the script's money()", page)
		}
	}
}

// The member page has one place to say who one is, before anything that needs
// to know: the field for an npub or a Nostr address, and next to it the two
// ways to sign in. Nothing further down asks again.
func TestMemberPageHasOneSignIn(t *testing.T) {
	srv, _, _, _ := newSite(t)
	_, body := get(t, srv.URL+"/member")
	at := func(what string) int {
		t.Helper()
		if n := strings.Count(body, what); n != 1 {
			t.Fatalf("%q is on the member page %d times, want once", what, n)
		}
		return strings.Index(body, what)
	}
	// who one is and one's account are in the band at the top, before
	// everything else: top up, prices, the relay's address, settings
	box, acct, main := at(`<div class="who" id="who">`), at(`<div id="acct" hidden>`), at(`<main `)
	topup, prices, add, notify := at(`<h2>Top up</h2>`), at(`<h2>Prices</h2>`), at(`<h2>Add the relay to your client</h2>`), at(`<h2>Notifications</h2>`)
	if !(box < acct && acct < main && main < topup && topup < prices && prices < add && add < notify) {
		t.Fatalf("sign-in at %d, account at %d, main at %d, top up at %d, prices at %d, relay at %d, notifications at %d", box, acct, main, topup, prices, add, notify)
	}
	for _, id := range []string{`id="key"`, `id="useExt"`, `id="rsOpen"`, `id="signout"`, `id="rs"`, `id="rsUrl"`} {
		if i := at(id); i < box || i > acct {
			t.Errorf("%s is not in the sign-in box", id)
		}
	}
	// settings are for who signed in: hidden until then
	for _, sec := range []string{`<section class="row" id="notify" hidden>`, `<section class="row" id="public" hidden>`} {
		at(sec)
	}
	for _, gone := range []string{`id="usekey"`, `id="rsOff"`, "Use my extension", "Connect a remote signer"} {
		if strings.Contains(body, gone) {
			t.Errorf("the member page still has %q", gone)
		}
	}
	if !strings.Contains(body, `placeholder="npub1… or name@example.com"`) {
		t.Error("the field does not say that it takes a Nostr address")
	}
}

// The terms must let the operator delete freely, say what a top-up is, and
// be linked from the pages people pay on.
func TestTermsPage(t *testing.T) {
	srv, l, _, s := newSite(t)
	s.PublicURL = "https://pay.example"
	s.Site.RelayURL = "wss://relay.example"
	resp, body := get(t, srv.URL+"/terms")
	if resp.StatusCode != 200 {
		t.Fatalf("terms: %d", resp.StatusCode)
	}
	for _, want := range []string{
		`<link rel="canonical" href="https://relay.example/terms">`,
		`<title>test terms of service</title>`,
		`We may delete any event, refuse any event, and limit or block any key or connection, at any time, for any reason or for none, without notice and without a refund.`,
		`It is not a deposit.`,
		`50% becomes the key's balance and 50% goes into its sponsor pool`,
		`up to 10% of everything that was put into the pool`,
		`<p>A balance has no time limit: time alone takes nothing off it. What comes off it are the charges for use named above.</p>`,
		`Last changed on ` + TermsDate,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("terms lack %q", want)
		}
	}
	if strings.Contains(body, "Contact") {
		t.Error("a contact section without a contact")
	}
	for _, p := range []string{"/", "/member"} {
		if _, page := get(t, srv.URL+p); !strings.Contains(page, `href="https://relay.example/terms"`) {
			t.Errorf("%s does not link the terms", p)
		}
	}
	if _, home := get(t, srv.URL+"/"); !strings.Contains(home, "Can the relay delete my events?") {
		t.Error("the questions do not say the relay may delete")
	}
	for contact, link := range map[string]string{
		"admin@relay.example":                     `<a href="mailto:admin@relay.example">admin@relay.example</a>`,
		"https://relay.example/contact":           `<a href="https://relay.example/contact">https://relay.example/contact</a>`,
		"npub1xyz on Nostr":                       `<p>npub1xyz on Nostr</p>`,
		`javascript:alert(1)`:                     `<p>javascript:alert(1)</p>`,
		`Eve <eve@x.example>"><script>x</script>`: `&lt;script&gt;`,
	} {
		s.Site.Contact = contact
		if _, body := get(t, srv.URL+"/terms"); !strings.Contains(body, link) || strings.Contains(body, "<script>x") {
			t.Errorf("contact %q is not shown as %q", contact, link)
		}
	}
	l.Share = 0
	if _, body := get(t, srv.URL+"/terms"); strings.Contains(body, "sponsor") {
		t.Error("with no sponsor share the terms still talk of a pool")
	}
}

// What the pages say about how long a sponsor pool lasts follows the
// setting: without a life it is the introductory offer with no time limit,
// with one every page names it and none promises more.
func TestPoolCopyFollowsThePoolLife(t *testing.T) {
	srv, l, _, s := newSite(t)
	s.Site.Strangers, s.Site.LaneChars = true, 280
	pages := func() (home, pay, terms string) {
		_, home = get(t, srv.URL+"/")
		_, pay = get(t, srv.URL+"/member")
		_, terms = get(t, srv.URL+"/terms")
		return
	}
	has := func(name, page string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(page, w) {
				t.Errorf("%s lacks %q", name, w)
			}
		}
	}
	lacks := func(name, page string, not ...string) {
		t.Helper()
		for _, n := range not {
			if strings.Contains(page, n) {
				t.Errorf("%s says %q", name, n)
			}
		}
	}
	// The balance has no time limit in every setting. What the tests below
	// must not find is the same promise for a pool, so the sentences on the
	// balance are taken out before they look.
	balance := strings.NewReplacer(
		"Your balance does not expire.", "", "There is no subscription, and your balance does not expire.", "", "what you store, download and query. It does not expire.", "",
		"Your balance is not part of this: it does not expire.", "",
		"There is no fixed fee and no time limit", "", "A balance has no time limit: time alone", "")
	all := func(home, pay, terms string) map[string]string {
		m := map[string]string{"home": home, "pay": pay, "terms": terms}
		for name, page := range m {
			// "starts over" said what the ledger does and was read as "the
			// money is gone": no page says it, whatever the setting
			lacks(name, page, "starts over", "start over", "starts it over", "A larger top-up", "every sat")
			m[name] = balance.Replace(page)
			if m[name] == page {
				t.Errorf("%s does not say that the balance has no time limit", name)
			}
		}
		return m
	}
	home, pay, terms := pages()
	has("home", home,
		"One person can use at most 10% of what the member put into the pool. What nobody ever uses stays with the relay. <b>Introductory offer:</b> a pool has no time limit. Once the offer ends, the relay may limit how long the pool share of a new top-up can be used.",
		"One person can use at most 10% of what you put into the pool. After a single $1.00 top-up, $0.50 sponsors the people you follow and nobody can use more than $0.05; further top-ups raise that limit.",
		"It has no time limit, and it keeps working when your own balance is empty. That is an introductory offer. Once it ends, we may limit how long the pool share of a new top-up can be used, as the terms say (",
		"What the people you follow never use stays with the relay.")
	has("pay", pay, "One person can use at most 10% of what you put into the pool. The pool has no time limit. What nobody ever uses stays with the relay.",
		"It has no time limit, and it starts working when a list shows up.")
	has("terms", terms,
		"up to 10% of everything that was put into the pool. What they never draw stays with us.",
		"For now a sponsor pool has no time limit. That is an introductory offer. For later top-ups we may limit how long a pool can be drawn on, for example to 30 days after the payment, and keep what is left.",
		"Access that a member sponsors, free reading and visitors&#39; replies are favours. Nobody has a claim to them, and what was published that way can be deleted at any time.")
	for name, page := range all(home, pay, terms) {
		lacks(name, page, "does not expire")
		if name != "terms" { // the terms name 30 days as what may come
			lacks(name, page, "after the payment")
		}
	}

	l.PoolLife = 30 * 24 * time.Hour
	home, pay, terms = pages()
	has("home", home,
		"One person can use at most 10% of the pool share of each top-up, for 30 days after the payment. What nobody uses in that time stays with the relay.",
		"After a $1.00 top-up, $0.50 sponsors the people you follow and nobody can use more than $0.05 of it.",
		"can be used for 30 days after the payment, also when your own balance is empty. What the people you follow have not used by then stays with the relay.")
	has("pay", pay, "One person can use at most 10% of the pool share of each top-up, for 30 days after the payment. What nobody uses in that time stays with the relay.",
		"and the 30 days it can be used count from the payment.")
	has("terms", terms,
		"The pool share of a top-up can be drawn on for 30 days after the payment, by each of them up to 10% of it. What is left of it then stays with us.",
		"Pools from top-ups made before this limit applied have no time limit",
		"are favours.")
	for name, page := range all(home, pay, terms) {
		lacks(name, page, "ntroductory offer", "does not expire", "It has no time limit", "The pool has no time limit", "For now a sponsor pool", "stays in the pool")
	}

	// as the relay runs: what is left stays in the pool, every 30 days the
	// limits count from zero, nothing goes to the relay, and fewer than ten
	// follows share a pool evenly
	l.PoolRenews, l.EvenSplit = true, true
	home, pay, terms = pages()
	has("home", home,
		"without paying anything. Of every top-up, 50% goes into the member's sponsor pool, which pays for them.</p>",
		"<b>Who pays</b> The sponsor pools of the members who follow them. One person can use at most 10% of a pool in 30 days. If the member follows fewer than 10 people, each of them can use an even share instead. <b>Introductory offer:</b> what nobody uses stays in the pool. Once the offer ends, the relay may keep what is left of a new top-up's pool share after 30 days.</p>",
		"One person can use at most 10% of the pool in 30 days. If you follow fewer than 10 people, each of them can use an even share instead. After a first $1.00 top-up the pool holds $0.50, and in the first 30 days nobody can use more than $0.05 of it if you follow 10 or more.",
		"<summary>How long does my sponsor pool last?</summary><p>Until the people you follow have used it up, also when your own balance is empty. What they have not used after 30 days stays in the pool. Then each person&#39;s limit counts from zero again, measured on what the pool holds at that time. A top-up begins a new 30 days at once, unless it is small: a pool share below one person&#39;s share of what the pool still holds is just added to the pool. That nothing leaves the pool is an introductory offer. Once it ends, we may keep what is left of a new top-up&#39;s pool share after 30 days, as the terms say (")
	has("pay", pay, `<p>Of every top-up, 50% is your balance and 50% goes into your sponsor pool, which pays for what the people you follow use here. One person can use at most 10% of the pool in 30 days. If you follow fewer than 10 people, each of them can use an even share instead. What nobody uses stays in the pool. <a href=`,
		"Nothing of it is lost meanwhile, and it starts working when a list shows up.")
	has("terms", terms,
		"Each of them can draw up to 10% of the pool in 30 days, or an even share of it when the key follows fewer than 10. What is left in the pool after those 30 days stays in it, and the next 30 days begin: each of them can then draw up to their share of what the pool holds at that time, whatever they drew before. A top-up begins a new 30 days at once, counted from the payment, unless the top-up's pool share is smaller than the share one of them could draw of what the pool holds at the payment: such a top-up is added to the pool, and what was drawn before stays counted.",
		"For now nothing of a sponsor pool goes to us. That is an introductory offer. For later top-ups we may keep what is left of a top-up's pool share 30 days after the payment.",
		"are favours.")
	for name, page := range all(home, pay, terms) {
		lacks(name, page, "stays with the relay", "stays with us", "does not expire", "no time limit", "can be drawn on for", "can be used for", "Pools from top-ups made before")
	}
	// the member page says what a top-up is before it asks who pays, and
	// leaves the pool to the place where the amount is chosen
	lede := pay[strings.Index(pay, `<p class="lede"`):]
	lede = lede[:strings.Index(lede, "</p>")]
	if strings.Contains(lede, "pool") || !strings.Contains(lede, "Your first top-up makes you a member. There is no subscription, and your balance does not expire.") || len(strings.Fields(lede)) > 60 {
		t.Errorf("the member page opens with: %s", lede)
	}
	if rules := strings.Index(pay, `id="poolRules"`); rules < strings.Index(pay, `id="amount"`) || rules > strings.Index(pay, `id="costs"`) {
		t.Error("the rules of the sponsor pool are not said where the amount is chosen")
	}
	// starting over without a life is nothing: the pages say what holds
	l.PoolLife = 0
	home, _, terms = pages()
	has("home", home, "a pool has no time limit", "put into the pool. If the member follows fewer than 10 people, each of them can use an even share instead.")
	has("terms", terms, "For now a sponsor pool has no time limit.", "or an even share of it when the key follows fewer than 10. What they never draw stays with us.")
	lacks("home", home, "stays in the pool")
	l.PoolLife, l.PoolRenews, l.EvenSplit = 30*24*time.Hour, false, false

	// no lane, no sponsor share: the favours are what is left of them
	l.PoolLife, l.Share, s.Site.LaneChars = 0, 0, 0
	_, _, terms = pages()
	has("terms", terms, "<p>Free reading is a favour. Nobody has a claim to it.</p>")
	l.Share = 0.5
	_, _, terms = pages()
	has("terms", terms, "<p>Access that a member sponsors and free reading are favours. Nobody")
}

// A reader asked whether a balance expires when "the pool resets", and
// another why to pay at all: the questions answer both for the member, no
// answer packs more rules than can be read, and no title says prices are in
// sats when they are set in dollars.
func TestQuestionsAnswerTheMember(t *testing.T) {
	srv, l, _, s := newSite(t)
	s.Site = Site{T1Bytes: 32_000_000, MaxBytes: 512_000, Strangers: true, LaneChars: 280, LaneKeep: 24 * time.Hour,
		FreeAge: 30 * 24 * time.Hour, PublicReads: true, PublicShare: 0.05, Views: true}
	l.PoolLife, l.PoolRenews, l.EvenSplit = 30*24*time.Hour, true, true
	_, home := get(t, srv.URL+"/")
	for _, want := range []string{
		"<summary>Why pay for a Nostr relay?</summary><p>A free relay pays for its storage and traffic out of someone&#39;s pocket. Here you pay for your own use, without a fixed fee: we estimate a typical member&#39;s use at about 3.6 cents a month. As a member you can publish any kind of event up to 32 MB and ask for as many results as you want, and when the relay gets busy, members are served first. Everyone who writes here is a paying member, someone members sponsor by following them, or a visitor sending a short reply to a member, so spam has no cheap way in. The people you follow can publish here too, paid for by your sponsor pool.</p>",
		"<summary>Does my balance expire?</summary><p>No. It stays until you have used it up. There is no fixed fee and no time limit: only use takes anything off the balance. Storing is use, so the events you keep here cost a little every month.</p>",
		"<summary>How do the people I follow get access?</summary>", "<summary>How much of my sponsor pool can one person use?</summary>", "<summary>How long does my sponsor pool last?</summary>",
		"<title>test: the Nostr relay your sats pay for, so your data doesn&#39;t</title>",
	} {
		if !strings.Contains(home, want) {
			t.Errorf("home page lacks %q", want)
		}
	}
	answers := regexp.MustCompile(`<details><summary>(.*?)</summary><p>(.*?)</p></details>`).FindAllStringSubmatch(home, -1)
	if len(answers) < 10 {
		t.Fatalf("%d questions found", len(answers))
	}
	for _, m := range answers {
		if n := len(strings.Fields(m[2])); n > 120 {
			t.Errorf("%q is answered in %d words", m[1], n)
		}
	}
	_, pay := get(t, srv.URL+"/member")
	for name, page := range map[string]string{"home": home, "pay": pay} {
		title := regexp.MustCompile(`<title>.*?</title>`).FindString(page)
		desc := regexp.MustCompile(`<meta name="description" content=".*?">`).FindString(page)
		if title == "" || desc == "" || strings.Contains(title, "in sats") || strings.Contains(desc, "prices in sats") || strings.Contains(page, "bills it in sats") {
			t.Errorf("%s: prices are set in dollars, and it says: %s %s", name, title, desc)
		}
		// how long a top-up lasts is said with its reason: the bill grows
		if !strings.Contains(page, "function lastsWhy(growthUsd, fmt, also)") || strings.Count(page, "lastsWhy(") < 2 || strings.Contains(page, "' if you keep publishing like this'") {
			t.Errorf("%s: an estimate says how long a top-up lasts without saying that the bill grows", name)
		}
	}
	// a relay that turns visitors away has nobody to serve members before,
	// and no visitor replies either, whatever the lane is set to
	s.Site.Strangers = false
	_, plain := get(t, srv.URL+"/")
	if strings.Contains(plain, "served first") || strings.Contains(plain, "a visitor sending") || !strings.Contains(plain, "Everyone who writes here is a paying member or someone members sponsor by following them, so spam") {
		t.Error("with visitors turned away the answer on why to pay still names them")
	}
	if !strings.Contains(plain, "paid for by your sponsor pool.") {
		t.Error("sponsoring is on and the answer on why to pay does not say so")
	}
	l.Share = 0
	_, plain = get(t, srv.URL+"/")
	if strings.Contains(plain, "sponsor pool") || !strings.Contains(plain, "Everyone who writes here is a paying member, so spam") || !strings.Contains(plain, "Does my balance expire?") {
		t.Error("with no sponsor share the questions still talk of a pool, or the balance question is gone")
	}
}

func TestRobotsAndSitemap(t *testing.T) {
	srv, _, _, s := newSite(t)
	s.PublicURL = "https://pay.example"
	s.Site.RelayURL = "wss://relay.example"
	_, robots := get(t, srv.URL+"/robots.txt")
	if !strings.Contains(robots, "Disallow: /api/") || !strings.Contains(robots, "Sitemap: https://relay.example/sitemap.xml") {
		t.Errorf("robots.txt: %s", robots)
	}
	resp, sm := get(t, srv.URL+"/sitemap.xml")
	if !strings.Contains(resp.Header.Get("Content-Type"), "xml") ||
		!strings.Contains(sm, "<loc>https://relay.example/</loc>") || !strings.Contains(sm, "<loc>https://pay.example/member</loc>") ||
		!strings.Contains(sm, "<loc>https://relay.example/terms</loc>") {
		t.Errorf("sitemap: %s", sm)
	}
	if resp, _ := get(t, srv.URL+"/assets/alfa-slab-one.woff2"); resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "font/woff2" {
		t.Errorf("font: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

func TestSpan(t *testing.T) {
	for days, want := range map[float64]string{0.5: "12 hours", 1: "24 hours", 7: "7 days", 30: "30 days", 80: "3 months", 510: "17 months", 800: "2 years", 365 * 28: "28 years"} {
		if got := span(days); got != want {
			t.Errorf("span(%v) = %q, want %q", days, got, want)
		}
	}
	if got := span(730.4); got != "2 years" {
		t.Errorf("got %q", got)
	}
}

// An estimate's amounts are small: cents with digits enough to tell them
// apart, dollars from one dollar up, and never a rounded "100 cents".
func TestMoney(t *testing.T) {
	for in, want := range map[float64]string{
		0: "0 cents", 0.00004: "less than 0.01 cents", 0.00046: "0.05 cents", 0.0046: "0.46 cents",
		0.00996: "1 cent", 0.0354: "3.5 cents", 0.0996: "10 cents", 0.242: "24 cents", 0.994: "99 cents",
		0.996: "$1.00", 1.2: "$1.20", 12.345: "$12.35",
		// on the edge between two answers the script must say the same: the larger
		0.995: "$1.00", 0.0355: "3.6 cents", 0.125: "13 cents", 1.125: "$1.13", 0.00995: "1 cent", 0.00005: "0.01 cents",
		-1: "0 cents", 0.0000004: "less than 0.01 cents",
	} {
		if got := money(in); got != want {
			t.Errorf("money(%v) = %q, want %q", in, got, want)
		}
	}
	if amount, unit := moneyParts(1.5); amount != "$1.50" || unit != "" {
		t.Errorf("dollars carry no unit: %q %q", amount, unit)
	}
}

func TestNum(t *testing.T) {
	for in, want := range map[float64]string{0: "0", 59.4: "59", 1000: "1,000", 1234567: "1,234,567", -0.2: "0"} {
		if got := num(in, 0); got != want {
			t.Errorf("num(%v, 0) = %q, want %q", in, got, want)
		}
	}
	if got := num(16.6667, 2); got != "16.67" {
		t.Errorf("got %q", got)
	}
	if got := num(91.70, 2); got != "91.7" {
		t.Errorf("got %q", got)
	}
	if got := num(int64(1_000_000), 0); got != "1,000,000" {
		t.Errorf("got %q", got)
	}
}

// The member page used to be at /pay: messages the relay sent, notes and
// clients still link there, with a key and a part of the page. Both hosts
// lead to the one member page, and the key goes along.
func TestOldPayLinksLeadToTheMemberPage(t *testing.T) {
	srv, _, _, s := newSite(t)
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	where := func(path string) string {
		t.Helper()
		resp, err := noFollow.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMovedPermanently {
			t.Fatalf("%s: status %d, want a permanent redirect", path, resp.StatusCode)
		}
		return resp.Header.Get("Location")
	}
	host := srv.URL
	// without a public address the redirect names no host: the page is on the one that was asked
	if got := where("/pay"); got != "/member" {
		t.Errorf("/pay leads to %q", got)
	}
	if got := where("/pay?npub=npub1xyz"); got != "/member?npub=npub1xyz" {
		t.Errorf("a link with a key leads to %q", got)
	}
	s.Site.RelayURL = "wss://relay.example"
	if got := where("/pay?npub=npub1xyz"); got != "/member?npub=npub1xyz" {
		t.Errorf("with a relay address it leads to %q", got)
	}
	s.PublicURL = "https://web.example/"
	if got := where("/pay"); got != "https://web.example/member" {
		t.Errorf("with a public address it leads to %q", got)
	}
	if got := where("/pay?npub=npub1xyz&x=%0d%0aSet-Cookie:a"); got != "https://web.example/member?npub=npub1xyz&x=%0d%0aSet-Cookie:a" {
		t.Errorf("a link with a key leads to %q", got)
	}
	// kept for a while, not for good: going back to a relay without /member must stay possible
	if resp, err := noFollow.Get(srv.URL + "/pay"); err != nil || resp.Header.Get("Cache-Control") != "public, max-age=3600" {
		t.Errorf("the redirect may be kept: %v %v", resp.Header.Get("Cache-Control"), err)
	}
	// the page itself is where it says it is
	s.PublicURL, s.Site.RelayURL = "", ""
	if resp, body := get(t, srv.URL+"/member"); resp.StatusCode != 200 || !strings.Contains(body, `<link rel="canonical" href="`+host+`/member">`) {
		t.Errorf("/member: %d", resp.StatusCode)
	}
}

// An amount somebody holds or pays is said in dollars and whole cents.
func TestDollars(t *testing.T) {
	for usd, want := range map[float64]string{
		0: "$0.00", -1: "$0.00", 0.004: "less than $0.01", 0.005: "$0.01", 0.3: "$0.30", 0.999: "$1.00", 1: "$1.00",
		12.345: "$12.35", 1234.5: "$1,234.50", math.NaN(): "$0.00",
	} {
		if got := dollars(usd); got != want {
			t.Errorf("dollars(%v) = %q, want %q", usd, got, want)
		}
	}
}

// The suggested top-up is a dollar unless the relay is told otherwise, and
// always an amount the relay takes.
func TestSuggestedTopUpIsWithinTheLimits(t *testing.T) {
	_, _, b, s := newSite(t)
	if got := s.sheet().DefaultUSD; got != 1 {
		t.Errorf("default %v", got)
	}
	s.DefaultUSD = 5
	if got := s.sheet().DefaultUSD; got != 5 {
		t.Errorf("set to 5: %v", got)
	}
	b.MinSats, b.MaxSats = 20_000, 50_000 // $12 to $30 at $60,000
	if sh := s.sheet(); sh.DefaultUSD != 12 || sh.MinUSD != 12 || sh.MaxUSD != 30 {
		t.Errorf("below the smallest: %+v", sh)
	}
	s.DefaultUSD = 100
	if got := s.sheet().DefaultUSD; got != 30 {
		t.Errorf("above the largest: %v", got)
	}
	// no largest top-up: nothing to stay under
	b.MaxSats = 0
	if sh := s.sheet(); sh.DefaultUSD != 100 || sh.MaxUSD != 0 {
		t.Errorf("without a largest: %+v", sh)
	}
	// the limits in whole cents never name an amount outside them
	b.MinSats, b.MaxSats = 100, 1_000_000
	s.BTCUSD = func() float64 { return 50_653 }
	if sh := s.sheet(); sh.MinUSD != 0.06 || sh.MaxUSD != 506.53 {
		t.Errorf("at an odd price: min %v max %v", sh.MinUSD, sh.MaxUSD)
	}
}

// The price list is in dollars and needs no BTC price.
func TestPricesShowWithoutBTCPrice(t *testing.T) {
	srv, _, _, s := newSite(t)
	s.BTCUSD = func() float64 { return 0 }
	for _, p := range []string{"/", "/member"} {
		_, body := get(t, srv.URL+p)
		for _, want := range []string{`per MB a month</th><td>1 cent</td>`, `per CPU hour</th><td>$1.60</td>`, `3.6 cents`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s without a BTC price lacks %q", p, want)
			}
		}
	}
	// what cannot be said without one is said in sats
	if _, home := get(t, srv.URL+"/"); !strings.Contains(home, "From 10 sats. No subscription.") {
		t.Error("the home page names no smallest top-up")
	}
}

// Leo set a day for the end of the introductory offer on sponsor pools.
// While it runs the pages name the day; from the day on they say what holds
// for a new top-up and that what was paid before stays in its pool; and a
// day without the offer is said nowhere.
func TestPagesNameTheDayTheOfferEnds(t *testing.T) {
	srv, l, _, s := newSite(t)
	day := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	until := day.Add(12 * time.Hour)
	now := time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC)
	l.Now = func() time.Time { return now }
	l.PoolLife, l.PoolRenews, l.EvenSplit, l.RenewsUntil = 30*24*time.Hour, true, true, until
	s.Site.OfferDay = day
	pages := func() map[string]string {
		m := map[string]string{}
		for name, path := range map[string]string{"home": "/", "member": "/member", "terms": "/terms"} {
			_, m[name] = get(t, srv.URL+path)
		}
		return m
	}
	check := func(when string, p map[string]string, want, not map[string][]string) {
		t.Helper()
		for name, ws := range want {
			for _, w := range ws {
				if !strings.Contains(p[name], w) {
					t.Errorf("%s: %s lacks %q", when, name, w)
				}
			}
		}
		for name, page := range p {
			for _, n := range append(not[name], not["all"]...) {
				if strings.Contains(page, n) {
					t.Errorf("%s: %s says %q", when, name, n)
				}
			}
		}
	}
	running := map[string][]string{
		"home": {
			"<b>Introductory offer for every top-up paid before 1 February 2027:</b> what nobody uses stays in the pool. Of a top-up paid from that day on, the relay keeps what is left of its pool share after 30 days.</p>",
			"That nothing leaves the pool is an introductory offer for every top-up paid before 1 February 2027. Of a top-up paid from that day on, we keep what is left of its pool share after 30 days, as the terms say (",
		},
		"member": {"What nobody uses stays in the pool. That holds for every top-up paid before 1 February 2027: of a later one, the relay keeps what is left of its pool share after 30 days. <a href="},
		"terms":  {"<p>Nothing of the pool share of a top-up paid before 1 February 2027 goes to us, then or later. That is an introductory offer. Of a top-up paid from that day on, we keep what is left of its pool share 30 days after the payment.</p>"},
	}
	vague := map[string][]string{"all": {"Once the offer ends", "Once it ends", "For now nothing", "For later top-ups", "may keep", "stays with the relay", "stays with us"}}
	check("eight weeks before", pages(), running, vague)
	// the day has not begun everywhere until 12:00 UTC: until then a
	// top-up is "before 1 February", and the ledger books it so
	now = until.Add(-time.Second)
	check("in the last second", pages(), running, vague)
	if !l.Renews(now) {
		t.Error("the pages name an offer the ledger has ended")
	}

	now = until
	check("from the day on", pages(), map[string][]string{
		"home": {
			"One person can use at most 10% of the pool share of each top-up, for 30 days after the payment. If the member follows fewer than 10 people, each of them can use an even share instead. What nobody uses in that time stays with the relay. What was paid into a pool before 1 February 2027 stays in it.</p>",
			"What the people you follow have not used by then stays with the relay. What was paid into a pool before 1 February 2027 stays in it until it is used. Your balance is not part of this",
		},
		"member": {"What nobody uses in that time stays with the relay. What you paid into your pool before 1 February 2027 stays in it. <a href=",
			// said by the page's script to a member whose follow list was not found
			"It starts working when a list shows up. What you paid into the pool before 1 February 2027 stays in it meanwhile; for a top-up from that day on, the 30 days it can be used count from the payment."},
		"terms": {"What is left of it then stays with us. Nothing of the pool share of a top-up paid before 1 February 2027 goes to us: what is left of it stays in the pool, and every 30 days each of those people can draw up to their share of what it holds then.</p>"},
	}, map[string][]string{"all": {"ntroductory offer", "Pools from top-ups made before", "have no end", "starts over", "start over", "and the 30 days it can be used count from the payment"}})
	if l.Renews(now) {
		t.Error("the pages say the offer is over and the ledger goes on with it")
	}

	// a day alone is no offer: with the pools' remainder going to the relay
	// by setting, or pools without a life, no page names it
	now = time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC)
	l.PoolRenews = false
	check("no offer", pages(), nil, map[string][]string{"all": {"February 2027"}})
	// nor after the day: what was paid then may have been paid to end
	now = until.Add(time.Hour)
	check("no offer, after the day", pages(), nil, map[string][]string{"all": {"February 2027"}})
	now = time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC)
	l.PoolLife, l.PoolRenews = 0, true
	check("no life", pages(), nil, map[string][]string{"all": {"February 2027"}})
	// and without a day the offer is said as before
	l.PoolLife, s.Site.OfferDay, l.RenewsUntil = 30*24*time.Hour, time.Time{}, time.Time{}
	check("no day", pages(), map[string][]string{
		"home":  {"<b>Introductory offer:</b> what nobody uses stays in the pool. Once the offer ends, the relay may keep what is left of a new top-up's pool share after 30 days."},
		"terms": {"For now nothing of a sponsor pool goes to us."},
	}, map[string][]string{"all": {"February 2027"}})
}

// Leo: announce that prices double on 1 February. While the change is ahead
// the price lists and the terms name the day and the prices of then, the
// prices of today stay what is charged, and what a top-up lasts counts the
// change and says so. From its moment on the new prices are the prices and
// nothing is announced.
func TestPagesAnnounceAChangeOfPrices(t *testing.T) {
	srv, l, _, s := newSite(t)
	day := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	from := day.Add(12 * time.Hour)
	now := time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC)
	l.Now = func() time.Time { return now }
	l.NextMarkup, l.NextFrom, s.Site.PriceDay = 2*l.Base.Markup, from, day
	pages := func() map[string]string {
		m := map[string]string{}
		for name, path := range map[string]string{"home": "/", "member": "/member", "terms": "/terms"} {
			_, m[name] = get(t, srv.URL+path)
		}
		return m
	}
	check := func(when string, p map[string]string, want, not map[string][]string) {
		t.Helper()
		for name, ws := range want {
			for _, w := range ws {
				if !strings.Contains(p[name], w) {
					t.Errorf("%s: %s lacks %q", when, name, w)
				}
			}
		}
		for name, page := range p {
			for _, n := range append(not[name], not["all"]...) {
				if strings.Contains(page, n) {
					t.Errorf("%s: %s says %q", when, name, n)
				}
			}
		}
	}
	today := []string{
		`<th scope="row">Storage, per MB a month</th><td>1 cent</td>`,
		`<th scope="row">Download, per GB</th><td>5.5 cents</td>`,
		`<th scope="row">Query and connection work, per CPU hour</th><td>$1.60</td>`,
	}
	then := []string{
		`<th scope="row">Storage, per MB a month</th><td>2 cents</td>`,
		`<th scope="row">Download, per GB</th><td>11 cents</td>`,
		`<th scope="row">Query and connection work, per CPU hour</th><td>$3.20</td>`,
	}
	ahead := map[string][]string{
		"home": append([]string{
			`<b>From 1 February 2027 these prices double:</b> 2 cents per MB a month, 11 cents per GB and $3.20 per CPU hour. Use before that day is charged at today's prices.</p>`,
			// $0.50 at 3.6 cents a month is 14 months; 54 days of them at
			// today's prices, the rest at twice that
			`A top-up of $1.00 puts $0.50 on your balance. That lasts about 8 months, counting the higher prices from 1 February 2027.</p>`,
			`<output id="estCost">3.6</output><small id="estUnit">cents a month</small>`,
		}, today...),
		"member": append([]string{
			`<b>From 1 February 2027 these prices double:</b> 2 cents per MB a month, 11 cents per GB and $3.20 per CPU hour. Use before that day is charged at today's prices; a balance is charged the prices of the day it is used.</p>`,
			`"next_prices":{"from":1801483200,"day":"1 February 2027","factor":2,"usd_per_mb_month":0.02,"usd_per_gb_served":0.11,"usd_per_cpu_hour":3.2}`,
			"stepWhy(own, e.month_usd, e.growth_usd_month, P.next_prices)",
		}, today...),
		"terms": {`a change applies to use from then on. On 1 February 2027 all prices double; the <a href="` + srv.URL + `/#prices">home page</a> lists the prices of then.</p>`},
	}
	check("eight weeks before", pages(), ahead, map[string][]string{"all": then})
	_, sheet := getJSON(t, srv.URL+"/api/prices")
	if n, _ := sheet["next_prices"].(map[string]any); n == nil || n["factor"] != 2.0 || n["from"] != float64(from.Unix()) || sheet["usd_per_mb_month"] != 0.01 {
		t.Errorf("the price sheet eight weeks before: %v", sheet)
	}

	// in the last minute before it the change is still ahead, and nearly
	// all of the balance is used at the prices of then
	now = from.Add(-time.Minute)
	last := pages()
	check("in the last minute", last, map[string][]string{
		"home": append([]string{"That lasts about 7 months, counting the higher prices from 1 February 2027.</p>", "<b>From 1 February 2027 these prices double:</b>"}, today...),
	}, map[string][]string{"all": then})

	now = from
	check("from its moment on", pages(), map[string][]string{
		"home": append([]string{
			"A top-up of $1.00 puts $0.50 on your balance. That lasts about 7 months.</p>",
			`<output id="estCost">7.1</output><small id="estUnit">cents a month</small>`,
		}, then...),
		"member": then,
		"terms":  {"a change applies to use from then on.</p>"},
	}, map[string][]string{"all": append([]string{"February 2027", `"next_prices":{`, "counting the higher prices"}, today...)})
	if _, sheet = getJSON(t, srv.URL+"/api/prices"); sheet["next_prices"] != nil || sheet["usd_per_mb_month"] != 0.02 {
		t.Errorf("the price sheet from its moment on: %v", sheet)
	}

	// another factor is worded as what it is
	now = time.Date(2026, 12, 9, 19, 0, 0, 0, time.UTC)
	l.NextMarkup = 1.76 * l.Base.Markup
	check("a rise by 76%", pages(), map[string][]string{
		"home":  {"<b>From 1 February 2027 these prices rise by 76%:</b>"},
		"terms": {"On 1 February 2027 all prices rise by 76%;"},
	}, nil)
	l.NextMarkup = 0.5 * l.Base.Markup
	check("half", pages(), map[string][]string{
		"home": {"<b>From 1 February 2027 these prices fall by 50%:</b>", "That lasts about 2 years, counting the lower prices from 1 February 2027.</p>"},
	}, nil)
	// and a top-up that is used up before the change says nothing of it
	l.NextMarkup, s.DefaultUSD = 2*l.Base.Markup, 0.06
	check("gone before the change", pages(), map[string][]string{"home": {"A top-up of $0.06 puts $0.03 on your balance. That lasts about 25 days.</p>"}}, nil)
}

// The account's "lasts" counts the announced change as well.
func TestAccountDaysCountAChangeOfPrices(t *testing.T) {
	srv, l, _, _ := newSite(t)
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)
	l.Share = 0
	// the week's use was three days ago
	l.Now = func() time.Time { return time.Now().Add(-72 * time.Hour) }
	l.Credit(pk, 1_300_000_000)
	l.Served(pk, 1_000_000_000) // a GB: 5.5 cents this week, of $1.30
	l.Flush()
	l.Now = time.Now
	a, _ := l.Account(pk)
	plain := a.DaysLeft(time.Now())
	if plain < 150 || plain > 170 {
		t.Fatalf("the account lasts %v days at this week's use", plain)
	}
	days := func() float64 {
		_, acct := do(t, signed(t, sk, "GET", srv.URL+"/api/account", nil, func(e *nostr.Event) { e.Tags = append(e.Tags, nostr.Tag{"nonce", nostr.Generate().Hex()[:8]}) }))
		d, _ := acct["days_left"].(float64)
		return d
	}
	if got := days(); math.Abs(got-plain) > 0.2 {
		t.Fatalf("without a change: %v days, want %v", got, plain)
	}
	l.NextMarkup, l.NextFrom = 2*l.Base.Markup, time.Now().Add(10*24*time.Hour)
	if got, want := days(), 10+(plain-10)/2; math.Abs(got-want) > 0.2 {
		t.Fatalf("with prices doubling in ten days: %v days, want %v", got, want)
	}
	// once the change came, the week's use from before it counts at the new
	// prices
	l.NextFrom = time.Now().Add(24 * time.Hour)
	if got, want := days(), 1+(plain-1)/2; math.Abs(got-want) > 0.2 {
		t.Fatalf("with prices doubling tomorrow: %v days, want %v", got, want)
	}
	l.NextFrom = time.Now().Add(-48 * time.Hour)
	if got, want := days(), plain/2; math.Abs(got-want) > 0.2 {
		t.Fatalf("with prices doubled two days ago: %v days, want %v", got, want)
	}
}

// The pages say that a member can name the keys its pool sponsors only
// where the relay offers it, and then on every page that tells whom a pool
// is open to.
func TestPagesOfferTheOwnListOnlyWhereItIsKept(t *testing.T) {
	srv, l, _, s := newSite(t)
	l.EvenSplit = true
	pages := func() map[string]string {
		m := map[string]string{}
		for name, path := range map[string]string{"home": "/", "member": "/member", "terms": "/terms"} {
			_, m[name] = get(t, srv.URL+path)
		}
		return m
	}
	with := map[string][]string{
		"home": {
			"Everyone a member follows can publish events up to",
			" A member can also name the keys to sponsor instead, on the member page.",
			"<b>Who pays</b> The sponsor pools of the members who follow or named them.",
			"If you would rather pick whom you sponsor, choose them on the member page after signing in: your pool then pays for those and not for everyone you follow.",
			"If the member follows fewer than 10 people, each of them can use an even share instead. On a list the member made instead, it stays at 10% for each, however short the list.",
			"If you follow fewer than 10 people, each of them can use an even share instead. On a list you made instead, it stays at 10% for each, however short the list.",
			"Writing is for people who pay and the people they vouch for by following or naming them, which is what keeps spam out.",
			"someone members sponsor by following or naming them",
		},
		"member": {
			`<section class="row" id="own" hidden>`,
			`<h2>Whom your pool sponsors</h2>`,
			"With a list, only they are sponsored, and nobody else you follow.",
			`<button class="plain" id="ownOpen" type="button">Choose instead</button>`,
			`<button class="plain" id="dropOwn" type="button" hidden>Sponsor everyone I follow again</button>`,
			"or the keys you name instead once you have paid",
			"On a list you made instead, it stays at 10% for each, however short the list.",
			"Each of them can use at most 10% of ",
			", however few you tick. The list is kept on this relay",
		},
		"terms": {
			"A key that paid into a sponsor pool can name the keys the pool is open to, on the member page.",
			"A sponsor pool is for other people: sponsoring a key of your own, by following or by naming it, is not allowed.",
			"holds for the keys it named, except the even share: each key on a list can draw up to 10%, however few are on it.",
		},
	}
	before := pages()
	for name, ws := range with {
		for _, w := range ws[min(1, len(ws)-1):] { // the first of home is there either way
			if strings.Contains(before[name], w) {
				t.Errorf("without the lists %s says %q", name, w)
			}
		}
	}
	for _, w := range []string{
		"<b>Who pays</b> The sponsor pools of the members who follow them.",
		"If the member follows fewer than 10 people, each of them can use an even share instead.",
		"If you follow fewer than 10 people, each of them can use an even share instead.",
		"the people they vouch for by following them, which is what keeps spam out.",
	} {
		if !strings.Contains(before["home"], w) {
			t.Errorf("without the lists the home page lacks %q", w)
		}
	}
	own, err := trust.OpenOwn(filepath.Join(t.TempDir(), "sponsored.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.Own = own
	after := pages()
	for name, ws := range with {
		for _, w := range ws {
			if !strings.Contains(after[name], w) {
				t.Errorf("with the lists %s lacks %q", name, w)
			}
		}
	}
	// no sponsor share, no pool to direct
	s.Ledger.Share = 0
	for name, page := range pages() {
		if strings.Contains(page, `id="own"`) || strings.Contains(page, "name the keys") {
			t.Errorf("without a sponsor share %s offers a list", name)
		}
	}
}

// The pages say what happens to events nobody pays for only when the relay
// removes them, and with the times it is set to.
func TestPagesSayWhenUnpaidEventsGo(t *testing.T) {
	srv, l, _, s := newSite(t)
	l.Share = 0.5
	_, terms := get(t, srv.URL+"/terms")
	_, home := get(t, srv.URL+"/")
	for _, body := range []string{terms, home} {
		for _, not := range []string{"Events nobody pays for do not stay for good", "What you stored stays for"} {
			if strings.Contains(body, not) {
				t.Errorf("with the rule off a page says %q", not)
			}
		}
	}
	s.Site.UnpaidKeep, s.Site.UnpaidKeepSponsored = 30*24*time.Hour, 7*24*time.Hour
	_, terms = get(t, srv.URL+"/terms")
	for _, want := range []string{
		`<p>Events nobody pays for do not stay for good. When a key's balance is used up and no sponsor pool pays for it, what it stored here stays for 30 days. After that we remove the events that nobody asked the relay for in that time, and go on removing those that nobody asks for. A top-up before then keeps them all. For a key that never had a balance of its own and stored on a sponsor pool, that time is 7 days, counted from when the pools stopped paying for it. An event counts as asked for when somebody requests it by its id, its author or a tag, not when somebody copies whatever the relay holds.</p>`,
	} {
		if !strings.Contains(terms, want) {
			t.Errorf("terms lack %q", want)
		}
	}
	_, home = get(t, srv.URL+"/")
	if want := `What you stored stays for 30 days after that. Then the relay removes the events that nobody asked it for in that time, and keeps removing those nobody asks for. A top-up before then keeps them all.`; !strings.Contains(home, want) {
		t.Errorf("the question on an empty balance lacks %q", want)
	}
	// one time for every key: the pages name it once, and no second one
	s.Site.UnpaidKeepSponsored = 30 * 24 * time.Hour
	_, terms = get(t, srv.URL+"/terms")
	if want := `<p>Events nobody pays for do not stay for good. When nobody pays for what a key stored here any more, neither a balance of its own nor a sponsor pool, it stays for 30 days. After that we remove the events that nobody asked the relay for in that time, and go on removing those that nobody asks for. A top-up before then keeps them all. An event counts as asked for when somebody requests it by its id, its author or a tag, not when somebody copies whatever the relay holds.</p>`; !strings.Contains(terms, want) {
		t.Errorf("terms with one time for every key lack %q", want)
	}
	// with the member page's list, the terms say what stopping to pay for an event means
	s.Stored = &fakeStored{}
	_, terms = get(t, srv.URL+"/terms")
	if want := `A top-up before then keeps them all. On the member page a key can also stop paying for single events; those stay as long as somebody asks for them, and go once nobody did for 30 days. An event counts`; !strings.Contains(terms, want) {
		t.Errorf("terms with the list lack %q", want)
	}
	s.Stored = nil
	for _, not := range []string{"that time is", "never had a balance", "7 days", "spam we remove"} {
		if strings.Contains(terms, not) {
			t.Errorf("terms with one time for every key say %q", not)
		}
	}
	s.Site.UnpaidKeepSponsored = 7 * 24 * time.Hour
	// without sponsoring nobody is told about sponsored keys
	l.Share = 0
	_, terms = get(t, srv.URL+"/terms")
	if strings.Contains(terms, "sponsor pool") || !strings.Contains(terms, "When a key's balance is used up, what it stored here stays for 30 days.") {
		t.Errorf("terms without sponsoring: wrong unpaid paragraph")
	}
}
