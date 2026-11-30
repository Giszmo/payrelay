package web

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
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
		LaneChars: 280, LaneMentions: 2, LaneDays: 7, NIPs: func() []int { return []int{1, 9, 42} }}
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
		`up to 32 MB`, `up to 512 kB`, `up to 280 characters`, `after 7 days`,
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

// Without -relay-url the address is the host the visitor used, and without
// a lane the page must not promise replies.
func TestHomePageDefaults(t *testing.T) {
	srv, _, _, s := newSite(t)
	s.Site = Site{T1Bytes: 32_000_000, MaxBytes: 512_000}
	_, body := get(t, srv.URL+"/")
	host := strings.TrimPrefix(srv.URL, "http://")
	if !strings.Contains(body, `<code id="relay">ws://`+host+`</code>`) || !strings.Contains(body, `href="http://`+host+`/pay"`) {
		t.Error("address or pay link do not follow the request's host")
	}
	if strings.Contains(body, "reply to a member") {
		t.Error("promises the reply lane though it is off")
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
		!strings.Contains(sm, "<loc>https://relay.example/</loc>") || !strings.Contains(sm, "<loc>https://pay.example/pay</loc>") {
		t.Errorf("sitemap: %s", sm)
	}
	if resp, _ := get(t, srv.URL+"/assets/alfa-slab-one.woff2"); resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "font/woff2" {
		t.Errorf("font: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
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
