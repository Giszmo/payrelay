package payers

import (
	"path/filepath"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/PowerDNS/lmdb-go/lmdb"
)

func TestSetTakeSurvivesReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "payers")
	ix, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var id nostr.ID
	id[0] = 7
	pk := nostr.GetPublicKey(nostr.Generate())
	ix.Set(id, pk)
	ix.Close()
	ix, _ = Open(dir)
	defer ix.Close()
	if got, ok := ix.Take(id); !ok || got != pk {
		t.Fatalf("take after reopen: %v %v", ok, got)
	}
	if _, ok := ix.Take(id); ok {
		t.Fatal("taken twice")
	}
}

func TestReadsMakeAnEventFree(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "payers")
	ix, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var id, unpaid nostr.ID
	id[0], unpaid[0] = 1, 2
	pk := nostr.GetPublicKey(nostr.Generate())
	ix.Set(id, pk)
	now := time.Unix(1_800_000_000, 0)

	for range 3 {
		ix.Read(id, 500)
		ix.Read(unpaid, 500)
	}
	ix.Flush(now)
	if ch, free, _ := ix.Roll(now, 4); len(ch) != 0 || free != 0 {
		t.Fatalf("free below the threshold: %v %d", ch, free)
	}
	ix.Read(id, 500)
	ix.Flush(now.Add(24 * time.Hour)) // a read on the next day still counts
	ch, free, _ := ix.Roll(now.Add(24*time.Hour), 4)
	if len(ch) != 1 || !ch[0].Free || ch[0].Payer != pk || ch[0].Size != 500 || free != 1 {
		t.Fatalf("not freed at the threshold: %v %d", ch, free)
	}
	if ch, _, _ := ix.Roll(now.Add(24*time.Hour), 4); len(ch) != 0 {
		t.Fatalf("freed twice: %v", ch)
	}

	// it survives a restart, and the reads of the first day leave the
	// window after Days days: billed again
	ix.Close()
	ix, _ = Open(dir)
	defer ix.Close()
	ch, free, _ = ix.Roll(now.Add(Days*24*time.Hour), 4)
	if len(ch) != 1 || ch[0].Free || free != 0 {
		t.Fatalf("not billed again once reads left the window: %v %d", ch, free)
	}
	// the counts of an unpaid event were never kept
	if err := ix.env.View(func(txn *lmdb.Txn) error {
		_, err := txn.Get(ix.reads, unpaid[:])
		return err
	}); !lmdb.IsNotFound(err) {
		t.Fatalf("counted reads of an event nobody pays for: %v", err)
	}

	// free again, then deleted: its payer is not relieved, as it no longer pays
	for range 4 {
		ix.Read(id, 500)
	}
	later := now.Add(Days * 24 * time.Hour)
	ix.Flush(later)
	if ch, _, _ := ix.Roll(later, 4); len(ch) != 1 || !ch[0].Free {
		t.Fatalf("not freed again: %v", ch)
	}
	if _, ok := ix.Take(id); ok {
		t.Fatal("a free event relieved its payer")
	}
	if ch, free, _ := ix.Roll(later, 4); len(ch) != 0 || free != 0 {
		t.Fatalf("a deleted event still counted: %v %d", ch, free)
	}
}

func TestReadCountsDropOut(t *testing.T) {
	ix, _ := Open(filepath.Join(t.TempDir(), "payers"))
	defer ix.Close()
	var id nostr.ID
	id[0] = 3
	ix.Set(id, nostr.GetPublicKey(nostr.Generate()))
	now := time.Unix(1_800_000_000, 0)
	ix.Read(id, 10)
	ix.Flush(now)
	ix.Roll(now.Add(Days*24*time.Hour), 4)
	n := 0
	ix.env.View(func(txn *lmdb.Txn) error {
		st, err := txn.Stat(ix.reads)
		if err == nil {
			n = int(st.Entries)
		}
		return err
	})
	if n != 0 {
		t.Fatalf("%d read counts left after their reads left the window", n)
	}
	if _, ok := ix.Take(id); !ok {
		t.Fatal("a billed event did not relieve its payer")
	}
}

// reads count from when the relay stored an event, not its created_at,
// which its author picks
func TestReadsOfNewlyStoredEventsDoNotCount(t *testing.T) {
	ix, _ := Open(filepath.Join(t.TempDir(), "payers"))
	defer ix.Close()
	ix.ReadAge = 30 * 24 * time.Hour
	var id nostr.ID
	id[0] = 4
	now := time.Unix(1_800_000_000, 0)
	ix.setAt(id, nostr.GetPublicKey(nostr.Generate()), now.Add(-29*24*time.Hour))
	ix.Read(id, 10)
	ix.Flush(now)
	if ch, _, _ := ix.Roll(now, 1); len(ch) != 0 {
		t.Fatalf("an event stored 29 days ago was freed: %v", ch)
	}
	ix.Read(id, 10)
	ix.Flush(now.Add(2 * 24 * time.Hour))
	if ch, _, _ := ix.Roll(now.Add(2*24*time.Hour), 1); len(ch) != 1 || !ch[0].Free {
		t.Fatalf("an event stored 31 days ago was not freed: %v", ch)
	}
}

// turning the waiver off bills every free event again
func TestRollWithoutThresholdBillsAgain(t *testing.T) {
	ix, _ := Open(filepath.Join(t.TempDir(), "payers"))
	defer ix.Close()
	var id nostr.ID
	id[0] = 5
	ix.Set(id, nostr.GetPublicKey(nostr.Generate()))
	now := time.Now().Add(time.Hour)
	ix.Read(id, 10)
	ix.Flush(now)
	ix.Roll(now, 1)
	ch, free, _ := ix.Roll(now, 0)
	if len(ch) != 1 || ch[0].Free || free != 0 {
		t.Fatalf("still free with the waiver off: %v %d", ch, free)
	}
	if _, ok := ix.Take(id); !ok {
		t.Fatal("its payer is not relieved on delete")
	}
}

// values written before reads were counted hold only the payer's key
func TestLegacyPayerValue(t *testing.T) {
	ix, _ := Open(filepath.Join(t.TempDir(), "payers"))
	defer ix.Close()
	var id nostr.ID
	id[0] = 6
	pk := nostr.GetPublicKey(nostr.Generate())
	ix.env.Update(func(txn *lmdb.Txn) error { return txn.Put(ix.dbi, id[:], pk[:], 0) })
	ix.Read(id, 10)
	ix.Flush(time.Now())
	if ch, _, _ := ix.Roll(time.Now(), 1); len(ch) != 1 || ch[0].Payer != pk {
		t.Fatalf("legacy value: %v", ch)
	}
	ix.Roll(time.Now(), 0)
	if got, ok := ix.Take(id); !ok || got != pk {
		t.Fatal("legacy payer lost")
	}
}

// Apply makes its changes in order: an event that came and went in one
// batch relieves the payer recorded a moment before.
func TestApplyKeepsTheOrder(t *testing.T) {
	ix, err := Open(filepath.Join(t.TempDir(), "payers"))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	a, b := nostr.GetPublicKey(nostr.Generate()), nostr.GetPublicKey(nostr.Generate())
	id := func(n byte) (id nostr.ID) { id[0] = n; return id }
	ix.Set(id(4), b)
	ops := []Op{
		{ID: id(1), Payer: a},
		{ID: id(1), Gone: true},
		{ID: id(2), Gone: true}, // never had a payer
		{ID: id(3), Payer: b},
		{ID: id(4), Gone: true}, // recorded before
	}
	if err := ix.Apply(ops); err != nil {
		t.Fatal(err)
	}
	if !ops[1].Billed || ops[1].Payer != a {
		t.Fatalf("an event stored and gone in one batch: %+v", ops[1])
	}
	if ops[2].Billed {
		t.Fatalf("an event without a payer relieved somebody: %+v", ops[2])
	}
	if !ops[4].Billed || ops[4].Payer != b {
		t.Fatalf("an event recorded earlier: %+v", ops[4])
	}
	if _, ok := ix.Payer(id(1)); ok {
		t.Fatal("a gone event kept its payer")
	}
	if pk, ok := ix.Payer(id(3)); !ok || pk != b {
		t.Fatalf("payer of the stored event: %v %v", pk, ok)
	}
	if err := ix.Apply(nil); err != nil {
		t.Fatal(err)
	}
}
