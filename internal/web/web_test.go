package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/notify"
	"github.com/Giszmo/payrelay/internal/pay"
	"github.com/Giszmo/payrelay/internal/trust"
)

func newServer(t *testing.T) (*httptest.Server, *billing.Ledger, *pay.Book) {
	srv, l, b, _ := newSite(t)
	return srv, l, b
}

func newSite(t *testing.T) (*httptest.Server, *billing.Ledger, *pay.Book, *Server) {
	dir := t.TempDir()
	l := billing.NewLedger(billing.DefaultPrices())
	f := &pay.Fake{}
	b := &pay.Book{Backend: f, Ledger: l, Path: filepath.Join(dir, "inv.json"), MinSats: 10, MaxSats: 1e6, Expiry: time.Hour}
	b.Load()
	n := &notify.Notifier{Path: filepath.Join(dir, "notify.json")}
	n.Load()
	s := &Server{Book: b, Ledger: l, Notifier: n, BTCUSD: func() float64 { return 60_000 }, Name: "test", Fake: f}
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, l, b, s
}

func signed(t *testing.T, sk nostr.SecretKey, method, u string, body []byte, edit func(*nostr.Event)) *http.Request {
	req, _ := http.NewRequest(method, u, bytes.NewReader(body))
	e := nostr.Event{Kind: 27235, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"u", u}, {"method", method}}}
	if len(body) > 0 {
		sum := sha256.Sum256(body)
		e.Tags = append(e.Tags, nostr.Tag{"payload", hex.EncodeToString(sum[:])})
	}
	if edit != nil {
		edit(&e)
	}
	e.Sign(sk)
	j, _ := json.Marshal(e)
	req.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString(j))
	return req
}

func do(t *testing.T, req *http.Request) (int, map[string]any) {
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

func TestPayFlowCreditsAndAccountShowsIt(t *testing.T) {
	srv, l, _ := newServer(t)
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)
	body, _ := json.Marshal(map[string]any{"pubkey": pk.Hex(), "sats": 2000})
	req, _ := http.NewRequest("POST", srv.URL+"/api/invoice", bytes.NewReader(body))
	code, inv := do(t, req)
	if code != 200 || inv["bolt11"] == "" {
		t.Fatalf("invoice: %d %v", code, inv)
	}
	hash := inv["hash"].(string)
	req, _ = http.NewRequest("GET", srv.URL+"/api/invoice/"+hash, nil)
	if _, st := do(t, req); st["paid"] != false {
		t.Fatalf("unpaid status %v", st)
	}
	req, _ = http.NewRequest("POST", srv.URL+"/api/fake/settle/"+hash, nil)
	do(t, req)
	time.Sleep(2100 * time.Millisecond) // past the per-hash lookup spacing
	req, _ = http.NewRequest("GET", srv.URL+"/api/invoice/"+hash, nil)
	if _, st := do(t, req); st["paid"] != true {
		t.Fatalf("paid status %v", st)
	}
	// 2,000 sats at $60,000 are $1.20, in nano-dollars: half of a payment
	// is the payer's balance, half its sponsor pool
	if a, _ := l.Account(pk); a.Balance != 600_000_000 || a.Pool != 600_000_000 {
		t.Fatalf("balance %d, pool %d", a.Balance, a.Pool)
	}
	code, acct := do(t, signed(t, sk, "GET", srv.URL+"/api/account", nil, nil))
	if code != 200 || acct["tier"] != "t1" {
		t.Fatalf("account: %d %v", code, acct)
	}
	// the account is in dollars, and nothing in it is in sats or depends on the BTC price
	if acct["balance_usd"] != 0.6 || acct["pool_usd"] != 0.6 || acct["spent_30d_usd"] != 0.0 || inv["usd"] != 1.2 {
		t.Fatalf("dollars: account %v, invoice %v", acct, inv["usd"])
	}
	for k := range acct {
		if strings.Contains(k, "sats") || strings.Contains(k, "btc") {
			t.Errorf("the account has a field %q", k)
		}
	}
	// each figure is its own: a correction comes off the balance alone and leaves the pool's
	l.Credit(pk, -300_000_000)
	_, acct = do(t, signed(t, sk, "GET", srv.URL+"/api/account", nil, func(e *nostr.Event) { e.Tags = append(e.Tags, nostr.Tag{"nonce", "2"}) }))
	if acct["balance_usd"] != 0.3 || acct["pool_usd"] != 0.6 {
		t.Fatalf("after a credit: balance %v, pool %v", acct["balance_usd"], acct["pool_usd"])
	}
	resp, _ := http.Get(srv.URL + inv["qr"].(string))
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("qr: %v", resp.Status)
	}
	// the payment hash alone, which every node on the payment's route sees,
	// does not fetch the invoice and the name in its text
	for _, u := range []string{"/api/invoice/" + hash + "/qr.png", "/api/invoice/" + hash + "/qr.png?k=" + strings.Repeat("0", 32)} {
		if resp, _ := http.Get(srv.URL + u); resp.StatusCode != 404 {
			t.Fatalf("%s: %v", u, resp.Status)
		}
	}
}

// The member page asks for an invoice in dollars: it asks for the sats that
// pay for them now, rounded up to a whole one, and credits the dollars,
// within the limits said in dollars. An amount in sats still works, and is
// credited as what it is worth now. Without a BTC price there is no invoice.
func TestInvoiceForADollarAmount(t *testing.T) {
	srv, l, b, s := newSite(t)
	key := nostr.GetPublicKey(nostr.Generate())
	pk := key.Hex()
	ask := func(amount string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", srv.URL+"/api/invoice", strings.NewReader(`{"pubkey":"`+pk+`",`+amount+`}`))
		return do(t, req)
	}
	// $1 at $60,000 is 1,666.67 sats: the invoice is for 1,667, and for a dollar
	code, m := ask(`"usd":1`)
	if code != 200 || m["sats"] != 1667.0 || m["usd"] != 1.0 || m["nusd"] != 1e9 || m["bolt11"] == nil {
		t.Fatalf("$1: %d %v", code, m)
	}
	// paid after the BTC price fell by half, it still credits the dollar
	s.BTCUSD = func() float64 { return 30_000 }
	s.Fake.Settle(m["hash"].(string))
	if paid, err := b.Settle(t.Context(), m["hash"].(string)); !paid || err != nil {
		t.Fatalf("settle: %v %v", paid, err)
	}
	if a, _ := l.Account(key); a.Balance+a.PoolLeft(time.Now()) != billing.PerUSD {
		t.Fatalf("a dollar paid: balance %d, pool %d", a.Balance, a.Pool)
	}
	s.BTCUSD = func() float64 { return 60_000 }
	// the limits are 10 and 1,000,000 sats: 1 cent and $600 in whole cents
	if code, m := ask(`"usd":0.01`); code != 200 || m["sats"] != 17.0 || m["usd"] != 0.01 {
		t.Errorf("the smallest: %d %v", code, m)
	}
	if code, m := ask(`"usd":600`); code != 200 || m["sats"] != 1e6 || m["usd"] != 600.0 {
		t.Errorf("the largest: %d %v", code, m)
	}
	for _, amount := range []string{`"usd":0.004`, `"usd":600.01`, `"usd":-1`, `"usd":1e300`, `"usd":0`} {
		if code, m := ask(amount); code != 400 || m["error"] != "a top-up is from $0.01 to $600.00" {
			t.Errorf("%s: %d %v", amount, code, m)
		}
	}
	if code, m := ask(`"sats":1000`); code != 200 || m["sats"] != 1000.0 || m["usd"] != 0.6 {
		t.Errorf("sats: %d %v", code, m)
	}
	// sats win when both are named: an invoice is made for sats
	if code, m := ask(`"sats":1000,"usd":5`); code != 200 || m["sats"] != 1000.0 || m["usd"] != 0.6 {
		t.Errorf("both: %d %v", code, m)
	}
	// a page made a moment ago, at a slightly other BTC price, named 6 cents as the smallest: 99.98 sats are 100
	b.MinSats = 100
	s.BTCUSD = func() float64 { return 60_010 }
	if code, m := ask(`"usd":0.06`); code != 200 || m["sats"] != 100.0 || m["usd"] != 0.06 {
		t.Errorf("the smallest of a moment ago: %d %v", code, m)
	}
	// no largest top-up
	b.MaxSats = 0
	if code, m := ask(`"usd":50000`); code != 200 || m["sats"] != 83319447.0 || m["usd"] != 50000.0 {
		t.Errorf("without a largest: %d %v", code, m)
	}
	if code, m := ask(`"usd":0.01`); code != 400 || m["error"] != "a top-up is from $0.07" {
		t.Errorf("too little without a largest: %d %v", code, m)
	}
	// an invoice asks for sats and credits dollars: without a BTC price there is none, however it is asked for
	s.BTCUSD = func() float64 { return 0 }
	for _, amount := range []string{`"usd":1`, `"sats":1000`} {
		if code, m := ask(amount); code != http.StatusServiceUnavailable || !strings.Contains(m["error"].(string), "does not know the Bitcoin price") {
			t.Errorf("%s without a BTC price: %d %v", amount, code, m)
		}
	}
}

func TestNIP98Rejections(t *testing.T) {
	srv, _, _ := newServer(t)
	sk := nostr.Generate()
	u := srv.URL + "/api/account"
	for name, edit := range map[string]func(*nostr.Event){
		"old":          func(e *nostr.Event) { e.CreatedAt -= 160 },
		"from later":   func(e *nostr.Event) { e.CreatedAt += 70 },
		"wrong kind":   func(e *nostr.Event) { e.Kind = 1 },
		"wrong path":   func(e *nostr.Event) { e.Tags[0][1] = srv.URL + "/api/notify" },
		"wrong method": func(e *nostr.Event) { e.Tags[1][1] = "PUT" },
	} {
		if code, _ := do(t, signed(t, sk, "GET", u, nil, edit)); code != 401 {
			t.Errorf("%s: %d", name, code)
		}
	}
	// signed two minutes ago: a remote signer's owner took that long to approve
	if code, _ := do(t, signed(t, sk, "GET", u, nil, func(e *nostr.Event) { e.CreatedAt -= 120 })); code == 401 {
		t.Errorf("signed two minutes ago: %d", code)
	}
	req, _ := http.NewRequest("GET", u, nil)
	if code, _ := do(t, req); code != 401 {
		t.Errorf("no header: %d", code)
	}
	// a body that does not match the signed payload hash
	body := []byte(`{"method":"nip17"}`)
	req = signed(t, sk, "PUT", srv.URL+"/api/notify", body, nil)
	req.Body = nopCloser{bytes.NewReader([]byte(`{"method":"nip04"}`))}
	req.ContentLength = 18
	if code, _ := do(t, req); code != 401 {
		t.Errorf("swapped body: %d", code)
	}
}

type nopCloser struct{ *bytes.Reader }

func (nopCloser) Close() error { return nil }

func TestNotifyPrefs(t *testing.T) {
	srv, _, _ := newServer(t)
	sk := nostr.Generate()
	body := []byte(`{"method":"nip17"}`)
	if code, m := do(t, signed(t, sk, "PUT", srv.URL+"/api/notify", body, nil)); code != 200 {
		t.Fatalf("set: %d %v", code, m)
	}
	_, acct := do(t, signed(t, sk, "GET", srv.URL+"/api/account", nil, nil))
	if acct["notify"].(map[string]any)["method"] != "nip17" {
		t.Fatalf("pref not kept: %v", acct)
	}
	// email is refused when the relay has no mail server, and bad methods always
	for _, b := range []string{`{"method":"email","email":"a@b.example"}`, `{"method":"sms"}`} {
		if code, _ := do(t, signed(t, sk, "PUT", srv.URL+"/api/notify", []byte(b), nil)); code != 400 {
			t.Errorf("%s: %d", b, code)
		}
	}
}

func TestClosedSignupsAre409(t *testing.T) {
	srv, _, b := newServer(t)
	b.Closed = func(time.Time) (bool, time.Time) { return true, time.Now().Add(time.Hour) }
	body, _ := json.Marshal(map[string]any{"pubkey": nostr.GetPublicKey(nostr.Generate()).Hex(), "sats": 1000})
	req, _ := http.NewRequest("POST", srv.URL+"/api/invoice", bytes.NewReader(body))
	if code, m := do(t, req); code != 409 {
		t.Fatalf("closed: %d %v", code, m)
	}
}

func TestPricesSheet(t *testing.T) {
	srv, _, _ := newServer(t)
	req, _ := http.NewRequest("GET", srv.URL+"/api/prices", nil)
	_, p := do(t, req)
	ex := p["examples"].([]any)
	if len(ex) != 3 || ex[1].(map[string]any)["month_usd"].(float64) <= 0 || p["sats_per_mb_month"] != nil {
		t.Fatalf("prices: %v", p)
	}
}

func TestNIP98ReplayAndHost(t *testing.T) {
	srv, _, _ := newServer(t)
	sk := nostr.Generate()
	req := signed(t, sk, "GET", srv.URL+"/api/account", nil, nil)
	again := req.Clone(req.Context())
	if code, _ := do(t, req); code != 200 {
		t.Fatalf("first use: %d", code)
	}
	if code, _ := do(t, again); code != 401 {
		t.Fatalf("replayed token: %d", code)
	}
	// with a public URL set, a token naming another host is refused
	req = signed(t, sk, "GET", srv.URL+"/api/account", nil, nil)
	pk, _, err := nip98(req, nil, "https://relay.example")
	if err == nil {
		t.Fatalf("token for %s accepted as relay.example's (%v)", srv.URL, pk)
	}
	// the member page is served on the pay host and on the relay's own: a token
	// for either is this service's, one for a third host is not
	for host, want := range map[string]bool{"pay.example": true, "relay.example": true, "RELAY.example": true, "other.example": false, "pay.example.other.example": false} {
		req = signed(t, sk, "GET", "https://"+host+"/api/account", nil, nil)
		if _, _, err := nip98(req, nil, "https://pay.example/", "wss://relay.example"); (err == nil) != want {
			t.Errorf("token for %s: %v, want accepted=%v", host, err, want)
		}
	}
	// no public URL: any host, as before
	if _, _, err := nip98(signed(t, sk, "GET", "https://other.example/api/account", nil, nil), nil, "", "wss://relay.example"); err != nil {
		t.Errorf("without a public URL: %v", err)
	}
	// and through the server: signed for the relay's host, asked at the pay host
	srv2, _, _, s2 := newSite(t)
	s2.PublicURL, s2.Site.RelayURL = "https://pay.example", "wss://relay.example"
	for host, want := range map[string]int{"relay.example": 200, "pay.example": 200, "other.example": 401} {
		req = signed(t, sk, "GET", "https://"+host+"/api/account", nil, nil)
		u, _ := url.Parse(srv2.URL + "/api/account")
		req.URL, req.Host = u, ""
		if code, body := do(t, req); code != want {
			t.Errorf("account asked with a token for %s: %d %s, want %d", host, code, body, want)
		}
	}
}

// The QR code was drawn one pixel per module in the corner of a mostly
// white image, too small to scan.
func TestQRFillsItsImage(t *testing.T) {
	srv, _, b := newServer(t)
	inv, err := b.Invoice(t.Context(), nostr.Generate().Public(), 1000, 600_000_000)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(srv.URL + "/api/invoice/" + inv.Hash + "/qr.png?k=" + qrKey(inv.Bolt11))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	img, err := png.Decode(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	maxX, w := 0, img.Bounds().Dx()
	for y := 0; y < img.Bounds().Dy(); y++ {
		for x := maxX; x < w; x++ {
			if r, _, _, _ := img.At(x, y).RGBA(); r < 0x8000 {
				maxX = x
			}
		}
	}
	if maxX < w*3/4 {
		t.Errorf("the code ends at x=%d of %d", maxX, w)
	}
}

// The member page tells a payer whom the sponsor pool is open to, once the
// trust job has read the payer's follow list after the payment.
func TestPaidInvoiceAndAccountSayWhomThePoolSponsors(t *testing.T) {
	srv, l, b, s := newSite(t)
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)
	var found trust.Pool
	var checked time.Time
	known := false
	var mu sync.Mutex
	set := func(p trust.Pool, at time.Time, ok bool) {
		mu.Lock()
		found, checked, known = p, at, ok
		mu.Unlock()
	}
	s.Pools = func(k nostr.PubKey) (trust.Pool, time.Time, bool) {
		mu.Lock()
		defer mu.Unlock()
		return found, checked, known && k == pk
	}
	status := func(hash string) map[string]any {
		req, _ := http.NewRequest("GET", srv.URL+"/api/invoice/"+hash, nil)
		_, st := do(t, req)
		return st
	}
	asked := 0
	account := func() map[string]any {
		asked++ // a signed request is taken once, so no two may be the same
		code, a := do(t, signed(t, sk, "GET", srv.URL+"/api/account", nil, func(e *nostr.Event) {
			e.Tags = append(e.Tags, nostr.Tag{"nonce", strconv.Itoa(asked)})
		}))
		if code != 200 {
			t.Fatalf("account: %d %v", code, a)
		}
		return a
	}
	if a := account(); a["pool"] != nil {
		t.Fatalf("a key without a pool is told about one: %v", a["pool"])
	}
	body, _ := json.Marshal(map[string]any{"pubkey": pk.Hex(), "sats": 2000})
	req, _ := http.NewRequest("POST", srv.URL+"/api/invoice", bytes.NewReader(body))
	_, inv := do(t, req)
	hash := inv["hash"].(string)
	if st := status(hash); st["paid"] != false || st["pool"] != nil {
		t.Fatalf("unpaid: %v", st)
	}
	// the job's last run was before the payment: it has not seen this payer
	set(trust.Pool{List: true, Sponsored: 9}, time.Now().Add(-time.Second), true)
	if !s.Fake.Settle(hash) {
		t.Fatal("settle")
	}
	if paid, err := b.Settle(t.Context(), hash); !paid || err != nil {
		t.Fatalf("settle: %v %v", paid, err)
	}
	if a, _ := l.Account(pk); a.Pool != 600_000_000 {
		t.Fatalf("pool %d", a.Pool)
	}
	want := func(got any, checked, list bool, sponsored, invalid float64) {
		t.Helper()
		p, _ := got.(map[string]any)
		if p == nil || p["checked"] != checked || p["list"] != list || p["sponsored"] != sponsored || p["invalid"] != invalid {
			t.Fatalf("pool %v, want checked=%v list=%v sponsored=%v invalid=%v", got, checked, list, sponsored, invalid)
		}
	}
	want(status(hash)["pool"], false, false, 0, 0)
	// the account asks what the job knows, whenever it learned it
	want(account()["pool"], true, true, 9, 0)
	// a run after the payment found three keys and two entries that are none
	set(trust.Pool{List: true, Entries: 5, Invalid: 2, Sponsored: 3}, time.Now().Add(time.Second), true)
	want(status(hash)["pool"], true, true, 3, 2)
	want(account()["pool"], true, true, 3, 2)
	// how old the counts are goes with them
	set(trust.Pool{List: true, Entries: 5, Invalid: 2, Sponsored: 3}, time.Now().Add(-5*time.Minute), true)
	if ago := account()["pool"].(map[string]any)["checked_ago_s"].(float64); ago < 299 || ago > 302 {
		t.Fatalf("checked %v s ago, want 300", ago)
	}
	// or no list at all
	set(trust.Pool{}, time.Now().Add(time.Second), true)
	want(status(hash)["pool"], true, false, 0, 0)
	// a payer the job's report does not have yet
	set(trust.Pool{}, time.Now().Add(time.Second), false)
	want(status(hash)["pool"], false, false, 0, 0)
	want(account()["pool"], false, false, 0, 0)
	// without sponsoring, or without the job's report, nothing is said
	l.Share = 0
	if st := status(hash); st["paid"] != true || st["pool"] != nil {
		t.Fatalf("no sponsor share: %v", st)
	}
	l.Share = 0.5
	s.Pools = nil
	if st, a := status(hash), account(); st["pool"] != nil || a["pool"] != nil {
		t.Fatalf("no report: %v %v", st["pool"], a["pool"])
	}
}

// A member lists kinds anyone may read at its cost and a daily budget, and
// sees what was used of it.
func TestPublicReadsSetting(t *testing.T) {
	_, l, _, s := newSite(t)
	pub := &gate.Public{Cfg: gate.DefaultPublicConfig(), Path: filepath.Join(t.TempDir(), "public.json")}
	if err := pub.Load(); err != nil {
		t.Fatal(err)
	}
	s.Public = pub
	s.Site.PublicReads, s.Site.PublicShare = true, pub.Cfg.IPShare
	mux := http.NewServeMux() // registered again, now with the setting's route
	s.Register(mux)
	srv2 := httptest.NewServer(mux)
	t.Cleanup(srv2.Close)
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)
	n := 0
	put := func(body string) (int, map[string]any) {
		n++
		return do(t, signed(t, sk, "PUT", srv2.URL+"/api/public-reads", []byte(body), func(e *nostr.Event) {
			e.Tags = append(e.Tags, nostr.Tag{"nonce", strconv.Itoa(n)})
		}))
	}
	// no balance, nothing to pay readers with
	if code, m := put(`{"kinds":[1],"day_usd":0.05}`); code != http.StatusPaymentRequired {
		t.Fatalf("without a balance: %d %v", code, m)
	}
	l.Credit(pk, billing.PerUSD)
	code, m := put(`{"kinds":[30023,1,1],"day_usd":0.05}`)
	if code != 200 || m["day_usd"] != 0.05 || len(m["kinds"].([]any)) != 2 || m["used_today_usd"] != 0.0 || m["address_share"] != 0.05 || m["max_day_usd"] != 50.0 {
		t.Fatalf("set: %d %v", code, m)
	}
	for k := range m {
		if strings.Contains(k, "sats") || strings.Contains(k, "btc") {
			t.Errorf("the setting has a field %q", k)
		}
	}
	if f := pub.Get(pk); f.Budget != 50_000_000 || len(f.Kinds) != 2 {
		t.Fatalf("stored: %+v", f)
	}
	for body, want := range map[string]string{
		`{"kinds":[1059],"day_usd":0.05}`:    "gift wraps (kind 1059) are only served to their recipient",
		`{"kinds":[70000],"day_usd":0.05}`:   "kinds are numbers from 0 to 65535",
		`{"kinds":[-1],"day_usd":0.05}`:      "kinds are numbers from 0 to 65535",
		`{"kinds":[1],"day_usd":0.00009}`:    "the daily budget is at least 0.01 cents",
		`{"kinds":[1],"day_usd":50.01}`:      "the daily budget is from $0.00 to $50.00",
		`{"kinds":[1],"day_usd":1e300}`:      "the daily budget is from $0.00 to $50.00",
		`{"kinds":[1],"day_usd":-1}`:         "the daily budget is from $0.00 to $50.00",
		`{"kinds":[1],"day_usd":-0.0000001}`: "the daily budget is from $0.00 to $50.00",
		`kinds=1`:                            "expected {kinds, day_usd}",
	} {
		if code, m := put(body); code != 400 || m["error"] != want {
			t.Errorf("%s: %d %v", body, code, m)
		}
	}
	if f := pub.Get(pk); f.Budget != 50_000_000 {
		t.Fatalf("a refused setting changed the stored one: %+v", f)
	}
	// the smallest and the largest
	if code, m := put(`{"kinds":[1],"day_usd":0.0001}`); code != 200 || m["day_usd"] != 0.0001 {
		t.Fatalf("the smallest: %d %v", code, m)
	}
	if code, m := put(`{"kinds":[1],"day_usd":50}`); code != 200 || m["day_usd"] != 50.0 {
		t.Fatalf("the largest: %d %v", code, m)
	}
	if code, m := put(`{"kinds":[1],"day_usd":0.06}`); code != 200 || m["day_usd"] != 0.06 {
		t.Fatalf("six cents: %d %v", code, m)
	}
	// without a budget in the request it stays what it is: the page sends
	// none when its field was not touched
	if code, m := put(`{"kinds":[30023,1]}`); code != 200 || m["day_usd"] != 0.06 || len(m["kinds"].([]any)) != 2 {
		t.Fatalf("kinds alone: %d %v", code, m)
	}
	if f := pub.Get(pk); f.Budget != 60_000_000 {
		t.Fatalf("kinds alone changed the budget: %+v", f)
	}
	// a budget is dollars: the BTC price has no say in it
	s.BTCUSD = func() float64 { return 0 }
	if code, m := put(`{"kinds":[30023,1],"day_usd":0.05}`); code != 200 || m["day_usd"] != 0.05 {
		t.Fatalf("without a BTC price: %d %v", code, m)
	}
	s.BTCUSD = func() float64 { return 60_000 }
	n++
	_, acct := do(t, signed(t, sk, "GET", srv2.URL+"/api/account", nil, func(e *nostr.Event) {
		e.Tags = append(e.Tags, nostr.Tag{"nonce", strconv.Itoa(n)})
	}))
	if p, _ := acct["public_reads"].(map[string]any); p == nil || p["day_usd"] != 0.05 {
		t.Fatalf("account: %v", acct["public_reads"])
	}
	// somebody else's signature sets somebody else's
	if f := pub.Get(nostr.GetPublicKey(nostr.Generate())); f.Budget != 0 {
		t.Fatalf("a stranger has a setting: %+v", f)
	}
	// off again, which needs no balance: by no kinds, or by a budget of 0
	l.Credit(pk, -billing.PerUSD)
	if code, m := put(`{"kinds":[]}`); code != 200 || m["day_usd"] != 0.0 || len(m["kinds"].([]any)) != 0 {
		t.Fatalf("off: %d %v", code, m)
	}
	if code, m := put(`{"kinds":[1],"day_usd":0}`); code != 200 || m["day_usd"] != 0.0 || len(m["kinds"].([]any)) != 0 {
		t.Fatalf("off by a budget of 0: %d %v", code, m)
	}
	// the home page and the terms say so only where it is offered
	for _, path := range []string{"/", "/terms"} {
		resp, err := http.Get(srv2.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(b), "public read") && !strings.Contains(string(b), "turns on public reads") {
			t.Errorf("%s does not mention public reads", path)
		}
	}
	s.Site.PublicReads = false
	for _, path := range []string{"/", "/terms"} {
		resp, _ := http.Get(srv2.URL + path)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(b), "public read") {
			t.Errorf("%s mentions public reads where they are not offered", path)
		}
	}
}

// with a pool life the account says what of the pool ends and when, and the
// price sheet says how long a pool share lasts; without one neither is there
func TestAccountAndSheetShowPoolLife(t *testing.T) {
	srv, l, _ := newServer(t)
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)
	now := time.Now()
	l.Now = func() time.Time { return now }
	l.Credit(pk, 400_000_000) // 20 cents without end
	n := 0
	account := func() map[string]any { // each request signed anew: one event is taken once
		n++
		_, m := do(t, signed(t, sk, "GET", srv.URL+"/api/account", nil, func(e *nostr.Event) {
			e.Tags = append(e.Tags, nostr.Tag{"n", strconv.Itoa(n)})
		}))
		return m
	}
	getSheet := func() map[string]any {
		req, _ := http.NewRequest("GET", srv.URL+"/api/prices", nil)
		_, m := do(t, req)
		return m
	}
	if _, has := getSheet()["sponsor_pool_life_s"]; has {
		t.Fatal("the sheet names a pool life though there is none")
	}
	acct := account()
	if _, has := acct["pool_parts"]; has || acct["pool_usd"] != 0.2 {
		t.Fatalf("account without a pool life: %v", acct)
	}
	l.PoolLife = 30 * 24 * time.Hour
	l.Credit(pk, 1_000_000_000) // 50 cents for 30 days
	paid := now
	now = now.Add(24 * time.Hour)
	l.Credit(pk, 100_000_000) // 5 cents, a day later
	if got := getSheet()["sponsor_pool_life_s"]; got != 2592000.0 {
		t.Fatalf("sheet: sponsor_pool_life_s %v", got)
	}
	// the life is changed after the payments: the sheet says the new one,
	// and each part keeps the end it was paid with
	l.PoolLife = 7 * 24 * time.Hour
	if got := getSheet()["sponsor_pool_life_s"]; got != 604800.0 {
		t.Fatalf("sheet after the change: sponsor_pool_life_s %v", got)
	}
	acct = account()
	parts, _ := acct["pool_parts"].([]any)
	if acct["pool_usd"] != 0.75 || len(parts) != 2 {
		t.Fatalf("account: %v", acct)
	}
	first, second := parts[0].(map[string]any), parts[1].(map[string]any)
	if first["left_usd"] != 0.5 || first["in_usd"] != 0.5 || first["ends"] != float64(paid.Unix()+2592000) ||
		second["left_usd"] != 0.05 || second["ends"] != float64(paid.Unix()+86400+2592000) {
		t.Fatalf("parts: %v", parts)
	}
	if _, has := first["renews"]; has {
		t.Fatalf("a part paid to end says it starts over: %v", first)
	}
	if m := getSheet(); m["sponsor_pool_renews"] != nil || m["sponsor_even_split"] != nil {
		t.Fatalf("sheet: %v", m)
	}
	// the first part's life is over: the account counts it for nothing
	now = paid.Add(30 * 24 * time.Hour)
	acct = account()
	if parts, _ = acct["pool_parts"].([]any); acct["pool_usd"] != 0.25 || len(parts) != 1 {
		t.Fatalf("account after the first part's life: %v", acct)
	}
	// a part paid to start over says so, and so does the sheet
	l.PoolRenews, l.EvenSplit = true, true
	l.Credit(pk, 200_000_000)
	acct = account()
	parts, _ = acct["pool_parts"].([]any)
	if len(parts) < 2 {
		t.Fatalf("account: %v", acct)
	}
	renews := 0
	for _, p := range parts {
		if p.(map[string]any)["renews"] == true {
			renews++
			// the payment's 10 cents and the 20 from before pools had a life
			if p.(map[string]any)["in_usd"] != 0.3 || acct["pool_usd"] != 0.35 {
				t.Fatalf("the part that starts over: %v", p)
			}
		}
	}
	if m := getSheet(); renews != 1 || m["sponsor_pool_renews"] != true || m["sponsor_even_split"] != true {
		t.Fatalf("parts %v, sheet %v", parts, m)
	}
}

// A member names the keys its sponsor pool is open to, changes the list and
// drops it again; the account shows the list and what the job made of it.
func TestMemberNamesTheKeysItsPoolSponsors(t *testing.T) {
	srv, l, b, s := newSite(t)
	path := filepath.Join(t.TempDir(), "sponsored.json")
	own, err := trust.OpenOwn(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Own = own
	// routes are registered when the server is built: a second one with the list
	mux := http.NewServeMux()
	s.Register(mux)
	srv2 := httptest.NewServer(mux)
	t.Cleanup(srv2.Close)
	if code, _ := do(t, signed(t, nostr.Generate(), "PUT", srv.URL+"/api/sponsored", []byte(`{"keys":[]}`), nil)); code != 404 && code != 405 {
		t.Fatalf("a relay without the lists answers %d", code)
	}
	srv = srv2
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)
	a1, a2 := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	asked := 0
	call := func(sk nostr.SecretKey, method string, body string) (int, map[string]any) {
		t.Helper()
		asked++ // a signed request is taken once, so no two may be the same
		path := "/api/sponsored"
		if method == "GET" {
			path = "/api/account"
		}
		var b []byte
		if body != "" {
			b = []byte(body)
		}
		return do(t, signed(t, sk, method, srv.URL+path, b, func(e *nostr.Event) {
			e.Tags = append(e.Tags, nostr.Tag{"nonce", strconv.Itoa(asked)})
		}))
	}
	list := func(keys ...string) string {
		j, _ := json.Marshal(map[string]any{"keys": func() []map[string]string {
			out := []map[string]string{}
			for _, k := range keys {
				key, note, _ := strings.Cut(k, " ")
				out = append(out, map[string]string{"key": key, "note": note})
			}
			return out
		}()})
		return string(j)
	}
	// unsigned, and signed by a key that never paid
	n1, n2 := nip19.EncodeNpub(a1), nip19.EncodeNpub(a2)
	req, _ := http.NewRequest("PUT", srv.URL+"/api/sponsored", strings.NewReader(list(n1)))
	if code, _ := do(t, req); code != 401 {
		t.Fatalf("unsigned: %d", code)
	}
	if code, e := call(sk, "PUT", list(n1)); code != 402 || !strings.Contains(e["error"].(string), "top up first") {
		t.Fatalf("without a pool: %d %v", code, e)
	}
	_, a := call(sk, "GET", "")
	if sp := a["sponsored"].(map[string]any); sp["own"] != false || sp["allowed"] != false || len(sp["keys"].([]any)) != 0 || sp["max"] != float64(trust.MaxOwn) {
		t.Fatalf("the account of a key that never paid: %v", sp)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("a key that never paid stored something")
	}
	l.Credit(pk, 1_000_000_000)
	// an npub with a note, and one as a nostr: link
	code, got := call(sk, "PUT", list(n1+" Alice of the garden", "nostr:"+n2))
	if code != 200 || got["own"] != true || got["allowed"] != true {
		t.Fatalf("save: %d %v", code, got)
	}
	keys := got["keys"].([]any)
	if len(keys) != 2 || keys[0].(map[string]any)["npub"] != nip19.EncodeNpub(a1) || keys[0].(map[string]any)["note"] != "Alice of the garden" || keys[1].(map[string]any)["npub"] != nip19.EncodeNpub(a2) {
		t.Fatalf("saved keys: %v", keys)
	}
	if job, err := trust.LoadOwn(path); err != nil || len(job[pk]) != 2 || job[pk][0] != a1 || job[pk][1] != a2 {
		t.Fatalf("the job reads %v %v", job, err)
	}
	_, a = call(sk, "GET", "")
	if sp := a["sponsored"].(map[string]any); sp["own"] != true || len(sp["keys"].([]any)) != 2 {
		t.Fatalf("the account after the save: %v", sp)
	}
	// what is no list is refused and changes nothing; a secret key is not echoed
	nsec := nip19.EncodeNsec(nostr.Generate())
	// a hex key that is a point on the curve, as half of all secret keys are
	for body, says := range map[string]string{
		list(n1, nsec):                           "entry 2 holds a secret key",
		list("nostr:" + nsec):                    "entry 1 holds a secret key",
		list(n1 + " mine is " + nsec):            "entry 1 holds a secret key",
		list(n1, "npub1qqqq"):                    "entry 2 is not an npub",
		list(n1, a2.Hex()):                       "entry 2 is not an npub",
		list(nip19.EncodeNpub(pk)):               "entry 1 is your own key",
		list(n1 + " " + strings.Repeat("x", 61)): "longer than 60 characters",
		`{"keys": "all"}`:                        "expected {keys",
		`{}`:                                     "expected {keys",
		`{"keys":[` + strings.Repeat(`{"key":"`+strings.Repeat("a", 600)+`"},`, 500) + `{}]}`: "500 keys at most",
	} {
		code, e := call(sk, "PUT", body)
		msg, _ := e["error"].(string)
		if code != 400 || !strings.Contains(msg, says) || strings.Contains(msg, nsec) || strings.Contains(msg, "nsec1") {
			t.Errorf("%.60s: %d %q, want %q", body, code, msg, says)
		}
	}
	if job, _ := trust.LoadOwn(path); len(job[pk]) != 2 {
		t.Fatalf("a refused list changed the saved one: %v", job[pk])
	}
	// a disk that fails is the relay's fault, said as that, and nothing changed
	good := own.Path
	own.Path = filepath.Join(t.TempDir(), "no-such-dir", "sponsored.json")
	if code, e := call(sk, "PUT", list(n1)); code != 500 || !strings.Contains(e["error"].(string), "could not be saved; nothing changed") || strings.Contains(e["error"].(string), "no-such-dir") {
		t.Fatalf("a failed save: %d %v", code, e)
	}
	if code, e := call(sk, "DELETE", ""); code != 500 {
		t.Fatalf("a failed drop: %d %v", code, e)
	}
	own.Path = good
	if got, _ := own.Get(pk); len(got.Keys) != 2 {
		t.Fatalf("a failed save changed the list held: %v", got)
	}
	// another member's request changes nothing of this one's
	other := nostr.Generate()
	l.Credit(nostr.GetPublicKey(other), 1_000_000_000)
	if code, _ := call(other, "DELETE", ""); code != 200 {
		t.Fatalf("drop without a list: %d", code)
	}
	if job, _ := trust.LoadOwn(path); len(job[pk]) != 2 || len(job) != 1 {
		t.Fatalf("another member's drop: %v", job)
	}

	// what the account says of the pool: the job's word counts once it read this list
	var found trust.Pool
	var checked time.Time
	s.Pools = func(k nostr.PubKey) (trust.Pool, time.Time, bool) { return found, checked, k == pk }
	pool := func() map[string]any {
		t.Helper()
		_, a := call(sk, "GET", "")
		p, _ := a["pool"].(map[string]any)
		if p == nil {
			t.Fatalf("no pool in %v", a)
		}
		return p
	}
	saved, _ := own.Get(pk)
	// the run before the list was made saw the follow list
	found, checked = trust.Pool{List: true, Sponsored: 40}, time.Unix(saved.At-60, 0)
	if p := pool(); p["checked"] != false || p["own"] != true || p["sponsored"] != float64(0) {
		t.Fatalf("before the job read the list: %v", p)
	}
	// a run that began in the second the list was saved may have missed it
	found, checked = trust.Pool{Own: true, Entries: 2, Sponsored: 2}, time.Unix(saved.At, 0)
	if p := pool(); p["checked"] != false || p["own"] != true {
		t.Fatalf("a run in the second of the save: %v", p)
	}
	found, checked = trust.Pool{Own: true, Entries: 2, Sponsored: 2}, time.Unix(saved.At+1, 0)
	if p := pool(); p["checked"] != true || p["own"] != true || p["sponsored"] != float64(2) || p["entries"] != float64(2) || p["list"] != false {
		t.Fatalf("after the job read the list: %v", p)
	}
	// anyone can pay the member's invoice and ask for its state: that answer
	// says nothing of a pool with a list of its own
	body, _ := json.Marshal(map[string]any{"pubkey": pk.Hex(), "sats": 2000})
	req, _ = http.NewRequest("POST", srv.URL+"/api/invoice", bytes.NewReader(body))
	_, inv := do(t, req)
	hash := inv["hash"].(string)
	if !s.Fake.Settle(hash) {
		t.Fatal("settle")
	}
	if paid, err := b.Settle(t.Context(), hash); !paid || err != nil {
		t.Fatalf("settle: %v %v", paid, err)
	}
	status := func() map[string]any {
		req, _ := http.NewRequest("GET", srv.URL+"/api/invoice/"+hash, nil)
		_, st := do(t, req)
		return st
	}
	checked = time.Now().Add(time.Hour) // the job ran after the payment
	if st := status(); st["paid"] != true || st["pool"] != nil {
		t.Fatalf("the invoice answer tells of the list: %v", st)
	}
	// an empty list is a list: it sponsors nobody
	if code, got := call(sk, "PUT", list()); code != 200 || got["own"] != true || len(got["keys"].([]any)) != 0 {
		t.Fatalf("the empty list: %d %v", code, got)
	}
	if job, _ := trust.LoadOwn(path); job[pk] == nil || len(job[pk]) != 0 {
		t.Fatalf("the job reads the empty list as %v", job[pk])
	}
	// dropped: the follow list counts again, and the job's word from before the drop does not
	if code, got := call(sk, "DELETE", ""); code != 200 || got["own"] != false {
		t.Fatalf("drop: %d %v", code, got)
	}
	if job, _ := trust.LoadOwn(path); len(job) != 0 {
		t.Fatalf("after the drop the job reads %v", job)
	}
	found, checked = trust.Pool{Own: true, Entries: 2, Sponsored: 2}, time.Now().Add(time.Hour)
	if p := pool(); p["checked"] != false || p["own"] != false {
		t.Fatalf("after the drop, before the job ran: %v", p)
	}
	found = trust.Pool{List: true, Sponsored: 40}
	if p := pool(); p["checked"] != true || p["own"] != false || p["sponsored"] != float64(40) {
		t.Fatalf("after the drop and a run: %v", p)
	}
	// and without a list the invoice answer says what it always said
	if p, _ := status()["pool"].(map[string]any); p == nil || p["checked"] != true || p["sponsored"] != float64(40) {
		t.Fatalf("the invoice answer without a list: %v", status())
	}
	// without sponsoring there is no pool to direct
	l.Share = 0
	if _, a := call(sk, "GET", ""); a["sponsored"] != nil {
		t.Fatalf("no sponsor share: %v", a["sponsored"])
	}
}

// A member choosing whom its pool sponsors is offered the keys it follows, as
// the trust job has them: only the member is told, and only one with a pool.
func TestMemberIsToldWhomItFollows(t *testing.T) {
	_, l, _, s := newSite(t)
	dir := t.TempDir()
	own, err := trust.OpenOwn(filepath.Join(dir, "sponsored.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.Own = own
	lists := filepath.Join(dir, "follow-lists.json")
	s.Follows = (&trust.ListsFile{Path: lists}).Get
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	sk, other := nostr.Generate(), nostr.Generate()
	pk := nostr.GetPublicKey(sk)
	a1, a2 := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	asked := 0
	get := func(sk nostr.SecretKey) (int, map[string]any) {
		t.Helper()
		asked++
		return do(t, signed(t, sk, "GET", srv.URL+"/api/sponsored/follows", nil, func(e *nostr.Event) {
			e.Tags = append(e.Tags, nostr.Tag{"nonce", strconv.Itoa(asked)})
		}))
	}
	req, _ := http.NewRequest("GET", srv.URL+"/api/sponsored/follows", nil)
	if code, _ := do(t, req); code != 401 {
		t.Fatalf("unsigned: %d", code)
	}
	if code, e := get(sk); code != 402 || !strings.Contains(e["error"].(string), "top up first") {
		t.Fatalf("without a pool: %d %v", code, e)
	}
	l.Credit(pk, 1_000_000_000)
	// the job has not read a follow list of this key yet
	if code, got := get(sk); code != 200 || got["known"] != false || len(got["follows"].([]any)) != 0 {
		t.Fatalf("before the job has a list: %d %v", code, got)
	}
	// it follows a1 twice, a2 and itself: each counts once, the key itself not
	k3 := nostr.Event{Kind: 3, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"p", a1.Hex()}, {"p", a2.Hex()}, {"p", a1.Hex()}, {"p", pk.Hex()}, {"p", "not a key"}}}
	if err := k3.Sign(sk); err != nil {
		t.Fatal(err)
	}
	theirs := nostr.Event{Kind: 3, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"p", pk.Hex()}}}
	if err := theirs.Sign(other); err != nil {
		t.Fatal(err)
	}
	if err := trust.SaveLists(lists, map[nostr.PubKey]nostr.Event{pk: k3, nostr.GetPublicKey(other): theirs}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // the file is looked at once a second
	code, got := get(sk)
	f, _ := got["follows"].([]any)
	if code != 200 || got["known"] != true || len(f) != 2 || f[0] != a1.Hex() || f[1] != a2.Hex() {
		t.Fatalf("with a list: %d %v", code, got)
	}
	// nobody is told whom somebody else follows: the answer is the signer's own
	l.Credit(nostr.GetPublicKey(other), 1_000_000_000)
	if _, got := get(other); len(got["follows"].([]any)) != 1 || got["follows"].([]any)[0] != pk.Hex() {
		t.Fatalf("another signer: %v", got)
	}
	// the account names each key on a list by npub and hex, which the page matches against the follows
	asked++
	if code, _ := do(t, signed(t, sk, "PUT", srv.URL+"/api/sponsored", []byte(`{"keys":[{"key":"`+nip19.EncodeNpub(a2)+`","note":"Two"}]}`), func(e *nostr.Event) {
		e.Tags = append(e.Tags, nostr.Tag{"nonce", strconv.Itoa(asked)})
	})); code != 200 {
		t.Fatalf("save: %d", code)
	}
	asked++
	_, acct := do(t, signed(t, sk, "GET", srv.URL+"/api/account", nil, func(e *nostr.Event) {
		e.Tags = append(e.Tags, nostr.Tag{"nonce", strconv.Itoa(asked)})
	}))
	k := acct["sponsored"].(map[string]any)["keys"].([]any)[0].(map[string]any)
	if k["hex"] != a2.Hex() || k["npub"] != nip19.EncodeNpub(a2) || k["note"] != "Two" {
		t.Fatalf("the account names the key as %v", k)
	}
}
