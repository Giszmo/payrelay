# payrelay

A pay-first nostr relay built on [khatru](https://fiatjaf.com/nostr/khatru).

- **T1** members prepay a balance in sats and are billed for what they use.
- **T2** are the follows of paying members, funded from a share of their payments.
- **T3** strangers may read while the relay has spare capacity; the stranger
  allotment shrinks to zero when the relay gets busy, so members are never
  crowded out.
- Strangers that authenticate (NIP-42) get `OK false` and a `NOTIFY` pay
  invitation, the flow Amethyst shows as a payable dialog.
- When members alone keep the relay at capacity, new signups close for 24 h
  and the admin is notified, so the operator can scale up.

Layout:

| path | what |
|---|---|
| `cmd/relay` | the relay |
| `cmd/trust` | trust job: sponsor pools from payers' follow lists, writes the member file |
| `cmd/flood`, `cmd/seed`, `bench.sh` | load tests |
| `cmd/authprobe` | records what a relay answers to a NIP-42 AUTH |
| `internal/gate` | admission, tiers, stranger allotment, load shedding |
| `internal/billing` | metering, prices, ledger, pay invitations |
| `internal/capacity` | capacity detector |
| `third_party/nostr` | vendored fiatjaf.com/nostr with two small khatru patches (refusing an AUTH, OnAuth before OK) |

Build and test (Go 1.25):

```sh
go build ./cmd/...
go test -race ./internal/... ./cmd/...
```
