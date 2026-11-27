package payers

import (
	"path/filepath"
	"testing"

	"fiatjaf.com/nostr"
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
