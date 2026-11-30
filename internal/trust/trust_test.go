package trust

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/slicestore"
	"fiatjaf.com/nostr/khatru"

	"github.com/Giszmo/payrelay/internal/gate"
)

func keys(n int) []nostr.PubKey {
	out := make([]nostr.PubKey, n)
	for i := range out {
		out[i] = nostr.GetPublicKey(nostr.Generate())
	}
	return out
}

func TestFollowsOfPayersWithAPoolAreSponsored(t *testing.T) {
	k := keys(6)
	alice, bob, broke, f1, f2, f3 := k[0], k[1], k[2], k[3], k[4], k[5]
	l := Ledger{
		alice: {Balance: 500_000, Pool: 500_000},
		bob:   {Balance: 0, Pool: 10_000}, // own balance gone, pool not: still sponsors, and is sponsored
		broke: {Balance: 5_000, Pool: 0},  // empty pool: sponsors nobody
	}
	follows := map[nostr.PubKey][]nostr.PubKey{
		alice: {f1, f2, bob, alice, f1}, // dup and self dropped
		bob:   {f1, alice},
		broke: {f3},
	}
	// the follow lists the job fetches are those of the keys with a pool,
	// whether or not they still have a balance
	if sp := l.Sponsors(); len(sp) != 2 || !slices.Contains(sp, alice) || !slices.Contains(sp, bob) {
		t.Errorf("sponsors %v, want alice and bob", sp)
	}
	r := Compute(l, follows, Params{})
	want := map[nostr.PubKey]gate.Tier{alice: gate.T1, broke: gate.T1, bob: gate.T2, f1: gate.T2, f2: gate.T2}
	for pk, tier := range want {
		if r.Tiers[pk] != tier {
			t.Errorf("%s: %v, want %v", pk.Hex()[:8], r.Tiers[pk], tier)
		}
	}
	if len(r.Tiers) != len(want) {
		t.Errorf("%d tiers, want %d (f3's only sponsor has no pool)", len(r.Tiers), len(want))
	}
	if got := r.Sponsors[f1]; len(got) != 2 || !slices.Contains(got, alice) || !slices.Contains(got, bob) {
		t.Errorf("f1 sponsors %v, want alice and bob", got)
	}
	// a payer is listed too: it falls back on its sponsors when its balance runs out
	if got := r.Sponsors[alice]; len(got) != 1 || got[0] != bob {
		t.Errorf("alice sponsors %v, want bob", got)
	}
	if len(r.Sponsors[alice]) > 0 && slices.Contains(r.Sponsors[alice], alice) {
		t.Error("a key sponsors itself")
	}
	b, err := r.SponsorsJSON()
	if err != nil || !strings.Contains(string(b), `"`+f2.Hex()+`": [`) {
		t.Errorf("sponsors.json: %s %v", b, err)
	}
}

// the ledger caps what follows draw, so a payer following 10k throwaway keys
// sponsors all of them, for its pool at most
func TestManyFollowsAreAllListed(t *testing.T) {
	payer := nostr.GetPublicKey(nostr.Generate())
	l := Ledger{payer: {Balance: 1_000_000, Pool: 1_000_000}}
	r := Compute(l, map[nostr.PubKey][]nostr.PubKey{payer: keys(10000)}, Params{})
	if len(r.Tiers) != 10001 || len(r.Sponsors) != 10000 {
		t.Fatalf("%d tiers, %d sponsored", len(r.Tiers), len(r.Sponsors))
	}
}

func TestAllowFileRoundTripsThroughTheGate(t *testing.T) {
	k := keys(2)
	r := Result{Tiers: map[nostr.PubKey]gate.Tier{k[0]: gate.T1, k[1]: gate.T2}}
	p := filepath.Join(t.TempDir(), "allow.txt")
	if err := WriteAtomic(p, r.AllowFile()); err != nil {
		t.Fatal(err)
	}
	m := &gate.FileMembers{Path: p}
	if _, err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	if m.Tier(k[0]) != gate.T1 || m.Tier(k[1]) != gate.T2 {
		t.Fatal("tiers lost on the way to the gate")
	}
	if ents, _ := os.ReadDir(filepath.Dir(p)); len(ents) != 1 {
		t.Fatalf("temp files left: %v", ents)
	}
}

// newest list wins across local and remote; a relay that is down keeps the
// known list; unrequested authors from a relay are ignored
func TestFetchNewestListAnywhere(t *testing.T) {
	a, b, stray := nostr.Generate(), nostr.Generate(), nostr.Generate()
	f := keys(3)
	list := func(sk nostr.SecretKey, at int, follows ...nostr.PubKey) nostr.Event {
		e := nostr.Event{Kind: 3, CreatedAt: nostr.Timestamp(1700000000 + at)}
		for _, pk := range follows {
			e.Tags = append(e.Tags, nostr.Tag{"p", pk.Hex()})
		}
		e.Tags = append(e.Tags, nostr.Tag{"p", "not-a-key"})
		e.Sign(sk)
		return e
	}
	local := &slicestore.SliceStore{}
	local.Init()
	local.SaveEvent(list(a, 1, f[0])) // older than the remote one

	remote := &slicestore.SliceStore{}
	remote.Init()
	remote.SaveEvent(list(a, 2, f[1], f[2]))
	remote.SaveEvent(list(stray, 5, f[0]))
	rl := khatru.NewRelay()
	rl.UseEventstore(remote, 500)
	srv := httptest.NewServer(rl)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")

	known := map[nostr.PubKey]nostr.Event{b.Public(): list(b, 3, f[0])}
	s := Source{Local: local, Pool: nostr.NewPool(), Relays: []string{url, "ws://127.0.0.1:1"}, Timeout: 3 * time.Second}
	got := s.Fetch(context.Background(), []nostr.PubKey{a.Public(), b.Public()}, known)
	if len(got) != 2 {
		t.Fatalf("%d lists, want 2: %v", len(got), got)
	}
	if fs := Follows(got[a.Public()]); len(fs) != 2 || fs[0] != f[1] {
		t.Fatalf("a: %v, want the newer remote list", fs)
	}
	if got[b.Public()].CreatedAt != 1700000003 {
		t.Fatal("known list for b lost")
	}

	p := filepath.Join(t.TempDir(), "lists.json")
	if err := SaveLists(p, got); err != nil {
		t.Fatal(err)
	}
	back, err := LoadLists(p)
	if err != nil || len(back) != 2 || back[a.Public()].ID != got[a.Public()].ID {
		t.Fatalf("lists did not round-trip: %v", err)
	}
}

// a blacklisted payer sponsors nobody, and a blacklisted follow is not sponsored
func TestBannedKeysNeitherSponsorNorGetSponsored(t *testing.T) {
	k := keys(4)
	alice, mallory, f1, f2 := k[0], k[1], k[2], k[3]
	l := Ledger{
		alice:   {Balance: 500_000, Pool: 100_000},
		mallory: {Balance: 500_000, Pool: 1_000_000},
	}
	follows := map[nostr.PubKey][]nostr.PubKey{
		alice:   {f1, mallory},
		mallory: {f2},
	}
	banned := func(pk nostr.PubKey) bool { return pk == mallory }
	r := Compute(l, follows, Params{Banned: banned})
	if _, ok := r.Tiers[mallory]; ok {
		t.Error("a banned payer got a tier")
	}
	if _, ok := r.Tiers[f2]; ok {
		t.Error("a banned payer sponsored a follow")
	}
	if _, ok := r.Sponsors[mallory]; ok {
		t.Error("a banned follow is sponsored")
	}
	if r.Tiers[f1] != gate.T2 || len(r.Sponsors[f1]) != 1 {
		t.Errorf("f1: %v %v", r.Tiers[f1], r.Sponsors[f1])
	}
}
