// books checks the storage bills against the store. It changes nothing.
//
// A member is billed for the bytes of the events it uploaded that are still
// stored: the ledger's stored_bytes, kept up to date as events come and go.
// The payer index names the payer of each event. books goes through the
// index, looks every event up in the store, and prints for each payer what
// the ledger says, what is really stored, and how many events it is named
// payer of that are not in the store any more.
//
// It may run next to the relay: it only reads (opening a store takes its
// write lock for a moment). The relay keeps writing meanwhile, and the
// ledger file is as old as the relay's last save, so a few events' worth of
// difference means nothing.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"sort"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/lmdb"

	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/payers"
)

func main() {
	dbPath := flag.String("db", "data", "lmdb path of the event store")
	payersPath := flag.String("payers", "payers", "lmdb directory of the payer index")
	ledgerPath := flag.String("ledger", "ledger.json", "the ledger file")
	flag.Parse()

	var ledger map[string]struct {
		StoredBytes int64 `json:"stored_bytes"`
	}
	b, err := os.ReadFile(*ledgerPath)
	if err != nil {
		log.Fatal(err)
	}
	if err := json.Unmarshal(b, &ledger); err != nil {
		log.Fatalf("%s: %v", *ledgerPath, err)
	}
	for _, dir := range []string{*dbPath, *payersPath} {
		if _, err := os.Stat(dir); err != nil {
			log.Fatal(err) // opening it would create it
		}
	}
	db := &lmdb.LMDBBackend{Path: *dbPath}
	if err := db.Init(); err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	px, err := payers.Open(*payersPath)
	if err != nil {
		log.Fatal(err)
	}
	defer px.Close()

	type entry struct {
		id   nostr.ID
		pk   nostr.PubKey
		free bool
	}
	var entries []entry
	if err := px.Each(func(id nostr.ID, pk nostr.PubKey, free bool) {
		entries = append(entries, entry{id, pk, free})
	}); err != nil {
		log.Fatal(err)
	}

	type sums struct {
		events, bytes int64 // stored and billed
		free          int64 // stored, and free for its payer just now
		gone          int64 // named payer of, but not stored
	}
	by := map[nostr.PubKey]*sums{}
	for _, en := range entries {
		s := by[en.pk]
		if s == nil {
			s = &sums{}
			by[en.pk] = s
		}
		found := false
		for e := range db.QueryEvents(nostr.Filter{IDs: []nostr.ID{en.id}}, 1) {
			found = true
			if en.free {
				s.free++
			} else {
				s.events++
				s.bytes += int64(gate.EventSize(e))
			}
		}
		if !found {
			s.gone++
		}
	}

	keys := make([]nostr.PubKey, 0, len(by))
	for pk := range by {
		keys = append(keys, pk)
	}
	for hex := range ledger {
		if pk, err := nostr.PubKeyFromHex(hex); err == nil && by[pk] == nil && ledger[hex].StoredBytes != 0 {
			by[pk] = &sums{}
			keys = append(keys, pk)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Hex() < keys[j].Hex() })
	fmt.Println("payer\tledger_bytes\tstored_bytes\tover_billed\tevents\tfree_events\tgone_events\tnote")
	var tot sums
	var totLedger, totOver int64
	for _, pk := range keys {
		s := by[pk]
		acct, has := ledger[pk.Hex()]
		note := ""
		if !has {
			note = "no account (not billed)"
		}
		over := acct.StoredBytes - s.bytes
		fmt.Printf("%s\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n", pk.Hex()[:12], acct.StoredBytes, s.bytes, over, s.events, s.free, s.gone, note)
		if has {
			totLedger += acct.StoredBytes
			totOver += over
			tot.bytes += s.bytes
		}
		tot.events += s.events
		tot.free += s.free
		tot.gone += s.gone
	}
	fmt.Printf("BOOKS payers=%d index_entries=%d stored_events=%d free_events=%d gone_events=%d ledger_bytes=%d stored_bytes=%d over_billed=%d\n",
		len(keys), len(entries), tot.events, tot.free, tot.gone, totLedger, tot.bytes, totOver)
}
