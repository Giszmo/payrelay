package gate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
)

func writeList(t *testing.T, l *KeyList, pks ...nostr.PubKey) {
	t.Helper()
	var b strings.Builder
	for _, pk := range pks {
		b.WriteString(pk.Hex() + " # note\n")
	}
	if err := os.WriteFile(l.Path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reload(); err != nil {
		t.Fatal(err)
	}
}

func TestListsOverrideTiers(t *testing.T) {
	k := make([]nostr.PubKey, 5)
	for i := range k {
		k[i] = nostr.GetPublicKey(nostr.Generate())
	}
	payer, stranger, both, self, sponsored := k[0], k[1], k[2], k[3], k[4]
	dir := t.TempDir()
	m := &Listed{
		Inner: StaticMembers{payer: T1, both: T1, sponsored: T2},
		White: &KeyList{Path: filepath.Join(dir, "white")},
		Black: &KeyList{Path: filepath.Join(dir, "black")},
		Self:  &self,
	}
	// missing files ban and free nobody
	for _, l := range []*KeyList{m.White, m.Black} {
		if n, err := l.Reload(); n != 0 || err != nil {
			t.Fatalf("missing list: %d, %v", n, err)
		}
	}
	if m.Tier(payer) != T1 || m.Tier(sponsored) != T2 || m.Tier(stranger) != T3 || m.Tier(self) != T1 {
		t.Fatal("tiers changed without lists")
	}

	writeList(t, m.White, stranger, both)
	writeList(t, m.Black, payer, both, sponsored)
	for pk, want := range map[nostr.PubKey]Tier{payer: T3, sponsored: T3, both: T3, stranger: T1, self: T1} {
		if got := m.Tier(pk); got != want {
			t.Errorf("%s: %v, want %v", pk.Hex()[:8], got, want)
		}
	}
	if m.Free(both) || !m.Free(stranger) || !m.Free(self) || m.Free(sponsored) {
		t.Error("Free disagrees with the lists")
	}

	// emptying the blacklist unbans everyone, unlike an empty member file
	writeList(t, m.Black)
	if m.Tier(payer) != T1 || m.Banned(both) {
		t.Error("an empty blacklist kept its old keys")
	}
}

func listedEnv(t *testing.T) (*env, *Listed, *testMeter) {
	e, _ := laneEnv(t)
	dir := t.TempDir()
	m := &Listed{Inner: e.gate.members, White: &KeyList{Path: filepath.Join(dir, "white")}, Black: &KeyList{Path: filepath.Join(dir, "black")}}
	e.gate.members = m
	meter := &testMeter{}
	e.gate.Meter = FreeMeter{Inner: meter, Free: m.Free}
	return e, m, meter
}

func TestBlacklistedKeyOnlyReads(t *testing.T) {
	e, m, _ := listedEnv(t)
	banned := nostr.Generate()
	writeList(t, m.Black, nostr.GetPublicKey(banned), nostr.GetPublicKey(e.member))

	// a paying member that is blacklisted is refused at AUTH
	cl := e.dial()
	cl.refusedAuth(e.member)
	if ok, _ := cl.publish(e.member, "still here?"); ok {
		t.Fatal("a blacklisted member wrote")
	}

	// a reply that the stranger lane would take is refused too
	writeList(t, m.Black, nostr.GetPublicKey(banned))
	cl = e.dial()
	cl.refusedAuth(banned)
	ok, msg := cl.publishEvent(reply(banned, "nice post!", e.pTag()))
	if ok || !strings.HasPrefix(msg, "blocked:") {
		t.Fatalf("blacklisted reply: %v %q", ok, msg)
	}
	if n, reason := cl.req("r", map[string]any{"kinds": []int{1}}); reason != "" {
		t.Fatalf("blacklisted key may not read: %d %q", n, reason)
	}
}

func TestWhitelistedKeyIsNotBilled(t *testing.T) {
	e, m, meter := listedEnv(t)
	free := nostr.Generate()
	writeList(t, m.White, nostr.GetPublicKey(free))

	cl := e.dial()
	cl.auth(free)
	if ok, msg := cl.publish(free, "on the house"); !ok {
		t.Fatalf("whitelisted key refused: %s", msg)
	}
	cl.req("r", map[string]any{"kinds": []int{1}})
	if meter.stored.Load()+meter.served.Load()+meter.queries.Load()+meter.conns.Load() != 0 {
		t.Fatal("a whitelisted key was billed")
	}

	cl = e.dial()
	cl.auth(e.member)
	if ok, msg := cl.publish(e.member, "paid for"); !ok {
		t.Fatalf("member refused: %s", msg)
	}
	waitFor(t, "member billed", func() bool { return meter.stored.Load() > 0 })
}
