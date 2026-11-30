// Trust job: reads the ledger, fetches the payers' follow lists and writes the
// gate's member file (t1/t2 per key) plus the sponsor shares metering debits
// T2 use from. The relay reloads the member file every minute.
package main

import (
	"context"
	"flag"
	"log"
	"maps"
	"os"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/lmdb"

	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/trust"
)

func main() {
	def := trust.DefaultParams()
	var (
		ledgerPath = flag.String("ledger", "ledger.json", "the relay's ledger (billing), read only")
		dbPath     = flag.String("db", "data", "the relay's lmdb, searched first for follow lists ('' to skip)")
		relays     = flag.String("relays", "wss://purplepag.es,wss://relay.damus.io,wss://relay.primal.net,wss://nos.lol", "public relays to fetch follow lists from ('' to skip)")
		allowPath  = flag.String("allow", "allow.txt", "member file to write")
		sponsors   = flag.String("sponsors", "sponsors.json", "sponsor shares to write")
		listsPath  = flag.String("lists", "follow-lists.json", "follow lists kept between runs")
		blackPath  = flag.String("blacklist", "blacklist.txt", "keys that neither sponsor nor get sponsored (the relay's blacklist, read only)")
		every      = flag.Duration("every", 0, "run again after this long (0: once)")
		p          = def
	)
	flag.Float64Var(&p.Share, "share", def.Share, "share of a payer's period payments that funds their sponsor pool")
	flag.Float64Var(&p.MinAllowance, "min-allowance", def.MinAllowance, "sats per period a follow needs to be t2")
	flag.Parse()
	black := &gate.KeyList{Path: *blackPath}
	p.Banned = black.Has

	src := trust.Source{Timeout: 10 * time.Second}
	if *dbPath != "" {
		db := &lmdb.LMDBBackend{Path: *dbPath}
		if err := db.Init(); err != nil {
			log.Fatalf("lmdb: %v", err)
		}
		defer db.Close()
		src.Local = db
	}
	if *relays != "" {
		src.Pool = nostr.NewPool()
		src.Relays = strings.Split(*relays, ",")
	}

	for {
		if _, err := black.Reload(); err != nil {
			log.Printf("trust: %s: %v (keeping %d)", black.Path, err, black.Len())
		}
		if err := run(src, p, *ledgerPath, *listsPath, *allowPath, *sponsors); err != nil {
			log.Printf("trust: %v", err)
			if *every == 0 {
				os.Exit(1)
			}
		}
		if *every == 0 {
			return
		}
		time.Sleep(*every)
	}
}

func run(src trust.Source, p trust.Params, ledgerPath, listsPath, allowPath, sponsorsPath string) error {
	t0 := time.Now()
	ledger, err := trust.LoadLedger(ledgerPath)
	if err != nil {
		return err
	}
	known, err := trust.LoadLists(listsPath)
	if err != nil {
		log.Printf("follow lists cache: %v (starting empty)", err)
		known = map[nostr.PubKey]nostr.Event{}
	}
	var payers []nostr.PubKey
	for pk, e := range ledger {
		if e.Balance > 0 {
			payers = append(payers, pk)
		}
	}
	lists := src.Fetch(context.Background(), payers, known)
	follows := make(map[nostr.PubKey][]nostr.PubKey, len(lists))
	for pk, e := range lists {
		follows[pk] = trust.Follows(e)
	}
	r := trust.Compute(ledger, follows, p)

	// keep lists for keys no longer paying too: they may top up again
	maps.Copy(known, lists)
	if err := trust.SaveLists(listsPath, known); err != nil {
		return err
	}
	sj, err := r.SponsorsJSON()
	if err != nil {
		return err
	}
	if err := trust.WriteAtomic(sponsorsPath, sj); err != nil {
		return err
	}
	if err := trust.WriteAtomic(allowPath, r.AllowFile()); err != nil {
		return err
	}
	t2 := 0
	for _, t := range r.Tiers {
		if t == gate.T2 {
			t2++
		}
	}
	log.Printf("trust: %d payers, %d with follow lists, %d t1, %d t2 in %v",
		len(ledger), len(lists), len(payers), t2, time.Since(t0).Round(time.Millisecond))
	return nil
}
