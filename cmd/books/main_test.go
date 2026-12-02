package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/lmdb"

	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/payers"
)

func TestBooks(t *testing.T) {
	dir := t.TempDir()
	db := &lmdb.LMDBBackend{Path: filepath.Join(dir, "data")}
	os.MkdirAll(db.Path, 0o755)
	if err := db.Init(); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	px, err := payers.Open(filepath.Join(dir, "payers"))
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()

	// store n events of sk and name it their payer; returns their ids and bytes
	store := func(sk nostr.SecretKey, n int) (ids []nostr.ID, size int64) {
		for i := range n {
			e := nostr.Event{Kind: 1, CreatedAt: nostr.Timestamp(1000 + i), Content: fmt.Sprint("note ", i, strings.Repeat("x", i))}
			e.Sign(sk)
			if err := db.SaveEvent(e); err != nil {
				t.Fatal(err)
			}
			px.Set(e.ID, nostr.GetPublicKey(sk))
			ids = append(ids, e.ID)
			size += int64(gate.EventSize(e))
		}
		return ids, size
	}
	sizeOf := func(id nostr.ID) int64 {
		for e := range db.QueryEvents(nostr.Filter{IDs: []nostr.ID{id}}, 1) {
			return int64(gate.EventSize(e))
		}
		t.Fatal("no such event")
		return 0
	}
	even, over, emptied, free := nostr.Generate(), nostr.Generate(), nostr.Generate(), nostr.Generate()
	_, evenBytes := store(even, 3)
	overIDs, overBytes := store(over, 5)
	emptiedIDs, emptiedBytes := store(emptied, 2)
	freeIDs, _ := store(free, 2) // a whitelisted key: payer entries, no account

	// events leave the store without the books hearing of it
	goneBytes := sizeOf(overIDs[1]) + sizeOf(overIDs[4])
	for _, id := range append([]nostr.ID{overIDs[1], overIDs[4], freeIDs[0]}, emptiedIDs...) {
		if err := db.DeleteEvent(id); err != nil {
			t.Fatal(err)
		}
	}
	hex := func(sk nostr.SecretKey) string { return nostr.GetPublicKey(sk).Hex() }
	ledgerPath := filepath.Join(dir, "ledger.json")
	ledger := fmt.Sprintf(`{
 %q: {"balance_msat": 1234567890123456789, "stored_bytes": %d, "payments": {"20000": 5}},
 %q: {"balance_msat": 77, "stored_bytes": %d, "warned": "low"},
 %q: {"stored_bytes": %d, "pool_msat": 9},
 %q: {"balance_msat": 3}
}`, hex(even), evenBytes, hex(over), overBytes, hex(emptied), emptiedBytes, hex(nostr.Generate()))
	if err := os.WriteFile(ledgerPath, []byte(ledger), 0o600); err != nil {
		t.Fatal(err)
	}

	// the check alone changes nothing
	var out bytes.Buffer
	if err := run(db, px, ledgerPath, false, &out); err != nil {
		t.Fatal(err)
	}
	wantTotals := fmt.Sprintf("BOOKS payers=4 index_entries=12 stored_events=7 free_events=0 gone_events=5 ledger_bytes=%d stored_bytes=%d over_billed=%d\n",
		evenBytes+overBytes+emptiedBytes, evenBytes+overBytes-goneBytes, goneBytes+emptiedBytes)
	if !strings.HasSuffix(out.String(), wantTotals) {
		t.Fatalf("check:\n%swant the totals\n%s", out.String(), wantTotals)
	}
	if b, _ := os.ReadFile(ledgerPath); string(b) != ledger {
		t.Fatal("the check changed the ledger")
	}
	if _, ok := px.Payer(overIDs[1]); !ok {
		t.Fatal("the check changed the payer index")
	}

	// the fix
	out.Reset()
	if err := run(db, px, ledgerPath, true, &out); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("FIXED accounts_corrected=2 bytes_taken_off=%d index_entries_dropped=5\n", goneBytes+emptiedBytes); !strings.HasSuffix(out.String(), want) {
		t.Fatalf("fix:\n%swant\n%s", out.String(), want)
	}
	var got map[string]map[string]json.RawMessage
	b, _ := os.ReadFile(ledgerPath)
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("%d accounts after the fix, want 4", len(got))
	}
	for sk, want := range map[nostr.SecretKey]string{
		even:    fmt.Sprintf(`{"balance_msat":1234567890123456789,"payments":{"20000":5},"stored_bytes":%d}`, evenBytes),
		over:    fmt.Sprintf(`{"balance_msat":77,"stored_bytes":%d,"warned":"low"}`, overBytes-goneBytes),
		emptied: `{"pool_msat":9}`,
	} {
		var compact bytes.Buffer
		acct, _ := json.Marshal(got[hex(sk)])
		json.Compact(&compact, acct)
		if compact.String() != want {
			t.Fatalf("account after the fix:\n%s\nwant\n%s", compact.String(), want)
		}
	}
	for _, id := range append([]nostr.ID{overIDs[1], overIDs[4], freeIDs[0]}, emptiedIDs...) {
		if _, ok := px.Payer(id); ok {
			t.Fatal("a gone event still has a payer")
		}
	}
	if pk, ok := px.Payer(overIDs[0]); !ok || pk != nostr.GetPublicKey(over) {
		t.Fatal("a stored event lost its payer")
	}

	// and now the books are even
	out.Reset()
	if err := run(db, px, ledgerPath, false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "gone_events=0 ") || !strings.HasSuffix(out.String(), "over_billed=0\n") {
		t.Fatalf("after the fix:\n%s", out.String())
	}
}
