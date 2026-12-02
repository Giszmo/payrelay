// books checks the storage bills against the store.
//
// A member is billed for the bytes of the events it uploaded that are still
// stored: the ledger's stored_bytes, kept up to date as events come and go.
// The payer index names the payer of each event. books goes through the
// index, looks every event up in the store, and prints for each payer what
// the ledger says, what is really stored, and how many events it is named
// payer of that are not in the store any more.
//
// Without -fix it changes nothing and may run next to the relay (opening a
// store takes its write lock for a moment). The relay keeps writing
// meanwhile, and the ledger file is as old as the relay's last save, so a
// few events' worth of difference means nothing then.
//
// With -fix it makes the books match the store: every account's
// stored_bytes becomes what the index says the account pays for and the
// store still has, and the index forgets the events that are gone. The
// relay must be stopped for that: it holds the ledger in memory and would
// write its own numbers over the corrected ones. Run it as the relay's
// user, since it writes the ledger file anew.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strconv"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/lmdb"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/payers"
)

func main() {
	dbPath := flag.String("db", "data", "lmdb path of the event store")
	payersPath := flag.String("payers", "payers", "lmdb directory of the payer index")
	ledgerPath := flag.String("ledger", "ledger.json", "the ledger file")
	fix := flag.Bool("fix", false, "make the ledger's stored_bytes and the payer index match the store; only with the relay stopped")
	flag.Parse()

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
	if err := run(db, px, *ledgerPath, *fix, os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// sums is what one payer's index entries come to.
type sums struct {
	events, bytes int64 // stored and billed
	free          int64 // stored, and free for its payer just now
	gone          int64 // named payer of, but not stored
}

func run(db *lmdb.LMDBBackend, px *payers.Index, ledgerPath string, fix bool, out io.Writer) error {
	before, err := os.Stat(ledgerPath)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(ledgerPath)
	if err != nil {
		return err
	}
	// accounts are kept as they are written, field by field, so that a fix
	// changes stored_bytes and nothing else
	var ledger map[string]map[string]json.RawMessage
	if err := json.Unmarshal(b, &ledger); err != nil {
		return fmt.Errorf("%s: %w", ledgerPath, err)
	}
	billed := func(hex string) (int64, bool) {
		acct, ok := ledger[hex]
		if !ok {
			return 0, false
		}
		n, _ := strconv.ParseInt(string(acct["stored_bytes"]), 10, 64)
		return n, true
	}

	type entry struct {
		id   nostr.ID
		pk   nostr.PubKey
		free bool
	}
	var entries []entry
	if err := px.Each(func(id nostr.ID, pk nostr.PubKey, free bool) {
		entries = append(entries, entry{id, pk, free})
	}); err != nil {
		return err
	}
	by := map[nostr.PubKey]*sums{}
	var gone []nostr.ID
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
			gone = append(gone, en.id)
		}
	}

	keys := make([]nostr.PubKey, 0, len(by))
	for pk := range by {
		keys = append(keys, pk)
	}
	for hex := range ledger {
		n, _ := billed(hex)
		if pk, err := nostr.PubKeyFromHex(hex); err == nil && by[pk] == nil && n != 0 {
			by[pk] = &sums{} // billed for storage the index knows nothing of
			keys = append(keys, pk)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Hex() < keys[j].Hex() })
	fmt.Fprintln(out, "payer\tledger_bytes\tstored_bytes\tover_billed\tevents\tfree_events\tgone_events\tnote")
	var tot sums
	var totLedger, totOver int64
	changed := 0
	for _, pk := range keys {
		s := by[pk]
		was, has := billed(pk.Hex())
		note := ""
		if !has {
			note = "no account (not billed)"
		}
		over := was - s.bytes
		if has && fix && over != 0 {
			acct := ledger[pk.Hex()]
			if s.bytes == 0 {
				delete(acct, "stored_bytes") // as the relay writes it
			} else {
				acct["stored_bytes"] = json.RawMessage(strconv.FormatInt(s.bytes, 10))
			}
			note = "corrected"
			changed++
		}
		fmt.Fprintf(out, "%s\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n", pk.Hex()[:12], was, s.bytes, over, s.events, s.free, s.gone, note)
		if has {
			totLedger += was
			totOver += over
			tot.bytes += s.bytes
		}
		tot.events += s.events
		tot.free += s.free
		tot.gone += s.gone
	}
	fmt.Fprintf(out, "BOOKS payers=%d index_entries=%d stored_events=%d free_events=%d gone_events=%d ledger_bytes=%d stored_bytes=%d over_billed=%d\n",
		len(keys), len(entries), tot.events, tot.free, tot.gone, totLedger, tot.bytes, totOver)
	if !fix {
		return nil
	}

	if changed > 0 {
		// a ledger that changed since it was read is a relay that runs
		if now, err := os.Stat(ledgerPath); err != nil || !now.ModTime().Equal(before.ModTime()) || now.Size() != before.Size() {
			return fmt.Errorf("%s changed while the books were checked: is the relay running? Nothing was corrected", ledgerPath)
		}
		fixed, err := json.MarshalIndent(ledger, "", " ")
		if err != nil {
			return err
		}
		if err := billing.WriteAtomic(ledgerPath, fixed); err != nil {
			return err
		}
	}
	// in one transaction: one sync of the disk, not one per entry
	ops := make([]payers.Op, len(gone))
	for i, id := range gone {
		ops[i] = payers.Op{ID: id, Gone: true}
	}
	if err := px.Apply(ops); err != nil {
		return err
	}
	fmt.Fprintf(out, "FIXED accounts_corrected=%d bytes_taken_off=%d index_entries_dropped=%d\n", changed, totOver, len(gone))
	return nil
}
