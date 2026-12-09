// Trust job: reads the ledger, fetches the payers' follow lists and writes the
// gate's member file (t1/t2 per key) plus who sponsors whom, which tells the
// metering whose pools a T2 key draws on. The relay reloads both every minute.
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
	var (
		ledgerPath = flag.String("ledger", "ledger.json", "the relay's ledger (billing), read only")
		dbPath     = flag.String("db", "data", "the relay's lmdb, searched first for follow lists ('' to skip)")
		relays     = flag.String("relays", "wss://purplepag.es,wss://relay.damus.io,wss://relay.primal.net,wss://nos.lol", "public relays to fetch follow lists from ('' to skip)")
		allowPath  = flag.String("allow", "allow.txt", "member file to write")
		sponsors   = flag.String("sponsors", "sponsors.json", "who sponsors whom, to write")
		poolsPath  = flag.String("pools", "pools.json", "what was found for each payer's sponsor pool, to write: the member page tells the payer ('' to skip)")
		listsPath  = flag.String("lists", "follow-lists.json", "follow lists kept between runs")
		ownPath    = flag.String("sponsored-lists", "sponsored.json", "the lists members made for their sponsor pools on the member page (the relay's, read only): a payer with one sponsors the keys on it and not the keys it follows ('' to skip)")
		blackPath  = flag.String("blacklist", "blacklist.txt", "keys that neither sponsor nor get sponsored (the relay's blacklist, read only)")
		every      = flag.Duration("every", 0, "run again after this long (0: once)")
		p          trust.Params
	)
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
		if err := run(src, p, *ledgerPath, *listsPath, *ownPath, *allowPath, *sponsors, *poolsPath); err != nil {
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

func run(src trust.Source, p trust.Params, ledgerPath, listsPath, ownPath, allowPath, sponsorsPath, poolsPath string) error {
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
	payers := ledger.Sponsors()
	lists := src.Fetch(context.Background(), payers, known)
	// after the ledger: a list saved before t0 is in this run
	var own map[nostr.PubKey][]nostr.PubKey
	if ownPath != "" {
		// a file that cannot be read ends the run, and what the last run
		// wrote stays: see LoadOwn
		if own, err = trust.LoadOwn(ownPath); err != nil {
			return err
		}
	}
	r := trust.Compute(ledger, trust.Open(lists, own), p)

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
	if poolsPath != "" {
		// after the sponsors: the page should not announce keys the relay
		// cannot have heard of yet
		pj, err := trust.Report(t0, payers, lists, own, r).JSON()
		if err != nil {
			return err
		}
		if err := trust.WriteAtomic(poolsPath, pj); err != nil {
			return err
		}
	}
	t2 := 0
	for _, t := range r.Tiers {
		if t == gate.T2 {
			t2++
		}
	}
	log.Printf("trust: %d accounts, %d sponsors, %d with follow lists, %d t2 in %v",
		len(ledger), len(payers), len(lists), t2, time.Since(t0).Round(time.Millisecond))
	return nil
}
