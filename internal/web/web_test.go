package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/notify"
	"github.com/Giszmo/payrelay/internal/pay"
)

func newServer(t *testing.T) (*httptest.Server, *billing.Ledger, *pay.Book) {
	srv, l, b, _ := newSite(t)
	return srv, l, b
}

func newSite(t *testing.T) (*httptest.Server, *billing.Ledger, *pay.Book, *Server) {
	dir := t.TempDir()
	l := billing.NewLedger(billing.DefaultPrices())
	l.BTCUSD = func() float64 { return 60_000 }
	f := &pay.Fake{}
	b := &pay.Book{Backend: f, Ledger: l, Path: filepath.Join(dir, "inv.json"), MinSats: 10, MaxSats: 1e6, Expiry: time.Hour}
	b.Load()
	n := &notify.Notifier{Path: filepath.Join(dir, "notify.json")}
	n.Load()
	s := &Server{Book: b, Ledger: l, Notifier: n, BTCUSD: l.BTCUSD, Name: "test", Default: 1000, Fake: f}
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
	// half of a payment is the payer's balance, half its sponsor pool
	if a, _ := l.Account(pk); a.Balance != 1_000_000 || a.Pool != 1_000_000 {
		t.Fatalf("balance %d, pool %d", a.Balance, a.Pool)
	}
	code, acct := do(t, signed(t, sk, "GET", srv.URL+"/api/account", nil, nil))
	if code != 200 || acct["balance_sats"] != 1000.0 || acct["pool_sats"] != 1000.0 || acct["tier"] != "t1" {
		t.Fatalf("account: %d %v", code, acct)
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

func TestNIP98Rejections(t *testing.T) {
	srv, _, _ := newServer(t)
	sk := nostr.Generate()
	u := srv.URL + "/api/account"
	for name, edit := range map[string]func(*nostr.Event){
		"old":          func(e *nostr.Event) { e.CreatedAt -= 120 },
		"wrong kind":   func(e *nostr.Event) { e.Kind = 1 },
		"wrong path":   func(e *nostr.Event) { e.Tags[0][1] = srv.URL + "/api/notify" },
		"wrong method": func(e *nostr.Event) { e.Tags[1][1] = "PUT" },
	} {
		if code, _ := do(t, signed(t, sk, "GET", u, nil, edit)); code != 401 {
			t.Errorf("%s: %d", name, code)
		}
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
	if len(ex) != 3 || ex[1].(map[string]any)["month_sats"].(float64) <= 0 {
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
}

// The QR code was drawn one pixel per module in the corner of a mostly
// white image, too small to scan.
func TestQRFillsItsImage(t *testing.T) {
	srv, _, b := newServer(t)
	inv, err := b.Invoice(t.Context(), nostr.Generate().Public(), 1000)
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
