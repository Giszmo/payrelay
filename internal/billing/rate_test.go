package billing

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// feed answers with the price it holds, or fails while that is 0.
func feed(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var price atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := price.Load(); p > 0 {
			fmt.Fprintf(w, `{"time":1,"USD":%d,"EUR":1}`, p)
			return
		}
		http.Error(w, "down", http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)
	return srv, &price
}

func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

func kept(t *testing.T, path string, usd float64, at time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"usd":%v,"fetched":%d}`, usd, at.Unix())), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A price the feed gave is there after a restart during which the feed
// does not answer, and goes when it is too old.
func TestRateKeptAcrossRestart(t *testing.T) {
	srv, price := feed(t)
	path := filepath.Join(t.TempDir(), "btc-price.json")
	price.Store(61234)

	ctx, stop := context.WithCancel(context.Background())
	a := &Rate{URL: srv.URL, Path: path}
	if err := a.Load(time.Hour); err != nil || a.USD() != 0 {
		t.Fatalf("no file yet: err %v, price %v", err, a.USD())
	}
	go a.Run(ctx, time.Hour, time.Hour)
	until(t, "the first fetch", func() bool { return a.USD() == 61234 })
	until(t, "the price file", func() bool { _, err := os.Stat(path); return err == nil })
	stop()
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("the temporary file is left: %v", err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}

	// the restart: the feed is down
	price.Store(0)
	b := &Rate{URL: srv.URL, Path: path}
	if err := b.Load(time.Hour); err != nil {
		t.Fatal(err)
	}
	if b.USD() != 61234 {
		t.Fatalf("after the restart: %v, want 61234", b.USD())
	}
	// a failed fetch keeps it while it is young enough
	ctx, stop = context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.Run(ctx, 10*time.Millisecond, time.Hour); close(done) }()
	time.Sleep(100 * time.Millisecond)
	if b.USD() != 61234 {
		t.Fatalf("dropped while young: %v", b.USD())
	}
	// and the feed's next answer replaces it, in the file too
	price.Store(59999)
	until(t, "the new price", func() bool { return b.USD() == 59999 })
	until(t, "the new price in the file", func() bool {
		c := &Rate{Path: path}
		return c.Load(time.Hour) == nil && c.USD() == 59999
	})
	stop()
	<-done
}

// The age of a kept price counts from its fetch, not from the restart: the
// feed staying down drops it when a relay that never restarted would have.
func TestRateKeptPriceGetsStale(t *testing.T) {
	srv, _ := feed(t) // down
	path := filepath.Join(t.TempDir(), "p.json")
	stale := time.Hour
	kept(t, path, 50000, time.Now().Add(-stale+2*time.Second))
	r := &Rate{URL: srv.URL, Path: path}
	if err := r.Load(stale); err != nil || r.USD() != 50000 {
		t.Fatalf("young enough by 2 s: err %v, price %v", err, r.USD())
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go r.Run(ctx, 20*time.Millisecond, stale)
	until(t, "the kept price is dropped", func() bool { return r.USD() == 0 })
	// the file of a price that was dropped is no use to the next start
	time.Sleep(time.Second)
	n := &Rate{URL: srv.URL, Path: path}
	if err := n.Load(stale); err == nil || n.USD() != 0 {
		t.Fatalf("a stale file: err %v, price %v", err, n.USD())
	}
}

func TestRateLoadPassesOver(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	for name, c := range map[string]struct {
		content string
		why     string
	}{
		"too old":        {fmt.Sprintf(`{"usd":50000,"fetched":%d}`, now.Add(-time.Hour-time.Minute).Unix()), "too old"},
		"from tomorrow":  {fmt.Sprintf(`{"usd":50000,"fetched":%d}`, now.Add(24*time.Hour).Unix()), "not in the past"},
		"no time":        {`{"usd":50000}`, "not in the past"},
		"negative time":  {`{"usd":50000,"fetched":-5}`, "not in the past"},
		"too low":        {fmt.Sprintf(`{"usd":999,"fetched":%d}`, now.Unix()), "implausible"},
		"too high":       {fmt.Sprintf(`{"usd":10000001,"fetched":%d}`, now.Unix()), "implausible"},
		"negative":       {fmt.Sprintf(`{"usd":-50000,"fetched":%d}`, now.Unix()), "implausible"},
		"no price":       {fmt.Sprintf(`{"fetched":%d}`, now.Unix()), "implausible"},
		"not json":       {`50000`, "cannot unmarshal"},
		"cut off":        {`{"usd":500`, "unexpected end"},
		"empty":          {``, "unexpected end"},
		"a huge number":  {fmt.Sprintf(`{"usd":1e999,"fetched":%d}`, now.Unix()), "1e999"},
		"price as words": {fmt.Sprintf(`{"usd":"50000","fetched":%d}`, now.Unix()), "cannot unmarshal"},
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		if err := os.WriteFile(path, []byte(c.content), 0o600); err != nil {
			t.Fatal(err)
		}
		r := &Rate{Path: path}
		err := r.Load(time.Hour)
		if err == nil || !strings.Contains(err.Error(), c.why) || r.USD() != 0 {
			t.Errorf("%s: err %v (want one naming %q), price %v", name, err, c.why, r.USD())
		}
	}
	// a clock a little behind the one that wrote the file is no reason
	path := filepath.Join(dir, "skew")
	kept(t, path, 50000, now.Add(30*time.Second))
	r := &Rate{Path: path}
	if err := r.Load(time.Hour); err != nil || r.USD() != 50000 {
		t.Errorf("30 s ahead: err %v, price %v", err, r.USD())
	}
	// a directory in the file's place
	r = &Rate{Path: dir}
	if err := r.Load(time.Hour); err == nil || r.USD() != 0 {
		t.Errorf("a directory: err %v, price %v", err, r.USD())
	}
}

// A fixed price neither reads nor writes the file, and no Path means no file.
func TestRateFixedAndNoPath(t *testing.T) {
	srv, price := feed(t)
	price.Store(61234)
	dir := t.TempDir()
	path := filepath.Join(dir, "p.json")
	kept(t, path, 50000, time.Now())
	before, _ := os.ReadFile(path)
	f := &Rate{Fixed: 70000, URL: srv.URL, Path: path}
	if err := f.Load(time.Hour); err != nil || f.USD() != 70000 {
		t.Fatalf("fixed: err %v, price %v", err, f.USD())
	}
	f.Run(context.Background(), time.Millisecond, time.Hour) // returns at once
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatalf("a fixed price wrote the file: %s", after)
	}

	// what cannot be written does not stop the price
	n := &Rate{URL: srv.URL, Path: filepath.Join(dir, "no-such-dir", "p.json")}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go n.Run(ctx, time.Hour, time.Hour)
	until(t, "a price without a writable file", func() bool { return n.USD() == 61234 })

	// no path: nothing is written, not into the working directory either
	cwd := t.TempDir()
	t.Chdir(cwd)
	o := &Rate{URL: srv.URL}
	if err := o.Load(time.Hour); err != nil {
		t.Fatal(err)
	}
	octx, ostop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { o.Run(octx, time.Hour, time.Hour); close(done) }()
	until(t, "a price without a file", func() bool { return o.USD() == 61234 })
	ostop()
	<-done // Run is past its save
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Fatalf("files written without a path: %v", es)
	}
	if es, _ := os.ReadDir(cwd); len(es) != 0 {
		t.Fatalf("files written without a path, into the working directory: %v", es)
	}
}

// A kept price is not used past stale, even while Run waits a whole period
// for its next look.
func TestRateStaleBetweenFetches(t *testing.T) {
	srv, _ := feed(t) // down
	path := filepath.Join(t.TempDir(), "p.json")
	stale := time.Hour
	kept(t, path, 50000, time.Now().Add(-stale+2*time.Second))
	r := &Rate{URL: srv.URL, Path: path}
	if err := r.Load(stale); err != nil || r.USD() != 50000 {
		t.Fatalf("young enough by 2 s: err %v, price %v", err, r.USD())
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go r.Run(ctx, time.Hour, stale) // one failed fetch now, the next in an hour
	time.Sleep(3 * time.Second)
	if p := r.USD(); p != 0 {
		t.Fatalf("a price past stale is still used: %v", p)
	}
}
