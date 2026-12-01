package pay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Phoenixd talks to ACINQ's phoenixd over its HTTP API. The limited-access
// password (http-password-limited-access in phoenix.conf) is enough: it
// allows invoices, lookups and the websocket, and no payments out.
type Phoenixd struct {
	URL      string // e.g. http://127.0.0.1:9740
	Password string
	Client   *http.Client
	// Liquidity is how this phoenixd buys inbound liquidity, for Receivable.
	Liquidity Liquidity
}

func (p *Phoenixd) client() *http.Client {
	if p.Client != nil {
		return p.Client
	}
	return &http.Client{Timeout: 20 * time.Second}
}

func (p *Phoenixd) do(req *http.Request, out any) error {
	req.SetBasicAuth("", p.Password)
	resp, err := p.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("phoenixd %s: %s: %s", req.URL.Path, resp.Status, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}

func (p *Phoenixd) Create(ctx context.Context, sats int64, description, externalID string, expiry time.Duration) (Invoice, error) {
	form := url.Values{
		"amountSat":     {strconv.FormatInt(sats, 10)},
		"description":   {truncate(description, 128)},
		"externalId":    {externalID},
		"expirySeconds": {strconv.Itoa(int(expiry.Seconds()))},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+"/createinvoice", strings.NewReader(form.Encode()))
	if err != nil {
		return Invoice{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var out struct {
		AmountSat   int64  `json:"amountSat"`
		PaymentHash string `json:"paymentHash"`
		Serialized  string `json:"serialized"`
	}
	if err := p.do(req, &out); err != nil {
		return Invoice{}, err
	}
	if out.PaymentHash == "" || out.Serialized == "" {
		return Invoice{}, fmt.Errorf("phoenixd createinvoice: empty answer")
	}
	return Invoice{Bolt11: out.Serialized, Hash: out.PaymentHash, Sats: sats, Expires: time.Now().Add(expiry)}, nil
}

func (p *Phoenixd) Lookup(ctx context.Context, hash string) (bool, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL+"/payments/incoming/"+url.PathEscape(hash), nil)
	if err != nil {
		return false, 0, err
	}
	var out struct {
		IsPaid      bool  `json:"isPaid"`
		ReceivedSat int64 `json:"receivedSat"`
	}
	if err := p.do(req, &out); err != nil {
		return false, 0, err
	}
	return out.IsPaid, out.ReceivedSat, nil
}

// Watch reads phoenixd's websocket, which sends
// {"type":"payment_received","paymentHash":...} for each payment.
func (p *Phoenixd) Watch(ctx context.Context, paid func(hash string)) error {
	u := "ws" + strings.TrimPrefix(p.URL, "http") + "/websocket"
	h := http.Header{}
	req, _ := http.NewRequest(http.MethodGet, p.URL, nil)
	req.SetBasicAuth("", p.Password)
	h.Set("Authorization", req.Header.Get("Authorization"))
	c, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		return err
	}
	defer c.CloseNow()
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return err
		}
		var m struct {
			Type        string `json:"type"`
			PaymentHash string `json:"paymentHash"`
		}
		if json.Unmarshal(data, &m) == nil && m.Type == "payment_received" && m.PaymentHash != "" {
			paid(m.PaymentHash)
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
