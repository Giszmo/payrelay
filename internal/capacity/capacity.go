// Package capacity notices when paying members alone keep the relay at its
// limit, closes new T1 signups for a 24 h cooldown and tells the admin to
// scale up or out.
//
// The trigger is CPU at Level (90%) or more with the stranger allotment
// already at 0, in at least 90% of the samples over the trailing Window
// (15 min). Allotment 0 means the strangers have been shed, so what is left
// is member load, not a flood. Each trigger closes signups until Cooldown
// (24 h) after it, so while the load lasts the block keeps extending. Top-ups
// and renewals are never blocked. The admin hears at most once per Cooldown.
package capacity

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
)

type Config struct {
	Level    float64       // CPU share, 0..1
	Window   time.Duration // how long the load must last
	Cooldown time.Duration // signups stay closed this long after a trigger
	Every    time.Duration // sample interval, to size the window
}

func DefaultConfig() Config {
	return Config{Level: 0.9, Window: 15 * time.Minute, Cooldown: 24 * time.Hour, Every: 5 * time.Second}
}

// Snapshot is what an alert reports.
type Snapshot struct {
	At       time.Time
	Window   time.Duration
	CPU      float64 // mean over the window
	Peak     float64
	T1, T2   int // members connected
	Until    time.Time
	Repeated bool // signups were already closed
}

type state struct {
	BlockedUntil time.Time `json:"blocked_until"`
	LastAlert    time.Time `json:"last_alert"`
}

type Detector struct {
	cfg   Config
	path  string // state file, so a restart keeps signups closed
	Alert func(Snapshot)

	mu      sync.Mutex
	hits    []bool // ring of samples over the window
	cpus    []float64
	next    int
	n       int
	st      state
	members func() (t1, t2 int)
}

// New loads the saved state from path ("" keeps it in memory only). members
// reports how many T1 and T2 connections are open, for the alert.
func New(cfg Config, path string, members func() (int, int)) (*Detector, error) {
	size := max(int(cfg.Window/cfg.Every), 1)
	d := &Detector{cfg: cfg, path: path, hits: make([]bool, size), cpus: make([]float64, size), members: members}
	if path != "" {
		b, err := os.ReadFile(path)
		switch {
		case err == nil:
			if err := json.Unmarshal(b, &d.st); err != nil {
				return nil, fmt.Errorf("capacity state %s: %w", path, err)
			}
		case !os.IsNotExist(err):
			return nil, err
		}
	}
	return d, nil
}

// Sample takes one interval's CPU share and the stranger allotment.
func (d *Detector) Sample(now time.Time, cpu float64, strangerLimit int64) {
	d.mu.Lock()
	d.hits[d.next] = cpu >= d.cfg.Level && strangerLimit == 0
	d.cpus[d.next] = cpu
	d.next = (d.next + 1) % len(d.hits)
	d.n = min(d.n+1, len(d.hits))
	if d.n < len(d.hits) {
		d.mu.Unlock()
		return
	}
	hit, sum, peak := 0, 0.0, 0.0
	for i, h := range d.hits {
		if h {
			hit++
		}
		sum += d.cpus[i]
		peak = max(peak, d.cpus[i])
	}
	if hit*10 < len(d.hits)*9 {
		d.mu.Unlock()
		return
	}
	snap := Snapshot{At: now, Window: d.cfg.Window, CPU: sum / float64(len(d.hits)), Peak: peak, Repeated: now.Before(d.st.BlockedUntil)}
	d.st.BlockedUntil = now.Add(d.cfg.Cooldown)
	snap.Until = d.st.BlockedUntil
	alert := d.Alert != nil && now.Sub(d.st.LastAlert) >= d.cfg.Cooldown
	if alert {
		d.st.LastAlert = now
	}
	d.save()
	d.mu.Unlock()
	if alert {
		if d.members != nil {
			snap.T1, snap.T2 = d.members()
		}
		go d.Alert(snap)
	}
}

// save writes the state; the caller holds mu. A failed write only loses the
// block across a restart, so it is not fatal.
func (d *Detector) save() {
	if d.path == "" {
		return
	}
	b, _ := json.Marshal(d.st)
	tmp := d.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		os.Rename(tmp, d.path)
	}
}

// SignupsClosed reports whether new T1 signups are refused, and until when.
func (d *Detector) SignupsClosed(now time.Time) (bool, time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return now.Before(d.st.BlockedUntil), d.st.BlockedUntil
}

// Message is the admin alert text.
func (s Snapshot) Message(relay string) string {
	again := ""
	if s.Repeated {
		again = " again"
	}
	return fmt.Sprintf("%s is at capacity%s: CPU averaged %.0f%% (peak %.0f%%) over the last %v with strangers already shed to zero, so paying members alone fill it. "+
		"Connected members: %d t1, %d t2. New t1 signups are closed until %s UTC (top-ups and renewals still work). Please scale up or out.",
		relay, again, 100*s.CPU, 100*s.Peak, s.Window, s.T1, s.T2, s.Until.UTC().Format("2006-01-02 15:04"))
}
