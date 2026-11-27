package gate

import (
	"context"
	"sync"
	"time"
)

// Allotment is Leo's rule for the stranger (t3) connection limit, re-set
// every tick (5 s in production):
//   - CPU at or above CPUOn: the limit drops to half the strangers connected.
//   - CPU below CPUOn and more than 90% of the limit in use: it grows by
//     max(10, 10%). A limit of 0 counts as full, so the relay reopens to
//     strangers once CPU is calm again.
//   - Otherwise it holds.
//
// The floor is 0, so a lasting flood locks strangers out completely within a
// few ticks; Max keeps a long calm spell from growing it without bound.
type Allotment struct {
	CPUOn float64
	Max   int
}

// Next is the limit after one tick, given the current limit, the strangers
// connected and the CPU share over the tick.
func (a Allotment) Next(limit, used int, cpu float64) int {
	if cpu >= a.CPUOn {
		return min(limit, used/2)
	}
	if used*10 > limit*9 || limit == 0 {
		return min(a.Max, limit+max(10, limit/10))
	}
	return limit
}

// slots is a semaphore whose size can change while it is held.
type slots struct {
	mu   sync.Mutex
	cap  int
	used int
	wake chan struct{} // closed and replaced whenever a slot may have freed
}

func newSlots(n int) *slots { return &slots{cap: n, wake: make(chan struct{})} }

// acquire waits up to d for a slot.
func (s *slots) acquire(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	for {
		s.mu.Lock()
		if s.used < s.cap {
			s.used++
			s.mu.Unlock()
			return true
		}
		w := s.wake
		s.mu.Unlock()
		select {
		case <-w:
		case <-t.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

func (s *slots) release() {
	s.mu.Lock()
	s.used--
	s.signal()
	s.mu.Unlock()
}

func (s *slots) setCap(n int) {
	s.mu.Lock()
	s.cap = n
	s.signal()
	s.mu.Unlock()
}

func (s *slots) signal() {
	close(s.wake)
	s.wake = make(chan struct{})
}
