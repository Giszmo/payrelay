package pay

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Receiver is a backend that can tell beforehand whether a payment would
// arrive. The book asks before it issues an invoice, so nobody is handed
// one that would fail in their wallet.
type Receiver interface {
	// Receivable returns nil when a payment of sats would be received now,
	// and otherwise an error saying what stands in the way, worded for the
	// operator.
	Receivable(ctx context.Context, sats int64) error
}

// Liquidity is how phoenixd is set to buy inbound liquidity, which decides
// what it can receive beyond what its channels hold. The zero value is
// phoenixd's defaults.
type Liquidity struct {
	// Auto is --auto-liquidity in sats: what phoenixd buys from its peer
	// when a payment does not fit. 0: 2,000,000. Negative: off.
	Auto int64
	// MaxFeeCredit is --max-fee-credit in sats. 0: 2.5% of Auto.
	MaxFeeCredit int64
	// MaxMiningFee is --max-mining-fee in sats. 0: 1% of Auto.
	MaxMiningFee int64
}

func (l Liquidity) auto() int64 {
	switch {
	case l.Auto < 0:
		return 0
	case l.Auto == 0:
		return 2_000_000
	}
	return l.Auto
}

func (l Liquidity) maxFeeCredit() int64 {
	if l.MaxFeeCredit != 0 {
		return max(l.MaxFeeCredit, 0)
	}
	return l.auto() * 25 / 1000
}

func (l Liquidity) maxMiningFee() int64 {
	if l.MaxMiningFee != 0 {
		return max(l.MaxMiningFee, 0)
	}
	return l.auto() / 100
}

// maxRelativeFee is phoenixd's hidden --max-relative-fee-percent default.
const maxRelativeFee = 30

// node is what phoenixd reports about itself.
type node struct {
	Online    int   // channels that can take a payment now
	Away      int   // channels whose peer is not connected, or still syncing
	Opening   int   // channels being funded, not ready yet
	Inbound   int64 // sats the online channels can receive
	FeeCredit int64 // sats the peer holds toward the next liquidity fee
}

func (n node) String() string {
	return fmt.Sprintf("%d channels online, %d waiting for the peer, %d opening, %d sats inbound, %d sats fee credit", n.Online, n.Away, n.Opening, n.Inbound, n.FeeCredit)
}

// liquidityFee is what the peer charges for an amount of inbound liquidity.
type liquidityFee struct{ Mining, Service int64 }

// decide follows what phoenixd 0.9 (lightning-kmp 1.13,
// IncomingPaymentHandler) does with a payment of sats. What fits the
// channels arrives. For the rest phoenixd buys liquidity from its peer, paid
// from the payment and the fee credit; a payment too small for that is kept
// as fee credit until enough has come together. It is refused when the fee
// credit is full and it cannot pay the fee, or when the mining fee is above
// what phoenixd accepts.
//
// phoenixd judges by the fees for opening a channel at a raised feerate,
// which its API does not quote. The estimates here are the lowest those can
// be, so near a limit this may refuse a payment phoenixd would still have
// kept as fee credit. A funding operation already under way also makes
// phoenixd refuse, which nothing here can see.
func (l Liquidity) decide(sats int64, n node, quote func(amount int64) (liquidityFee, error)) error {
	// without a channel that is ready, phoenixd funds nothing while one is
	// on its way (Peer.selectChannelForSplicing: NotReady)
	if n.Online == 0 && n.Away > 0 {
		return fmt.Errorf("the node is not connected to its peer: none of its %d channels is online", n.Away)
	}
	if n.Online == 0 && n.Opening > 0 {
		return fmt.Errorf("the node's channel is being opened and takes payments once it is ready")
	}
	if sats <= n.Inbound {
		return nil
	}
	missing := sats - n.Inbound
	want := missing + l.auto()
	fee, err := quote(want)
	if err != nil {
		return fmt.Errorf("no quote for %d sats of inbound liquidity: %w", want, err)
	}
	total := fee.Mining + fee.Service
	next := missing + n.FeeCredit
	// the fee at the feerate phoenixd allows for, at least 2.2 times today's
	if next <= l.maxFeeCredit() && next <= fee.Service+fee.Mining*22/10 {
		return nil // kept as fee credit
	}
	if fee.Mining > l.maxMiningFee() {
		return fmt.Errorf("%d sats of inbound liquidity cost %d sats in mining fees, above the %d phoenixd accepts (--max-mining-fee)", want, fee.Mining, l.maxMiningFee())
	}
	if total*100 > want*maxRelativeFee {
		return fmt.Errorf("%d sats of inbound liquidity cost %d sats, above the %d%% of it phoenixd accepts", want, total, maxRelativeFee)
	}
	// phoenixd wants the payment and the credit to cover the fee with the
	// mining part raised for a feerate that climbs meanwhile
	if worst := fee.Service + fee.Mining*miningMargin(fee.Mining)/2; next > l.maxFeeCredit() && next < worst {
		return fmt.Errorf("the fee credit is full (--max-fee-credit %d sats) and the payment is too small to pay for %d sats of inbound liquidity (about %d sats)", l.maxFeeCredit(), want, worst)
	}
	return nil
}

// fundingVBytes is the size of the funding transaction the peer charges
// for, from ACINQ's funding rates in December 2026: the mining fee quoted
// at 1 sat/vB.
const fundingVBytes = 411

// miningMargin is twice the factor lightning-kmp raises the mining fee by
// (miningFeeFactor): 8 up to 5 sat/vB, 4 up to 10, 2 up to 20, 1.5 above.
// The feerate is told from the quoted fee, so the steps are approximate.
func miningMargin(mining int64) int64 {
	switch {
	case mining <= 5*fundingVBytes:
		return 16
	case mining <= 10*fundingVBytes:
		return 8
	case mining <= 20*fundingVBytes:
		return 4
	}
	return 3
}

// Receivable asks phoenixd for its channels, its fee credit and, when the
// payment does not fit the channels, the price of more liquidity.
func (p *Phoenixd) Receivable(ctx context.Context, sats int64) error {
	n, err := p.node(ctx)
	if err != nil {
		return fmt.Errorf("the lightning node does not answer: %w", err)
	}
	err = p.Liquidity.decide(sats, n, func(amount int64) (liquidityFee, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL+"/estimateliquidityfees?"+url.Values{"amountSat": {strconv.FormatInt(amount, 10)}}.Encode(), nil)
		if err != nil {
			return liquidityFee{}, err
		}
		var out struct {
			MiningFeeSat  int64 `json:"miningFeeSat"`
			ServiceFeeSat int64 `json:"serviceFeeSat"`
		}
		if err := p.do(req, &out); err != nil {
			return liquidityFee{}, err
		}
		return liquidityFee{Mining: out.MiningFeeSat, Service: out.ServiceFeeSat}, nil
	})
	if err != nil {
		return fmt.Errorf("%w (%s)", err, n)
	}
	return nil
}

func (p *Phoenixd) node(ctx context.Context) (node, error) {
	var n node
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL+"/getinfo", nil)
	if err != nil {
		return n, err
	}
	var info struct {
		Channels []struct {
			State               string `json:"state"`
			InboundLiquiditySat int64  `json:"inboundLiquiditySat"`
		} `json:"channels"`
	}
	if err := p.do(req, &info); err != nil {
		return n, err
	}
	for _, c := range info.Channels {
		// lightning-kmp names a channel's state after its class. Only a
		// Normal one relays payments. "Offline(Normal)" and "Syncing(Normal)"
		// are channels of a node that is not connected to its peer now, and
		// "WaitFor..." ones are being funded. The rest are closing or closed
		// and stay listed: for a payment they are as good as no channel,
		// and phoenixd opens a new one.
		switch {
		case c.State == "Normal":
			n.Online++
			n.Inbound += c.InboundLiquiditySat
		case strings.HasPrefix(c.State, "Offline") || strings.HasPrefix(c.State, "Syncing"):
			n.Away++
		case strings.HasPrefix(c.State, "WaitFor"):
			n.Opening++
		}
	}
	if req, err = http.NewRequestWithContext(ctx, http.MethodGet, p.URL+"/getbalance", nil); err != nil {
		return n, err
	}
	var bal struct {
		FeeCreditSat int64 `json:"feeCreditSat"`
	}
	if err := p.do(req, &bal); err != nil {
		return n, err
	}
	n.FeeCredit = bal.FeeCreditSat
	return n, nil
}
