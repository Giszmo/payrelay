package web

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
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
// need: the relay's address, the prices in sats, one canonical URL and FAQ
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
		`href="https://pay.example/pay"`,
		`<title>test: a paid Nostr relay`,
		`up to 32 MB`, `up to 512 kB`, `up to 280 characters`, `after 7 days`, `older than 30 days`, `Everyone can read`,
		`puts 500 on your balance, which lasts about 8 months`, // 500 of the 1,000 sat top-up are the member's
		`50% goes into the member's sponsor pool`, `up to 10% of what the member put into the pool`,
		`After a single 1,000 sat top-up, 500 sats sponsor the people you follow and nobody can take more than 50; further top-ups raise that limit.`,
		`sats of balance a month`,
		`"sponsor_share":0.5`,
		`16.67 sats`, // storage per MB-month at $60,000
		`59 sats`,    // the median member's month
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
	if !strings.Contains(body, `<code id="relay">ws://`+host+`</code>`) || !strings.Contains(body, `href="http://`+host+`/pay"`) {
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
	if regexp.MustCompile(`(?i)sponsor[^_]|vouch`).MatchString(plain) || !strings.Contains(plain, "lasts about 17 months") {
		t.Error("with no sponsor share the page still talks of sponsoring, or the top-up is not all balance")
	}
	if _, pay := get(t, srv.URL+"/pay"); strings.Contains(pay, "sponsor pool instead") {
		t.Error("with no sponsor share the pay page still splits the top-up")
	}
	if !strings.Contains(body, "up to 500 kB") || !strings.Contains(body, "up to 64 kB") {
		t.Error("limits under 1 MB are not shown in kB")
	}
	if resp, _ := get(t, srv.URL+"/nothing-here"); resp.StatusCode != 404 {
		t.Errorf("unknown path: %d", resp.StatusCode)
	}
}

func TestPagesWithoutBTCPrice(t *testing.T) {
	srv, l, _, s := newSite(t)
	l.BTCUSD = func() float64 { return 0 }
	s.BTCUSD = l.BTCUSD
	for _, p := range []string{"/", "/pay"} {
		resp, body := get(t, srv.URL+p)
		if resp.StatusCode != 200 || regexp.MustCompile(`\b0 sats`).MatchString(body) || !strings.Contains(body, "</html>") {
			t.Errorf("%s without a price: %d, or it shows zero prices", p, resp.StatusCode)
		}
	}
}

func TestPayPageIsCanonicalOnThePayHost(t *testing.T) {
	srv, _, _, s := newSite(t)
	s.PublicURL = "https://pay.example/"
	s.Site.RelayURL = "wss://relay.example"
	_, body := get(t, srv.URL+"/pay")
	for _, want := range []string{
		`<link rel="canonical" href="https://pay.example/pay">`,
		`<title>Top up your test balance`,
		`href="https://relay.example/"`,
		`id="payBtn"`, `id="key"`, `id="signin"`, `value="1000"`,
		`16.667 sats`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("pay page lacks %q", want)
		}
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
		`Last changed on ` + TermsDate,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("terms lack %q", want)
		}
	}
	if strings.Contains(body, "Contact") {
		t.Error("a contact section without a contact")
	}
	for _, p := range []string{"/", "/pay"} {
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
		!strings.Contains(sm, "<loc>https://relay.example/</loc>") || !strings.Contains(sm, "<loc>https://pay.example/pay</loc>") ||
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
