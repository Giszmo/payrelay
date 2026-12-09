# Pricing

Members pay for what they use, priced at what it costs to provide times one
markup. Prices are kept in USD, because the costs are, and the pages show
them in USD: with the defaults 1 cent per MB a month, 5.5 cents per GB and
$1.60 per CPU hour. Balances are in USD too: a payment is turned into dollars
at the BTC price of the moment its invoice is made, and use is debited from
it in dollars (every minute), so neither a price nor a balance moves with the
BTC price.

```
price = markup x ( stored MB x months x cost-stored
                 + GB sent x cost-served
                 + CPU hours x cost-core-hour )
CPU   = measured store time of each query
      + cost-query-cpu per query      (parsing, matching, framing)
      + cost-conn-cpu per connection  (TLS handshake, AUTH)
```

- **Storage** is billed by the month for the bytes a member's uploads keep
  stored. Replaced versions, kind-5 deletions and expired events stop
  costing at once. Size is the event's JSON size.
- **Popular old events are free to keep.** An event stored over 30 days ago
  stops costing its payer while members are sent it often enough in 7 days
  that their traffic bills cover a week of its storage: 43 times at the
  default costs (`-free-reads`). Every billed read counts, the payer's own
  included, since each one is paid for. Strangers' reads are not billed, so
  they do not count. When reads drop below, the payer pays again.
- **Traffic** counts every event sent: query results and live events.
- **Public reads** are a member's own choice: for the kinds it lists on the
  member page, the connections, filters, store time and bytes of anyone
  reading its events are charged to it at the same prices, up to the daily
  budget it set. At the default costs one cent pays for about 69,000 filters
  that each return one event of 1 kB. They count as reads of the member's
  old events too, toward making those free to keep.
- **Queries** cost the time the store spent on them, excluding the time spent
  waiting for the client to read. `limit: 1` costs less than `limit: 1000`, and
  `limit: -1` (everything) costs what it scanned and sent. A filter without a
  limit gets 500 events, like other relays.

## Default costs (2026-11-27, Hetzner, EUR 1 = $1.093)

| | default | source |
|---|---|---|
| `-cost-core-hour` | $0.032 | CCX13, 2 dedicated vCPU, EUR 43.49/month in Nuremberg: EUR 21.75 per core per 730 h. https://www.hetzner.com/cloud/general-purpose |
| `-cost-stored` | $0.0002 per MB-month | volume storage EUR 0.0572/GB-month (https://cloudtally.eu/hetzner-cloud-prices), times 3 for LMDB's indexes and free space |
| `-cost-served` | $0.0011 per GB | traffic beyond the included 20 TB, EUR 1/TB |
| `-cost-query-cpu` | 200 us | parsing and framing a filter, besides the measured store time |
| `-cost-conn-cpu` | 600 us | phase 0 flood test: a TLS handshake plus AUTH took 530 us of relay CPU |
| `-markup` | 50 | see below |

A change of the markup can be announced with its day (`-next-markup`,
`-next-markup-from`): the relay then charges the new prices from 12:00 UTC of
that day on, use before it stays at the old ones, and a balance is charged
the prices of the day it is used.

Marginal costs this low make the markup the real price lever: it pays for
the headroom a relay needs at peak, the fixed cost of an idle server, and
the operator's time and profit.

## Calibration against nostr.wine

nostr.wine charges a one-time 18,888 sats and publishes no fair-use limits
(https://nostr.wine/terms). To see what its members use, `cmd/usage`
sampled 200 of the 1,462 keys whose relay list on nostr.wine names
nostr.wine. 36 had published there in the last 30 days; those are the
active members below. Stored bytes are their public events on nostr.wine
(DMs are not readable, so they are missing). Inflow is the bytes their
follows published in 30 days plus the events mentioning them, measured on
relay.primal.net.

| active nostr.wine members | median | 90th pct | 99th pct |
|---|---|---|---|
| stored | 2.8 MB | 16 MB | 33 MB |
| follows | 401 | 1,048 | 1,452 |
| inflow, 30 days (unique) | 29 MB | 171 MB | 266 MB |

What a member downloads is more than the unique inflow: several devices,
and clients that fetch the same events again. `billing.Profiles` assumes 3x,
plus 5k / 20k / 60k queries and 600 / 1.5k / 3k connections a month. Those are
assumptions to replace with a week of real metering.

At $59,809 per BTC and the defaults, a month costs:

| | median | 90th pct | 99th pct |
|---|---|---|---|
| sats per month | 60 | 333 | 680 |
| of which storage | 47 | 268 | 552 |

A 90th-percentile member uses about 12,000 sats over three years, about 64%
of nostr.wine's one-time fee. `TestDefaultPricesUndercutWine` holds the
defaults to that. Since nostr.wine's fee is in sats and ours follows USD, a
falling BTC price narrows the gap.

These are prices for use, charged to the balance. Half of every payment goes
to the payer's sponsor pool (`-sponsor-share`), so covering 12,000 sats of
own use takes 24,000 sats of top-ups, about 127% of nostr.wine's fee; the
other 12,000 sponsor the member's follows or stay with the relay.

## Recalibrating

```sh
go run ./cmd/usage -members -public-kinds -relay wss://nostr.wine \
  -inflow-relay wss://relay.primal.net -n 200 > usage.tsv
```

prints one line per sampled member and the percentiles. Large samples get
rate-limited by nostr.wine; 200 works. Better still, once the relay has
members, read their real use from the ledger (`spent_nusd`, `stored_bytes`,
and the per-flush `billing:` log lines).
