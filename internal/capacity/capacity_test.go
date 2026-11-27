package capacity

import (
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func cfg() Config {
	return Config{Level: 0.9, Window: time.Minute, Cooldown: 24 * time.Hour, Every: 5 * time.Second} // 12 samples
}

func run(d *Detector, t0 time.Time, n int, cpu float64, limit int64) time.Time {
	for i := range n {
		d.Sample(t0.Add(time.Duration(i)*5*time.Second), cpu, limit)
	}
	return t0.Add(time.Duration(n) * 5 * time.Second)
}

func TestTriggersOnlyOnSustainedMemberLoad(t *testing.T) {
	t0 := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	var alerts atomic.Int32
	d, _ := New(cfg(), "", nil)
	d.Alert = func(Snapshot) { alerts.Add(1) }
	if now := run(d, t0, 11, 0.97, 0); func() bool { c, _ := d.SignupsClosed(now); return c }() {
		t.Fatal("closed before the window was full")
	}
	d, _ = New(cfg(), "", nil)
	d.Alert = func(Snapshot) { alerts.Add(1) }

	now := run(d, t0, 12, 0.97, 50) // strangers still served: a flood, not members
	if c, _ := d.SignupsClosed(now); c {
		t.Fatal("closed while strangers were still being served")
	}
	now = run(d, now, 10, 0.97, 0) // 10 of 12 samples: under 90%
	if c, _ := d.SignupsClosed(now); c {
		t.Fatal("closed with 10 of 12 samples at capacity")
	}
	now = run(d, now, 1, 0.97, 0)
	c, until := d.SignupsClosed(now)
	if !c || until.Sub(now) > 24*time.Hour || until.Sub(now) < 24*time.Hour-10*time.Second {
		t.Fatalf("closed=%v until %v (now %v)", c, until, now)
	}
	time.Sleep(10 * time.Millisecond)
	if alerts.Load() != 1 {
		t.Fatalf("%d alerts", alerts.Load())
	}
}

func TestToleratesOneDipInTen(t *testing.T) {
	t0 := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	d, _ := New(Config{Level: 0.9, Window: 50 * time.Second, Cooldown: 24 * time.Hour, Every: 5 * time.Second}, "", nil)
	now := run(d, t0, 9, 0.95, 0)
	now = run(d, now, 1, 0.85, 0) // 9 of 10
	if c, _ := d.SignupsClosed(now); !c {
		t.Fatal("one dip in ten prevented the trigger")
	}
	d2, _ := New(Config{Level: 0.9, Window: 50 * time.Second, Cooldown: 24 * time.Hour, Every: 5 * time.Second}, "", nil)
	now = run(d2, t0, 8, 0.95, 0)
	now = run(d2, now, 2, 0.85, 0) // 8 of 10
	if c, _ := d2.SignupsClosed(now); c {
		t.Fatal("two dips in ten still triggered")
	}
}

func TestCooldownRollsAndAlertsOncePerCooldown(t *testing.T) {
	t0 := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	var alerts atomic.Int32
	path := filepath.Join(t.TempDir(), "capacity.json")
	d, _ := New(cfg(), path, nil)
	d.Alert = func(Snapshot) { alerts.Add(1) }
	now := run(d, t0, 12, 0.95, 0)
	_, first := d.SignupsClosed(now)
	// load lasts another 20 h: the block extends to 24 h after the last trigger
	now = run(d, now.Add(20*time.Hour), 12, 0.95, 0)
	_, until := d.SignupsClosed(now)
	if !until.After(first.Add(19 * time.Hour)) {
		t.Fatalf("block did not roll: %v then %v", first, until)
	}
	time.Sleep(10 * time.Millisecond)
	if alerts.Load() != 1 {
		t.Fatalf("%d alerts within one cooldown, want 1", alerts.Load())
	}
	// calm afterwards: open 24 h after the last trigger, not at UTC midnight
	if c, _ := d.SignupsClosed(until.Add(-time.Minute)); !c {
		t.Fatal("opened early")
	}
	if c, _ := d.SignupsClosed(until.Add(time.Second)); c {
		t.Fatal("still closed after the cooldown")
	}
	// a restart keeps the block and the alert time
	d2, err := New(cfg(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c, u := d2.SignupsClosed(now); !c || !u.Equal(until) {
		t.Fatalf("after restart: closed=%v until %v, want %v", c, u, until)
	}
	d2.Alert = func(Snapshot) { alerts.Add(1) }
	run(d2, now, 12, 0.95, 0)
	time.Sleep(10 * time.Millisecond)
	if alerts.Load() != 1 {
		t.Fatal("restart re-sent the alert within the cooldown")
	}
	run(d2, first.Add(time.Hour), 12, 0.95, 0) // 25 h after the first alert
	time.Sleep(10 * time.Millisecond)
	if alerts.Load() != 2 {
		t.Fatalf("%d alerts after the cooldown, want 2", alerts.Load())
	}
}

func TestMessage(t *testing.T) {
	s := Snapshot{CPU: 0.93, Peak: 0.99, Window: 15 * time.Minute, T1: 120, T2: 40, Until: time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC)}
	m := s.Message("relay.example")
	for _, want := range []string{"93%", "15m0s", "120 t1", "2026-11-28 16:00", "scale up or out"} {
		if !strings.Contains(m, want) {
			t.Errorf("message lacks %q: %s", want, m)
		}
	}
}
