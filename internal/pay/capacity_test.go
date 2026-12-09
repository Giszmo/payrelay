package pay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
)

// quoteAt is the peer's price list as phoenixd quotes it: 1% of the amount
// plus 1,000 sats, and a mining fee.
func quoteAt(mining int64) func(int64) (liquidityFee, error) {
	return func(amount int64) (liquidityFee, error) {
		return liquidityFee{Mining: mining, Service: amount/100 + 1000}, nil
	}
}

func TestDecide(t *testing.T) {
	var l Liquidity // phoenixd's defaults: 2m, fee credit up to 50k, mining fee up to 20k
	open := node{Online: 1, Inbound: 300_000}
	for _, c := range []struct {
		name   string
		sats   int64
		n      node
		mining int64
		refuse string // "" : receivable
	}{
		{"fits the channel", 300_000, open, 411, ""},
		{"fits the channel whatever the fees", 1000, open, 90_000, ""},
		{"no channel: kept as fee credit", 1000, node{FeeCredit: 8420}, 411, ""},
		{"no channel: opens one", 20_000, node{FeeCredit: 8420}, 411, ""},
		{"no channel, largest top-up: opens one", 1_000_000, node{}, 411, ""},
		{"channel full: buys more", 400_000, open, 411, ""},
		{"channel full, small rest: fee credit", 300_500, open, 411, ""},
		{"channel offline", 1000, node{Away: 1}, 411, "none of its 1 channels is online"},
		{"one channel offline, one online", 1000, node{Away: 1, Online: 1, Inbound: 5000}, 411, ""},
		{"first channel being opened", 1000, node{Opening: 1}, 411, "being opened"},
		{"mining fee over the cap, payment pays the fee", 60_000, node{}, 20_001, "--max-mining-fee"},
		{"mining fee over the cap, but it fits the fee credit", 30_000, node{FeeCredit: 10_000}, 20_001, ""},
		{"mining fee at the cap", 60_000, node{}, 20_000, ""},
		{"fee credit full and the fee out of reach", 100, node{FeeCredit: 50_000}, 19_999, "--max-fee-credit"},
		{"fee credit full, payment covers the fee", 10_000, node{FeeCredit: 50_000}, 411, ""},
	} {
		err := l.decide(c.sats, c.n, quoteAt(c.mining))
		switch {
		case c.refuse == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.refuse != "" && err == nil:
			t.Errorf("%s: not refused", c.name)
		case c.refuse != "" && !strings.Contains(err.Error(), c.refuse):
			t.Errorf("%s: refused with %q, want %q in it", c.name, err, c.refuse)
		}
	}
	// no price for the amount: phoenixd has no funding rate for it
	err := l.decide(1000, node{}, func(int64) (liquidityFee, error) { return liquidityFee{}, errors.New("no available funding rates") })
	if err == nil || !strings.Contains(err.Error(), "no quote") {
		t.Errorf("without a quote: %v", err)
	}
	// fee credit off: a payment must cover the fee with phoenixd's margin on
	// the mining part, 8 times at a low feerate: 21,230 + 8 x 500 sats here
	noCredit := Liquidity{MaxFeeCredit: -1}
	if err := noCredit.decide(25_000, node{}, quoteAt(500)); err == nil || !strings.Contains(err.Error(), "too small") {
		t.Errorf("fee credit off, payment below the fee with its margin: %v", err)
	}
	if err := noCredit.decide(25_300, node{}, quoteAt(500)); err != nil {
		t.Errorf("fee credit off, payment covers the fee with its margin: %v", err)
	}
	// automatic liquidity off: only what the channels hold
	off := Liquidity{Auto: -1}
	if err := off.decide(300_000, open, quoteAt(411)); err != nil {
		t.Errorf("auto off, fits: %v", err)
	}
	if err := off.decide(300_001, open, quoteAt(411)); err == nil {
		t.Errorf("auto off, does not fit: not refused")
	}
}

// phoenix answers like phoenixd 0.9.3 does.
type phoenix struct {
	channels  string // the JSON array
	feeCredit int64
	mining    int64
	down      bool
	asked     []string
}

func (p *phoenix) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.asked = append(p.asked, r.URL.Path)
	if _, pw, _ := r.BasicAuth(); pw != "secret" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if p.down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	switch r.URL.Path {
	case "/getinfo":
		fmt.Fprintf(w, `{"nodeId":"03","channels":%s,"chain":"mainnet","blockHeight":978334,"version":"0.9.3-66420de"}`, p.channels)
	case "/getbalance":
		fmt.Fprintf(w, `{"balanceSat":0,"feeCreditSat":%d,"swapIn":{}}`, p.feeCredit)
	case "/estimateliquidityfees":
		var amount int64
		fmt.Sscan(r.URL.Query().Get("amountSat"), &amount)
		json.NewEncoder(w).Encode(map[string]int64{"miningFeeSat": p.mining, "serviceFeeSat": amount/100 + 1000})
	default:
		http.NotFound(w, r)
	}
}

func TestPhoenixdReceivable(t *testing.T) {
	ph := &phoenix{channels: `[]`, feeCredit: 8420, mining: 411}
	srv := httptest.NewServer(ph)
	defer srv.Close()
	p := &Phoenixd{URL: srv.URL, Password: "secret"}
	ctx := context.Background()

	// the node as it is before its first channel
	for _, sats := range []int64{100, 1000, 20_000, 1_000_000} {
		if err := p.Receivable(ctx, sats); err != nil {
			t.Errorf("%d sats without a channel: %v", sats, err)
		}
	}
	// a channel with room is not asked what more liquidity costs
	ph.channels = `[{"state":"Normal","channelId":"aa","balanceSat":7000,"inboundLiquiditySat":1990000,"capacitySat":2000000,"fundingTxId":"bb"}]`
	ph.asked = nil
	if err := p.Receivable(ctx, 1000); err != nil {
		t.Errorf("fits the channel: %v", err)
	}
	if strings.Contains(strings.Join(ph.asked, " "), "estimate") {
		t.Errorf("asked for a quote though the payment fits: %v", ph.asked)
	}
	// its peer is gone: phoenixd names the state "Offline(Normal)"
	ph.channels = `[{"state":"Offline(Normal)","channelId":"aa","balanceSat":7000,"inboundLiquiditySat":1990000}]`
	if err := p.Receivable(ctx, 1000); err == nil || !strings.Contains(err.Error(), "not connected to its peer") {
		t.Errorf("offline channel: %v", err)
	}
	// channels that are closing or gone stay listed until phoenixd restarts:
	// they are no reason to refuse, phoenixd opens a new one
	for _, state := range []string{"Closing", "Closed", "Aborted", "ShuttingDown"} {
		ph.channels = `[{"state":"` + state + `"}]`
		if err := p.Receivable(ctx, 1000); err != nil {
			t.Errorf("a %s channel: %v", state, err)
		}
	}
	// a channel on its way: phoenixd funds nothing until it is ready
	ph.channels = `[{"state":"WaitForFundingConfirmed"}]`
	if err := p.Receivable(ctx, 1000); err == nil || !strings.Contains(err.Error(), "being opened") {
		t.Errorf("an opening channel: %v", err)
	}
	// on-chain fees above what phoenixd pays: the refusal names the node's state
	ph.channels, ph.feeCredit, ph.mining = `[{"state":"Normal","inboundLiquiditySat":500}]`, 300, 25_000
	err := p.Receivable(ctx, 100_000)
	if err == nil || !strings.Contains(err.Error(), "25000 sats in mining fees") || !strings.Contains(err.Error(), "1 channels online, 0 waiting for the peer, 0 opening, 500 sats inbound, 300 sats fee credit") {
		t.Errorf("high fees: %v", err)
	}
	if err := p.Receivable(ctx, 400); err != nil {
		t.Errorf("high fees, but it fits the channel: %v", err)
	}
	ph.down = true
	if err := p.Receivable(ctx, 400); err == nil || !strings.Contains(err.Error(), "does not answer") {
		t.Errorf("node down: %v", err)
	}
}

func TestBookRefusesWithoutCapacity(t *testing.T) {
	b, f, _ := newBook(t)
	var told []string
	b.Full = func(sats int64, why string) { told = append(told, fmt.Sprintf("%d: %s", sats, why)) }
	pk := nostr.Generate().Public()
	ctx := context.Background()

	open, err := b.Invoice(ctx, pk, 1000, 1000*1000)
	if err != nil {
		t.Fatal(err)
	}
	f.Refuse("no inbound liquidity")
	if _, err := b.Invoice(ctx, pk, 2000, 2000*1000); !errors.Is(err, ErrCapacity) {
		t.Fatalf("a new invoice without capacity: %v", err)
	}
	// the invoice that is still open is not handed out again either
	if _, err := b.Invoice(ctx, pk, 1000, 1000*1000); !errors.Is(err, ErrCapacity) {
		t.Fatalf("the open invoice without capacity: %v", err)
	}
	if _, err := b.InviteInvoice(ctx, pk, 1000, 1000*1000); !errors.Is(err, ErrCapacity) {
		t.Fatalf("an invitation invoice without capacity: %v", err)
	}
	if len(told) != 3 || told[0] != "2000: no inbound liquidity" {
		t.Fatalf("Full heard %q", told)
	}
	// a request its caller gave up on is no news about the node
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := b.Invoice(gone, pk, 3000, 3000*1000); errors.Is(err, ErrCapacity) || err == nil || len(told) != 3 {
		t.Fatalf("a cancelled request: %v, Full heard %d", err, len(told))
	}
	// capacity back: the open invoice is handed out again
	f.Refuse("")
	again, err := b.Invoice(ctx, pk, 1000, 1000*1000)
	if err != nil || again.Hash != open.Hash {
		t.Fatalf("after capacity came back: %v, same invoice %v", err, again.Hash == open.Hash)
	}
	if len(told) != 3 {
		t.Fatalf("Full heard %q", told)
	}
}

// failing makes no invoices, like a node that is down or, with hang, one
// that does not answer in time.
type failing struct {
	Fake
	hang bool
}

func (f *failing) Create(ctx context.Context, _ int64, _, _ string, _ time.Duration) (Invoice, error) {
	if f.hang {
		<-ctx.Done()
		return Invoice{}, ctx.Err()
	}
	return Invoice{}, errors.New("connection refused")
}

func TestBookReportsNodeWithoutInvoice(t *testing.T) {
	b, _, _ := newBook(t)
	b.Backend = &failing{}
	var told []string
	b.Full = func(sats int64, why string) { told = append(told, why) }
	_, err := b.Invoice(context.Background(), nostr.Generate().Public(), 1000, 1000*1000)
	if !errors.Is(err, ErrCapacity) || len(told) != 1 || !strings.Contains(told[0], "connection refused") {
		t.Fatalf("err %v, Full heard %q", err, told)
	}
	// a node that takes longer than the request may is reported as well
	b.Backend = &failing{hang: true}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = b.Invoice(ctx, nostr.Generate().Public(), 1000, 1000*1000)
	if !errors.Is(err, ErrCapacity) || len(told) != 2 || !strings.Contains(told[1], "deadline exceeded") {
		t.Fatalf("a node that hangs: err %v, Full heard %q", err, told)
	}
}

// TestLivePhoenixd asks a running phoenixd what it can receive, to check
// the API fields against a real node. It runs only with PHOENIXD_URL and
// PHOENIXD_PASSWORD set (the limited-access password is enough), and
// creates nothing on the node.
func TestLivePhoenixd(t *testing.T) {
	u, pw := os.Getenv("PHOENIXD_URL"), os.Getenv("PHOENIXD_PASSWORD")
	if u == "" || pw == "" {
		t.Skip("PHOENIXD_URL and PHOENIXD_PASSWORD are not set")
	}
	p := &Phoenixd{URL: u, Password: pw}
	n, err := p.node(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("node: %s", n)
	for _, sats := range []int64{100, 1000, 20_000, 60_000, 1_000_000, 3_000_000} {
		t.Logf("%d sats: receivable error = %v", sats, p.Receivable(context.Background(), sats))
	}
}
