package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/trust"
)

// A run takes a member's own list in place of its follow list, writes what
// the relay and the member page read, and stops at a list file it cannot
// read without touching what the run before wrote.
func TestRunTakesAMembersOwnList(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	key := func() nostr.PubKey { return nostr.GetPublicKey(nostr.Generate()) }
	alice, bob, f1, f2, picked := key(), key(), key(), key(), key()
	ledger := map[string]map[string]int64{
		alice.Hex(): {"balance_nusd": 500_000_000, "pool_parts_left_nusd": 500_000_000},
		bob.Hex():   {"balance_nusd": 500_000_000, "pool_parts_left_nusd": 500_000_000},
	}
	b, _ := json.Marshal(ledger)
	os.WriteFile(at("ledger.json"), b, 0o600)
	follow := func(pk nostr.PubKey, ps ...nostr.PubKey) nostr.Event {
		e := nostr.Event{Kind: 3, PubKey: pk, CreatedAt: nostr.Now()}
		for _, p := range ps {
			e.Tags = append(e.Tags, nostr.Tag{"p", p.Hex()})
		}
		return e
	}
	// the follow lists as an earlier run kept them: no store and no relay to ask
	if err := trust.SaveLists(at("follow-lists.json"), map[nostr.PubKey]nostr.Event{alice: follow(alice, f1, f2), bob: follow(bob, f1)}); err != nil {
		t.Fatal(err)
	}
	run1 := func() error {
		return run(trust.Source{}, trust.Params{}, at("ledger.json"), at("follow-lists.json"), at("sponsored.json"), at("allow.txt"), at("sponsors.json"), at("pools.json"))
	}
	sponsors := func() map[string][]string {
		var m map[string][]string
		b, err := os.ReadFile(at("sponsors.json"))
		if err != nil || json.Unmarshal(b, &m) != nil {
			t.Fatalf("sponsors.json: %v", err)
		}
		return m
	}
	pool := func(pk nostr.PubKey) trust.Pool {
		var p trust.Pools
		b, _ := os.ReadFile(at("pools.json"))
		if err := json.Unmarshal(b, &p); err != nil {
			t.Fatal(err)
		}
		return p.Payers[pk.Hex()]
	}
	tier := func(pk nostr.PubKey) string {
		b, _ := os.ReadFile(at("allow.txt"))
		for _, line := range strings.Split(string(b), "\n") {
			if rest, ok := strings.CutPrefix(line, pk.Hex()+" "); ok {
				return rest
			}
		}
		return ""
	}
	// no list file: the follow lists count
	if err := run1(); err != nil {
		t.Fatal(err)
	}
	sp := sponsors()
	if len(sp[f1.Hex()]) != 2 || !slices.Equal(sp[f2.Hex()], []string{alice.Hex()}) || sp[picked.Hex()] != nil {
		t.Fatalf("without lists: %v", sp)
	}
	if p := pool(alice); p.Own || !p.List || p.Sponsored != 2 {
		t.Fatalf("alice's pool without a list: %+v", p)
	}
	// alice makes a list of one
	own, err := trust.OpenOwn(at("sponsored.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := own.Set(alice, []trust.OwnEntry{{Key: picked.Hex(), Note: "picked"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := run1(); err != nil {
		t.Fatal(err)
	}
	sp = sponsors()
	if !slices.Equal(sp[picked.Hex()], []string{alice.Hex()}) || !slices.Equal(sp[f1.Hex()], []string{bob.Hex()}) || sp[f2.Hex()] != nil {
		t.Fatalf("with alice's list: %v", sp)
	}
	if p := pool(alice); !p.Own || p.List || p.Entries != 1 || p.Sponsored != 1 {
		t.Fatalf("alice's pool with her list: %+v", p)
	}
	if p := pool(bob); p.Own || !p.List || p.Sponsored != 1 {
		t.Fatalf("bob's pool: %+v", p)
	}
	if tier(picked) != "t2" || tier(f1) != "t2" || tier(f2) != "" || tier(alice) != "t1" {
		t.Fatalf("tiers: picked %q f1 %q f2 %q alice %q", tier(picked), tier(f1), tier(f2), tier(alice))
	}
	// a list file that cannot be read: the run fails and nothing it wrote before changes
	before := map[string][]byte{}
	for _, name := range []string{"sponsors.json", "allow.txt", "pools.json"} {
		before[name], _ = os.ReadFile(at(name))
	}
	os.WriteFile(at("sponsored.json"), []byte(`{"`+alice.Hex()+`": {"keys": [`), 0o600)
	if err := run1(); err == nil || !strings.Contains(err.Error(), "sponsored.json") {
		t.Fatalf("a broken list file: %v", err)
	}
	for name, was := range before {
		if now, _ := os.ReadFile(at(name)); string(now) != string(was) {
			t.Errorf("%s changed in a run that failed", name)
		}
	}
	// the list dropped: the follow list counts again
	os.Remove(at("sponsored.json"))
	if err := run1(); err != nil {
		t.Fatal(err)
	}
	if sp = sponsors(); len(sp[f1.Hex()]) != 2 || sp[picked.Hex()] != nil {
		t.Fatalf("after the drop: %v", sp)
	}
	// and with the flag off a list is not read at all
	own.Set(alice, []trust.OwnEntry{{Key: picked.Hex()}}, time.Now())
	if err := run(trust.Source{}, trust.Params{}, at("ledger.json"), at("follow-lists.json"), "", at("allow.txt"), at("sponsors.json"), at("pools.json")); err != nil {
		t.Fatal(err)
	}
	if sp = sponsors(); len(sp[f1.Hex()]) != 2 || sp[picked.Hex()] != nil {
		t.Fatalf("with the lists off: %v", sp)
	}
}
