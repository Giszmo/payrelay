package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/lmdb"
	"fiatjaf.com/nostr/khatru"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/payers"
)

// realBooks is the relay's own ledger, payers index, event store and gate
// put together as main does it, with a clock the test moves.
type realBooks struct {
	t      *testing.T
	now    time.Time
	ledger *billing.Ledger
	px     *payers.Index
	db     *lmdb.LMDBBackend
	g      *gate.Gate
	listed *gate.Listed
	sw     *sweeper
}

func newRealBooks(t *testing.T, white ...nostr.PubKey) *realBooks {
	t.Helper()
	b := &realBooks{t: t, now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
	dir := t.TempDir()
	b.ledger = billing.NewLedger(billing.Prices{StoredMBMonth: 0.00002, ServedGB: 0.002, CoreHour: 0.0036, QueryCPU: 10 * time.Millisecond, Markup: 1})
	b.ledger.Share = 0
	b.ledger.Now = func() time.Time { return b.now }
	wl := filepath.Join(dir, "whitelist.txt")
	text := ""
	for _, pk := range white {
		text += pk.Hex() + "\n"
	}
	if err := os.WriteFile(wl, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	b.listed = &gate.Listed{Inner: b.ledger, White: &gate.KeyList{Path: wl}, Black: &gate.KeyList{Path: filepath.Join(dir, "none")}}
	b.listed.White.Reload()
	b.listed.Black.Reload()
	b.db = &lmdb.LMDBBackend{Path: filepath.Join(dir, "db")}
	os.MkdirAll(b.db.Path, 0o755)
	if err := b.db.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.db.Close)
	var err error
	if b.px, err = payers.Open(filepath.Join(dir, "payers")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.px.Close)
	rl := khatru.NewRelay()
	rl.UseEventstore(b.db, 500)
	b.g = gate.New(gate.DefaultConfig(), b.listed, &gate.Load{On: time.Hour, Off: time.Hour, Cooldown: time.Hour})
	b.g.Store, b.g.Payers = b.db, b.px
	b.g.Meter = gate.FreeMeter{Inner: b.ledger, Free: b.listed.Free}
	b.g.Install(rl)
	b.sw = newSweeper(30*24*time.Hour, 7*24*time.Hour, b.ledger, b.listed, &gate.KeyList{Path: filepath.Join(dir, "purge.txt")}, b.px, b.g, b.db)
	b.sw.Now = func() time.Time { return b.now }
	return b
}

// store puts e into the store as uploaded by payer: stored, its payer
// recorded and billed, as the gate's write path does it.
func (b *realBooks) store(payer nostr.PubKey, e nostr.Event) nostr.Event {
	b.t.Helper()
	if err := b.db.SaveEvent(e); err != nil {
		b.t.Fatal(err)
	}
	if err := b.px.Apply([]payers.Op{{ID: e.ID, Payer: payer}}); err != nil {
		b.t.Fatal(err)
	}
	gate.FreeMeter{Inner: b.ledger, Free: b.listed.Free}.Stored(payer, gate.EventSize(e))
	return e
}

func (b *realBooks) note(sk nostr.SecretKey, kind nostr.Kind, content string, tags ...nostr.Tag) nostr.Event {
	e := nostr.Event{Kind: kind, CreatedAt: nostr.Timestamp(b.now.Unix()), Content: content, Tags: tags}
	e.Sign(sk)
	return e
}

func (b *realBooks) has(id nostr.ID) bool {
	for range b.db.QueryEvents(nostr.Filter{IDs: []nostr.ID{id}}, 1) {
		return true
	}
	return false
}

// days lets n days pass, a flush every 6 hours.
func (b *realBooks) days(n float64) {
	for end := b.now.Add(time.Duration(n * 24 * float64(time.Hour))); b.now.Before(end); {
		b.now = b.now.Add(6 * time.Hour)
		b.ledger.Flush()
	}
}

// The whole rule with the relay's own parts: a payer that ran dry keeps
// its events for 30 days and then loses those nobody asked for, its bill
// shrinks by exactly what went, and what must stay stays: an event that was
// asked for, a deletion request, an event whose author pays for itself.
func TestUnpaidRuleWithTheRealBooks(t *testing.T) {
	b := newRealBooks(t)
	dry, author := nostr.Generate(), nostr.Generate()
	dryPK, authorPK := nostr.GetPublicKey(dry), nostr.GetPublicKey(author)
	b.ledger.Credit(dryPK, 3_000)        // gone within days
	b.ledger.Credit(authorPK, 5_000_000) // lasts
	pad := fmt.Sprintf("%0200000d", 0)   // 200 kB each: the storage is what costs
	plain := b.store(dryPK, b.note(dry, 1, "plain "+pad))
	asked := b.store(dryPK, b.note(dry, 1, "asked for "+pad))
	deletion := b.store(dryPK, b.note(dry, 5, "", nostr.Tag{"e", plain.ID.Hex()}))
	others := b.store(dryPK, b.note(author, 1, "a paying member's note that the dry key brought here "+pad))
	mine := b.store(authorPK, b.note(author, 1, "paid by its author "+pad))
	b.ledger.Flush()

	b.days(10)
	u, ok := b.sw.Unpaid()[dryPK]
	if !ok || !u.Paid {
		t.Fatalf("after 10 days the key that ran dry is not unpaid: %+v", b.sw.Unpaid())
	}
	if _, ok := b.sw.Unpaid()[authorPK]; ok {
		t.Fatal("the key with a balance is unpaid")
	}
	b.sw.pass()
	for _, e := range []nostr.Event{plain, asked, deletion, others, mine} {
		if !b.has(e.ID) {
			t.Fatalf("an event went before the 30 days were over: %.30s", e.Content)
		}
	}
	// 20 days into the unpaid time somebody asks for one event
	b.days(20 - b.now.Sub(u.Since).Hours()/24)
	b.px.Asked(asked.ID)
	b.px.Flush(b.now)
	b.days(11) // 31 days unpaid
	before, _ := b.ledger.Account(dryPK)
	out := b.sw.pass()
	if !b.has(asked.ID) {
		t.Error("an event that was asked for 11 days ago went")
	}
	if !b.has(deletion.ID) {
		t.Error("a deletion request went: the deleted event could be stored again")
	}
	if !b.has(others.ID) {
		t.Error("the note of an author with a balance went because its first uploader ran dry")
	}
	if !b.has(mine.ID) {
		t.Error("an event its author pays for went")
	}
	if b.has(plain.ID) {
		t.Error("the event nobody pays for and nobody asked for is still there")
	}
	if x := out[dryPK]; x == nil || x.events != 1 || x.spared != 2 || x.bytes != int64(gate.EventSize(plain)) {
		t.Fatalf("summary %+v, want 1 removed, 2 spared", out[dryPK])
	}
	b.ledger.Flush()
	after, _ := b.ledger.Account(dryPK)
	if got, want := before.StoredBytes-after.StoredBytes, int64(gate.EventSize(plain)); got != want {
		t.Errorf("the bill shrank by %d bytes, want %d", got, want)
	}
	if _, ok := b.px.Payer(plain.ID); ok {
		t.Error("the removed event still has a payer")
	}
	// 31 more days: nobody asked for it again, so the asked-for one goes too
	b.days(31)
	b.sw.pass()
	if b.has(asked.ID) {
		t.Error("42 days after anybody asked for it the event is still there")
	}
	if !b.has(deletion.ID) || !b.has(others.ID) || !b.has(mine.ID) {
		t.Error("something that must stay went in the second removal")
	}
}

// A whitelisted key is never billed, so nothing of it is ever unpaid, also
// when the ledger kept stored bytes from before it was whitelisted.
func TestWhitelistedKeyIsNeverUnpaid(t *testing.T) {
	sk := nostr.Generate()
	pk := nostr.GetPublicKey(sk)
	b := newRealBooks(t)
	b.ledger.Credit(pk, 100)
	pad := fmt.Sprintf("%0200000d", 0)
	paid := b.store(pk, b.note(sk, 1, "stored while it paid "+pad))
	b.ledger.Flush()
	b.days(5) // ran dry
	if _, ok := b.sw.Unpaid()[pk]; !ok {
		t.Fatal("the test wants the key unpaid before it is whitelisted")
	}
	// the operator whitelists it
	if err := os.WriteFile(b.listed.White.Path, []byte(pk.Hex()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.listed.White.Reload()
	free := b.store(pk, b.note(sk, 1, "stored for free "+pad))
	b.days(60)
	if _, ok := b.sw.Unpaid()[pk]; ok {
		t.Fatal("a whitelisted key is listed as unpaid")
	}
	b.sw.pass()
	if !b.has(paid.ID) || !b.has(free.ID) {
		t.Fatal("a whitelisted key's events were removed")
	}
}

// A note that somebody else brought here stays while its author, a payer
// that ran dry itself, still has time: to the author it is one of the events
// it stored, and those were promised 30 days. When the author's time is up
// it goes like the author's own.
func TestBroughtInNoteStaysWhileItsAuthorHasTime(t *testing.T) {
	b := newRealBooks(t)
	dry, author := nostr.Generate(), nostr.Generate()
	dryPK, authorPK := nostr.GetPublicKey(dry), nostr.GetPublicKey(author)
	b.ledger.Credit(dryPK, 100)
	b.ledger.Credit(authorPK, 100)
	pad := fmt.Sprintf("%0200000d", 0)
	plain := b.store(dryPK, b.note(dry, 1, "plain "+pad))
	others := b.store(dryPK, b.note(author, 1, "the author's note that the dry key brought here "+pad))
	mine := b.store(authorPK, b.note(author, 1, "stored by its author "+pad))
	b.ledger.Flush()
	b.days(15)
	b.ledger.Credit(authorPK, 100) // the author pays once more and runs dry again
	b.days(5)
	ud, ok1 := b.sw.Unpaid()[dryPK]
	ua, ok2 := b.sw.Unpaid()[authorPK]
	if !ok1 || !ok2 || ua.Since.Sub(ud.Since) < 10*24*time.Hour {
		t.Fatalf("the test wants both dry, the author at least 10 days later: %+v %+v", ud, ua)
	}
	b.days(31 - b.now.Sub(ud.Since).Hours()/24)
	if b.now.Sub(ua.Since) >= 30*24*time.Hour {
		t.Fatal("the test wants the author's time not up yet")
	}
	b.sw.pass()
	if b.has(plain.ID) {
		t.Error("the dry key's own note is still there after its 30 days")
	}
	if !b.has(others.ID) {
		t.Error("a note went while its author, a payer that ran dry, still had time")
	}
	if !b.has(mine.ID) {
		t.Error("the author's own note went before its time")
	}
	b.days(31 - b.now.Sub(ua.Since).Hours()/24)
	b.sw.pass()
	if b.has(others.ID) || b.has(mine.ID) {
		t.Error("31 days after the author ran dry its notes are still there")
	}
}
