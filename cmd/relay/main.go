// Pay-first relay: khatru with the gate from internal/gate. Members (paying
// users, T1, and the follows they sponsor, T2) get full access after NIP-42
// AUTH; strangers (T3) read inside an allotment re-set every 5 s from CPU load.
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"flag"
	"fmt"
	"iter"
	"log"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/lmdb"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/nip11"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/capacity"
	"github.com/Giszmo/payrelay/internal/estimate"
	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/notify"
	"github.com/Giszmo/payrelay/internal/pay"
	"github.com/Giszmo/payrelay/internal/payers"
	"github.com/Giszmo/payrelay/internal/relaylist"
	"github.com/Giszmo/payrelay/internal/trust"
	"github.com/Giszmo/payrelay/internal/watch"
	"github.com/Giszmo/payrelay/internal/web"
)

// priceStale is how old a BTC price may get, with the feed not answering,
// before no invoice is made at it any more.
const priceStale = 6 * time.Hour

func main() {
	def := gate.DefaultConfig()
	var (
		addr      = flag.String("addr", ":7447", "listen address")
		dbPath    = flag.String("db", "data", "lmdb path")
		allowFile = flag.String("allow", "allow.txt", "member hex pubkeys, one per line, optionally followed by t1 or t2 (default t1); reloaded every minute and on SIGHUP")
		useTLS    = flag.Bool("tls", false, "serve wss with a self-signed ECDSA P-256 cert (benchmarks only; production terminates TLS at the edge)")
		noGate    = flag.Bool("nogate", false, "baseline: plain khatru, no gate")
		strangers = flag.String("strangers", "auto", "auto | on | off: serve strangers by measured load, always, or never")
		strainOn  = flag.Duration("strain-on", 0, "scheduler latency p99 that turns strain on (0 disables)")
		strainOff = flag.Duration("strain-off", 1*time.Millisecond, "p99 that must hold for -cooldown to turn strain off")
		cpuOn     = flag.Float64("cpu-on", 0.8, "CPU share of GOMAXPROCS that turns strain on (0 disables)")
		cpuOff    = flag.Float64("cpu-off", 0.6, "CPU share that must hold for -cooldown to turn strain off")
		cooldown  = flag.Duration("cooldown", 10*time.Second, "calm time before strangers are served again")
		maxCool   = flag.Duration("max-cooldown", 5*time.Minute, "cooldown cap when strain keeps coming back")
		cfg       = def
	)
	flag.DurationVar(&cfg.AuthWait, "auth-wait", def.AuthWait, "close connections that neither authenticate nor read within this time")
	flag.IntVar(&cfg.StrangerConns, "stranger-conns", def.StrangerConns, "starting stranger allotment (connections), re-set every 5 s from CPU load")
	flag.IntVar(&cfg.StrangerMax, "stranger-max", def.StrangerMax, "ceiling for the stranger allotment")
	flag.IntVar(&cfg.StrangerQueries, "stranger-queries", def.StrangerQueries, "concurrent stored queries for strangers per -stranger-conns of allotment")
	flag.IntVar(&cfg.T2Queries, "t2-queries", def.T2Queries, "concurrent stored queries for T2 while strained")
	flag.IntVar(&cfg.StrangerLimit, "stranger-limit", def.StrangerLimit, "max events per stranger filter")
	flag.IntVar(&cfg.StrangerSubs, "stranger-subs", def.StrangerSubs, "max live subscriptions per stranger connection")
	flag.IntVar(&cfg.StrikesMax, "strikes", def.StrikesMax, "ban an IP after this many drops under strain per minute (0 = never)")
	flag.StringVar(&cfg.JoinURL, "join-url", "", "where non-members can pay or sign up")
	flag.IntVar(&cfg.MemberBacklog, "member-backlog", def.MemberBacklog, "messages of one member key handled at once; past it the member's connections are not read from until some are done, which holds a flood to the store's pace without refusing anything (0: no bound)")
	flag.IntVar(&cfg.WriteBatch, "write-batch", def.WriteBatch, "writes that go to the event store in one transaction when that many wait, a member's and everybody else's in turn; one sync of the disk for all of them is what makes an upload fast, and a write that finds the store idle does not wait for others (1: every write its own transaction)")
	flag.DurationVar(&cfg.ReadAge, "read-age", def.ReadAge, "reads of events older than this count toward -free-reads")
	flag.BoolVar(&cfg.Views, "tier-views", def.Views, "serve /tier1 and /tier2: read-only addresses of this relay that show only the events by authors of that tier")
	flag.Int64Var(&cfg.T1MessageSize, "t1-message-size", def.T1MessageSize, "largest message in bytes from a T1 connection after AUTH (everyone else: 512000)")
	laneCfg := gate.DefaultLaneConfig()
	lanePath := flag.String("lane", "lane.json", "stranger notes taken through the write lane (\"\": no lane, strangers are read-only)")
	flag.IntVar(&laneCfg.MaxChars, "lane-chars", laneCfg.MaxChars, "longest stranger note, in characters")
	flag.IntVar(&laneCfg.MaxMentions, "lane-mentions", laneCfg.MaxMentions, "most people a stranger note may mention")
	flag.IntVar(&laneCfg.PerKey, "lane-per-key", laneCfg.PerKey, "stranger notes per key in 24 hours")
	flag.IntVar(&laneCfg.PerMember, "lane-per-member", laneCfg.PerMember, "stranger notes mentioning one member in 24 hours")
	flag.IntVar(&laneCfg.PerIP, "lane-per-ip", laneCfg.PerIP, "stranger notes delivered from one IP in 24 hours")
	flag.IntVar(&laneCfg.Total, "lane-total", laneCfg.Total, "stranger notes from all strangers in 24 hours")
	flag.DurationVar(&laneCfg.Keep, "lane-keep", laneCfg.Keep, "stranger notes are deleted after this unless their author became a member; the caps count 24 hours whatever this is")
	signerCfg := gate.DefaultSignerConfig()
	signerMsgs := flag.Bool("signer-messages", true, "let a connection that is not signed in deliver remote signer messages (NIP-46, kind 24133) to a signer that is signed in as a member and listens for them, so members can use this relay with a signer app such as Amber; with -relay-url the member page then names this relay first in its nostrconnect:// link")
	flag.IntVar(&signerCfg.MaxBytes, "signer-max-bytes", signerCfg.MaxBytes, "largest remote signer message taken from a connection that is not signed in")
	flag.IntVar(&signerCfg.PerIP, "signer-per-ip", signerCfg.PerIP, "remote signer messages one address (an IPv6 /64) may try to deliver in a minute without signing in")
	flag.IntVar(&signerCfg.PerMember, "signer-per-member", signerCfg.PerMember, "bytes of remote signer messages an hour that connections not signed in may deliver to one member's signers, which the member pays for as a download")
	flag.Float64Var(&signerCfg.IPShare, "signer-ip-share", signerCfg.IPShare, "the most one address may use of -signer-per-member for one member, as a share of it")
	pubCfg := gate.DefaultPublicConfig()
	publicPath := flag.String("public-reads", "public-reads.json", "paid public reads: the kinds each paying member lets anyone read at the member's cost, the daily budget it set and what was spent of it (\"\": not offered)")
	publicMaxDay := flag.Float64("public-max-day-usd", billing.USD(pubCfg.MaxDay), "the largest daily budget a member may set for public reads, in dollars")
	flag.Float64Var(&pubCfg.IPShare, "public-ip-share", pubCfg.IPShare, "the most one address (an IPv6 /48) may use of a member's daily budget for public reads, as a share of it; past it the address is served as a visitor")
	flag.IntVar(&pubCfg.Queries, "public-queries", pubCfg.Queries, "paid public queries running at once: they wait for one another, never for members")
	flag.IntVar(&pubCfg.Conns, "public-conns", pubCfg.Conns, "connections that read on members' budgets without a stranger slot, and are not shed with the strangers")
	flag.IntVar(&pubCfg.ConnsPerIP, "public-conns-per-ip", pubCfg.ConnsPerIP, "such connections from one address")
	flag.DurationVar(&pubCfg.Idle, "public-idle", pubCfg.Idle, "such a connection becomes a visitor after this long without a paid read")
	var (
		billingOn   = flag.Bool("billing", true, "tiers from the ledger and metered use; false: the member file alone decides, nothing is billed (benchmarks)")
		ledgerPath  = flag.String("ledger", "ledger.json", "the ledger, owned by this process: saved every flush and on exit")
		whiteFile   = flag.String("whitelist", "whitelist.txt", "hex pubkeys that are always members and never billed; the trust job never writes it; reloaded with the member file")
		blackFile   = flag.String("blacklist", "blacklist.txt", "hex pubkeys that are never members and may not write, whatever they paid; reloaded with the member file")
		sponsorPath = flag.String("sponsors", "sponsors.json", "who sponsors whom, from the trust job, reloaded with the member file")
		ownPath     = flag.String("sponsored-lists", "sponsored.json", "the lists members make for their sponsor pools on the member page, owned by this process and read by the trust job: a member with one sponsors the keys on it and not the keys it follows (\"\": the page offers none)")
		followsPath = flag.String("follow-lists", "follow-lists.json", "the follow lists the trust job keeps (its -lists), only read here: a member choosing whom its pool sponsors is offered the keys it follows (\"\": the page offers no keys to choose from)")
		poolsPath   = flag.String("pools", "pools.json", "what the trust job found for each payer's sponsor pool, which the member page tells the payer (\"\": it says nothing)")
		poolShare   = flag.Float64("sponsor-share", billing.DefaultShare, "share of every payment that goes to the payer's sponsor pool instead of its balance")
		maxDraw     = flag.Float64("sponsor-max-draw", billing.DefaultMaxDraw, "the most one follow may draw from a sponsor, as a share of all the sponsor put into its pool (with -sponsor-pool-life: of the pool share of each payment)")
		poolLife    = flag.Duration("sponsor-pool-life", 0, "how long the pool share of a payment can be drawn on, counted from the payment, and one follow may draw -sponsor-max-draw of each such share; what is left of it then starts over or goes to the relay (-sponsor-pool-renews); it holds for the payments made while it is set, and each of them keeps the end it got then (0: no end)")
		poolRenews  = flag.Bool("sponsor-pool-renews", true, "with -sponsor-pool-life: what is left of the pool share of a payment when its life is over stays in the pool and starts over for as long again, every follow drawing its share of what is left anew; pools from before -sponsor-pool-life are taken over and do the same. false: it goes to the relay, for the payments made from then on; pools from before stay without end")
		offerEnds   = flag.String("sponsor-offer-ends", "", "with -sponsor-pool-life and -sponsor-pool-renews: the day, as 2027-02-01, on which that introductory offer ends. The pool share of a payment made from then on goes to the relay at its end, as with -sponsor-pool-renews=false; what was paid before keeps starting over. The pages name the day. A payment is from before the day until 12:00 UTC of it, when the day has begun everywhere")
		evenSplit   = flag.Bool("sponsor-even-split", true, "a member that follows fewer keys than 1/-sponsor-max-draw lets each of them draw an even share of its pool instead of -sponsor-max-draw")
		flushEvery  = flag.Duration("flush", time.Minute, "how often metered use is priced and debited")
		unpaidKeep  = flag.Duration("unpaid-keep", 0, "how long the events stay that a key paid for whose balance is used up and that no sponsor pays for: after that, those nobody asked the relay for in the last so long are removed, and one that is asked for stays while it is. A filter asks for an event when it names ids, authors or tags. Counted from the first flush that found nobody to charge, and from the start for a ledger that never counted (0: such events are never removed)")
		unpaidKeepS = flag.Duration("unpaid-keep-sponsored", 0, "the same for a key that never had a balance of its own and stored on a sponsor's pool (0: never removed)")
		unpaidEvery = flag.Duration("unpaid-every", time.Hour, "how often unpaid events that are due are removed, and the \"unpaid:\" line is logged")
		purgeFile   = flag.String("purge", "purge.txt", "hex pubkeys whose stored events are spam by the operator's word: every event such a key pays for is removed within a minute of the file's change, paid for or not, asked for or not. It does not ban the key: see -blacklist. Reloaded with the member file")
		prices      = billing.DefaultPrices()
		inviteEvery = flag.Duration("invite-every", 6*time.Hour, "a non-member key hears the NOTIFY pay invitation at most this often")
		relayName   = flag.String("name", "this relay", "relay name in NIP-11, NOTIFY texts and the admin alert")
		capState    = flag.String("capacity-state", "capacity.json", "keeps closed signups across restarts")
		capCfg      = capacity.DefaultConfig()
		adminNpub   = flag.String("admin-npub", "", "gets a NIP-17 DM when members alone keep the relay at capacity")
		relayKey    = flag.String("relay-key", "", "file holding the relay's hex secret key, which signs DMs to members and the admin")
		lookup      = flag.String("dm-lookup", "wss://purplepag.es,wss://relay.damus.io,wss://nos.lol", "relays to look up DM relay lists (kind 10050) and inbox relays (kind 10002) on")
		dmFallback  = flag.String("dm-fallback", "wss://relay.damus.io,wss://nos.lol", "relays for DMs to keys that publish no list")
	)
	flag.Float64Var(&prices.StoredMBMonth, "cost-stored", prices.StoredMBMonth, "USD per MB stored for 30 days (your storage cost, indexes included)")
	flag.Float64Var(&prices.ServedGB, "cost-served", prices.ServedGB, "USD per GB sent (your traffic cost)")
	flag.Float64Var(&prices.CoreHour, "cost-core-hour", prices.CoreHour, "USD per CPU core-hour (your server cost per core)")
	flag.DurationVar(&prices.QueryCPU, "cost-query-cpu", prices.QueryCPU, "CPU charged per filter besides its measured store time")
	flag.DurationVar(&prices.ConnCPU, "cost-conn-cpu", prices.ConnCPU, "CPU charged per admitted connection (TLS handshake and AUTH)")
	flag.Float64Var(&prices.Markup, "markup", prices.Markup, "price = cost x markup")
	nextMarkup := flag.Float64("next-markup", 0, "an announced change of all prices: the markup from -next-markup-from on. While the change is ahead the pages name its day and the prices of then, and what they say a balance lasts counts it")
	nextFrom := flag.String("next-markup-from", "", "the day, as 2027-02-01, from which -next-markup holds: from 12:00 UTC of it, when the day has begun everywhere. Use before that is charged at -markup")
	var (
		btcFixed     = flag.Float64("btc-usd", 0, "fixed BTC price in USD (0: fetch from -price-feed)")
		priceFeed    = flag.String("price-feed", "https://mempool.space/api/v1/prices", "BTC price feed answering {\"USD\": price}")
		priceFile    = flag.String("price-file", "btc-price.json", "keeps the last BTC price the feed gave, so that a restart while the feed does not answer goes on with it until it is 6 hours old (\"\": start without a price)")
		lightning    = flag.String("lightning", "none", "none | fake | phoenixd: where invoices come from (fake: unpayable invoices, settled with POST /api/fake/settle/<hash>)")
		phoenixURL   = flag.String("phoenixd-url", "http://127.0.0.1:9740", "phoenixd HTTP API")
		phoenixPass  = flag.String("phoenixd-password-file", "", "file holding phoenixd's http-password-limited-access")
		autoLiq      = flag.Int64("phoenixd-auto-liquidity", 0, "phoenixd's --auto-liquidity in sats, to tell beforehand whether a payment can be received (0: its default, 2000000; -1: off)")
		maxFeeCredit = flag.Int64("phoenixd-max-fee-credit", 0, "phoenixd's --max-fee-credit in sats (0: its default, 2.5% of the auto-liquidity)")
		maxMiningFee = flag.Int64("phoenixd-max-mining-fee", 0, "phoenixd's --max-mining-fee in sats (0: its default, 1% of the auto-liquidity)")
		fullEvery    = flag.Duration("full-alert-every", time.Hour, "the admin hears at most this often that invoices are refused because the lightning node cannot receive")
		invoices     = flag.String("invoices", "invoices.json", "open and recently paid invoices")
		inviteUSD    = flag.Float64("invite-usd", 0.5, "invoice amount in the NOTIFY invitation, in dollars")
		topupUSD     = flag.Float64("topup-usd", 1, "the top-up the pages suggest, in dollars")
		minSats      = flag.Int64("min-sats", 100, "smallest top-up")
		maxSats      = flag.Int64("max-sats", 1_000_000, "largest top-up")
		invExpiry    = flag.Duration("invoice-expiry", time.Hour, "invoice lifetime")
		invRate      = flag.Int("invoices-per-minute", 30, "cap on invoices the member page issues per minute")
		inviteRate   = flag.Int("invite-invoices-per-minute", 10, "cap on invoices in NOTIFY invitations per minute (they go to any key that AUTHs); past it the invitation carries only the pay link")
		relayIcon    = flag.String("icon", "", "URL of the relay's icon in NIP-11 and on its pages (empty: none)")
		relayURL     = flag.String("relay-url", "", "wss URL clients connect to, shown on the home page, e.g. wss://relay.example (empty: the host of each request)")
		contact      = flag.String("contact", "", "how to reach the operator, shown on the terms page and in NIP-11: an email address, an https URL or other text")
		socialImage  = flag.String("social-image", "", "URL of a 1200x630 image for link previews of the pages (empty: the icon)")
		publicURL    = flag.String("public-url", "", "https URL of this relay's web side, e.g. https://relay.example; sets -join-url to <url>/member")
		payersPath   = flag.String("payers", "payers", "lmdb directory remembering which key pays for each stored event")
		freeReads    = flag.Int("free-reads", 0, "members' reads in 7 days that make an old event free for its payer (0: as many as cover a week of its storage at -cost-stored and -cost-served; -1: never)")
		prefsPath    = flag.String("notify-prefs", "notify.json", "how each member wants to be notified")
		lowDays      = flag.Float64("low-days", 7, "warn a member whose balance lasts less than this many days at last week's use")
		smtpAddr     = flag.String("smtp-addr", "", "SMTP server host:port for email notifications (empty: email is not offered)")
		smtpUser     = flag.String("smtp-user", "", "SMTP user")
		smtpPass     = flag.String("smtp-password-file", "", "file holding the SMTP password")
		smtpFrom     = flag.String("smtp-from", "", "From address for email notifications")
	)
	flag.Float64Var(&capCfg.Level, "capacity-cpu", capCfg.Level, "CPU share that counts as capacity when strangers are already shed")
	flag.DurationVar(&capCfg.Window, "capacity-window", capCfg.Window, "how long members must hold the relay at -capacity-cpu")
	flag.DurationVar(&capCfg.Cooldown, "capacity-cooldown", capCfg.Cooldown, "how long new t1 signups stay closed after a trigger")
	estRelays := flag.String("estimate-relays", "wss://relay.primal.net,wss://nos.lol,wss://relay.damus.io", "public relays the pages' cost estimate reads a key's activity from, the first that answers; an aggregator first (\"\": no estimate is offered)")
	estPerMinute := flag.Int("estimates-per-minute", 10, "cost estimates looked up per minute; each is some thirty queries to -estimate-relays. Answers are kept for six hours")
	profileRelays := flag.String("profile-relays", "wss://relay.ditto.pub,wss://purplepag.es,wss://relay.primal.net,wss://nos.lol", "public relays that keep profiles (kind 0): the member page asks them, from the member's browser, for the names of the keys a member follows when it chooses whom its pool sponsors (\"\": the page shows the keys without names)")
	signerRelays := flag.String("signer-relays", "wss://relay.primal.net,wss://nos.lol", "public relays that carry remote signer messages (NIP-46, kind 24133) for anybody: the member page names them in the nostrconnect:// link it makes for a signer app, after this relay if -signer-messages is on (\"\": no such link, only a signer's bunker:// address)")
	listRelays := flag.String("list-relays", "wss://purplepag.es,wss://relay.damus.io,wss://nos.lol,wss://relay.primal.net", "public relays that keep relay lists (kind 10002): asked whether a member's list names this relay, which the member page and the message after a first payment say, and how many keys' lists do; needs -relay-url (\"\": not asked)")
	listPrivate := flag.Bool("list-relays-private", false, "for tests on one machine only: relays that somebody's relay list names may be at ws:// and at addresses of this machine and of private networks")
	tellEvery := flag.Duration("tell-sponsored-every", 0, "tell a key that members sponsor, when it signs in, who sponsors it and how to add the relay: about each new sponsor and each top-up of a sponsor, and one message per key in this time at most, as a NIP-17 DM from the relay's key; not to keys that paid here or whose relay list names the relay; needs -relay-url and -list-relays (0: nobody is told)")
	tellPerHour := flag.Int("tell-sponsored-per-hour", 60, "how many sponsored keys an hour are looked up for -tell-sponsored-every")
	tellRemind := flag.Duration("tell-sponsored-remind", 0, "remind a sponsored key that was told and has no news since, when it signs in this long after the last message; each further reminder waits twice as long (0: no reminders)")
	tellMaxReports := flag.Int("tell-sponsored-max-reports", 5, "pause the notes to sponsored keys while this many of the keys the relay wrote to have reported its key (kind 1984) or put it on their public mute list within 30 days, as -watch-every sees it, and tell the admin (0: never pause)")
	tellReminders := flag.Int("tell-sponsored-reminders", 3, "how many reminders in a row a sponsored key gets at most; a new sponsor or a sponsor's top-up starts the count again")
	toldPath := flag.String("told", "told.json", "which sponsored key was told of which sponsor, and when")
	remindEvery := flag.Duration("remind-list-every", 7*24*time.Hour, "remind a member that has a balance and whose relay list does not name the relay to add it, the way it chose to be notified and as a NIP-17 DM from the relay's key when it never chose: once in this time per key at most, the first time this long after its last payment; never a member that answered a reminder in private, reported or muted the relay's key or chose not to be notified; needs -relay-url and -list-relays (0: nobody is reminded)")
	remindMax := flag.Int("remind-list-max", 3, "how many reminders for -remind-list-every one member gets in all; a payment does not start the count again (0: no end)")
	remindPerPass := flag.Int("remind-list-per-pass", 5, "how many members are reminded for -remind-list-every in one pass at most")
	outEvery := flag.Duration("out-remind-every", 7*24*time.Hour, "remind a member whose balance ran out this long after the warning, and again as long after each reminder (0: never)")
	outMost := flag.Int("out-reminders", 4, "how many reminders for -out-remind-every one member gets after its balance ran out; a payment starts the count again")
	remindPass := flag.Duration("remind-list-pass", time.Hour, "how often a pass is made for -remind-list-every: the members that are due are looked up, at most four times as many as -remind-list-per-pass; the first pass comes two minutes after the start, or this long after it if that is less")
	remindedPath := flag.String("reminded", "reminded.json", "which member was reminded for -remind-list-every, and when")
	watchEvery := flag.Duration("watch-every", 15*time.Minute, "how often -watch-relays and this relay's own store are asked for what is sent to the relay's key: private messages, public replies, reports (kind 1984) and public mute lists that name it; what is new is logged (\"watch:\") and sent to the admin; needs -relay-key (0: nobody looks)")
	watchRelays := flag.String("watch-relays", "wss://nos.lol,wss://relay.primal.net,wss://offchain.pub,wss://relay.ditto.pub", "public relays asked for -watch-every: those the relay's key names as its inbox (kind 10050) and where people answer in public")
	watchState := flag.String("watch-state", "watch.json", "what -watch-every handled already and its counts, so that nothing is reported twice")
	answersPath := flag.String("answers", "answers.jsonl", "the private answers of keys the relay wrote to, for the admin to look into, one JSON object a line; `file`.done says which are dealt with (empty: not kept)")
	watchAlertEvery := flag.Duration("watch-alert-every", time.Hour, "the admin gets at most one message in this time about what -watch-every found; what is new meanwhile goes out together")
	funnelEvery := flag.Duration("funnel-every", time.Hour, "how often the \"funnel:\" line is logged, after a first one a minute after the start: page views, invoices, payments and relay lists since the start")
	memberIPs := flag.String("member-ips", "", "file kept up to date with the addresses members are signed in from, or were until -member-ips-keep ago, one per line (IPv6 as its /64): for a firewall that lets those open more connections than strangers. Members pay for each connection (\"\": not written)")
	memberIPsKeep := flag.Duration("member-ips-keep", 10*time.Minute, "how long an address stays in -member-ips after its last member connection")
	proxies := flag.String("trusted-proxies", "", "comma-separated peer IPs whose X-Forwarded-For is trusted (the edge proxy)")
	flag.Parse()
	if u := *relayURL; u != "" && !strings.HasPrefix(u, "wss://") && !strings.HasPrefix(u, "ws://") {
		log.Fatalf("-relay-url must start with wss:// or ws://")
	}
	if *publicURL != "" && cfg.JoinURL == "" {
		cfg.JoinURL = strings.TrimSuffix(*publicURL, "/") + "/member"
	}
	if *proxies != "" {
		cfg.TrustedProxies = strings.Split(*proxies, ",")
	}

	relay := khatru.NewRelay()
	relay.Info.Name = "pay-first relay"
	if *relayName != "this relay" {
		relay.Info.Name = *relayName
	}
	relay.Info.Icon = *relayIcon
	if u := strings.TrimSuffix(*relayURL, "/"); u != "" {
		// an AUTH must be signed for this relay, not for whatever host the
		// request names: a key counts as proved by it
		relay.ServiceURL = "http" + strings.TrimPrefix(u, "ws")
	}
	relay.Info.Contact = *contact
	db := &lmdb.LMDBBackend{Path: *dbPath}
	os.MkdirAll(db.Path, 0o755)
	if err := db.Init(); err != nil {
		log.Fatal(err)
	}
	relay.UseEventstore(db, cfg.PageSize)

	handler := http.Handler(relay)
	var site *web.Server // the home and member pages; nil without lightning
	// funnelLine, when set, is the log line that counts how many get how
	// far from a page or an invitation to using the relay.
	var funnelLine func(ctx context.Context) string
	// -sponsor-offer-ends: the day as the pages name it, and the moment the
	// ledger ends the offer. Read whatever else is set, so that a mistyped
	// day never goes unnoticed.
	offerDay, offerUntil, err := offerEnd(*offerEnds)
	if err != nil {
		log.Fatalf("-sponsor-offer-ends: %v", err)
	}
	if !offerDay.IsZero() && (*noGate || !*billingOn) {
		log.Fatalf("-sponsor-offer-ends needs billing: without it there are no sponsor pools")
	}
	// -next-markup and its day, read the same way
	priceDay, priceFrom, err := offerEnd(*nextFrom)
	if err != nil {
		log.Fatalf("-next-markup-from: %v", err)
	}
	// written so that NaN fails too
	if (*nextMarkup != 0) != !priceDay.IsZero() || !(*nextMarkup >= 0) || math.IsInf(*nextMarkup, 0) {
		log.Fatalf("-next-markup and -next-markup-from go together: a markup above 0 and the day it holds from")
	}
	if !priceDay.IsZero() && (*noGate || !*billingOn) {
		log.Fatalf("-next-markup needs billing: without it nothing is charged")
	}
	if !*noGate {
		file := &gate.FileMembers{Path: *allowFile}
		var members gate.Members = file
		var ledger *billing.Ledger
		rate := &billing.Rate{Fixed: *btcFixed, URL: *priceFeed, Path: *priceFile}
		if *billingOn {
			// before anything asks for a price: the first fetch takes a moment
			if err := rate.Load(priceStale); err != nil {
				log.Printf("btc price: starting without the kept one: %v", err)
			} else if p := rate.USD(); p > 0 && *btcFixed == 0 {
				log.Printf("btc price: $%.0f kept from before the restart, until the feed answers", p)
			}
			go rate.Run(context.Background(), 10*time.Minute, priceStale)
			ledger = billing.NewLedger(prices)
			ledger.LowDays = *lowDays
			// written so that NaN fails too
			if !(*poolShare >= 0 && *poolShare < 1) || !(*maxDraw >= 0 && *maxDraw <= 1) || (*poolShare > 0 && *maxDraw == 0) {
				log.Fatalf("-sponsor-share must be in [0, 1) and -sponsor-max-draw in (0, 1]")
			}
			ledger.Share, ledger.MaxDraw = *poolShare, *maxDraw
			if *poolLife != 0 && *poolLife < time.Second {
				log.Fatalf("-sponsor-pool-life must be 0 or a second at least")
			}
			ledger.PoolLife, ledger.PoolRenews, ledger.EvenSplit = *poolLife, *poolRenews, *evenSplit
			if !offerDay.IsZero() && (*poolLife == 0 || !*poolRenews) {
				log.Fatalf("-sponsor-offer-ends needs -sponsor-pool-life and -sponsor-pool-renews: without them there is no offer to end")
			}
			if ledger.RenewsUntil = offerUntil; !offerDay.IsZero() {
				log.Print(offerLine(offerUntil, time.Now()))
			}
			if ledger.NextMarkup, ledger.NextFrom = *nextMarkup, priceFrom; !priceDay.IsZero() {
				log.Print(priceLine(prices.Markup, *nextMarkup, priceFrom, time.Now()))
			}
			if err := ledger.Load(*ledgerPath); err != nil {
				log.Fatalf("ledger: %v", err) // never start over an unreadable ledger: it would be overwritten
			}
			members = ledger
		}
		listed := &gate.Listed{Inner: members, White: &gate.KeyList{Path: *whiteFile}, Black: &gate.KeyList{Path: *blackFile}}
		members = listed
		purge := &gate.KeyList{Path: *purgeFile}
		reload := func() {
			for _, l := range []*gate.KeyList{listed.White, listed.Black, purge} {
				if n, err := l.Reload(); err != nil {
					log.Printf("%s: %v (keeping %d)", l.Path, err, n)
				}
			}
			n, err := file.Reload()
			if err != nil {
				log.Printf("members: %v (keeping %d)", err, n)
			} else {
				log.Printf("members: %d", n)
			}
			if ledger != nil {
				sp, err := billing.LoadSponsors(*sponsorPath)
				if err != nil && !os.IsNotExist(err) {
					log.Printf("sponsors: %v (keeping the old ones)", err)
					return
				}
				// which of them sponsor by a list of their own is in the job's
				// report, written right after the sponsors: read here, with them,
				// so that both are of the same run, or the report of the run before
				var listed map[nostr.PubKey]bool
				if *poolsPath != "" {
					if listed, err = trust.LoadListed(*poolsPath); err != nil {
						log.Printf("sponsors: %v (keeping the old ones)", err)
						return
					}
				}
				ledger.SetSponsoring(sp, listed)
			}
		}
		reload()

		load := &gate.Load{On: *strainOn, Off: *strainOff, CPUOn: *cpuOn, CPUOff: *cpuOff, Cooldown: *cooldown, MaxCooldown: *maxCool}
		switch *strangers {
		case "on":
			load.Force(-1)
		case "off":
			load.Force(1)
			cfg.StrangerConns, cfg.StrangerMax = 0, 0 // no allotment at all
		case "auto":
		default:
			log.Fatalf("-strangers must be auto, on or off")
		}
		threshold := *freeReads
		if threshold == 0 {
			threshold = prices.FreeReads(payers.Days)
		}
		if threshold <= 0 {
			cfg.ReadAge = 0
		}
		g := gate.New(cfg, members, load)
		g.Store = db
		capDet, err := capacity.New(capCfg, *capState, g.MemberConns)
		if err != nil {
			log.Fatal(err)
		}
		var admin *nostr.PubKey
		var relaySK nostr.SecretKey
		haveKey := false
		if *relayKey != "" {
			b, err := os.ReadFile(*relayKey)
			if err != nil {
				log.Fatalf("-relay-key: %v", err)
			}
			if relaySK, err = nostr.SecretKeyFromHex(strings.TrimSpace(string(b))); err != nil {
				log.Fatalf("-relay-key: %v", err)
			}
			haveKey = true
			self := relaySK.Public()
			listed.Self = &self
		}
		if *adminNpub != "" {
			pk, err := parseNpub(*adminNpub)
			if err != nil {
				log.Fatalf("-admin-npub: %v", err)
			}
			if !haveKey {
				log.Fatalf("-relay-key is needed with -admin-npub")
			}
			admin = &pk
		}
		// the admin's copy is also kept here, where the admin can read it
		// after AUTH like any gift wrap
		tellAdmin := func(text string) bool {
			if admin == nil {
				return false
			}
			return dmAdmin(relaySK, *admin, strings.Split(*lookup, ","), strings.Split(*dmFallback, ","), func(e nostr.Event) {
				if err := db.SaveEvent(e); err == nil {
					relay.BroadcastEvent(e)
				}
			}, text)
		}
		// profileName is what a key calls itself: its profile (kind 0) in
		// the relay's own store, else on the lookup relays; "" when it has
		// none or ctx ends first. Whoever shows it cleans it.
		namePool := nostr.NewPool()
		profileName := func(ctx context.Context, pk nostr.PubKey) string {
			f := nostr.Filter{Kinds: []nostr.Kind{0}, Authors: []nostr.PubKey{pk}, Limit: 1}
			for e := range db.QueryEvents(f, 1) {
				if n := pay.ProfileName(e); n != "" {
					return n
				}
			}
			if re := namePool.QuerySingle(ctx, strings.Split(*lookup, ","), f, nostr.SubscriptionOptions{}); re != nil {
				return pay.ProfileName(re.Event)
			}
			return ""
		}
		// watcher reads what comes back to the relay's key; nil when it has
		// no key or nobody is to look. Hooks are set before it runs.
		var watcher *watch.Watcher
		if haveKey {
			// The relay's own store is not asked: a member may store events
			// of many megabytes that name the key, and reading those every
			// pass is not worth what they could say. Whoever answers the
			// relay's key in public or in private does it on other relays too.
			watcher = newWatcher(relaySK, *watchRelays, *watchState, *watchEvery, *watchAlertEvery, nil,
				func(text string) { tellAdmin(*relayName + ": " + text) })
			if watcher != nil {
				// the admin reads names, not npubs. This asks the store for
				// one profile by its author, which is bounded.
				watcher.Name = profileName
			}
		}
		// SIGUSR1 sends the admin a test message, to check that alerts
		// arrive. It is caught without an admin too: unhandled it would end
		// the process.
		usr1 := make(chan os.Signal, 1)
		signal.Notify(usr1, syscall.SIGUSR1)
		go func() {
			for range usr1 {
				if admin == nil {
					log.Printf("SIGUSR1: no -admin-npub to send a test message to")
					continue
				}
				tellAdmin(fmt.Sprintf("This is a test of %s's alerts to its admin, sent on SIGUSR1. Nothing is wrong.", *relayName))
			}
		}()
		capDet.Alert = func(s capacity.Snapshot) {
			msg := s.Message(*relayName)
			log.Printf("capacity: %s", msg)
			if admin != nil {
				tellAdmin(msg)
			}
		}
		if ledger != nil {
			g.Meter = gate.FreeMeter{Inner: ledger, Free: listed.Free}
			px, err := payers.Open(*payersPath)
			if err != nil {
				log.Fatalf("payers: %v", err)
			}
			g.Payers = px
			px.ReadAge = cfg.ReadAge
			// flushMu keeps the free flags, the ledger and its save in step (see roll)
			var flushMu sync.Mutex
			if threshold > 0 {
				log.Printf("billing: events stored over %v ago are free for their payer after %d member reads in %d days", cfg.ReadAge, threshold, payers.Days)
			}
			if *publicPath != "" {
				if !(*publicMaxDay >= 0 && *publicMaxDay <= 1e6) {
					log.Fatalf("-public-max-day-usd must be from 0 to 1000000")
				}
				pubCfg.MaxDay = billing.FromUSD(*publicMaxDay)
				pubCfg.Limit = cfg.PageSize
				pub := &gate.Public{Cfg: pubCfg, Path: *publicPath,
					Price: ledger.PriceNow,
					// a whitelisted key is never billed, so it has nothing to pay public reads with
					Funded: func(pk nostr.PubKey) bool { return ledger.Funded(pk) && !listed.Banned(pk) && !listed.Free(pk) }}
				if err := pub.Load(); err != nil {
					log.Fatalf("public reads: %v", err)
				}
				g.Public = pub
			}
			iv := &billing.Inviter{Ledger: ledger, Relay: *relayName, JoinURL: cfg.JoinURL, Every: *inviteEvery, Closed: capDet.SignupsClosed}
			g.Invite = iv.Text

			nt := &notify.Notifier{Path: *prefsPath, SK: relaySK, Relay: *relayName,
				Lookup: strings.Split(*lookup, ","), Fallback: strings.Split(*dmFallback, ",")}
			if !haveKey {
				nt.SK = nostr.Generate() // DMs still work, from a key that changes per run
				log.Printf("notify: no -relay-key, DMs come from a throwaway key")
			}
			nt.Local = func(e nostr.Event) {
				if err := db.SaveEvent(e); err == nil {
					relay.BroadcastEvent(e)
				}
			}
			if *smtpAddr != "" {
				pw := ""
				if *smtpPass != "" {
					b, err := os.ReadFile(*smtpPass)
					if err != nil {
						log.Fatalf("-smtp-password-file: %v", err)
					}
					pw = strings.TrimSpace(string(b))
				}
				nt.Mail = &notify.SMTP{Addr: *smtpAddr, User: *smtpUser, Password: pw, From: *smtpFrom}
			}
			if err := nt.Load(); err != nil {
				log.Fatalf("notify prefs: %v", err)
			}
			ledger.Warn = func(pk nostr.PubKey, state string, a billing.Account) {
				days, why := warnDays(ledger, a, time.Now(), priceDay)
				nt.Send(pk, warnSubject(*relayName, state), warnText(*relayName, cfg.JoinURL, pk, state, a, days, why, unpaidRule(*unpaidKeep)))
			}
			// warnings sent before they pointed to the member page's tools
			// go out once more, with them
			go func() {
				time.Sleep(time.Minute)
				for _, o := range ledger.Unlinked(*outEvery, *outMost) {
					log.Printf("notify %s: balance warning %q once more, with the member page", o.Key.Hex(), o.Account.Warned)
					ledger.Warn(o.Key, o.Account.Warned, o.Account)
				}
			}()
			if *outEvery > 0 && *outMost > 0 {
				go func() {
					for range time.Tick(10 * time.Minute) {
						for _, o := range ledger.DueOut(time.Now(), *outEvery, *outMost) {
							log.Printf("notify %s: balance still empty, reminder %d of %d", o.Key.Hex(), o.N, *outMost)
							nt.Send(o.Key, outSubject(*relayName), outText(*relayName, cfg.JoinURL, o.Key, o.Account, o.N, *outMost, *outEvery, *unpaidKeep, time.Now()))
						}
					}
				}()
			}

			var backend pay.Backend
			var fake *pay.Fake
			switch *lightning {
			case "none":
			case "fake":
				fake = &pay.Fake{}
				backend = fake
			case "phoenixd":
				b, err := os.ReadFile(*phoenixPass)
				if err != nil {
					log.Fatalf("-phoenixd-password-file: %v", err)
				}
				backend = &pay.Phoenixd{URL: *phoenixURL, Password: strings.TrimSpace(string(b)),
					Liquidity: pay.Liquidity{Auto: *autoLiq, MaxFeeCredit: *maxFeeCredit, MaxMiningFee: *maxMiningFee}}
			default:
				log.Fatalf("-lightning must be none, fake or phoenixd")
			}
			if backend != nil {
				book := &pay.Book{Backend: backend, Ledger: ledger, Path: *invoices, Relay: *relayName,
					MinSats: *minSats, MaxSats: *maxSats, Expiry: *invExpiry, PerMinute: *invRate, InvitePerMinute: *inviteRate,
					Closed: capDet.SignupsClosed, BTCUSD: rate.USD}
				book.Commit = func() error { return ledger.Save(*ledgerPath) }
				book.Name = profileName
				// finder looks relay lists up; nil when the relay does not
				// know its own address or has no relays to ask
				var finder *relaylist.Finder
				if *relayURL != "" && *listRelays != "" {
					finder = &relaylist.Finder{Relay: listAddress(*relayURL), Lookup: strings.Split(*listRelays, ","),
						Local: func(f nostr.Filter) iter.Seq[nostr.Event] { return db.QueryEvents(f, 500) }, Private: *listPrivate}
					if *listPrivate {
						log.Printf("WARNING: -list-relays-private is set: relays named in anybody's relay list are connected to at any address, also on this machine. For tests only.")
					}
				}
				// teller writes to sponsored keys; nil when that is off
				var teller *notify.Teller
				if finder != nil && *tellEvery > 0 {
					nt.Publish = func(ctx context.Context, relays []string, e nostr.Event) (int, int) {
						took, unsure := finder.Send(ctx, relays, e, 8)
						return len(took), unsure
					}
					note := &sponsorNote{Relay: *relayName, Address: finder.Relay, Every: *tellEvery,
						Home: "http" + strings.TrimPrefix(strings.TrimSuffix(nostr.NormalizeURL(*relayURL), "/"), "ws"),
						Find: finder.Find, Tell: nt.Tell,
						Room: func(pk nostr.PubKey) int64 { _, room := ledger.SponsorsOf(pk); return room }}
					teller = &notify.Teller{Path: *toldPath, Every: *tellEvery, PerHour: *tellPerHour,
						Remind: *tellRemind, Reminders: *tellReminders,
						PutIn: ledger.PutIn,
						// a key that paid knows the relay, and one that wants no messages gets none
						// nor one that reported the relay's key or mutes it
						Skip: func(pk nostr.PubKey) bool {
							return ledger.Paid(pk) || nt.Refuses(pk) || (watcher != nil && watcher.Against(pk))
						},
						Sponsors: func(pk nostr.PubKey) []nostr.PubKey { sp, _ := ledger.SponsorsOf(pk); return sp },
						Send:     note.send}
					if err := teller.Load(); err != nil {
						log.Fatalf("-told: %v", err)
					}
					if watcher != nil {
						// what comes back decides who is written to: a key
						// that answers in private, reports or mutes hears
						// no more, and too many of those pause it all
						note.Stop = true
						watcher.Told = teller.Wrote
						stop := func(from nostr.PubKey, why string) {
							if fresh, err := teller.Stop(from); err != nil {
								log.Printf("tell %s: %s, but that could not be written down: %v", from.Hex(), why, err)
							} else if fresh {
								log.Printf("tell %s: %s: no more notes to it", from.Hex(), why)
							}
						}
						watcher.OnPrivate = func(from nostr.PubKey, text string) {
							// only from a key that got a note: strangers
							// write to the relay's key too, mostly spam.
							// Whatever it says ends the notes: an answer
							// that is not the word "stop" is seldom a wish
							// for more of them, and the admin reads it
							if teller.Wrote(from) {
								stop(from, "it answered in private")
							}
						}
						// only for a key that got a note, like the stop
						// word: anybody can sign a report. One that was
						// never written to stays unwritten through Skip.
						watcher.OnReport = func(from nostr.PubKey) {
							if teller.Wrote(from) {
								stop(from, "it reported or muted the relay's key")
							}
						}
						if *tellMaxReports > 0 {
							teller.Hold = reportBrake(*tellMaxReports, billing.Period, watcher.Reported, time.Now,
								func(text string) { tellAdmin(*relayName + ": " + text) })
						}
					}
					g.Sponsored = teller.SignedIn
				}
				// reminder writes to paying members whose relay list lacks
				// the relay; nil when that is off
				var reminder *notify.Reminder
				if finder != nil && *remindEvery > 0 {
					var hold func() bool
					if teller != nil {
						hold = teller.Hold // too many reports pause these too
					}
					var err error
					reminder, err = newReminder(*remindedPath, *remindEvery, *remindPerPass,
						&listReminder{Relay: *relayName, Address: finder.Relay, JoinURL: cfg.JoinURL, Every: *remindEvery, Max: *remindMax, Find: finder.Find, Greet: nt.Greet},
						&notify.Reminder{Members: ledger.FundedKeys, Max: *remindMax, Looks: 4 * *remindPerPass}, watcher,
						func(pk nostr.PubKey) bool { return nt.Refuses(pk) || listed.Banned(pk) }, hold)
					if err != nil {
						log.Fatalf("-reminded: %v", err)
					}
					// the first pass a while after the start, when the
					// lookup relays have been seen to answer
					pass := max(*remindPass, time.Second)
					go reminder.Run(context.Background(), min(2*time.Minute, pass), pass)
				}
				// what a key the relay wrote to answers in private ended
				// its notes: it is kept until somebody has looked into it
				if *answersPath != "" {
					keepAnswers(watcher, &answerLog{Path: *answersPath, Name: profileName})
				}
				var firstPayments, greeted atomic.Int64
				book.Paid = func(pk nostr.PubKey, sats, value int64) {
					g.Readmit() // the payer's client may be connected and refused: let it in now
					a, _ := ledger.Account(pk)
					first := len(a.Invoices) <= 1
					if first {
						firstPayments.Add(1)
					}
					go func() { // the lookup takes seconds, and whoever settled the invoice does not wait for it
						subject, text := *relayName+": payment received", receiptText(*relayName, sats, value)+storedLink(cfg.JoinURL, pk)
						hint := false
						if finder != nil {
							ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
							f := finder.Find(ctx, pk)
							cancel()
							// only when the lookup relays answered: if they are
							// down, members that did add the relay are not told to
							hint = f.Looked && !f.Uses()
						}
						if hint {
							text += "\n\n" + addHint(finder.Relay, cfg.JoinURL)
						}
						// a first payment that leaves that step open is worth
						// a message also to a member that never chose one
						if !first || !hint {
							nt.Send(pk, subject, text)
						} else if nt.Greet(pk, subject, text) {
							greeted.Add(1)
						}
					}()
				}
				var fullMu sync.Mutex
				var fullAt time.Time
				fullMore := 0 // refused since the last alert
				book.Full = func(sats int64, why string) {
					log.Printf("pay: no invoice for %d sats: %s", sats, why)
					fullMu.Lock()
					if time.Since(fullAt) < *fullEvery {
						fullMore++
						fullMu.Unlock()
						return
					}
					more := fullMore
					fullAt, fullMore = time.Now(), 0
					fullMu.Unlock()
					go func() {
						if admin == nil || tellAdmin(fullText(*relayName, sats, why, more, *fullEvery)) {
							return
						}
						// no relay took it: the next refusal after a few minutes tries
						// again, instead of an hour passing with nothing said
						fullMu.Lock()
						fullAt = time.Now().Add(5*time.Minute - *fullEvery)
						fullMore += more + 1
						fullMu.Unlock()
					}()
				}
				if err := book.Load(); err != nil {
					log.Fatalf("invoices: %v", err)
				}
				go book.Run(context.Background(), 30*time.Second)
				iv.Invoice = func(pk nostr.PubKey) (string, error) {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					// an invoice asks for sats and credits dollars: none while
					// the BTC price is not known
					value := billing.FromUSD(*inviteUSD)
					sats := billing.Sats(value, rate.USD())
					if sats <= 0 {
						return "", fmt.Errorf("no BTC price")
					}
					inv, err := book.InviteInvoice(ctx, pk, sats, value)
					return inv.Bolt11, err
				}
				site = &web.Server{Book: book, Ledger: ledger, Notifier: nt, BTCUSD: rate.USD, Name: *relayName,
					DefaultUSD: *topupUSD, Fake: fake, Email: nt.Mail != nil, PublicURL: *publicURL,
					ClientIP: func(r *http.Request) string { return gate.AddrKey(g.ClientIP(r)) }}
				if finder != nil {
					site.Lists = &web.Lists{Finder: finder}
				}
				funnelLine = func(ctx context.Context) string {
					st := &book.Stats
					line := fmt.Sprintf("funnel: %s; invitations sent=%d; invoices handed out: page=%d invitation=%d; paid: page=%d (%d sats) invitation=%d (%d sats), first payments=%d, greetings sent=%d",
						site.Funnel.Line(), g.Stats.Notified.Load(), st.Asked[0].Load(), st.Asked[1].Load(),
						st.Paid[0].Load(), st.PaidSats[0].Load(), st.Paid[1].Load(), st.PaidSats[1].Load(), firstPayments.Load(), greeted.Load())
					if teller != nil {
						line += fmt.Sprintf(", notes to sponsored keys=%d (reminders %d), keys that stopped them=%d", teller.Told(), teller.Reminded(), teller.Stopped())
					}
					if reminder != nil {
						line += fmt.Sprintf(", list reminders sent=%d, keys that stopped them=%d", reminder.Sent(), reminder.Stopped())
					}
					if watcher != nil {
						line += "; sent to the relay's key: " + watcher.Line()
					}
					if finder != nil && ctx != nil {
						if n, ok := finder.Count(ctx); ok {
							line += fmt.Sprintf("; keys whose relay list names %s: %d", finder.Relay, n)
						} else {
							line += "; keys whose relay list names " + finder.Relay + ": no relay answered"
						}
					}
					return line
				}
				if *poolsPath != "" {
					site.Pools = (&trust.PoolsFile{Path: *poolsPath}).Get
				}
				if *ownPath != "" && ledger.Share > 0 {
					// a file that cannot be read does not keep the relay down: the
					// page offers no lists until it is repaired, and the trust job
					// stops at the same file, so nobody's sponsoring changes meanwhile
					if own, err := trust.OpenOwn(*ownPath); err != nil {
						log.Printf("SPONSORED LISTS OFF: %v. Members cannot see or change their lists, and the trust job writes nothing new, until the file is repaired or moved away", err)
					} else {
						site.Own = own
						ledger.SetListed(own.Listed)
						if *followsPath != "" {
							site.Follows = (&trust.ListsFile{Path: *followsPath}).Get
						}
					}
				}
				site.Public = g.Public
				if *estRelays != "" {
					src := estimate.Source{Relays: strings.Split(*estRelays, ","), Pool: nostr.NewPool(),
						Local: func(f nostr.Filter) iter.Seq[nostr.Event] { return db.QueryEvents(f, 3000) }}
					site.Estimates = &web.Estimator{Lookup: src.Estimate, PerMinute: *estPerMinute,
						ClientIP: func(r *http.Request) string { return gate.AddrKey(g.ClientIP(r)) }}
				}
				site.Tiers = &web.Tiers{Tier: members.Tier, Keys: g.TierKeys, Payer: px.Payer, Started: time.Now(),
					Query: func(_ context.Context, f nostr.Filter) iter.Seq[nostr.Event] { return db.QueryEvents(f, 500) },
					Count: func(f nostr.Filter) int { n, _ := db.CountEvents(f); return int(n) }}
				site.Stored = &storedBook{Payers: px, Query: db.QueryEvents, Remove: g.Remove, Unstored: g.Meter.Unstored, Lock: &flushMu, Keep: *unpaidKeep}
				site.Register(relay.Router())
			}
			// roll decides which old events their readers carry. It runs with
			// the ledger flush under one lock, so the ledger is saved right
			// after the free flags change and SIGTERM cannot land in between.
			// A crash in that moment can still leave one event billed wrong.
			// With the waiver off (threshold 0) it bills every free event again.
			lastRoll := time.Time{}
			roll := func() {
				if err := px.Flush(time.Now()); err != nil {
					log.Printf("reads: flush: %v", err)
				}
				if time.Since(lastRoll) < time.Hour {
					return
				}
				lastRoll = time.Now()
				changes, free, err := px.Roll(time.Now(), max(threshold, 0))
				if err != nil {
					log.Printf("reads: roll: %v", err)
					return
				}
				freed := 0
				for _, c := range changes {
					if c.Free {
						ledger.Unstored(c.Payer, c.Size)
						freed++
					} else {
						ledger.Stored(c.Payer, c.Size)
					}
				}
				if free > 0 || len(changes) > 0 {
					log.Printf("reads: %d events free for their payers (%d newly free, %d billed again)", free, freed, len(changes)-freed)
				}
			}
			flush := func() {
				flushMu.Lock()
				defer flushMu.Unlock()
				roll()
				var charged, unpaid int64
				charges := ledger.Flush()
				unfunded := map[nostr.PubKey]bool{}
				for _, c := range charges {
					charged += c.Amount
					unpaid += c.Unpaid
					if c.Unpaid > 0 {
						unfunded[c.Key] = true
					}
				}
				closed := g.Unfunded(unfunded)
				if len(charges) > 0 {
					log.Printf("billing: %d keys charged $%.9f ($%.9f unpaid, %d connections closed for it)", len(charges), billing.USD(charged), billing.USD(unpaid), closed)
				}
				if err := ledger.Save(*ledgerPath); err != nil {
					log.Printf("billing: save ledger: %v", err)
				}
				if g.Public != nil {
					if err := g.Public.Save(); err != nil {
						log.Printf("public reads: save: %v", err)
					}
				}
			}
			go func() {
				for range time.Tick(*flushEvery) {
					flush()
				}
			}()
			// what nobody pays for and nobody wants goes, and what the
			// operator calls spam
			sw := newSweeper(*unpaidKeep, *unpaidKeepS, ledger, listed, purge, px, g, db)
			sw.Tell = func(text string) { go tellAdmin(*relayName + ": " + text) }
			if *unpaidKeep > 0 || *unpaidKeepS > 0 {
				log.Printf("unpaid: events of a key nobody pays for are removed after %v (%v for a key that never paid) unless somebody asked for them in that time", *unpaidKeep, *unpaidKeepS)
			}
			go func() {
				var last time.Time
				lastPurge := ""
				for range time.Tick(min(time.Minute, max(*unpaidEvery, time.Second))) {
					// the purge list is acted on within a minute of its
					// change, the rest every -unpaid-every
					sig := fmt.Sprint(sw.Purge())
					full := time.Since(last) >= *unpaidEvery
					if !full && sig == lastPurge {
						continue
					}
					lastPurge = sig
					if !full {
						(&sweeper{Purge: sw.Purge, Flush: sw.Flush, Unwanted: sw.Unwanted, Remove: sw.Remove, Now: sw.Now, Tell: sw.Tell}).pass() // only the purge list
						continue
					}
					last = time.Now()
					sw.pass()
					if *unpaidKeep > 0 || *unpaidKeepS > 0 {
						log.Print(sw.standing(time.Now()))
					}
				}
			}()
			term := make(chan os.Signal, 1)
			signal.Notify(term, syscall.SIGTERM, os.Interrupt)
			go func() {
				<-term
				flush()
				log.Printf("billing: ledger saved, exiting")
				if funnelLine != nil {
					log.Print(funnelLine(nil)) // the counts start over with the next process
				}
				os.Exit(0)
			}()
		}
		if *lanePath != "" {
			g.Lane = &gate.Lane{Cfg: laneCfg, Path: *lanePath}
			if err := g.Lane.Load(); err != nil {
				log.Fatalf("lane: %v", err)
			}
			go func() {
				for ; ; time.Sleep(time.Hour) {
					g.Lane.Sweep(time.Now(), members.Tier, db.DeleteEvent)
				}
			}()
		}
		if *signerMsgs {
			g.Signers = &gate.Signers{Cfg: signerCfg}
			go func() {
				for range time.Tick(time.Hour) {
					st := &g.Signers.Stats
					log.Printf("signer messages: carried=%d, for no member's signer=%d, refused big=%d ip-cap=%d member-cap=%d ip-share=%d",
						st.Carried.Load(), st.NoSigner.Load(), st.Big.Load(), st.IPCap.Load(), st.MemberCap.Load(), st.ShareCap.Load())
				}
			}()
		}
		g.Install(relay)
		handler = g.Handler(relay)
		go load.Run(250*time.Millisecond, nil)
		go func() {
			share := gate.CPUShare()
			for range time.Tick(5 * time.Second) {
				cpu := share()
				capDet.Sample(time.Now(), cpu, g.StrangerLimit())
				switch *strangers {
				case "on":
					cpu = 0
				case "off":
					cpu = 1
				}
				was, used := g.StrangerLimit(), g.StrangerConns()
				g.Step(cpu)
				if now := g.StrangerLimit(); now != was {
					log.Printf("allotment %d -> %d (cpu %.0f%%, strangers %d)", was, now, 100*cpu, used)
				}
			}
		}()

		if *memberIPs != "" {
			go func() {
				// written when it changes, and every few minutes anyway: the
				// firewall forgets entries it is not told again
				var last string
				var at time.Time
				for ; ; time.Sleep(5 * time.Second) {
					list := strings.Join(g.MemberAddrs(time.Now(), *memberIPsKeep), "\n")
					if list == last && time.Since(at) < 4*time.Minute {
						continue
					}
					out := list
					if out != "" {
						out += "\n"
					}
					if err := billing.WriteAtomic(*memberIPs, []byte(out)); err != nil {
						log.Printf("member-ips: %v", err)
						continue
					}
					last, at = list, time.Now()
				}
			}()
		}

		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		go func() {
			tick := time.NewTicker(time.Minute)
			for {
				select {
				case <-tick.C:
					g.ResetStrikes()
				case <-hup:
				}
				reload()
				// keys a payer began to follow are members from here on
				if n := g.Readmit(); n > 0 {
					log.Printf("members: closed %d connections refused before their key became a member, to let them back in", n)
				}
			}
		}()
		go func() {
			for range time.Tick(5 * time.Second) {
				s := &g.Stats
				pp, pc := load.Peaks()
				waiting, keys, wait := g.WriteLine()
				log.Printf("strained=%v peak-p99=%v peak-cpu=%.0f%% strangers=%d/%d admitted=%d reads=%d full=%d shed=%d dropped=%d timeout=%d banned=%d writes-refused=%d writes-waiting=%d/%d-keys peak-write-wait=%v",
					load.Strained(), pp, 100*pc, g.StrangerConns(), g.StrangerLimit(), s.Admitted.Load(), s.StrangerReads.Load(), s.StrangerFull.Load(),
					s.Shed.Load(), s.Dropped.Load(), s.Timeout.Load(), s.Banned.Load(), s.WriteRefused.Load(), waiting, keys, wait.Round(time.Millisecond))
			}
		}()
		go func() {
			for range time.Tick(time.Hour) {
				if g.Lane == nil {
					return
				}
				l := &g.Lane.Stats
				log.Printf("lane: accepted=%d refused kind=%d long=%d links=%d tags=%d no-member=%d mentions=%d dup=%d key-cap=%d member-cap=%d ip-cap=%d total-cap=%d strained=%d; swept deleted=%d kept=%d; claimed by members=%d",
					l.Accepted.Load(), l.Kind.Load(), l.Long.Load(), l.Links.Load(), l.Tags.Load(), l.NoMember.Load(), l.Mentions.Load(), l.Dup.Load(),
					l.KeyCap.Load(), l.MemberCap.Load(), l.IPCap.Load(), l.TotalCap.Load(), l.Strained.Load(), l.Deleted.Load(), l.Kept.Load(), l.Claimed.Load())
				if k := l.KindsText(20); k != "" {
					log.Printf("lane: refused by kind: %s", k)
				}
			}
		}()

		if watcher != nil {
			go watcher.Run(context.Background())
		}
		go func() {
			if funnelLine == nil {
				return
			}
			// the first one a minute after the start: it shows that the
			// lookups work, and how many keys' relay lists name the relay
			every := max(*funnelEvery, time.Second)
			for time.Sleep(min(every, time.Minute)); ; time.Sleep(every) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				log.Print(funnelLine(ctx))
				cancel()
			}
		}()

		go func() {
			for range time.Tick(time.Hour) {
				if g.Public == nil {
					return
				}
				p := &g.Public.Stats
				log.Printf("public reads: connections=%d (open now %d) queries=%d events=%d live=%d; turned to visitors: budget=%d address-share=%d no-place=%d idle=%d",
					p.Conns.Load(), g.PublicConns(), p.Queries.Load(), p.Events.Load(), p.Live.Load(), p.NoBudget.Load(), p.NoShare.Load(), p.Full.Load(), p.Idle.Load())
			}
		}()

		relay.Info.Limitation = &nip11.RelayLimitationDocument{
			AuthRequired:     false, // strangers may read while the relay is calm
			PaymentRequired:  true,
			RestrictedWrites: true,
			DefaultLimit:     cfg.PageSize,              // members may ask for more, or -1 for everything, and pay for it
			MaxMessageLength: int(relay.MaxMessageSize), // T1 members may send up to -t1-message-size after AUTH
		}
		relay.Info.Description = fmt.Sprintf("Paying members may send events up to %d MB after AUTH.", cfg.T1MessageSize/1_000_000)
		if ledger != nil && ledger.Share > 0 {
			relay.Info.Description = fmt.Sprintf("Paying members may send events up to %d MB after AUTH, the keys they sponsor up to %d kB.", cfg.T1MessageSize/1_000_000, relay.MaxMessageSize/1000)
		}
		if g.Lane != nil {
			relay.Info.Description += fmt.Sprintf(" Non-members may post short replies to members: kind 1, or kind 1111 in a kind 1 thread, at most %d characters, no links, mentioning a member; they are deleted after %s.", laneCfg.MaxChars, web.Span(laneCfg.Keep))
		}
		if g.Signers != nil {
			relay.Info.Description += " A member's remote signer (NIP-46) that authenticates is sent requests from connections that do not."
		}
		relay.Info.PaymentsURL = cfg.JoinURL
		// khatru lists NIP-86, but no management method is set up here
		relay.Info.SupportedNIPs = slices.DeleteFunc(relay.Info.SupportedNIPs, func(n any) bool { return n == 86 })
		if site != nil {
			if u := strings.TrimSuffix(*relayURL, "/"); u != "" {
				relay.Info.PostingPolicy = "http" + strings.TrimPrefix(u, "ws") + "/terms"
			}
			site.Site = web.Site{RelayURL: *relayURL, Icon: *relayIcon, Image: *socialImage, Contact: *contact,
				T1Bytes: cfg.T1MessageSize, MaxBytes: relay.MaxMessageSize, Strangers: *strangers != "off", Views: cfg.Views, OfferDay: offerDay, PriceDay: priceDay}
			for _, u := range strings.Split(*signerRelays, ",") {
				if u = strings.TrimSpace(u); u == "" {
					continue
				}
				// they end up in a link on the member page
				if p, err := url.Parse(u); err != nil || (p.Scheme != "wss" && p.Scheme != "ws") || p.Host == "" {
					log.Fatalf("-signer-relays: %q is not a ws:// or wss:// address", u)
				}
				site.Site.SignerRelays = append(site.Site.SignerRelays, u)
			}
			site.Site.SignerRelays = linkRelays(*relayURL, g.Signers != nil, site.Site.SignerRelays)
			for _, u := range strings.Split(*profileRelays, ",") {
				if u = strings.TrimSpace(u); u == "" {
					continue
				}
				// the member page connects to them
				if p, err := url.Parse(u); err != nil || (p.Scheme != "wss" && p.Scheme != "ws") || p.Host == "" {
					log.Fatalf("-profile-relays: %q is not a ws:// or wss:// address", u)
				}
				site.Site.ProfileRelays = append(site.Site.ProfileRelays, u)
			}
			if g.Public != nil {
				site.Site.PublicReads, site.Site.PublicShare = true, pubCfg.IPShare
			}
			if g.Lane != nil {
				site.Site.LaneChars, site.Site.LaneKeep = laneCfg.MaxChars, laneCfg.Keep
				site.Tiers.Lane = g.Lane
			}
			if *freeReads >= 0 {
				site.Site.FreeAge = cfg.ReadAge
			}
			if ledger != nil {
				site.Site.UnpaidKeep, site.Site.UnpaidKeepSponsored = *unpaidKeep, *unpaidKeepS
			}
			// khatru adds some NIPs only while answering NIP-11, so ask it
			site.Site.NIPs = sync.OnceValue(func() []int {
				var rec recorder
				req, _ := http.NewRequest("GET", "/", nil)
				relay.HandleNIP11(&rec, req)
				var doc struct {
					NIPs []any `json:"supported_nips"`
				}
				json.Unmarshal(rec.Bytes(), &doc)
				var nips []int
				for _, n := range doc.NIPs {
					if n, err := strconv.Atoi(fmt.Sprint(n)); err == nil {
						nips = append(nips, n)
					}
				}
				slices.Sort(nips)
				return nips
			})
		}
	}

	srv := &http.Server{Addr: *addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("listening on %s tls=%v gate=%v", *addr, *useTLS, !*noGate)
	if *useTLS {
		srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{selfSigned()}}
		log.Fatal(srv.ListenAndServeTLS("", ""))
	}
	log.Fatal(srv.ListenAndServe())
}

// recorder keeps a handler's answer in memory.
type recorder struct {
	bytes.Buffer
	h http.Header
}

func (r *recorder) Header() http.Header {
	if r.h == nil {
		r.h = http.Header{}
	}
	return r.h
}
func (r *recorder) WriteHeader(int) {}

func selfSigned() tls.Certificate {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		DNSNames:     []string{"localhost"},
	}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// offerEnd reads -sponsor-offer-ends, a day as 2027-02-01: the day as the
// pages name it, and the moment the offer ends for the ledger. That is 12:00
// UTC of the day, when it has begun everywhere on earth: "paid before 1
// February" then holds for a member in any time zone. Empty: no end.
func offerEnd(s string) (day, until time.Time, err error) {
	if s == "" {
		return
	}
	if day, err = time.Parse("2006-01-02", s); err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("%q is not a day like 2027-02-01", s)
	}
	return day, day.Add(12 * time.Hour), nil
}

// offerLine is what the log says at the start about -sponsor-offer-ends: a
// wrong year would otherwise show 30 days after the first payment it took
// the offer from.
func offerLine(until, now time.Time) string {
	when := until.UTC().Format("2 January 2006 15:04 UTC")
	days := until.Sub(now).Hours() / 24
	if days > 0 {
		return fmt.Sprintf("sponsor pools: the introductory offer ends on %s, in %.0f days; pool shares paid from then on go to the relay at their end", when, days)
	}
	return fmt.Sprintf("sponsor pools: the introductory offer ended on %s, %.0f days ago; pool shares paid since go to the relay at their end, those paid before stay in their pools", when, -days)
}

// priceLine is what the log says at the start about -next-markup, for the
// same reason as offerLine.
func priceLine(markup, next float64, from, now time.Time) string {
	when := from.UTC().Format("2 January 2006 15:04 UTC")
	days := from.Sub(now).Hours() / 24
	if days > 0 {
		return fmt.Sprintf("prices: markup %g until %s, in %.0f days, then %g (all prices times %.4g)", markup, when, days, next, next/markup)
	}
	return fmt.Sprintf("prices: markup %g since %s, %.0f days ago (%g before)", next, when, -days, markup)
}

// linkRelays are the relays the member page names in its nostrconnect:// link:
// the public ones, and before them this relay if it carries members'
// signer messages. Never this relay alone: it carries nothing for a visitor
// who is no member yet, and the others do.
func linkRelays(own string, carries bool, public []string) []string {
	own = strings.TrimSuffix(own, "/")
	if !carries || own == "" || len(public) == 0 || slices.Contains(public, own) {
		return public
	}
	return append([]string{own}, public...)
}
