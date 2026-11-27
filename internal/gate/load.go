package gate

import (
	"math"
	"runtime"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Load decides whether the relay is strained. While it is, unknown-key AUTHs
// from connections without a stranger slot are dropped, refused non-members
// are struck when their short wait to AUTH runs out, non-member writes and
// COUNTs hear auth-required, and T2 queries queue behind T1. How many
// strangers are served is the allotment's job (Gate.Step), which sheds them
// a half per tick rather than all at once. Two signals, either one strains:
//   - CPU: the process's CPU time over the last interval, as a share of
//     GOMAXPROCS. This is the main one: a flood saturates the cores long
//     before goroutines queue for them.
//   - Go scheduler latency p99: how long runnable goroutines wait for a CPU,
//     which catches saturation from outside the process (a TLS proxy on the
//     same cores). Off when On is 0, the default: it never fired in testing.
//
// Strain turns on at once when a signal crosses its On level, and turns off
// only after both have stayed below their Off levels for the cooldown, so
// strangers do not flap in and out at the edge of saturation. If strain comes
// back within a minute of relaxing, the next cooldown doubles, up to MaxCooldown.
type Load struct {
	On, Off       time.Duration // scheduler latency p99 levels
	CPUOn, CPUOff float64       // CPU share levels, 0..1; 0 disables the CPU signal
	Cooldown      time.Duration
	MaxCooldown   time.Duration

	strained  atomic.Bool
	forced    atomic.Int32 // 0 auto, 1 forced strained, -1 forced relaxed
	mu        sync.Mutex
	calmSince time.Time
	relaxedAt time.Time
	cooldown  time.Duration // current, after backoff
	lastP99   atomic.Int64
	lastCPU   atomic.Uint64 // float64 bits
	peakP99   atomic.Int64
	peakCPU   atomic.Uint64

	// OnStrain runs (in the sampling goroutine) each time strain turns on.
	OnStrain func()
}

func (l *Load) Strained() bool {
	switch l.forced.Load() {
	case 1:
		return true
	case -1:
		return false
	}
	return l.strained.Load()
}

// Force pins the state: 1 strained, -1 relaxed, 0 back to measuring.
func (l *Load) Force(v int32) {
	was := l.Strained()
	l.forced.Store(v)
	if !was && l.Strained() && l.OnStrain != nil {
		l.OnStrain()
	}
}

func (l *Load) P99() time.Duration { return time.Duration(l.lastP99.Load()) }
func (l *Load) CPU() float64       { return math.Float64frombits(l.lastCPU.Load()) }

// Peaks returns the highest p99 and CPU share seen since the last call.
func (l *Load) Peaks() (time.Duration, float64) {
	return time.Duration(l.peakP99.Swap(0)), math.Float64frombits(l.peakCPU.Swap(0))
}

// Observe feeds one sample taken at now: scheduler latency p99 and CPU share.
func (l *Load) Observe(p99 time.Duration, cpu float64, now time.Time) {
	l.lastP99.Store(int64(p99))
	l.lastCPU.Store(math.Float64bits(cpu))
	if int64(p99) > l.peakP99.Load() {
		l.peakP99.Store(int64(p99))
	}
	if cpu > math.Float64frombits(l.peakCPU.Load()) {
		l.peakCPU.Store(math.Float64bits(cpu))
	}
	cpuOn := l.CPUOn > 0 && cpu >= l.CPUOn
	cpuCalm := l.CPUOn <= 0 || cpu < l.CPUOff
	latOn := l.On > 0 && p99 >= l.On
	latCalm := l.On <= 0 || p99 < l.Off

	l.mu.Lock()
	defer l.mu.Unlock()
	if latOn || cpuOn {
		l.calmSince = time.Time{}
		if !l.strained.Swap(true) {
			switch {
			case l.cooldown == 0:
				l.cooldown = l.Cooldown
			case !l.relaxedAt.IsZero() && now.Sub(l.relaxedAt) < time.Minute:
				l.cooldown = min(2*l.cooldown, max(l.MaxCooldown, l.Cooldown))
			default:
				l.cooldown = l.Cooldown
			}
			if l.forced.Load() == 0 && l.OnStrain != nil {
				go l.OnStrain()
			}
		}
		return
	}
	if !l.strained.Load() {
		return
	}
	if !latCalm || !cpuCalm {
		l.calmSince = time.Time{}
		return
	}
	if l.calmSince.IsZero() {
		l.calmSince = now
	}
	if now.Sub(l.calmSince) >= l.cooldown {
		l.strained.Store(false)
		l.calmSince = time.Time{}
		l.relaxedAt = now
	}
}

// Run samples the scheduler latency histogram every interval until stop closes.
func (l *Load) Run(interval time.Duration, stop <-chan struct{}) {
	s := []metrics.Sample{{Name: "/sched/latencies:seconds"}}
	metrics.Read(s)
	prev := cloneCounts(s[0].Value.Float64Histogram())
	prevCPU, prevAt := processCPU(), time.Now()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			metrics.Read(s)
			h := s[0].Value.Float64Histogram()
			cpu := processCPU()
			// GOMAXPROCS is read each time: Go 1.25 adjusts it to cgroup limits at runtime
			share := (cpu - prevCPU).Seconds() / now.Sub(prevAt).Seconds() / float64(runtime.GOMAXPROCS(0))
			l.Observe(quantile(h, prev, 0.99), share, now)
			prev, prevCPU, prevAt = cloneCounts(h), cpu, now
		}
	}
}

// CPUShare returns a function giving this process's CPU time as a share of
// GOMAXPROCS since its previous call (the first call measures from now).
func CPUShare() func() float64 {
	prev, at := processCPU(), time.Now()
	return func() float64 {
		cpu, now := processCPU(), time.Now()
		share := (cpu - prev).Seconds() / now.Sub(at).Seconds() / float64(runtime.GOMAXPROCS(0))
		prev, at = cpu, now
		return share
	}
}

// processCPU is user plus system time of this process.
func processCPU() time.Duration {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func cloneCounts(h *metrics.Float64Histogram) []uint64 {
	return append([]uint64(nil), h.Counts...)
}

// quantile of the samples added to h since the counts in prev.
func quantile(h *metrics.Float64Histogram, prev []uint64, q float64) time.Duration {
	var total uint64
	for i, c := range h.Counts {
		total += c - prev[i]
	}
	if total == 0 {
		return 0
	}
	want := uint64(math.Ceil(q * float64(total)))
	var acc uint64
	for i, c := range h.Counts {
		acc += c - prev[i]
		if acc >= want {
			// upper bound of the bucket; the last bucket is +Inf, use its lower bound
			b := h.Buckets[i+1]
			if math.IsInf(b, 1) {
				b = h.Buckets[i]
			}
			return time.Duration(b * float64(time.Second))
		}
	}
	return 0
}
