package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"

	"github.com/Giszmo/payrelay/internal/billing"
	"github.com/Giszmo/payrelay/internal/gate"
	"github.com/Giszmo/payrelay/internal/pay"
	"github.com/Giszmo/payrelay/internal/trust"
)

const (
	alice = "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	bob   = "c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5"
	carol = "f9308a019258c31049344f85f89d5229b531c845836f99b08601f113bce036f9"
)

// an account with every kind of amount the relay ever saved
const oldLedger = `{
 "` + alice + `": {"balance_msat": 500000, "payments": {"20431": 1000000}, "pool_parts": [
   {"at": 1765000000, "ends": 1767592000, "in_msat": 300000, "left_msat": 249990, "by": {"` + bob + `": 30007, "` + carol + `": 20003}},
   {"at": 1765100000, "ends": 1767692000, "in_msat": 200000, "left_msat": 200000, "to_relay": true}],
  "pool_parts_in_msat": 500000, "pool_lapsed_msat": 7, "spent_msat": 123, "used": {"20431": 100, "20432": 23},
  "stored_bytes": 84916378, "warned": "low", "invoices": ["aa", "bb"], "paid_msat": 1000000, "pool_parts_left_msat": 449990},
 "` + bob + `": {"balance_msat": -41, "drawn": {"20431": 30007}, "pool_msat": 11, "pool_in_msat": 13,
  "drawn_from": {"` + alice + `": 5}, "drawn_parts_msat": 30007, "spent_msat": 0, "paid_msat": 0},
 "` + carol + `": {"balance_msat": 0, "spent_msat": 0, "drawn_parts_msat": 20003, "paid_msat": 0}
}`

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal([]byte(a), &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(b), &y); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(x, y)
}

func pk(t *testing.T, hex string) nostr.PubKey {
	t.Helper()
	k, err := nostr.PubKeyFromHex(hex)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestRate(t *testing.T) {
	for btc, want := range map[float64]int64{50_960: 510, 60_000: 600, 100_000: 1000, 50_901: 510, 50_900: 509, 99_999.5: 1000} {
		if got := Rate(btc); got != want {
			t.Errorf("at $%v: %d nano-dollars per millisat, want %d", btc, got, want)
		}
	}
}

// The files of a relay that counted in millisats become files the relay
// that counts in dollars reads, with every amount 510 times what it was,
// and the way back gives the files there were.
func TestThereAndBack(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	open := `{"hash":"h1","key":"` + alice + `","invoice":{"bolt11":"lnbc1","hash":"h1","sats":1963,"expires":"` + now.Add(time.Hour).Format(time.RFC3339) + `"},"created":"` + now.Format(time.RFC3339) + `"}`
	credited := `{"hash":"h2","key":"` + bob + `","invoice":{"bolt11":"lnbc2","hash":"h2","sats":1000,"expires":"` + now.Add(time.Hour).Format(time.RFC3339) + `"},"created":"` + now.Format(time.RFC3339) + `","credited":true}`
	invoices := open + "\n" + credited + "\n" + `{"hash":"h3","key":"torn` + "\n"
	today := strconv.FormatInt(now.Unix()/86400, 10) // what was spent counts for the day it names
	public := `{"` + alice + `": {"kinds": [1, 30023], "day_msat": 5000, "day": ` + today + `, "spent_msat": 12.5, "total_msat": 99.25}}`
	told := `{"` + bob + `":{"at":1796799927,"of":["` + alice + `","` + carol + `"],"in":{"` + alice + `":500000,"` + carol + `":-1}},"` + carol + `":{"at":5,"stop":true}}`
	f := Files{
		Ledger:   write(t, dir, "ledger.json", oldLedger),
		Invoices: write(t, dir, "invoices.json", invoices),
		Public:   write(t, dir, "public-reads.json", public),
		Told:     write(t, dir, "told.json", told),
	}
	var out bytes.Buffer
	// a look first changes nothing
	if err := run(f, 510, false, true, &out); err != nil {
		t.Fatal(err)
	}
	if read(t, f.Ledger) != oldLedger || read(t, f.Told) != told || !strings.Contains(out.String(), "nothing written") {
		t.Fatalf("a dry run wrote: %s", out.String())
	}
	out.Reset()
	if err := run(f, 510, false, false, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"at 510 nano-dollars per millisat (a BTC price of $51000)",
		"ledger: 3 accounts; balances 499959 millisats -> 254979090 nano-dollars ($0.25); sponsor pools 450001 millisats -> 229500510 nano-dollars ($0.23)",
		"invoice book: 1 open invoices given a value",
		"public-reads settings: 1 records",
		"notes to sponsored keys: 2 records",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report lacks %q:\n%s", want, out.String())
		}
	}
	if st, err := os.Stat(f.Ledger); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the ledger's mode: %v %v", st.Mode(), err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.todollars")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if got := read(t, filepath.Join(dir, "dollars.json")); got != "{\"nano_dollars_per_millisat\":510}\n" {
		t.Errorf("dollars.json: %s", got)
	}

	// the relay reads the ledger, and every amount is 510 times what it was
	l := billing.NewLedger(billing.DefaultPrices())
	if err := l.Load(f.Ledger); err != nil {
		t.Fatal(err)
	}
	a, _ := l.Account(pk(t, alice))
	if a.Balance != 500000*510 || a.Payments[20431] != 1000000*510 || a.PartsIn != 500000*510 || a.Lapsed != 7*510 || a.Spent != 123*510 ||
		a.Used[20431] != 100*510 || a.Used[20432] != 23*510 || a.StoredBytes != 84916378 || a.Warned != "low" || len(a.Invoices) != 2 || len(a.Parts) != 2 {
		t.Fatalf("alice: %+v", a)
	}
	p := a.Parts[0]
	if p.At != 1765000000 || p.Ends != 1767592000 || p.In != 300000*510 || p.Left != 249990*510 || p.By[bob] != 30007*510 || p.By[carol] != 20003*510 || p.ToRelay {
		t.Fatalf("alice's first part: %+v", p)
	}
	// a part is still what was put in less what was drawn, to the last unit
	if p.In-p.Left != p.By[bob]+p.By[carol] {
		t.Fatalf("the part does not add up: %+v", p)
	}
	if q := a.Parts[1]; q.In != 200000*510 || q.Left != 200000*510 || !q.ToRelay {
		t.Fatalf("alice's second part: %+v", q)
	}
	b, _ := l.Account(pk(t, bob))
	if b.Balance != -41*510 || b.Drawn[20431] != 30007*510 || b.Pool != 11*510 || b.PoolIn != 13*510 || b.From[alice] != 5*510 || b.FromParts != 30007*510 {
		t.Fatalf("bob: %+v", b)
	}
	// the trust job reads it too, and sees who has a pool
	tl, err := trust.LoadLedger(f.Ledger)
	if err != nil || tl[pk(t, alice)].Parts != 449990*510 || tl[pk(t, bob)].Pool != 11*510 || tl[pk(t, alice)].Balance != 500000*510 {
		t.Fatalf("the trust job's view: %+v %v", tl, err)
	}
	// public reads
	pub := &gate.Public{Path: f.Public}
	if err := pub.Load(); err != nil {
		t.Fatal(err)
	}
	if fund := pub.Get(pk(t, alice)); fund.Budget != 5000*510 || fund.Spent != 12.5*510 || fund.Total != 99.25*510 || fund.Day != now.Unix()/86400 || len(fund.Kinds) != 2 {
		t.Fatalf("public reads: %+v", fund)
	}
	// what a sponsored key was told of a pool, and the pool nobody knew
	var recs map[string]struct {
		At   int64            `json:"at"`
		Of   []string         `json:"of"`
		In   map[string]int64 `json:"in"`
		Stop bool             `json:"stop"`
	}
	if err := json.Unmarshal([]byte(read(t, f.Told)), &recs); err != nil {
		t.Fatal(err)
	}
	if r := recs[bob]; r.At != 1796799927 || len(r.Of) != 2 || r.In[alice] != 500000*510 || r.In[carol] != -1 || !recs[carol].Stop {
		t.Fatalf("told: %+v", recs)
	}
	// the open invoice credits what its sats were worth at the rate; the credited one and the torn line are as they were
	book := &pay.Book{Backend: &pay.Fake{}, Path: f.Invoices}
	if err := book.Load(); err != nil {
		t.Fatal(err)
	}
	if inv, credited, err := book.Status("h1"); err != nil || credited || inv.Value != 1963*1000*510 || inv.Sats != 1963 {
		t.Fatalf("the open invoice: %+v %v %v", inv, credited, err)
	}
	if inv, credited, err := book.Status("h2"); err != nil || !credited || inv.Value != 0 {
		t.Fatalf("the credited invoice: %+v %v %v", inv, credited, err)
	}

	// twice is refused, and changes nothing
	before := read(t, f.Ledger)
	if err := run(f, 510, false, false, &out); err == nil || !strings.Contains(err.Error(), "counts in nano-dollars already") {
		t.Fatalf("a second run: %v", err)
	}
	if read(t, f.Ledger) != before {
		t.Fatal("a refused run changed the ledger")
	}

	// and back: the ledger, the settings and the notes are what they were
	if err := run(f, 510, true, false, &out); err != nil {
		t.Fatal(err)
	}
	if !sameJSON(t, read(t, f.Ledger), oldLedger) {
		t.Errorf("the ledger after the way back:\n%s", read(t, f.Ledger))
	}
	if !sameJSON(t, read(t, f.Public), public) || !sameJSON(t, read(t, f.Told), told) {
		t.Errorf("after the way back: %s\n%s", read(t, f.Public), read(t, f.Told))
	}
	if _, err := os.Stat(filepath.Join(dir, "dollars.json")); !os.IsNotExist(err) {
		t.Error("dollars.json is still there")
	}
	// the relay that counts in dollars refuses that ledger
	if err := billing.NewLedger(billing.DefaultPrices()).Load(f.Ledger); err == nil {
		t.Error("the ledger in millisats was loaded")
	}
	if err := run(f, 510, true, false, &out); err == nil || !strings.Contains(err.Error(), "counts in millisats already") {
		t.Fatalf("back twice: %v", err)
	}
}

// The ledger file that the relay's code of before wrote (the golden file of
// the billing tests, as it was in commit 323a3be) goes there and back
// unchanged, and loads in between.
// With only the old ledger put back, a second run would turn the notes to
// sponsored keys into dollars twice: they name no unit.
func TestASecondRunOverHalfTheFiles(t *testing.T) {
	dir := t.TempDir()
	told := `{"` + bob + `":{"at":1796799927,"of":["` + alice + `"],"in":{"` + alice + `":500000}}}`
	f := Files{Ledger: write(t, dir, "ledger.json", oldLedger), Told: write(t, dir, "told.json", told)}
	var out bytes.Buffer
	if err := run(f, 510, false, false, &out); err != nil {
		t.Fatal(err)
	}
	once := read(t, f.Told)
	if !strings.Contains(once, "255000000") {
		t.Fatalf("the notes after one run: %s", once)
	}
	write(t, dir, "ledger.json", oldLedger)
	for _, dry := range []bool{true, false} {
		if err := run(f, 510, false, dry, &out); err == nil || !strings.Contains(err.Error(), "converted before") {
			t.Fatalf("a second run (dry %v): %v", dry, err)
		}
	}
	if read(t, f.Told) != once || read(t, f.Ledger) != oldLedger {
		t.Fatal("the refused run changed a file")
	}
}

func TestALedgerTheOldRelayWrote(t *testing.T) {
	old := read(t, "testdata/ledger-msat.json")
	dir := t.TempDir()
	f := Files{Ledger: write(t, dir, "ledger.json", old)}
	var out bytes.Buffer
	if err := run(f, 1000, false, false, &out); err != nil {
		t.Fatal(err)
	}
	l := billing.NewLedger(billing.DefaultPrices())
	if err := l.Load(f.Ledger); err != nil {
		t.Fatal(err)
	}
	var was map[string]map[string]json.RawMessage
	if err := json.Unmarshal([]byte(old), &was); err != nil {
		t.Fatal(err)
	}
	if len(was) < 3 {
		t.Fatalf("the old ledger has %d accounts", len(was))
	}
	for hex, o := range was {
		var bal, spent int64
		json.Unmarshal(o["balance_msat"], &bal)
		json.Unmarshal(o["spent_msat"], &spent)
		a, ok := l.Account(pk(t, hex))
		if !ok || a.Balance != bal*1000 || a.Spent != spent*1000 {
			t.Errorf("%s: balance %d spent %d, was %d and %d millisats", hex, a.Balance, a.Spent, bal, spent)
		}
	}
	if err := run(f, 1000, true, false, &out); err != nil {
		t.Fatal(err)
	}
	if !sameJSON(t, read(t, f.Ledger), old) {
		t.Errorf("there and back changed the ledger:\n%s", read(t, f.Ledger))
	}
}

// What does not look as expected stops the run before anything is written.
func TestNothingIsWrittenWhenAFileIsOff(t *testing.T) {
	for name, c := range map[string]struct{ ledger, public, want string }{
		"an amount field this program does not know": {`{"` + alice + `": {"balance_msat": 1, "bonus_msat": 5}}`, "", `unknown amount field "bonus_msat"`},
		"an account without a balance":               {`{"` + alice + `": {"spent_msat": 1}}`, "", "has no balance_msat"},
		"an amount that is no number":                {`{"` + alice + `": {"balance_msat": "1"}}`, "", "balance_msat is not a number"},
		"a ledger that is no JSON":                   {`{"` + alice + `": {"balance_msat": 1}`, "", "unexpected EOF"},
		"public reads in dollars already":            {`{"` + alice + `": {"balance_msat": 1}}`, `{"` + alice + `": {"day_nusd": 5}}`, "counts in nano-dollars already"},
	} {
		dir := t.TempDir()
		f := Files{Ledger: write(t, dir, "ledger.json", c.ledger), Invoices: filepath.Join(dir, "invoices.json"), Told: filepath.Join(dir, "told.json")}
		if c.public != "" {
			f.Public = write(t, dir, "public-reads.json", c.public)
		}
		var out bytes.Buffer
		err := run(f, 510, false, false, &out)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
		if read(t, f.Ledger) != c.ledger {
			t.Errorf("%s: the ledger was changed", name)
		}
		if all, _ := filepath.Glob(filepath.Join(dir, "*")); len(all) != 1+len(c.public)/max(len(c.public), 1) {
			t.Errorf("%s: files %v", name, all)
		}
	}
	// no ledger at all
	if err := run(Files{Ledger: filepath.Join(t.TempDir(), "ledger.json")}, 510, false, false, &bytes.Buffer{}); err == nil {
		t.Error("a missing ledger is no error")
	}
}

// On the way back an amount that changed since is rounded to the nearest
// millisat, also below zero.
func TestBackRounds(t *testing.T) {
	c := newConv(510, true)
	for in, want := range map[string]string{"510": "1", "254": "0", "255": "1", "764": "1", "765": "2", "-254": "0", "-255": "-1", "-510": "-1", "0": "0", "5100000000000": "10000000000"} {
		if got, err := c.num(json.Number(in), false); err != nil || got.String() != want {
			t.Errorf("%s nano-dollars: %s millisats (%v), want %s", in, got, err, want)
		}
	}
	if got, _ := c.num(json.Number("6375"), true); got.String() != "12.5" {
		t.Errorf("a fraction: %s", got)
	}
}
