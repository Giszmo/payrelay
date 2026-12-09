// todollars turns the files of a relay that counted in millisats into those
// of one that counts in dollars, once, with the relay and the trust job
// stopped. Since then the ledger's unit is the nano-dollar (billing.PerUSD):
// balances, sponsor pools, what was spent and drawn, the public-reads
// budgets, and what the notes to sponsored keys remember of a pool.
//
// Every millisat becomes the same whole number of nano-dollars: the BTC
// price given, divided by 100 and rounded up, so that nobody's balance is
// worth less than at that price. Multiplying by a whole number keeps every
// sum in the ledger what it was: a pool part is still what was put in less
// what was drawn, to the last unit.
//
// An invoice that is still open is given the value it is credited with when
// it is paid, at the same rate.
//
// -back turns the files into millisats again, for a binary from before, at
// the rate given (the one of the way there: it is printed, and written to
// the file dollars.json). Amounts that changed since are rounded to the
// nearest millisat, so a sum may then be off by one.
//
// Each file is written next to the old one and renamed over it only when
// all of them are written. Nothing is changed when a file does not look
// like what is expected: a ledger that counts in dollars already, or -back
// on one that counts in millisats.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func main() {
	log.SetFlags(0)
	dir := flag.String("dir", ".", "the relay's data directory")
	ledger := flag.String("ledger", "ledger.json", "the ledger file")
	invoices := flag.String("invoices", "invoices.json", "the invoice book (may be missing)")
	public := flag.String("public-reads", "public-reads.json", "the public-reads settings (may be missing)")
	told := flag.String("told", "told.json", "what sponsored keys were told (may be missing)")
	btc := flag.Float64("btc-usd", 0, "the BTC price in USD the millisats are turned into dollars at")
	rate := flag.Int64("rate", 0, "nano-dollars per millisat, instead of -btc-usd: what an earlier run printed")
	back := flag.Bool("back", false, "turn dollars into millisats again, at -rate")
	dry := flag.Bool("n", false, "say what would be done and write nothing")
	flag.Parse()
	k := *rate
	switch {
	case k != 0 && *btc != 0:
		log.Fatal("give -btc-usd or -rate, not both")
	case *back && k <= 0:
		log.Fatal("-back needs -rate, the nano-dollars per millisat of the way there")
	case k == 0:
		if !(*btc >= 1000 && *btc <= 10_000_000) {
			log.Fatal("-btc-usd must be a BTC price in USD, from 1000 to 10000000")
		}
		k = Rate(*btc)
	}
	if k <= 0 || k > 1_000_000 {
		log.Fatalf("a rate of %d nano-dollars per millisat is out of range", k)
	}
	path := func(name string) string {
		if name == "" || filepath.IsAbs(name) {
			return name
		}
		return filepath.Join(*dir, name)
	}
	files := Files{Ledger: path(*ledger), Invoices: path(*invoices), Public: path(*public), Told: path(*told)}
	if err := run(files, k, *back, *dry, os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// Rate is how many nano-dollars a millisat becomes at btcUSD: a whole
// number, rounded up.
func Rate(btcUSD float64) int64 {
	// a BTC is 1e11 millisats and a dollar 1e9 nano-dollars
	return int64(math.Ceil(btcUSD/100 - 1e-9))
}

// Files are the files that hold amounts.
type Files struct{ Ledger, Invoices, Public, Told string }

// amount fields of a ledger account, without their unit suffix
var (
	acctScalars = []string{"balance", "pool", "pool_in", "pool_parts_in", "pool_lapsed", "drawn_parts", "spent", "paid", "pool_parts_left"}
	acctMaps    = []string{"payments", "drawn", "used", "drawn_from"} // these have no unit in their name
	partScalars = []string{"in", "left"}
	pubWhole    = []string{"day"}
	pubFloats   = []string{"spent", "total"} // counted with fractions
)

const (
	msat = "_msat"
	nusd = "_nusd"
)

func unitName(suffix string) string {
	if suffix == msat {
		return "millisats"
	}
	return "nano-dollars"
}

// conv turns amounts from one unit into the other.
type conv struct {
	k        int64
	back     bool
	from, to string // unit suffixes
}

func newConv(k int64, back bool) conv {
	if back {
		return conv{k, true, nusd, msat}
	}
	return conv{k, false, msat, nusd}
}

// num converts one amount. Whole numbers stay whole; -back rounds to the
// nearest one, halves away from zero. A number with a fraction keeps one,
// and so does every number when float is set: what was spent of a
// public-reads budget is counted with fractions, whether or not the number
// in the file shows one.
func (c conv) num(n json.Number, float bool) (json.Number, error) {
	s := n.String()
	if !float && !strings.ContainsAny(s, ".eE") {
		v, ok := new(big.Int).SetString(s, 10)
		if !ok {
			return n, fmt.Errorf("not a number: %q", s)
		}
		k := big.NewInt(c.k)
		if !c.back {
			return json.Number(v.Mul(v, k).String()), nil
		}
		half := big.NewInt(c.k / 2)
		if v.Sign() < 0 {
			half.Neg(half)
		}
		return json.Number(v.Add(v, half).Quo(v, k).String()), nil
	}
	f, err := n.Float64()
	if err != nil {
		return n, err
	}
	if c.back {
		f /= float64(c.k)
	} else {
		f *= float64(c.k)
	}
	b, err := json.Marshal(f)
	return json.Number(b), err
}

// scalar renames obj[name+from] to obj[name+to] and converts it, if it is
// there.
func (c conv) scalar(obj map[string]any, name string, float bool) error {
	v, ok := obj[name+c.from]
	if !ok {
		return nil
	}
	n, ok := v.(json.Number)
	if !ok {
		return fmt.Errorf("%s is not a number", name+c.from)
	}
	out, err := c.num(n, float)
	if err != nil {
		return fmt.Errorf("%s: %w", name+c.from, err)
	}
	delete(obj, name+c.from)
	obj[name+c.to] = out
	return nil
}

// amounts converts every value of the map at obj[name], if it is there.
// keep, when set, says which values are no amounts and stay.
func (c conv) amounts(obj map[string]any, name string, keep func(json.Number) bool) error {
	v, ok := obj[name]
	if !ok || v == nil {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("%s is not an object", name)
	}
	for key, v := range m {
		n, ok := v.(json.Number)
		if !ok {
			return fmt.Errorf("%s[%s] is not a number", name, key)
		}
		if keep != nil && keep(n) {
			continue
		}
		out, err := c.num(n, false)
		if err != nil {
			return fmt.Errorf("%s[%s]: %w", name, key, err)
		}
		m[key] = out
	}
	return nil
}

// leftover is an error if obj still has a field in the unit converted from:
// one this program does not know, which it must not pass over.
func (c conv) leftover(obj map[string]any) error {
	for key := range obj {
		if strings.HasSuffix(key, c.from) {
			return fmt.Errorf("unknown amount field %q", key)
		}
	}
	return nil
}

func decode(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("more than one JSON value")
	}
	return nil
}

// ledger converts a ledger file's content. It refuses one that is not in
// the unit converted from.
func (c conv) ledger(b []byte) ([]byte, int, error) {
	var accts map[string]map[string]any
	if err := decode(b, &accts); err != nil {
		return nil, 0, err
	}
	for hex, a := range accts {
		if _, ok := a["balance"+c.to]; ok {
			return nil, 0, fmt.Errorf("account %s counts in %s already", hex, unitName(c.to))
		}
		if _, ok := a["balance"+c.from]; !ok {
			return nil, 0, fmt.Errorf("account %s has no balance%s", hex, c.from)
		}
		for _, name := range acctScalars {
			if err := c.scalar(a, name, false); err != nil {
				return nil, 0, fmt.Errorf("account %s: %w", hex, err)
			}
		}
		for _, name := range acctMaps {
			if err := c.amounts(a, name, nil); err != nil {
				return nil, 0, fmt.Errorf("account %s: %w", hex, err)
			}
		}
		if v, ok := a["pool_parts"]; ok && v != nil {
			parts, ok := v.([]any)
			if !ok {
				return nil, 0, fmt.Errorf("account %s: pool_parts is not a list", hex)
			}
			for i, v := range parts {
				p, ok := v.(map[string]any)
				if !ok {
					return nil, 0, fmt.Errorf("account %s: pool part %d is not an object", hex, i)
				}
				for _, name := range partScalars {
					if err := c.scalar(p, name, false); err != nil {
						return nil, 0, fmt.Errorf("account %s, pool part %d: %w", hex, i, err)
					}
				}
				if err := c.amounts(p, "by", nil); err != nil {
					return nil, 0, fmt.Errorf("account %s, pool part %d: %w", hex, i, err)
				}
				if err := c.leftover(p); err != nil {
					return nil, 0, fmt.Errorf("account %s, pool part %d: %w", hex, i, err)
				}
			}
		}
		if err := c.leftover(a); err != nil {
			return nil, 0, fmt.Errorf("account %s: %w", hex, err)
		}
	}
	out, err := json.MarshalIndent(accts, "", " ")
	return out, len(accts), err
}

// public converts the public-reads settings.
func (c conv) public(b []byte) ([]byte, int, error) {
	var funds map[string]map[string]any
	if err := decode(b, &funds); err != nil {
		return nil, 0, err
	}
	for hex, f := range funds {
		if _, ok := f["day"+c.to]; ok {
			return nil, 0, fmt.Errorf("the setting of %s counts in %s already", hex, unitName(c.to))
		}
		for _, name := range pubWhole {
			if err := c.scalar(f, name, false); err != nil {
				return nil, 0, fmt.Errorf("the setting of %s: %w", hex, err)
			}
		}
		for _, name := range pubFloats {
			if err := c.scalar(f, name, true); err != nil {
				return nil, 0, fmt.Errorf("the setting of %s: %w", hex, err)
			}
		}
		if err := c.leftover(f); err != nil {
			return nil, 0, fmt.Errorf("the setting of %s: %w", hex, err)
		}
	}
	out, err := json.MarshalIndent(funds, "", " ")
	return out, len(funds), err
}

// told converts what each sponsored key was told its sponsors had put in.
// -1 stands for a pool nobody knew and stays.
func (c conv) told(b []byte) ([]byte, int, error) {
	var recs map[string]map[string]any
	if err := decode(b, &recs); err != nil {
		return nil, 0, err
	}
	n := 0
	for hex, r := range recs {
		if r == nil {
			continue
		}
		if err := c.amounts(r, "in", func(n json.Number) bool { return n.String() == "-1" }); err != nil {
			return nil, 0, fmt.Errorf("the record of %s: %w", hex, err)
		}
		n++
	}
	out, err := json.Marshal(recs)
	return out, n, err
}

// invoices gives every open invoice of the book (one JSON line per state,
// the last one of a hash counts) the nano-dollars it is credited with when
// it is paid: what its sats are worth at the rate. Lines that are credited
// stay as they are, and so does every line on the way back: a binary from
// before does not read the value.
func (c conv) invoices(b []byte) ([]byte, int, error) {
	if c.back {
		return b, 0, nil
	}
	var out bytes.Buffer
	n := 0
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		var e map[string]any
		if err := decode(line, &e); err != nil {
			// a line torn by a crash: the book skips it too
			out.Write(line)
			out.WriteByte('\n')
			continue
		}
		inv, _ := e["invoice"].(map[string]any)
		credited, _ := e["credited"].(bool)
		sats, _ := inv["sats"].(json.Number)
		if _, has := inv["nusd"]; inv != nil && !credited && !has && sats != "" {
			v, err := c.num(json.Number(sats.String()+"000"), false)
			if err != nil {
				return nil, 0, fmt.Errorf("invoice %v: %w", e["hash"], err)
			}
			inv["nusd"] = v
			n++
			nl, err := json.Marshal(e)
			if err != nil {
				return nil, 0, err
			}
			line = nl
		}
		out.Write(line)
		out.WriteByte('\n')
	}
	return out.Bytes(), n, sc.Err()
}

// total sums the balances and what the pools hold of a ledger in unit.
func total(b []byte, unit string) (accounts int, balances, pools *big.Int, err error) {
	var accts map[string]map[string]any
	if err := decode(b, &accts); err != nil {
		return 0, nil, nil, err
	}
	balances, pools = new(big.Int), new(big.Int)
	add := func(sum *big.Int, v any) {
		if n, ok := v.(json.Number); ok {
			if x, ok := new(big.Int).SetString(n.String(), 10); ok {
				sum.Add(sum, x)
			}
		}
	}
	for _, a := range accts {
		add(balances, a["balance"+unit])
		add(pools, a["pool"+unit])
		if parts, ok := a["pool_parts"].([]any); ok {
			for _, v := range parts {
				if p, ok := v.(map[string]any); ok {
					add(pools, p["left"+unit])
				}
			}
		}
	}
	return len(accts), balances, pools, nil
}

// say words a sum in its unit: millisats, or nano-dollars with the dollars
// they are.
func say(sum *big.Int, unit string) string {
	if unit == msat {
		return sum.String() + " millisats"
	}
	usd, _ := new(big.Float).Quo(new(big.Float).SetInt(sum), big.NewFloat(1e9)).Float64()
	return fmt.Sprintf("%s nano-dollars ($%.2f)", sum, usd)
}

func run(f Files, k int64, back, dry bool, out io.Writer) error {
	c := newConv(k, back)
	type job struct {
		what, path string
		conv       func([]byte) ([]byte, int, error)
		must       bool
		result     []byte
	}
	jobs := []*job{
		{"ledger", f.Ledger, c.ledger, true, nil},
		{"invoice book", f.Invoices, c.invoices, false, nil},
		{"public-reads settings", f.Public, c.public, false, nil},
		{"notes to sponsored keys", f.Told, c.told, false, nil},
	}
	dir := "millisats into nano-dollars"
	if back {
		dir = "nano-dollars into millisats"
	}
	fmt.Fprintf(out, "turning %s at %d nano-dollars per millisat (a BTC price of $%d)\n", dir, k, k*100)
	for _, j := range jobs {
		if j.path == "" {
			continue
		}
		b, err := os.ReadFile(j.path)
		if os.IsNotExist(err) && !j.must {
			fmt.Fprintf(out, "%s: no file %s\n", j.what, j.path)
			j.path = ""
			continue
		}
		if err != nil {
			return err
		}
		res, n, err := j.conv(b)
		if err != nil {
			return fmt.Errorf("%s: %w", j.path, err)
		}
		j.result = res
		switch j.what {
		case "ledger":
			_, b0, p0, err := total(b, c.from)
			if err != nil {
				return err
			}
			_, b1, p1, err := total(res, c.to)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "ledger: %d accounts; balances %s -> %s; sponsor pools %s -> %s\n", n, say(b0, c.from), say(b1, c.to), say(p0, c.from), say(p1, c.to))
		case "invoice book":
			fmt.Fprintf(out, "invoice book: %d open invoices given a value\n", n)
		default:
			fmt.Fprintf(out, "%s: %d records\n", j.what, n)
		}
	}
	// The notes to sponsored keys name no unit, so nothing in them says they
	// were converted before: the note of an earlier run does.
	note := filepath.Join(filepath.Dir(f.Ledger), "dollars.json")
	if _, err := os.Stat(note); err == nil && !back {
		return fmt.Errorf("%s is there: these files were converted before, and converting again would count the notes to sponsored keys twice; put all the old files back and remove it first", note)
	}
	if dry {
		fmt.Fprintln(out, "nothing written (-n)")
		return nil
	}
	// all of them next to the old ones first, then all renamed: a failure
	// before the first rename leaves every file what it was
	var tmps []string
	clean := func() {
		for _, t := range tmps {
			os.Remove(t)
		}
	}
	for _, j := range jobs {
		if j.path == "" {
			continue
		}
		st, err := os.Stat(j.path)
		if err != nil {
			clean()
			return err
		}
		tmp := j.path + ".todollars"
		tmps = append(tmps, tmp)
		if err := writeSync(tmp, j.result, st.Mode().Perm()); err != nil {
			clean()
			return err
		}
	}
	for _, j := range jobs {
		if j.path == "" {
			continue
		}
		if err := os.Rename(j.path+".todollars", j.path); err != nil {
			return fmt.Errorf("%w: the files before %s are converted, this one and those after it are not", err, j.path)
		}
	}
	if back {
		os.Remove(note)
	} else {
		b, _ := json.Marshal(map[string]int64{"nano_dollars_per_millisat": k})
		if err := os.WriteFile(note, append(b, '\n'), 0o644); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(jobs))
	for _, j := range jobs {
		if j.path != "" {
			names = append(names, filepath.Base(j.path))
		}
	}
	sort.Strings(names)
	fmt.Fprintf(out, "written: %s\n", strings.Join(names, ", "))
	return nil
}

// writeSync writes a new file and waits until it is on the disk.
func writeSync(path string, b []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
