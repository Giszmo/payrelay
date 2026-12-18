# payrelay

A pay-first nostr relay built on [khatru](https://fiatjaf.com/nostr/khatru).

It runs as **Mammut** at [mammut.nostr.info](https://mammut.nostr.info)
(relay address `wss://mammut.nostr.info`).

[![The Mammut home page](docs/img/home.png)](https://mammut.nostr.info)

- **T1** members prepay a balance over Lightning and are billed for what they
  use, at prices set in US dollars.
- **T2** are the follows of paying members. Half of every payment goes to the
  payer's sponsor pool instead of its balance, and everyone the payer follows
  pays their use from that pool, each a tenth of it at most, or an even share
  when the payer follows fewer than ten. A payer can choose the keys instead,
  on the member page: those get a tenth each, however few. Every 30 days, and with a payment
  that is not small against the pool, the pool starts over: each follow can
  draw its share of what is in it again.
- **T3** strangers may read while the relay has spare capacity; the stranger
  allotment shrinks to zero when the relay gets busy, so members are never
  crowded out.
- Strangers may also post short replies to members (the lane): kind 1, at
  most 280 characters, no links, mentioning a member and at most 2 people,
  with daily caps per key, per member, per IP and overall. The relay pays
  for them and deletes them after a day unless the author became a member
  or a member uploaded the note again, which makes the member pay for it.
- `/tier1` and `/tier2` are read-only addresses of the same relay that
  each serve only the events whose author is in that tier now: a client
  that adds `wss://relay.example/tier2` reads what sponsored keys wrote and
  nothing else. Members get no priority there, since a client cannot
  authenticate for an address that is not the relay's own. The `/tiers`
  page shows the newest notes of all three tiers side by side, with what
  the lane took and refused, to judge by eye whether the rules keep spam
  out.
- **Paid public reads.** A paying member can list kinds of its own events
  and a daily budget on the member page. Anyone may then read those events
  without being a member, and the member's balance pays for it as if the
  member had read them itself: the connection, the filter, the store's time
  and the bytes. Such a reader needs no stranger slot, is not shed when the
  relay gets busy (not even with `-strangers off`), gets up to 500 events
  per filter instead of a stranger's 100, and gets new events as they
  arrive. A filter is paid for when it names authors and kinds, every
  author offers every kind, and there are at most 20 authors; each event is
  charged to its author. Since strangers spend somebody else's money, four
  bounds keep an attacker from doing much with it:
  - the budget is per UTC day, and once it is used up readers are ordinary
    visitors again until the next day;
  - one address (an IPv6 /48) may use 5% of a day's budget
    (`-public-ip-share`), after which that address is a visitor;
  - a filter's fixed cost and each event are taken from the budget before
    the query runs and before the event is sent; only the store's time is
    charged afterwards, so a budget is overdrawn by the work of the few
    queries running at that moment at most;
  - paid queries run on a few slots of their own (`-public-queries`), and
    the connections reading this way are bounded (`-public-conns`, 20 per
    address) and lose their place after 10 minutes without a paid read, so
    no amount of them takes the store from members.

  A reader past any of these is served as a visitor: on a stranger slot if
  there is one, never refused for the budget's sake. The per-tier addresses
  serve no paid reads.
- T1 members may send events up to 32 MB after AUTH; everyone else up to
  512 kB.
- Nothing limits how fast a member writes. Writes wait in a line in which
  every member key with writes waiting gets a turn in rotation, and go to
  the store in batches: one write of each waiting key, round after round,
  until the batch is full. So a note goes in with the next batch, while
  somebody's archive of a million events waits behind its own. A key alone
  gets the store's full speed, and a write that finds the store idle does
  not wait for others to join it. All strangers together share one turn.
  A batch is one transaction, and its one sync of the disk is what makes an
  upload fast.
- Strangers that authenticate (NIP-42) get `OK false` and a `NOTIFY` pay
  invitation, the flow Amethyst shows as a payable dialog.
- When members alone keep the relay at capacity, new signups close for 24 h
  and the admin is notified, so the operator can scale up.

- Members prepay over lightning on the relay's `/member` page or straight from
  the invitation, and pay for what they use: see [PRICING.md](PRICING.md).
- **An estimate from a visitor's own npub.** The home and member pages take
  an npub and say what its public activity would cost here
  (`/api/estimate/<npub>`): the events it published in the last 90 days,
  kept stored, and three times what the keys it follows publish and what
  tags it, downloaded. The follows are measured on a sample of 25, and
  what was not read to its end is scaled from the time the read part
  covers. A lookup is some thirty queries to a public relay, so answers
  are kept for six hours and fresh lookups are limited per minute, in all
  and per address. What a month costs is said in US cents on the pages,
  here and for the example members, and so is how long a top-up lasts.
- **Prices and balances are in dollars.** The price list is in US dollars
  per MB a month, per GB and per CPU hour. A top-up is asked for in
  dollars (`POST /api/invoice` with `usd`): its invoice asks for the sats
  that amount costs at the BTC price of that moment, rounded up to a whole
  one, and credits the dollars when it is paid, whatever the price did in
  between (`sats` still works, and credits what they are worth when the
  invoice is made). From there nothing moves with the BTC price: the
  ledger counts in nano-dollars (a billionth of a dollar; `*_nusd` in
  `ledger.json`), use is charged in them, and the relay holds the sats and
  their price risk. Only an invoice needs the BTC price; billing does not.
- **Coming from a ledger in millisats**: a relay from before balances were
  in dollars saved `*_msat` fields, which this one refuses to load. Stop
  the relay and the trust job and run `todollars -dir <data dir> -btc-usd
  <price>` once: it turns the ledger, the public-reads settings, what the
  notes to sponsored keys remember and the open invoices into dollars, at
  a whole number of nano-dollars per millisat (the price divided by 100,
  rounded up), so that every sum in the ledger stays what it was.
  `todollars -back -rate <that number>` is the way back for an older
  binary.
- The relay serves its own website: a home page at `/` that explains the
  tiers and shows the prices with an estimator, and the member page at
  `/member`: sign in, top up, the account and its settings. (`/pay`, where
  that page used to be, redirects to it and keeps a link's `?npub=`.) Both
  are rendered on the server, so search engines and link
  previews see the prices, and come with canonical URLs, Open Graph and
  FAQ markup, `/robots.txt` and `/sitemap.xml`.

| [The member page](https://mammut.nostr.info/member) | [Who writes here, by tier](https://mammut.nostr.info/tiers) |
| --- | --- |
| [![The member page: balance, top-up and prices](docs/img/member.png)](https://mammut.nostr.info/member) | [![The tiers page](docs/img/tiers.png)](https://mammut.nostr.info/tiers) |

## Run it

```sh
go build -o relay ./cmd/relay
go build -o trust ./cmd/trust
echo "<64 hex chars>" > relay.sk   # the relay's own key: signs DMs to members and the admin
./relay -addr 127.0.0.1:7447 -name relay.example -public-url https://relay.example \
  -relay-key relay.sk -admin-npub npub1... \
  -lightning phoenixd -phoenixd-password-file phoenixd.pw
./trust -every 2m          # who sponsors whom, from payers' follow lists, in a second process
```

Put TLS in front (Caddy, nginx) and pass `-trusted-proxies <proxy IP>` so bans
and limits see the client's address from `X-Forwarded-For`. The proxy must
forward both the websocket and plain HTTP (`/`, `/member`, `/pay`, `/terms`, `/tiers`,
`/tier1`, `/tier2`, `/api/...`, `/assets/...`, `/robots.txt`,
`/sitemap.xml`) on the same host, and should compress responses. A second host that serves only the member page needs
`/member`, `/pay`, `/api/...`, `/assets/...` and `/robots.txt`, and `-public-url` naming it.

Try it without a node: `-lightning fake -btc-usd 60000` issues unpayable
invoices you settle with `curl -X POST http://127.0.0.1:7447/api/fake/settle/<hash>`.

## Configuration

`./relay -h` lists every flag. The ones that matter in production:

| flag | default | |
|---|---|---|
| `-name` | `this relay` | display name in invitations, invoices and DMs |
| `-public-url` | | `https://` base of the relay's web side; the member page is `<url>/member`, which invitations, balance warnings and NIP-11 link. Signed requests (NIP-98) must name this host or that of `-relay-url` |
| `-relay-url` | the request's host | `wss://` URL clients connect to, shown on the home page and used for its canonical URL. Set it when the member page lives on another host than the relay |
| `-icon`, `-social-image` | | URLs of the relay's icon (NIP-11 and the pages) and of a 1200x630 image for link previews |
| `-relay-key` | | file with the relay's hex secret key; signs member DMs and the admin alert |
| `-admin-npub` | | gets a NIP-17 DM when members alone keep the relay at capacity, and when the lightning node cannot receive |
| `-lightning` | `none` | `phoenixd`, `fake` or `none` (no invoices, no member page) |
| `-phoenixd-url`, `-phoenixd-password-file` | `http://127.0.0.1:9740` | use phoenixd's `http-password-limited-access`: it can create invoices and look them up but not send |
| `-phoenixd-auto-liquidity`, `-phoenixd-max-fee-credit`, `-phoenixd-max-mining-fee` | phoenixd's defaults | set them if phoenixd runs with other values than its defaults: the relay uses them to tell whether a payment can be received |
| `-full-alert-every` | 1h | how often the admin is told at most that invoices are being refused |
| `-tier-views` | true | serve the read-only `/tier1` and `/tier2` addresses |
| `-min-sats`, `-max-sats` | 100, 1000000 | the bounds of a top-up, which are the lightning node's and so in sats; the pages say them in dollars at the current BTC price |
| `-topup-usd`, `-invite-usd` | 1, 0.5 | the top-up the pages suggest and reckon their examples with, and the invoice amount in the NOTIFY invitation, in dollars |
| `-invoices-per-minute`, `-invite-invoices-per-minute` | 30, 10 | separate caps for the member page and for NOTIFY invitations, which any key can trigger |
| `-cost-*`, `-markup` | Hetzner costs, 50 | prices, see PRICING.md |
| `-next-markup`, `-next-markup-from` | off | an announced change of all prices: the markup from 12:00 UTC of a day (`2027-02-01`) on. Until then the pages name the day and the prices of then, and what they say a balance lasts counts the change; the relay switches by itself |
| `-btc-usd` / `-price-feed` | mempool.space | fixed BTC price, or a feed answering `{"USD": price}` every 10 min |
| `-price-file` | `btc-price.json` | keeps the last price the feed gave, for a restart while the feed does not answer; `""` starts without a price |
| `-low-days` | 7 | warn members whose balance lasts less than this at last week's use |
| `-out-remind-every`, `-out-reminders` | 168h, 4 | after the warning that a balance ran out, remind the member this often, this many times; a payment ends it (0: no reminders) |
| `-smtp-addr`, `-smtp-user`, `-smtp-password-file`, `-smtp-from` | | offer email notifications |
| `-stranger-max`, `-strangers` | 20000, `auto` | how many non-members may read, `on`/`off` to force |
| `-lane` | `lane.json` | stranger notes taken through the lane; `""` turns the lane off |
| `-lane-chars`, `-lane-mentions` | 280, 2 | the shape of a stranger note |
| `-lane-per-key`, `-lane-per-member`, `-lane-per-ip`, `-lane-total` | 5, 20, 20, 500 | stranger notes per 24 h |
| `-lane-keep` | 24h | when stranger notes of authors still not members are deleted |
| `-signer-messages` | true | a connection that is not signed in may deliver remote signer messages (NIP-46, kind 24133) to a signer that is signed in as a member and listens for them: see Clients. With `-relay-url`, and unless `-signer-relays` is empty, the member page names this relay first in its `nostrconnect://` link, before `-signer-relays` |
| `-signer-relays` | relay.primal.net, nos.lol | public relays that carry remote signer messages for anybody, named in the member page's `nostrconnect://` link; `""` offers no link, only the field for a signer's `bunker://` address |
| `-signer-max-bytes`, `-signer-per-ip`, `-signer-per-member`, `-signer-ip-share` | 64000, 60, 512000, 0.25 | the largest such message; how many one address (an IPv6 /64) may try to deliver in a minute, carried or not; how many bytes of them an hour go to one member's signers, which the member pays for as a download; and the share of that hour one address may use |
| `-t1-message-size` | 32000000 | largest message from a T1 after AUTH (go-nostr clients read at most 33 MB) |
| `-member-backlog` | 256 | messages of one member key handled at once, over all its connections, and 16 MB of them at most. Past that the key's connections are not read from until some are done: an upload faster than the store is held to the store's pace by TCP instead of waiting in memory. Nothing is refused; `0` removes the bound |
| `-write-batch` | 64 | writes that go to the event store in one transaction when that many wait, and 1 MB of events at most (a larger event goes alone). A larger batch stores an upload faster and makes a note sent meanwhile wait longer for the batch in the works; `1` gives every write its own transaction |
| `-free-reads`, `-read-age` | 0 (from the prices), 720h | an event stored longer than `-read-age` and sent to members this often in 7 days costs its payer nothing; `-1` turns it off |
| `-capacity-cpu`, `-capacity-window`, `-capacity-cooldown` | 90%, 15 min, 24 h | when new signups close |
| `-sponsored-lists` | `sponsored.json` | the lists members make for their sponsor pools on the member page: a member with one sponsors the keys on it and not the keys it follows. The trust job reads the same file (its flag has the same name); `""` and the page offers none |
| `-follow-lists` | `follow-lists.json` | the follow lists the trust job keeps (its `-lists`), only read here: a member choosing whom its pool sponsors is offered the keys it follows, from this copy (`GET /api/sponsored/follows`, signed with NIP-98, answered only for a key with a pool). `""`: the page offers no keys to choose from |
| `-profile-relays` | `wss://relay.ditto.pub,wss://purplepag.es,wss://relay.primal.net,wss://nos.lol` | public relays that keep profiles (kind 0): the member page asks them, from the member's browser, for the names of those keys. `""`: the page shows the keys without names |
| `-public-reads` | `public-reads.json` | members' settings for paid public reads and what was spent of each day's budget; `""` turns them off |
| `-public-ip-share`, `-public-max-day-usd` | 0.05, 50 | the share of a member's daily budget one address may use, and the largest budget a member may set, in dollars |
| `-public-queries`, `-public-conns`, `-public-conns-per-ip`, `-public-idle` | a quarter of the cores, 2000, 20, 10m | paid queries running at once; connections that read on members' budgets without a stranger slot, in all and per address; how long one keeps its place without a paid read |
| `-estimate-relays`, `-estimates-per-minute` | relay.primal.net, nos.lol, relay.damus.io; 10 | public relays the "estimate" on the home and member pages reads a key's last 90 days from (the first that answers, so an aggregator first), and how many fresh lookups a minute; `""` offers no estimate |
| `-member-ips`, `-member-ips-keep` | off, 10m | file of the addresses members are signed in from, for the firewall: see Operations |
| `-trusted-proxies` | | the edge proxy's IPs |

Sponsoring: `-sponsor-share` (0.5) is the part of every payment that goes to
the payer's sponsor pool, `-sponsor-max-draw` (0.1) the most one follow may
draw from a sponsor, as a share of all the sponsor put into its pool. A pool
does not expire and outlasts its payer's own balance, unless
`-sponsor-pool-life` (off) is set: then the pool share of each payment made
from then on can be drawn on for that long, by one follow up to
`-sponsor-max-draw` of that share. What is left of it then starts over for as
long again (`-sponsor-pool-renews`, on): every follow can draw its share of
what is left anew, nothing goes to the relay, and the pools from before are
taken over and do the same, counted from the takeover. A payment starts the
payer's pool over as well: what was left and the payment's share are one pool
from there, with a life that counts from the payment. A payment whose pool
share is less than the most one follow can draw of what is left is added to
the pool as it is: anybody can pay into any key, and a follow must not buy
itself a new share for the smallest payment. With
`-sponsor-pool-renews=false` what is left goes to the relay instead, for the
payments made from then on; each payment keeps what it was paid with.
`-sponsor-offer-ends 2027-02-01` does that switch by itself on its day, and
the pages name the day while the offer runs: the pool share of a payment
credited before 12:00 UTC of that day (when the day has begun everywhere)
keeps starting over, and that of a later payment goes to the relay at its
end.
`-sponsor-even-split` (on): a payer that follows fewer keys than
1/`-sponsor-max-draw` lets each of them draw an even share. Not so the keys
on a list the payer made (`sponsored.json`): each stays at
`-sponsor-max-draw`, so that a list of one does not open the whole pool to
one key at once (a payment that starts the pool over gives every key its
share again, on a list as for follows). The relay
takes whose keys are from a list from `pools.json`, read together with
`sponsors.json`, and from its own list file, which knows of a list before
the trust job does and counts a removed one for 15 more minutes. The trust
job (`./trust -h`) only finds out who sponsors whom.

Where the trust job gets follow lists from: every run reads the relay's own
store, so a list a member sends to this relay counts at the next run. For
lists kept elsewhere it holds a connection open to each public relay
(`-relays`) with the payers' lists subscribed, 500 payers to a subscription,
and a changed list arrives when its owner publishes it. Nothing it already
has is downloaded again: a relay is asked for everything about a new payer
once, and for the others only for lists made since it last answered, every
hour (`-ask-again`) and after a lost connection. A relay that refuses or
does not answer is asked again after two minutes, then at growing
intervals. Once a day (`-ask-all`) each relay is asked for every list: that
is how a list is found that was made earlier and reached that relay more
than an hour late, so such a list can take up to a day to count. What each
relay has answered for is kept in `lists-heard.json` (`-heard`), written
after the lists of each run, so a restart asks only for what is new.
Without `-every` the job runs once and downloads every list.

## Operations

- **Going back to a binary from before pools started over** (9c65e6e and
  older) is safe for one `-sponsor-pool-life` after the first start of a newer
  one: those binaries read the ledger, but give what is left of a part at its
  end to the relay, and no part written here ends sooner. Later, fold each
  part's `left_msat` back into `pool_msat` first. Either way such a binary
  needs the ledger in millisats: `todollars -back` (above) comes first.

- **Events nobody pays for** (`-unpaid-keep`, `-unpaid-keep-sponsored`; off
  unless set). A key's time starts with the first flush that finds neither
  its balance nor a sponsor's pool to charge for what it keeps stored
  (`unpaid_since` in the ledger), and for a ledger from before this version
  with the first flush of a relay that knows the flags, set or not: set them
  later and what was unpaid for that long by then goes at the next pass. A
  key taken off the whitelist gets no new time either, the ledger counted
  while it was listed. When the time is up, every
  `-unpaid-every` the relay removes those of its events that nobody asked
  for in the last so long, and keeps the ones somebody does ask for. A
  filter asks for an event when it names ids, authors or tags; one with
  kinds and times only takes what the store has and asks for nothing. The
  `unpaid:` log line names the keys with the most unpaid storage and the day
  their removal starts. Put a key's hex into `purge.txt` (`-purge`) and send
  SIGHUP to remove everything it pays for within a minute, paid or not; that
  does not ban the key (`blacklist.txt` does).
  With both flags set to the same time the terms name one time for every
  key. A key's time starts anew when it next runs out, and a sponsored key
  is paid for again when a pool starts over (`-sponsor-pool-life`): with a
  time as long as the pool life, the events of a key whose sponsors keep
  paying are never unpaid for that long, so the rule only reaches keys
  whose sponsors stopped.
  Deletion requests (kind 5) are never removed for being unpaid, nor are
  events whose author has a balance of its own.
- **What a member pays for** (on the member page, with `-unpaid-keep` for
  the time). A signed-in key lists the events it pays for, filters them
  (by itself or others, kind, age, last asked for, an id or author) and
  either removes those it signed (at once, as the relay's own removal: no
  kind 5, so other relays keep them and its client may send them again) or
  stops paying for any of them. Those it stops paying for leave its bill at
  once and keep their entry in `payers/`, marked; each `-unpaid-every` the
  relay removes the ones let go of over `-unpaid-keep` ago that nobody asked
  for since, except deletion requests and other paying authors' events. A
  binary from before this reads such an entry as the key's again, without
  billing it: its `books` shows the difference, `books -fix` bills it, and
  it removes such events only with the key's own when the key runs dry.
  Going back to a binary from before this is safe for the data: it ignores
  `unpaid_since`, the third database in `payers/` and `reminded.json`,
  removes nothing, and the times start anew when a newer binary runs again.
  Take `-unpaid-*`, `-purge`, `-remind-list-*` and `-reminded` out of its
  command line first: it does not start with flags it does not know.

State lives in the working directory (paths are flags):

| file | written by | |
|---|---|---|
| `data/` | relay | LMDB event store |
| `ledger.json` | relay | balances, sponsor pools, payments, spend, stored bytes per key. Saved every flush and on SIGTERM. **Back it up: it is the money.** |
| `invoices.json` | relay | open and recently paid invoices, one JSON line per change, compacted on start. The ledger also records each credited payment hash and is saved before an invoice counts as credited, so a crash never loses or doubles a payment |
| `payers/` | relay | LMDB: which key pays for each stored event, so the same key stops paying when it goes, members' reads of old events over the last 7 days, and the last day somebody asked for each event |
| `purge.txt` | operator | hex keys whose stored events are spam by the operator's word: see above |
| `reminded.json` | relay | with `-remind-list-every` (a week by default): when each paying member whose relay list lacks the relay was last reminded to add it, and whose reminders are ended (it answered one in private, reported or muted the relay's key). The relay does not start without this file being readable and writable |
| `notify.json` | relay | how each member wants to be told (contains email addresses) |
| `capacity.json` | relay | closed-signups state |
| `btc-price.json` | relay | the last BTC price the feed gave and when (`-price-file`). Safe to delete: the relay then waits for the feed |
| `told.json` | relay | with `-tell-sponsored-every`: what each sponsored key was told and when it was last written to: per sponsor the pool the sponsor had then (a larger one later is a top-up, which the key hears of), the reminders since the last news, and whether the notes to the key are ended (it answered in private, reported or muted the relay's key). The relay does not start without this file being readable and writable: without it every sponsored key would be written to again |
| `answers.jsonl` | relay | with `-answers` (on by default): the private answers of keys the relay wrote to (a note to a sponsored key or a reminder), one JSON object a line, only ever added to; at most 5 of one key wait at a time, and nothing is added past 1 MiB (the log then says so, and has every private message anyway). Any such answer ends the notes and reminders to its key, whatever it says, so each is something for the admin to look into; what waits is listed under every message the watcher sends the admin. To switch a key on again, stop the relay and take `"stop": true` off its record in `told.json` or `reminded.json` |
| `answers.jsonl.done` | operator | which of those answers are dealt with: a line `<hex key or npub> <unix time>` says that the answers of that key up to that time are. Take the `at` of the newest answer that was read, so that one that came in since still waits. The relay only reads the file, so add to it while the relay runs: `echo "<key> <at>" >> answers.jsonl.done` |
| `watch.json` | relay | with `-watch-every` (on by default when the relay has a key): which events sent to the relay's key were handled (private messages, public replies, reports, mute lists) and their counts, so that the admin hears of each once |
| `lane.json` | relay | stranger notes of the last day (`-lane-keep`): who wrote them, to whom, from which IP. The daily caps are counted from it, so they survive restarts |
| `lists-heard.json` | trust job | for each public relay: the payers whose follow lists it has sent, and when it was last asked. Without it the next start downloads every list once |
| `allow.txt`, `sponsors.json`, `follow-lists.json` | trust job | who sponsors whom, and the T1/T2 member file a relay without billing goes by; the relay reloads them every minute and on SIGHUP. The home page tells members that a first top-up or a new follow counts within a few minutes, so run the trust job every 2 minutes: with the relay's reload that is 3 to 4 minutes at worst |
| `public-reads.json` | relay | which kinds each member lets anyone read at its cost, its daily budget, and what was spent today and ever. Saved every flush. What each address used of a day is kept in memory only, so a restart gives every address its share again, but not the day its budget |
| `sponsored.json` | relay | the lists members made for their sponsor pools on the member page, by key: up to 500 keys each, with a note of the member's own next to each. Written when a member saves or drops a list (`PUT`/`DELETE /api/sponsored`, signed with NIP-98, only for keys that paid into a pool). The trust job reads it on every run: a payer with a list sponsors the keys on it and not the keys it follows, an empty list sponsors nobody. A file the job cannot read ends its run and leaves what the last run wrote, so that nobody sponsors by mistake whom it chose not to. Not published. |
| `pools.json` | trust job | what it found for each payer's sponsor pool: whether there is a follow list, how many keys it sponsors and how many entries are no public key. The member page says so after a payment and in the account, so a list that sponsors nobody does not go unnoticed |

- **Upgrading a ledger from before sponsor pools**: old accounts load with
  their whole balance and no pool, so they sponsor nobody until their next
  top-up. To apply the split to what a payer already paid, stop the relay,
  run `attic/migrate_pool.py ledger.json <payer hex> --write`, check and move
  the result into place. It takes half of that payer's balance for its pool,
  so each payer is named; the others stay as they are. Replace the relay and the trust job together, and run the trust
  job once before starting the relay: each refuses the other's old
  `sponsors.json`.
- **A firewall in front** counts new connections per address before it can
  know who connects, so it holds members to the limit it sets for
  strangers. Members pay for every connection they open
  (`-cost-conn-cpu`) and may open as many as they pay for. With
  `-member-ips member-ips.txt` the relay keeps a file of the addresses
  members are signed in from, or were until 10 minutes ago
  (`-member-ips-keep`), IPv6 as its /64. `contrib/firewall` has what loads
  it into nftables: an example ruleset in which those addresses get ten
  times a stranger's 60 new connections a minute, a script that puts the
  file into two sets (it runs as root and passes on nothing but parsed
  public addresses), and a systemd path unit that runs it when the file
  changes. A member's first connections from a new address still pass the
  stranger limit, and whoever shares a member's address passes the
  firewall with it; the relay closes a connection that does not sign in.
  The relay must see the client's address: `-trusted-proxies`.
- **Stop** with SIGTERM: the relay prices the last minute of use and saves the
  ledger before exiting. SIGKILL loses up to one flush of debits.
- **Lightning**: phoenixd buys inbound liquidity automatically (1% plus the
  mining fee, in 2M-sat chunks). Until the first purchase, small payments go
  to its fee credit and never reach the node's balance, though members are
  credited in full. Fund liquidity before opening the relay. Payments are
  matched by the invoice's payment hash; the relay polls open invoices every
  30 s besides listening on phoenixd's websocket.
- **A node that cannot receive**: before each invoice the relay asks
  phoenixd for its channels and fee credit and, when the payment does not
  fit the channels, for the price of more liquidity. It issues no invoice
  when phoenixd would refuse the payment: its peer not connected, the fee credit
  full with a payment too small to buy liquidity, or a mining fee above
  `--max-mining-fee`. The same goes for a node that does not answer. The
  member page then says "Slow down there, we are increasing our capacity.
  Please come back later.", pay invitations carry only the link, and the
  admin gets a DM with the reason and the node's state, at most every
  `-full-alert-every`. The log line is `pay: no invoice for`. To check
  that the admin's DMs arrive, send the relay SIGUSR1: it sends a test
  message and logs which relays took it. A funding
  operation in progress also makes phoenixd refuse payments, for seconds;
  the relay cannot see that.
- **Members are notified** the way they chose on the member page: NIP-17
  DM (the default), NIP-04 DM (both sent to their DM or inbox relays and
  stored on this relay too), email, or not at all. Messages: payment
  received, balance low (`-low-days`), balance ran out, and then a reminder
  every `-out-remind-every`, `-out-reminders` times, until a payment. The
  balance messages point to the member page's list of what the member pays
  for.
- **Relay-list reminders** (`-remind-list-every`) and notes to sponsored
  keys skip a key whose client uses the relay: its relay list names it, or,
  failing that, its newest follow list does in its content (how clients
  named relays before NIP-65) or its DM relays (kind 10050) do.
- **Logs** worth watching: `billing:` per flush, `public reads:` hourly (connections, queries and events members paid for, and how often a budget, an address's share or the places ran out), `pay: credited`, `pay: no invoice for`, `capacity:`,
  `allotment`, the 5-second `strained=` line with stranger counts, and the
  hourly `lane:` line: stranger notes accepted, refused by reason, and swept.
  The hourly `signer messages:` line counts the remote signer messages that
  connections not signed in delivered to members' signers, those that no
  member's signer listened for, and those refused by each cap.
  The `strained=` line ends with `writes-waiting=<writes>/<keys>-keys`, what
  waits for the store right now, and `peak-write-wait=`, the longest a
  write waited for the batch in the works in those 5 seconds: what a member
  feels who writes a note now and then. What an upload waits behind its
  own writes does not count, so one key uploading shows a few hundred
  waiting and a peak of some milliseconds. A peak that stays high means
  members wait for each other: the store is too slow for what they write.
- **Storage format**: events with more than 64 KB of content are stored with
  a flag in the record's first byte. Relay builds from before 2026-11-29
  misread them, so rolling back past that needs those records deleted first.
- **No BTC price**: without one no invoice is made, on the member page or in
  an invitation. While the feed does not answer, the last price it gave is
  used until it is 6 h old, across restarts too (`-price-file`); a relay
  that never had one waits for the feed. After a restart the kept price is
  used from the first moment, until the feed's first answer replaces it.
  Billing goes on, as it is in dollars. Use `-btc-usd` if the relay cannot
  reach the feed.

## Clients

- Members must authenticate (NIP-42). Clients do so when told
  `auth-required:`, which the relay says to unauthenticated writes. A message
  over 512 kB before AUTH is read and dropped with the same answer, so a T1
  client authenticates and sends its big event again. At most 4 messages
  over 512 kB are handled at once relay-wide; further ones wait.
- An upload may be sent as fast as the connection takes it, without waiting
  for each `OK`. The relay reads a member's connections only as fast as it
  stores what they send, so a client that floods sees its socket fill up,
  not a refusal. Every event is answered with its `OK` once it is stored.
  The bound is per member key over all its connections and counts every
  message, so while a member uploads, that member's other clients wait
  their turn for a read too: a fraction of a second at a time, longer
  behind events of megabytes. Other members do not wait.
- A non-member's AUTH is answered `OK false` and followed by a `NOTIFY` with
  an invoice and the pay link. Amethyst shows that as a payable dialog.
  When that key pays, or a payer begins to follow it, the relay closes the
  refused connection, and the client's reconnect is let in.
- Remote signers (NIP-46). A signer app such as Amber writes and listens
  with a key of its own for each thing it is connected to, and answers the
  relay's AUTH with its owner's key. Signed in as a member that way, its
  messages are a member's writes. The requests to it come from a web page
  or client that writes with a key of the moment and signs in nowhere:
  such a kind 24133 event is taken from any connection when a connection
  signed in as a member has a subscription that names the kind and, in
  `#p`, the event's one `p` tag. Nothing of it is stored. The member pays
  for what the signer is sent, bounded by `-signer-per-member`. A signer
  that does not authenticate, or whose owner is no member, is served
  nothing this way, and nobody is while the relay is strained or has no
  room for strangers: a `nostrconnect://` link should name other relays
  besides this one. A request that no member's signer listens for is
  answered `auth-required:` to a connection that has not authenticated,
  so a signer whose message overtook its own AUTH sends it again. Like
  any event, these messages are handed to every subscription they match,
  so who talks to which signer key is as public here as on any relay.
- Gift wraps (kind 1059) are served only to the key a `p` tag names, after
  that key's AUTH on the connection (NIP-17). A refused AUTH counts too, so a
  member whose balance ran out still reads its messages. Before AUTH, a
  filter for kind 1059, alone or with other kinds and a `#p`, hears
  `auth-required:`. After it, a filter for kind 1059 alone must name the
  authenticated key in `#p`, or it hears `restricted:`. Any other filter is
  served with other keys' wraps left out, and they do not count toward its
  `limit`. COUNT refuses filters that would count them: those naming the
  kind, and those naming no kind, author or id.
- With `-relay-url` set, an AUTH must be signed for that URL, and the relay
  answers websockets only at its root path.
- A filter without `limit` gets 500 events. Members may send any larger limit
  or `-1` for everything; it is paged from the store and billed.

Layout:

| path | what |
|---|---|
| `cmd/relay` | the relay |
| `cmd/trust` | trust job: who sponsors whom from payers' follow lists, writes the member file |
| `cmd/flood`, `cmd/seed`, `bench.sh` | load tests |
| `cmd/authprobe` | records what a relay answers to a NIP-42 AUTH |
| `internal/gate` | admission, tiers, stranger allotment, load shedding |
| `internal/billing` | metering, prices, ledger, pay invitations |
| `internal/capacity` | capacity detector |
| `internal/pay` | invoices and crediting (phoenixd, fake) |
| `internal/notify` | member notification preferences, DMs and email |
| `internal/web` | home page, `/member` page and its API, robots.txt, sitemap |
| `cmd/usage` | measures what a relay's members store and pull (pricing calibration) |
| `third_party/nostr` | vendored fiatjaf.com/nostr with two small khatru patches (refusing an AUTH, OnAuth before OK) |

Build and test (Go 1.25):

```sh
go build ./cmd/...
go test -race ./internal/... ./cmd/...
```
